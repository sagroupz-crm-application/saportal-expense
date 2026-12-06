// Package handler — manual_expenses.go: standalone draft expenses and
// server-calculated manual mileage for visits whose GPS trail is incomplete.
package handler

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"expense/services"
)

var standaloneExpenseTypes = map[string]bool{
	"travel": true, "toll": true, "parking": true, "meal": true,
	"flight": true, "train": true, "bus": true, "hotel": true,
	"food": true, "other": true,
}

var expensePaymentModes = map[string]bool{
	"personal_cash_card": true, "company_card": true, "cash": true, "other": true,
}

type manualExpenseRequest struct {
	Type           string     `json:"type"`
	Amount         float64    `json:"amount"`
	Km             float64    `json:"km"`
	Vehicle        string     `json:"vehicle"`
	SpentOn        string     `json:"spent_on"`
	Currency       string     `json:"currency"`
	PaymentMode    string     `json:"payment_mode"`
	Merchant       string     `json:"merchant"`
	Purpose        string     `json:"purpose"`
	StartLocation  string     `json:"start_location"`
	EndLocation    string     `json:"end_location"`
	RouteStops     []string   `json:"route_stops"`
	RoundTrip      bool       `json:"round_trip"`
	ClientID       *uuid.UUID `json:"client_id"`
	ReceiptKey     *string    `json:"receipt_key"`
	Note           *string    `json:"note"`
	RecurrenceID   *uuid.UUID `json:"-"`
	OccurrenceDate string     `json:"-"`
}

type expenseClientSnapshot struct {
	ID      uuid.UUID
	Name    string
	Address *string
	Lat     *float64
	Lng     *float64
}

// resolveExpenseClient enforces the same workspace boundary as the client
// master. The snapshot copied to an expense is deliberately immutable: later
// client-master edits cannot rewrite a submitted claim's destination history.
func resolveExpenseClient(ctx context.Context, q services.Querier, p services.Principal, req *manualExpenseRequest) (*expenseClientSnapshot, error) {
	if req.ClientID == nil {
		return nil, nil
	}
	var client expenseClientSnapshot
	err := q.QueryRow(ctx, `
		SELECT id,name,address,lat,lng FROM clients
		WHERE id=$1 AND org_id IN (SELECT id FROM organizations WHERE workspace_id=client_workspace_id($2))`,
		*req.ClientID, p.OrgID).Scan(&client.ID, &client.Name, &client.Address, &client.Lat, &client.Lng)
	if err == pgx.ErrNoRows {
		return nil, services.BadRequest("selected client is not available in this workspace")
	}
	if err != nil {
		return nil, err
	}
	if req.Type == "travel" && strings.TrimSpace(req.EndLocation) == "" && client.Address != nil {
		req.EndLocation = cleanExpenseText(*client.Address, 500)
	}
	return &client, nil
}

type manualExpenseResult struct {
	ID     uuid.UUID `json:"id"`
	Amount float64   `json:"amount"`
	Km     float64   `json:"km"`
	Rate   float64   `json:"rate_per_km,omitempty"`
}

func cleanExpenseText(value string, max int) string {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return string(runes[:max])
}

func normalizeManualExpense(req *manualExpenseRequest) error {
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	if !standaloneExpenseTypes[req.Type] {
		return services.BadRequest("unsupported expense type")
	}
	req.Purpose = cleanExpenseText(req.Purpose, 500)
	if req.Purpose == "" {
		return services.BadRequest("purpose is required")
	}
	if req.SpentOn == "" {
		req.SpentOn = time.Now().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", req.SpentOn); err != nil {
		return services.BadRequest("spent_on must be YYYY-MM-DD")
	}
	req.Currency = strings.ToUpper(strings.TrimSpace(req.Currency))
	if req.Currency == "" {
		req.Currency = "INR"
	}
	if len(req.Currency) != 3 {
		return services.BadRequest("currency must be a three-letter code")
	}
	for _, r := range req.Currency {
		if r < 'A' || r > 'Z' {
			return services.BadRequest("currency must be a three-letter code")
		}
	}
	req.PaymentMode = strings.TrimSpace(req.PaymentMode)
	if req.PaymentMode == "" {
		req.PaymentMode = "personal_cash_card"
	}
	if !expensePaymentModes[req.PaymentMode] {
		return services.BadRequest("unsupported payment mode")
	}
	req.Merchant = cleanExpenseText(req.Merchant, 300)
	req.StartLocation = cleanExpenseText(req.StartLocation, 500)
	req.EndLocation = cleanExpenseText(req.EndLocation, 500)
	if len(req.RouteStops) > 8 {
		return services.BadRequest("a mileage route can contain at most 8 stops")
	}
	for index := range req.RouteStops {
		req.RouteStops[index] = cleanExpenseText(req.RouteStops[index], 500)
	}
	if req.RouteStops == nil {
		req.RouteStops = []string{}
	}
	if req.Type == "travel" {
		if req.Vehicle != "two_wheeler" && req.Vehicle != "car" {
			return services.BadRequest("vehicle must be two_wheeler or car for mileage")
		}
		if math.IsNaN(req.Km) || math.IsInf(req.Km, 0) || req.Km <= 0 || req.Km > 2000 {
			return services.BadRequest("mileage distance must be greater than 0 and at most 2000 km")
		}
		return nil
	}
	if math.IsNaN(req.Amount) || math.IsInf(req.Amount, 0) || req.Amount <= 0 || req.Amount > 10000000 {
		return services.BadRequest("amount must be greater than 0")
	}
	req.Km, req.Vehicle, req.RoundTrip = 0, "", false
	req.StartLocation, req.EndLocation, req.RouteStops = "", "", []string{}
	return nil
}

func mileageTotalKm(distance float64, roundTrip bool) float64 {
	if roundTrip {
		distance *= 2
	}
	return math.Round(distance*100) / 100
}

func mileageAmount(distance, rate float64) float64 {
	return math.Round(distance*rate*100) / 100
}

func lookupMileageRate(ctx context.Context, q services.Querier, orgID uuid.UUID, vehicle, spentOn string) (float64, error) {
	var rate float64
	err := q.QueryRow(ctx, `
		WITH RECURSIVE up AS (
			SELECT id,parent_id,0 AS depth FROM organizations WHERE id=$1
			UNION ALL
			SELECT o.id,o.parent_id,up.depth+1 FROM organizations o JOIN up ON o.parent_id=up.id
		)
		SELECT er.rate_per_km FROM up
		JOIN expense_rates er ON er.org_id=up.id
		WHERE er.vehicle=$2::vehicle_type AND er.is_active AND er.effective_from<=$3::date
		ORDER BY up.depth,er.effective_from DESC LIMIT 1`, orgID, vehicle, spentOn).Scan(&rate)
	if err == pgx.ErrNoRows {
		return 0, services.Conflict("no active mileage rate is configured for " + vehicle + " on " + spentOn)
	}
	return rate, err
}

func insertManualExpense(ctx context.Context, q services.Querier, p services.Principal, req manualExpenseRequest) (manualExpenseResult, error) {
	var result manualExpenseResult
	if err := normalizeManualExpense(&req); err != nil {
		return result, err
	}
	amount := req.Amount
	km := 0.0
	rate := 0.0
	if req.Type == "travel" {
		km = mileageTotalKm(req.Km, req.RoundTrip)
		var err error
		rate, err = lookupMileageRate(ctx, q, p.OrgID, req.Vehicle, req.SpentOn)
		if err != nil {
			return result, err
		}
		amount = mileageAmount(km, rate)
	} else {
		amount = math.Round(amount*100) / 100
	}
	client, err := resolveExpenseClient(ctx, q, p, &req)
	if err != nil {
		return result, err
	}
	var clientName *string
	var clientAddress *string
	var clientLat, clientLng *float64
	if client != nil {
		clientName, clientAddress, clientLat, clientLng = &client.Name, client.Address, client.Lat, client.Lng
	}
	err = q.QueryRow(ctx, `
		INSERT INTO expenses (org_id,user_id,type,amount,km,rate_snapshot,receipt_key,note,spent_on,
			vehicle,distance_source,merchant,currency,payment_mode,purpose,start_location,end_location,route_stops,round_trip,
			client_id,client_name_snapshot,client_address,client_lat,client_lng,recurrence_id,occurrence_date)
		VALUES ($1,$2,$3::expense_type,$4,NULLIF($5,0),NULLIF($6,0),$7,$8,$9::date,
			NULLIF($10,'')::vehicle_type,'manual',NULLIF($11,''),$12,$13,$14,
			NULLIF($15,''),NULLIF($16,''),$17,$18,$19,$20,$21,$22,$23,$24,NULLIF($25,'')::date)
		ON CONFLICT (recurrence_id,occurrence_date) WHERE recurrence_id IS NOT NULL DO NOTHING
		RETURNING id`, p.OrgID, p.UserID, req.Type, amount, km, rate, req.ReceiptKey, req.Note,
		req.SpentOn, req.Vehicle, req.Merchant, req.Currency, req.PaymentMode, req.Purpose,
		req.StartLocation, req.EndLocation, req.RouteStops, req.RoundTrip,
		req.ClientID, clientName, clientAddress, clientLat, clientLng, req.RecurrenceID, req.OccurrenceDate).Scan(&result.ID)
	if err != nil {
		return result, err
	}
	result.Amount, result.Km, result.Rate = amount, km, rate
	return result, nil
}

// CreateManualExpense saves a standalone draft line. The server, not the UI,
// calculates mileage from distance, round-trip selection and the effective rate.
func (h *Handler) CreateManualExpense(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req manualExpenseRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var result manualExpenseResult
	err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		var err error
		result, err = insertManualExpense(r.Context(), tx, p, req)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, result)
}

// CreateBulkExpenses saves up to 100 reviewed lines atomically. Any invalid row
// rejects the batch so the user never mistakes a partial import for a full save.
func (h *Handler) CreateBulkExpenses(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Expenses []manualExpenseRequest `json:"expenses"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if len(req.Expenses) == 0 || len(req.Expenses) > 100 {
		services.Error(w, r, services.BadRequest("expenses must contain 1..100 entries"))
		return
	}
	results := []manualExpenseResult{}
	err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		for index, item := range req.Expenses {
			result, err := insertManualExpense(r.Context(), tx, p, item)
			if err != nil {
				return fmt.Errorf("expense row %d: %w", index+1, err)
			}
			results = append(results, result)
		}
		return nil
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	totalAmount, totalKm := 0.0, 0.0
	for _, item := range results {
		totalAmount += item.Amount
		totalKm += item.Km
	}
	services.JSON(w, http.StatusCreated, map[string]any{
		"data": results, "count": len(results), "total_amount": math.Round(totalAmount*100) / 100,
		"total_km": math.Round(totalKm*100) / 100,
	})
}

// ListExpenseRates returns the nearest effective organization rate for each
// vehicle, including inherited root-company rates for suborganizations.
func (h *Handler) ListExpenseRates(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	spentOn := strings.TrimSpace(r.URL.Query().Get("spent_on"))
	rows, err := h.DB.Query(r.Context(), `
		WITH RECURSIVE up AS (
			SELECT id,parent_id,0 AS depth FROM organizations WHERE id=$1
			UNION ALL
			SELECT o.id,o.parent_id,up.depth+1 FROM organizations o JOIN up ON o.parent_id=up.id
		), ranked AS (
			SELECT er.vehicle::text,er.rate_per_km,er.km_cap_daily,er.effective_from,
				row_number() OVER(PARTITION BY er.vehicle ORDER BY up.depth,er.effective_from DESC) AS rn
			FROM up JOIN expense_rates er ON er.org_id=up.id
			WHERE er.is_active AND er.effective_from<=COALESCE(NULLIF($2,'')::date,CURRENT_DATE)
		)
		SELECT vehicle,rate_per_km,km_cap_daily,effective_from FROM ranked WHERE rn=1 ORDER BY vehicle`,
		p.OrgID, spentOn)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var vehicle string
		var rate, capKm float64
		var effective time.Time
		if err := rows.Scan(&vehicle, &rate, &capKm, &effective); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"vehicle": vehicle, "rate_per_km": rate,
			"km_cap_daily": capKm, "effective_from": effective})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}
