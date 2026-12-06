// Package handler — expenses.go: per-visit expense lines with rate snapshots.
package handler

import (
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"expense/services"
)

// Handler bundles expense service dependencies.
type Handler struct {
	DB   *services.Pool
	Blob *services.Blob
}

type expenseRequest struct {
	VisitID    uuid.UUID `json:"visit_id"`
	Type       string    `json:"type"` // travel | toll | parking | meal | other
	Amount     float64   `json:"amount"`
	ReceiptKey *string   `json:"receipt_key"`
	Note       *string   `json:"note"`
}

// CreateExpense adds an expense line to a visit. Travel expenses are
// auto-computed from visit km x the user's vehicle rate (rate snapshot).
func (h *Handler) CreateExpense(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req expenseRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	switch req.Type {
	case "travel", "toll", "parking", "meal", "other":
	default:
		services.Error(w, r, services.BadRequest("type must be travel|toll|parking|meal|other"))
		return
	}

	var amount, km, rate float64
	vehicleName := ""
	distanceSource := "legacy"
	spentOn := time.Now().Format("2006-01-02")
	if req.Type == "travel" {
		// Auto from the live visit trail x the effective vehicle rate. Manual
		// distance is handled separately by CreateManualExpense.
		var vehicle *string
		var visitDay time.Time
		err := h.DB.QueryRow(r.Context(), `
			SELECT v.km, u.vehicle::text, dl.day
			FROM visits v JOIN users u ON u.id = v.user_id
			JOIN daily_logs dl ON dl.id=v.daily_log_id
			WHERE v.id = $1 AND v.org_id = $2 AND v.user_id = $3`,
			req.VisitID, p.OrgID, p.UserID).Scan(&km, &vehicle, &visitDay)
		if errors.Is(err, pgx.ErrNoRows) {
			services.Error(w, r, services.NotFound("visit not found"))
			return
		}
		if err != nil {
			services.Error(w, r, err)
			return
		}
		if vehicle == nil {
			services.Error(w, r, services.BadRequest("user has no vehicle type configured"))
			return
		}
		vehicleName = *vehicle
		distanceSource = "gps_live"
		spentOn = visitDay.Format("2006-01-02")
		if err := h.DB.QueryRow(r.Context(), `
			SELECT rate_per_km FROM expense_rates
			WHERE org_id = $1 AND vehicle = $2 AND is_active AND effective_from <= $3::date
			ORDER BY effective_from DESC LIMIT 1`,
			p.OrgID, *vehicle, visitDay).Scan(&rate); err != nil {
			services.Error(w, r, services.Conflict("no expense rate configured for vehicle "+*vehicle))
			return
		}
		// Daily km cap check + anomaly flag (organization-configurable).
		var capKm float64
		_ = h.DB.QueryRow(r.Context(), `
			SELECT km_cap_daily FROM expense_rates
			WHERE org_id = $1 AND vehicle = $2 AND is_active AND effective_from <= $3::date
			ORDER BY effective_from DESC LIMIT 1`, p.OrgID, *vehicle, visitDay).Scan(&capKm)
		var dayKm float64
		_ = h.DB.QueryRow(r.Context(), `
			SELECT COALESCE(sum(v.km),0) FROM visits v
			JOIN daily_logs dl ON dl.id = v.daily_log_id
			WHERE v.user_id = $1 AND dl.day = $2::date`, p.UserID, visitDay).Scan(&dayKm)
		if dayKm > capKm {
			_, _ = h.DB.Exec(r.Context(),
				`UPDATE visits SET km_flagged = true WHERE id = $1`, req.VisitID)
		}
		amount = mileageAmount(km, rate)
	} else {
		if req.Amount <= 0 {
			services.Error(w, r, services.BadRequest("amount must be > 0"))
			return
		}
		amount = req.Amount
	}

	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		INSERT INTO expenses (org_id, visit_id, user_id, type, amount, km, rate_snapshot, receipt_key, note,
			vehicle,distance_source,spent_on)
		VALUES ($1,$2,$3,$4,$5,NULLIF($6,0),NULLIF($7,0),$8,$9,
			NULLIF($10,'')::vehicle_type,$11,$12::date) RETURNING id`,
		p.OrgID, req.VisitID, p.UserID, req.Type, amount, km, rate, req.ReceiptKey, req.Note,
		vehicleName, distanceSource, spentOn).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id, "amount": amount})
}

// ListExpenses returns the caller's expenses (or organization-wide for approvers).
func (h *Handler) ListExpenses(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	q := r.URL.Query()
	scopeOwn := p.Role.IsFieldStaff()
	rows, err := h.DB.Query(r.Context(), `
		SELECT e.id,e.visit_id,e.trip_id,e.user_id,u.name,e.type::text,e.amount,e.km,
			e.rate_snapshot,e.receipt_key,e.note,e.spent_on,e.created_at,e.vehicle::text,
			e.distance_source,e.merchant,e.currency,e.payment_mode,e.purpose,
			e.start_location,e.end_location,e.route_stops,e.round_trip,
			e.client_id,e.client_name_snapshot,e.client_address,e.client_lat,e.client_lng,e.recurrence_id,
			EXISTS(SELECT 1 FROM claim_items ci WHERE ci.expense_id=e.id) AS claimed
		FROM expenses e JOIN users u ON u.id=e.user_id
		WHERE org_in_subtree(e.org_id,$1) AND e.is_active
		  AND (NOT $2 OR e.user_id=$3)
		  AND ($4::text='' OR e.type::text=$4)
		  AND ($5::text='' OR e.visit_id=$5::uuid)
		  AND (NOT $6 OR NOT EXISTS(SELECT 1 FROM claim_items ci WHERE ci.expense_id=e.id))
		  AND (NOT $7 OR (e.visit_id IS NULL AND e.trip_id IS NULL))
		ORDER BY e.spent_on DESC,e.created_at DESC LIMIT $8 OFFSET $9`,
		p.OrgID, scopeOwn, p.UserID, q.Get("type"), q.Get("visit_id"),
		q.Get("unclaimed") == "1", q.Get("standalone") == "1", pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, uid uuid.UUID
		var vid, tripID *uuid.UUID
		var uname, typ, distanceSource, currency, paymentMode string
		var amount float64
		var km, rate *float64
		var receipt, note, vehicle, merchant, purpose, startLocation, endLocation *string
		var routeStops []string
		var clientID, recurrenceID *uuid.UUID
		var clientName, clientAddress *string
		var clientLat, clientLng *float64
		var roundTrip, claimed bool
		var spentOn, at time.Time
		if err := rows.Scan(&id, &vid, &tripID, &uid, &uname, &typ, &amount, &km, &rate,
			&receipt, &note, &spentOn, &at, &vehicle, &distanceSource, &merchant, &currency,
			&paymentMode, &purpose, &startLocation, &endLocation, &routeStops, &roundTrip,
			&clientID, &clientName, &clientAddress, &clientLat, &clientLng, &recurrenceID, &claimed); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "visit_id": vid, "trip_id": tripID,
			"user_id": uid, "user_name": uname, "type": typ, "amount": amount, "km": km,
			"rate_snapshot": rate, "receipt_key": receipt, "note": note, "spent_on": spentOn,
			"created_at": at, "vehicle": vehicle, "distance_source": distanceSource,
			"merchant": merchant, "currency": currency, "payment_mode": paymentMode,
			"purpose": purpose, "start_location": startLocation, "end_location": endLocation,
			"route_stops": routeStops, "round_trip": roundTrip, "claimed": claimed,
			"client_id": clientID, "client_name": clientName, "client_address": clientAddress,
			"client_lat": clientLat, "client_lng": clientLng, "recurrence_id": recurrenceID})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// DeleteExpense soft-deletes an unclaimed draft. Claim history and receipt
// references remain recoverable and no approved financial record is removed.
func (h *Handler) DeleteExpense(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE expenses e SET is_active=false,deleted_at=now(),deleted_by=$4,updated_at=now()
		WHERE e.id=$1 AND e.org_id=$2 AND e.user_id=$3 AND e.is_active
		  AND NOT EXISTS(SELECT 1 FROM claim_items ci WHERE ci.expense_id=e.id)`,
		services.IDFromPath(r, "id"), p.OrgID, p.UserID, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("expense not found or already attached to a claim"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "inactive"})
}
