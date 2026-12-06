// Package handler — recurring_expenses.go: user-owned expense schedules. Due
// occurrences become ordinary unclaimed drafts and are never auto-submitted.
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"expense/services"
)

const maxRecurrenceCatchUp = 100

type recurrenceRequest struct {
	Name          string               `json:"name"`
	Frequency     string               `json:"frequency"`
	IntervalCount int                  `json:"interval_count"`
	StartDate     string               `json:"start_date"`
	EndDate       string               `json:"end_date"`
	AsOf          string               `json:"as_of"`
	Template      manualExpenseRequest `json:"template"`
}

// recurrenceAsOf uses the browser/workspace calendar date around midnight while
// bounding arbitrary future generation. Generated rows remain unclaimed drafts.
func recurrenceAsOf(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = time.Now().Format("2006-01-02")
	}
	day, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, services.BadRequest("as_of must be YYYY-MM-DD")
	}
	if day.After(time.Now().Add(36 * time.Hour)) {
		return time.Time{}, services.BadRequest("as_of cannot be more than one day in the future")
	}
	return day, nil
}

type recurrenceGeneration struct {
	Created    int `json:"created"`
	Duplicates int `json:"duplicates"`
}

func advanceRecurrenceDate(anchor, current time.Time, frequency string, interval int) time.Time {
	switch frequency {
	case "daily":
		return current.AddDate(0, 0, interval)
	case "weekly":
		return current.AddDate(0, 0, interval*7)
	case "monthly":
		// Calculate from the target month rather than adding a day-of-month that
		// may not exist. Retain the original anchor day where possible, clamping
		// only short months (for example Jan 31 -> Feb 28 -> Mar 31).
		first := time.Date(current.Year(), current.Month()+time.Month(interval), 1, 0, 0, 0, 0, current.Location())
		lastDay := first.AddDate(0, 1, -1).Day()
		day := anchor.Day()
		if day > lastDay {
			day = lastDay
		}
		return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, current.Location())
	case "yearly":
		year := current.Year() + interval
		month := anchor.Month()
		lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, current.Location()).Day()
		day := anchor.Day()
		if day > lastDay {
			day = lastDay
		}
		return time.Date(year, month, day, 0, 0, 0, 0, current.Location())
	default:
		return current
	}
}

func normalizeRecurrence(req *recurrenceRequest) error {
	req.Name = cleanExpenseText(req.Name, 200)
	req.Frequency = strings.ToLower(strings.TrimSpace(req.Frequency))
	if req.Name == "" {
		return services.BadRequest("recurring expense name is required")
	}
	if req.Frequency != "daily" && req.Frequency != "weekly" && req.Frequency != "monthly" && req.Frequency != "yearly" {
		return services.BadRequest("frequency must be daily, weekly, monthly or yearly")
	}
	if req.IntervalCount == 0 {
		req.IntervalCount = 1
	}
	if req.IntervalCount < 1 || req.IntervalCount > 52 {
		return services.BadRequest("repeat interval must be between 1 and 52")
	}
	if _, err := time.Parse("2006-01-02", req.StartDate); err != nil {
		return services.BadRequest("start_date must be YYYY-MM-DD")
	}
	if req.EndDate != "" {
		if _, err := time.Parse("2006-01-02", req.EndDate); err != nil {
			return services.BadRequest("end_date must be YYYY-MM-DD")
		}
		if req.EndDate < req.StartDate {
			return services.BadRequest("end_date must not be before start_date")
		}
	}
	req.Template.ReceiptKey = nil // each occurrence needs its own supporting bill
	if err := normalizeManualExpense(&req.Template); err != nil {
		return err
	}
	return nil
}

// materializeRecurrence locks one schedule so concurrent requests cannot both
// advance it. The database occurrence unique key is a second idempotency guard.
func materializeRecurrence(ctx context.Context, tx services.Querier, p services.Principal, id uuid.UUID, today time.Time) (recurrenceGeneration, error) {
	var result recurrenceGeneration
	var frequency string
	var interval int
	var anchor, next time.Time
	var end *time.Time
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT frequency,interval_count,start_date,next_run_on,end_date,template
		FROM recurring_expenses WHERE id=$1 AND org_id=$2 AND user_id=$3 AND is_active AND deleted_at IS NULL FOR UPDATE`,
		id, p.OrgID, p.UserID).Scan(&frequency, &interval, &anchor, &next, &end, &raw)
	if err == pgx.ErrNoRows {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	var template manualExpenseRequest
	if err := json.Unmarshal(raw, &template); err != nil {
		return result, fmt.Errorf("stored recurring expense template is invalid: %w", err)
	}
	processed := 0
	for !next.After(today) && (end == nil || !next.After(*end)) {
		if processed >= maxRecurrenceCatchUp {
			return result, services.Conflict("this schedule has more than 100 pending occurrences; adjust its start date before generating drafts")
		}
		template.SpentOn = next.Format("2006-01-02")
		template.RecurrenceID = &id
		template.OccurrenceDate = template.SpentOn
		_, err = insertManualExpense(ctx, tx, p, template)
		if err == pgx.ErrNoRows {
			result.Duplicates++
		} else if err != nil {
			return result, err
		} else {
			result.Created++
		}
		processed++
		next = advanceRecurrenceDate(anchor, next, frequency, interval)
	}
	_, err = tx.Exec(ctx, `UPDATE recurring_expenses SET next_run_on=$4,
		last_generated_on=CASE WHEN $5>0 THEN $6::date ELSE last_generated_on END,updated_at=now()
		WHERE id=$1 AND org_id=$2 AND user_id=$3`, id, p.OrgID, p.UserID, next, result.Created, today)
	return result, err
}

func (h *Handler) CreateRecurringExpense(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req recurrenceRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if err := normalizeRecurrence(&req); err != nil {
		services.Error(w, r, err)
		return
	}
	asOf, err := recurrenceAsOf(req.AsOf)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var id uuid.UUID
	var generated recurrenceGeneration
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		if _, err := resolveExpenseClient(r.Context(), tx, p, &req.Template); err != nil {
			return err
		}
		template, err := json.Marshal(req.Template)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(r.Context(), `INSERT INTO recurring_expenses
			(org_id,user_id,name,frequency,interval_count,start_date,next_run_on,end_date,template)
			VALUES ($1,$2,$3,$4,$5,$6::date,$6::date,NULLIF($7,'')::date,$8) RETURNING id`,
			p.OrgID, p.UserID, req.Name, req.Frequency, req.IntervalCount, req.StartDate, req.EndDate, string(template)).Scan(&id); err != nil {
			return err
		}
		generated, err = materializeRecurrence(r.Context(), tx, p, id, asOf)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id, "generation": generated})
}

func (h *Handler) ListRecurringExpenses(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	asOf, err := recurrenceAsOf(r.URL.Query().Get("as_of"))
	if err != nil {
		services.Error(w, r, err)
		return
	}
	ids := []uuid.UUID{}
	rows, err := h.DB.Query(r.Context(), `SELECT id FROM recurring_expenses
		WHERE org_id=$1 AND user_id=$2 AND deleted_at IS NULL ORDER BY created_at DESC`, p.OrgID, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			services.Error(w, r, err)
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	generated := recurrenceGeneration{}
	for _, id := range ids {
		err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
			result, err := materializeRecurrence(r.Context(), tx, p, id, asOf)
			generated.Created += result.Created
			generated.Duplicates += result.Duplicates
			return err
		})
		if err != nil {
			services.Error(w, r, err)
			return
		}
	}
	rows, err = h.DB.Query(r.Context(), `SELECT id,name,frequency,interval_count,start_date,next_run_on,end_date,
		template,is_active,last_generated_on,created_at FROM recurring_expenses
		WHERE org_id=$1 AND user_id=$2 AND deleted_at IS NULL ORDER BY created_at DESC`, p.OrgID, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var name, frequency string
		var interval int
		var start, next, created time.Time
		var end, last *time.Time
		var template map[string]any
		var active bool
		if err := rows.Scan(&id, &name, &frequency, &interval, &start, &next, &end, &template, &active, &last, &created); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "name": name, "frequency": frequency,
			"interval_count": interval, "start_date": start, "next_run_on": next, "end_date": end,
			"template": template, "is_active": active, "last_generated_on": last, "created_at": created})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out, "generation": generated})
}

func (h *Handler) SetRecurringExpenseState(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Action string `json:"action"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var query string
	switch req.Action {
	case "pause":
		query = `UPDATE recurring_expenses SET is_active=false,updated_at=now() WHERE id=$1 AND org_id=$2 AND user_id=$3 AND is_active AND deleted_at IS NULL`
	case "resume":
		query = `UPDATE recurring_expenses SET is_active=true,updated_at=now() WHERE id=$1 AND org_id=$2 AND user_id=$3 AND NOT is_active AND deleted_at IS NULL`
	case "delete":
		query = `UPDATE recurring_expenses SET is_active=false,deleted_at=now(),deleted_by=$4,updated_at=now() WHERE id=$1 AND org_id=$2 AND user_id=$3 AND deleted_at IS NULL`
	default:
		services.Error(w, r, services.BadRequest("action must be pause, resume or delete"))
		return
	}
	args := []any{services.IDFromPath(r, "id"), p.OrgID, p.UserID}
	if req.Action == "delete" {
		args = append(args, p.UserID)
	}
	tag, err := h.DB.Exec(r.Context(), query, args...)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("schedule not found or already in that state"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": req.Action + "d"})
}
