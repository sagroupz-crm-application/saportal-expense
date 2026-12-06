// Package handler — claims.go: claim generation and two-tier approval.
package handler

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"expense/services"
)

// GenerateClaim builds a draft claim for a period from approved visits'
// expenses not yet attached to any claim (Q3: weekly batch proposed).
func (h *Handler) GenerateClaim(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		PeriodStart  string         `json:"period_start"` // YYYY-MM-DD
		PeriodEnd    string         `json:"period_end"`
		CustomFields map[string]any `json:"custom_fields"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.PeriodStart == "" || req.PeriodEnd == "" {
		services.Error(w, r, services.BadRequest("period_start and period_end are required"))
		return
	}

	var claimID uuid.UUID
	var claimNumber *string
	err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		var configured *string
		if err := tx.QueryRow(r.Context(), `SELECT allocate_number_series($1,'claim','{}'::jsonb)`, p.OrgID).Scan(&configured); err != nil {
			return err
		}
		if configured != nil {
			claimNumber = configured
		} else {
			if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtext($1))`, p.OrgID.String()); err != nil {
				return err
			}
			if err := tx.QueryRow(r.Context(), `SELECT 'CLM-'||to_char(now(),'YYYY')||'-'||lpad((COALESCE(max((substring(claim_number from '([0-9]+)$'))::int),0)+1)::text,6,'0')
				FROM claims WHERE org_id=$1 AND claim_number LIKE ('CLM-'||to_char(now(),'YYYY')||'-%')`, p.OrgID).Scan(&claimNumber); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO claims (org_id, user_id, period_start, period_end, claim_number, custom_fields)
			VALUES ($1,$2,$3,$4,$5,COALESCE($6,'{}'::jsonb)) RETURNING id`,
			p.OrgID, p.UserID, req.PeriodStart, req.PeriodEnd, claimNumber, req.CustomFields).Scan(&claimID); err != nil {
			return err
		}
		// Materialize approved live-GPS mileage even when the employee did not
		// manually create a travel line. Rate snapshots use the actual visit day.
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO expenses (org_id,visit_id,user_id,type,amount,km,rate_snapshot,spent_on,
				vehicle,distance_source,purpose)
			SELECT v.org_id,v.id,v.user_id,'travel',round((v.km*er.rate_per_km)::numeric,2),
				v.km,er.rate_per_km,dl.day,u.vehicle,'gps_live',v.purpose
			FROM visits v
			JOIN daily_logs dl ON dl.id=v.daily_log_id
			JOIN users u ON u.id=v.user_id
			JOIN LATERAL (
				SELECT rate_per_km FROM expense_rates er
				WHERE er.org_id=v.org_id AND er.vehicle=u.vehicle AND er.is_active
				  AND er.effective_from<=dl.day ORDER BY er.effective_from DESC LIMIT 1
			) er ON TRUE
			WHERE v.org_id=$1 AND v.user_id=$2 AND v.status='approved' AND v.mode='direct'
			  AND v.km>0 AND dl.day BETWEEN $3::date AND $4::date
			  AND NOT EXISTS(SELECT 1 FROM expenses e WHERE e.visit_id=v.id AND e.type='travel' AND e.is_active)`,
			p.OrgID, p.UserID, req.PeriodStart, req.PeriodEnd); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO claim_items (org_id, claim_id, expense_id)
			SELECT $2, $1, e.id
			FROM expenses e
			LEFT JOIN visits v ON v.id = e.visit_id
			LEFT JOIN daily_logs dl ON dl.id = v.daily_log_id
			LEFT JOIN travel_trips t ON t.id = e.trip_id
			WHERE e.org_id = $3 AND e.user_id = $4 AND e.is_active
			  AND (
			       (v.status = 'approved' AND dl.day BETWEEN $5::date AND $6::date)
			    OR (t.status = 'approved' AND e.spent_on BETWEEN $5::date AND $6::date)
			    OR (e.visit_id IS NULL AND e.trip_id IS NULL AND e.spent_on BETWEEN $5::date AND $6::date)
			  )
			  AND NOT EXISTS (SELECT 1 FROM claim_items ci WHERE ci.expense_id = e.id)`,
			claimID, p.OrgID, p.OrgID, p.UserID, req.PeriodStart, req.PeriodEnd); err != nil {
			return err
		}
		_, err := tx.Exec(r.Context(), `
			UPDATE claims c SET
			  total_amount = COALESCE((SELECT sum(e.amount) FROM claim_items ci
			                 JOIN expenses e ON e.id = ci.expense_id WHERE ci.claim_id = c.id), 0),
			  total_km = COALESCE((SELECT sum(e.km) FROM claim_items ci
			                 JOIN expenses e ON e.id = ci.expense_id WHERE ci.claim_id = c.id), 0)
			WHERE c.id = $1`, claimID)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": claimID, "claim_number": claimNumber})
}

// ListClaims scopes normal lists by role. The pending_for_me view additionally
// admits only the exact configured approver for each current workflow step.
func (h *Handler) ListClaims(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	q := r.URL.Query()
	scopeOwn := p.Role.IsFieldStaff()
	pendingForMe := q.Get("pending_for_me") == "1"
	rows, err := h.DB.Query(r.Context(), `
		SELECT c.id, c.user_id, u.name, c.period_start, c.period_end, c.total_km,
		       c.total_amount, c.status::text, c.payment_status, c.workflow_step, c.created_at, c.claim_number
		FROM claims c JOIN users u ON u.id = c.user_id
		WHERE client_workspace_id(c.org_id) = client_workspace_id($1)
		  AND (($5 AND c.workflow_step > 0 AND c.status IN ('submitted','tier1_approved')
		        AND workflow_approver_matches(c.org_id,'claim',c.workflow_step,$3,c.user_id)
		        AND NOT EXISTS (SELECT 1 FROM workflow_instance wi WHERE wi.workspace_id=client_workspace_id(c.org_id)
		          AND wi.subject='expense_claim' AND wi.record_id=c.id AND wi.state IN ('pending','sent_back','escalated')))
		    OR (NOT $5 AND org_in_subtree(c.org_id,$1) AND (NOT $2 OR c.user_id = $3)))
		  AND ($4::text = '' OR c.status::text = $4)
		ORDER BY c.created_at DESC LIMIT $6 OFFSET $7`,
		p.OrgID, scopeOwn, p.UserID, q.Get("status"), pendingForMe, pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, uid uuid.UUID
		var uname, status, payStatus string
		var claimNumber *string
		var ps, pe, at time.Time
		var km, amount float64
		var step int
		if err := rows.Scan(&id, &uid, &uname, &ps, &pe, &km, &amount, &status, &payStatus, &step, &at, &claimNumber); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "user_id": uid, "user_name": uname,
			"period_start": ps, "period_end": pe, "total_km": km, "total_amount": amount,
			"status": status, "payment_status": payStatus, "workflow_step": step, "created_at": at, "claim_number": claimNumber})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// GetClaim returns a claim with line items and the full audit trail.
func (h *Handler) GetClaim(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var (
		uid, orgID   uuid.UUID
		status       string
		ps, pe       time.Time
		km, amount   float64
		payStatus    string
		paidBy       *uuid.UUID
		paidAt       *time.Time
		t1by, t2by   *uuid.UUID
		t1at, t2at   *time.Time
		t1rem, t2rem *string
		workflowStep int
		claimNumber  *string
		customFields map[string]any
	)
	err := h.DB.QueryRow(r.Context(), `
		SELECT c.user_id, c.org_id, c.status::text, c.period_start, c.period_end, c.total_km, c.total_amount,
		       c.payment_status, c.paid_by, c.paid_at,
		       c.tier1_by, c.tier1_at, c.tier1_remarks, c.tier2_by, c.tier2_at, c.tier2_remarks, c.workflow_step, c.claim_number, c.custom_fields
		FROM claims c
		WHERE c.id = $1 AND (
		  c.user_id = $3 OR org_in_subtree(c.org_id,$2) OR
		  (c.workflow_step > 0 AND workflow_approver_matches(c.org_id,'claim',c.workflow_step,$3,c.user_id))
		)`, id, p.OrgID, p.UserID).
		Scan(&uid, &orgID, &status, &ps, &pe, &km, &amount, &payStatus, &paidBy, &paidAt,
			&t1by, &t1at, &t1rem, &t2by, &t2at, &t2rem, &workflowStep, &claimNumber, &customFields)
	if errors.Is(err, pgx.ErrNoRows) {
		services.Error(w, r, services.NotFound("claim not found"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if p.Role.IsFieldStaff() && uid != p.UserID {
		var allowed bool
		if workflowStep > 0 {
			_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'claim',$2,$3,$4)`, orgID, workflowStep, p.UserID, uid).Scan(&allowed)
		}
		if !allowed {
			services.Error(w, r, services.Forbidden("not your claim or approval"))
			return
		}
	}
	items := []map[string]any{}
	rows, err := h.DB.Query(r.Context(), `
		SELECT ci.id,e.id,e.type::text,e.amount,e.km,e.note,ci.decision,ci.remarks,
			e.spent_on,e.merchant,e.purpose,e.start_location,e.end_location,e.route_stops,
			e.vehicle::text,e.rate_snapshot,e.distance_source,e.round_trip,e.currency,e.receipt_key,
			e.client_id,e.client_name_snapshot,e.client_address,e.client_lat,e.client_lng
		FROM claim_items ci JOIN expenses e ON e.id = ci.expense_id
		WHERE ci.claim_id = $1 ORDER BY e.spent_on,e.created_at`, id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var ciID, eID uuid.UUID
		var typ, decision, distanceSource, currency string
		var amt float64
		var kmV, rate *float64
		var note, rem, merchant, purpose, startLocation, endLocation, vehicle, receipt *string
		var routeStops []string
		var clientID *uuid.UUID
		var clientName, clientAddress *string
		var clientLat, clientLng *float64
		var spentOn time.Time
		var roundTrip bool
		if err := rows.Scan(&ciID, &eID, &typ, &amt, &kmV, &note, &decision, &rem,
			&spentOn, &merchant, &purpose, &startLocation, &endLocation, &routeStops,
			&vehicle, &rate, &distanceSource, &roundTrip, &currency, &receipt,
			&clientID, &clientName, &clientAddress, &clientLat, &clientLng); err != nil {
			services.Error(w, r, err)
			return
		}
		items = append(items, map[string]any{"item_id": ciID, "expense_id": eID,
			"type": typ, "amount": amt, "km": kmV, "note": note, "decision": decision, "remarks": rem,
			"spent_on": spentOn, "merchant": merchant, "purpose": purpose,
			"start_location": startLocation, "end_location": endLocation, "route_stops": routeStops,
			"vehicle": vehicle, "rate_per_km": rate, "distance_source": distanceSource,
			"round_trip": roundTrip, "currency": currency, "receipt_key": receipt,
			"client_id": clientID, "client_name": clientName, "client_address": clientAddress,
			"client_lat": clientLat, "client_lng": clientLng})
	}
	history := []map[string]any{}
	hrows, err := h.DB.Query(r.Context(), `SELECT ah.id,ah.step_order,ah.step_label,ah.actor_id,u.name,ah.action,ah.remarks,ah.created_at
		FROM approval_history ah LEFT JOIN users u ON u.id=ah.actor_id
		WHERE ah.workspace_id=client_workspace_id($1) AND ah.entity_type='claim' AND ah.entity_id=$2::uuid ORDER BY ah.created_at`, p.OrgID, id)
	if err == nil {
		defer hrows.Close()
		for hrows.Next() {
			var historyID, actorID *uuid.UUID
			var step int
			var label, actorName, remarks *string
			var action string
			var createdAt time.Time
			if hrows.Scan(&historyID, &step, &label, &actorID, &actorName, &action, &remarks, &createdAt) == nil {
				history = append(history, map[string]any{"id": historyID, "step_order": step, "step_label": label, "actor_id": actorID, "actor_name": actorName, "action": action, "remarks": remarks, "created_at": createdAt})
			}
		}
	}
	comments := []map[string]any{}
	crows, err := h.DB.Query(r.Context(), `
		SELECT cc.id,cc.user_id,u.name,cc.body,cc.created_at
		FROM claim_comments cc LEFT JOIN users u ON u.id=cc.user_id
		WHERE cc.claim_id=$1 ORDER BY cc.created_at`, id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer crows.Close()
	for crows.Next() {
		var commentID uuid.UUID
		var userID *uuid.UUID
		var userName *string
		var body string
		var createdAt time.Time
		if err := crows.Scan(&commentID, &userID, &userName, &body, &createdAt); err != nil {
			services.Error(w, r, err)
			return
		}
		comments = append(comments, map[string]any{"id": commentID, "user_id": userID,
			"user_name": userName, "body": body, "created_at": createdAt})
	}
	services.JSON(w, http.StatusOK, map[string]any{
		"id": id, "user_id": uid, "status": status, "period_start": ps, "period_end": pe,
		"total_km": km, "total_amount": amount, "items": items, "workflow_step": workflowStep, "approval_history": history, "comments": comments,
		"payment_status": payStatus, "paid_by": paidBy, "paid_at": paidAt, "claim_number": claimNumber, "custom_fields": customFields,
		"tier1": map[string]any{"by": t1by, "at": t1at, "remarks": t1rem},
		"tier2": map[string]any{"by": t2by, "at": t2at, "remarks": t2rem},
	})
}

// SetPayment moves the payment_status of an approved claim:
// unpaid → processing → paid. Finance (tier-2) role only.
func (h *Handler) SetPayment(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Status string `json:"status"` // processing | paid
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Status != "processing" && req.Status != "paid" {
		services.Error(w, r, services.BadRequest("status must be processing|paid"))
		return
	}
	claimID := services.IDFromPath(r, "id")
	var ownerID, claimOrgID uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		UPDATE claims SET
		  payment_status = $3,
		  paid_by        = CASE WHEN $3 = 'paid' THEN $4 ELSE paid_by END,
		  paid_at        = CASE WHEN $3 = 'paid' THEN now() ELSE paid_at END,
		  updated_at     = now()
		WHERE id = $1 AND org_in_subtree(org_id,$2)
		  AND status = 'tier2_approved' AND payment_status <> 'paid'
		RETURNING user_id, org_id`, claimID, p.OrgID, req.Status, p.UserID).Scan(&ownerID, &claimOrgID)
	if err != nil {
		services.Error(w, r, services.Conflict("claim not approved for payment (or already paid)"))
		return
	}
	h.notify(r, claimOrgID, ownerID, "claim_status", "Claim "+req.Status,
		fmt.Sprintf("Your claim %s payment is now %s", claimID, req.Status), "/claims/"+claimID)
	if cid, err := uuid.Parse(claimID); err == nil {
		h.DB.Audit(r.Context(), claimOrgID, p.UserID, "claim", cid, "payment_"+req.Status, "", "")
	}
	services.JSON(w, http.StatusOK, map[string]string{"payment_status": req.Status})
}

// SubmitClaim moves Draft -> Submitted (locks the claim for Tier-1 review).
// Before locking, the claim is checked against the company policy engine:
// hard-block breaches reject the submission, soft breaches are allowed but
// reported back so the UI can surface a warning.
func (h *Handler) SubmitClaim(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	claimID := services.IDFromPath(r, "id")
	var ownerID uuid.UUID
	var hard []PolicyBreach
	var soft []PolicyBreach
	step := 0
	central := false
	err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		if err := tx.QueryRow(r.Context(), `
			SELECT user_id FROM claims
			WHERE id = $1 AND org_id = $2 AND user_id = $3 AND status IN ('draft','rejected')`,
			claimID, p.OrgID, p.UserID).Scan(&ownerID); err != nil {
			return err
		}
		breaches, err := h.EvaluatePolicies(r.Context(), p.OrgID, uuid.MustParse(claimID), ownerID)
		if err != nil {
			return err
		}
		for _, b := range breaches {
			if b.HardBlock {
				hard = append(hard, b)
			} else {
				soft = append(soft, b)
			}
		}
		if len(hard) > 0 {
			return nil // blocked below — no status change
		}
		err = tx.QueryRow(r.Context(), `
			UPDATE claims c SET status='submitted',workflow_step=COALESCE((
				SELECT min(wr.step_order) FROM workflow_rules wr WHERE wr.org_id=c.org_id AND wr.request_type='claim'
				AND wr.is_active AND (wr.min_amount IS NULL OR wr.min_amount<=c.total_amount)),0),updated_at=now()
			WHERE id=$1 AND org_id=$2 AND user_id=$3 AND status IN ('draft','rejected') RETURNING workflow_step`,
			claimID, p.OrgID, p.UserID).Scan(&step)
		if err != nil {
			return err
		}
		_, err = tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action)
			VALUES(client_workspace_id($1),$1,'claim',$2::uuid,0,'Claim submitted',$3,'submitted')`, p.OrgID, claimID, p.UserID)
		if err != nil {
			return err
		}
		central, err = startCentralWorkflow(r.Context(), tx, p.OrgID, "expense_claim", uuid.MustParse(claimID), ownerID)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if len(hard) > 0 {
		services.Error(w, r, &services.APIError{
			Status: http.StatusUnprocessableEntity, Code: "policy_blocked",
			Message: "claim exceeds a hard policy limit",
			Details: map[string]any{"breaches": hard},
		})
		return
	}
	if !central {
		h.notifyCurrentApprovers(r, p.OrgID, ownerID, "claim", step, "Claim approval requested",
			fmt.Sprintf("Claim %s was submitted for your review", claimID), "/claims/"+claimID)
	}
	services.JSON(w, http.StatusOK, map[string]any{"status": "submitted", "policy_warnings": soft})
}

// Tier1Decision: Lead/Manager approves or rejects (with optional line items).
func (h *Handler) Tier1Decision(w http.ResponseWriter, r *http.Request) {
	h.tierDecision(w, r, 1)
}

// Tier2Decision: HR Admin final financial approval -> Approved for Payment.
func (h *Handler) Tier2Decision(w http.ResponseWriter, r *http.Request) {
	h.tierDecision(w, r, 2)
}

func (h *Handler) tierDecision(w http.ResponseWriter, r *http.Request, tier int) {
	p, _ := services.FromContext(r.Context())
	var req claimDecisionRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	claimID := services.IDFromPath(r, "id")
	managed, err := centralWorkflowOpen(r.Context(), h.DB, p.OrgID, "expense_claim", claimID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if managed {
		services.Error(w, r, services.Conflict("this claim is managed by the central approval inbox"))
		return
	}
	if h.configuredClaimDecision(w, r, p, req) {
		return
	}

	fromStatus, toApproved := "submitted", "tier1_approved"
	if tier == 2 {
		fromStatus, toApproved = "tier1_approved", "tier2_approved"
	}
	newStatus := toApproved
	if !req.Approve {
		newStatus = "rejected"
	}

	var ownerID, claimOrgID uuid.UUID
	col := fmt.Sprintf("tier%d", tier)
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		for _, it := range req.Items {
			dec := "rejected"
			if it.Approve {
				dec = "approved"
			}
			if _, err := tx.Exec(r.Context(),
				`UPDATE claim_items SET decision = $3, remarks = $4 WHERE id = $1 AND claim_id = $2`,
				it.ItemID, claimID, dec, it.Remarks); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE claims c SET total_amount = COALESCE((
			  SELECT sum(e.amount) FROM claim_items ci JOIN expenses e ON e.id = ci.expense_id
			  WHERE ci.claim_id = c.id AND ci.decision <> 'rejected'), 0)
			WHERE c.id = $1`, claimID); err != nil {
			return err
		}
		q := fmt.Sprintf(`
			UPDATE claims SET status = $3::claim_status, %s_by = $4, %s_at = now(), %s_remarks = $5,
			      updated_at = now()
			WHERE id = $1 AND org_in_subtree(org_id,$2) AND status = $6::claim_status
			RETURNING user_id, org_id`, col, col, col)
		return tx.QueryRow(r.Context(), q, claimID, p.OrgID, newStatus, p.UserID, req.Remarks, fromStatus).Scan(&ownerID, &claimOrgID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		services.Error(w, r, services.Conflict("claim is not awaiting a decision at this tier"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	title := "Claim " + newStatus
	if tier == 2 && req.Approve {
		title = "Claim approved for payment"
	}
	h.notify(r, claimOrgID, ownerID, "claim_status", title,
		fmt.Sprintf("Your claim %s was %s", claimID, newStatus), "/claims/"+claimID)
	if newStatus == "tier1_approved" {
		h.notifyRoleApprovers(r, claimOrgID, ownerID, []string{"hr_admin", "super_admin"}, "Claim financial approval requested",
			fmt.Sprintf("Claim %s passed tier 1 and awaits financial review", claimID), "/claims/"+claimID)
	}
	if cid, err := uuid.Parse(claimID); err == nil {
		h.DB.Audit(r.Context(), claimOrgID, p.UserID, "claim", cid,
			fmt.Sprintf("tier%d_%s", tier, newStatus),
			`{"from":"`+fromStatus+`"}`, `{"to":"`+newStatus+`"}`)
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": newStatus})
}

// ExportClaim streams a CSV of an approved claim for HR payroll processing.
func (h *Handler) ExportClaim(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	rows, err := h.DB.Query(r.Context(), `
		SELECT e.type::text, e.amount, COALESCE(e.km,0), COALESCE(e.rate_snapshot,0),
		       COALESCE(e.note,''), ci.decision
		FROM claim_items ci JOIN expenses e ON e.id = ci.expense_id
		WHERE ci.claim_id = $1 AND org_in_subtree(ci.org_id,$2)`,
		services.IDFromPath(r, "id"), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", `attachment; filename="claim.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"type", "amount", "km", "rate_per_km", "note", "decision"})
	for rows.Next() {
		var typ, note, dec string
		var amt, km, rate float64
		if err := rows.Scan(&typ, &amt, &km, &rate, &note, &dec); err != nil {
			continue
		}
		_ = cw.Write([]string{typ, fmt.Sprintf("%.2f", amt), fmt.Sprintf("%.2f", km),
			fmt.Sprintf("%.2f", rate), note, dec})
	}
	cw.Flush()
}

func (h *Handler) notify(r *http.Request, orgID, userID uuid.UUID, kind, title, body, link string) {
	_, _ = h.DB.Exec(r.Context(), `
		INSERT INTO notifications (org_id, user_id, kind, title, body, link)
		VALUES ($1,$2,$3,$4,$5,$6)`, orgID, userID, kind, title, body, link)
}
