// Package handler — trips.go: outstation travel, bill expenses and executable
// client-configured workflows. Trips without rules retain legacy approval.
package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"expense/services"
)

var tripExpenseTypes = map[string]bool{
	"flight": true, "train": true, "bus": true,
	"hotel": true, "food": true, "toll": true, "other": true,
}

func legacyTripApprover(role services.Role) bool {
	return role == services.RoleManager || role == services.RoleLead || role == services.RoleHRAdmin || role == services.RoleSuperAdmin
}

// CreateTrip starts a draft outstation trip for the caller.
func (h *Handler) CreateTrip(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Title       string `json:"title"`
		Destination string `json:"destination"`
		StartDate   string `json:"start_date"`
		EndDate     string `json:"end_date"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if strings.TrimSpace(req.Title) == "" || req.StartDate == "" || req.EndDate == "" {
		services.Error(w, r, services.BadRequest("title, start_date and end_date are required"))
		return
	}
	if req.EndDate < req.StartDate {
		services.Error(w, r, services.BadRequest("end_date must not be before start_date"))
		return
	}
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		INSERT INTO travel_trips (org_id,user_id,title,destination,start_date,end_date)
		VALUES ($1,$2,$3,NULLIF($4,''),$5,$6) RETURNING id`,
		p.OrgID, p.UserID, req.Title, req.Destination, req.StartDate, req.EndDate).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id})
}

// ListTrips scopes employees to their own trips and identifies exactly which
// submitted trips the caller can decide at the current workflow step.
func (h *Handler) ListTrips(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	q := r.URL.Query()
	scopeOwn := p.Role.IsFieldStaff()
	legacyApprover := legacyTripApprover(p.Role)
	rows, err := h.DB.Query(r.Context(), `
		SELECT t.id,t.user_id,u.name,t.title,t.destination,t.start_date,t.end_date,t.status::text,
		       COALESCE((SELECT sum(e.amount) FROM expenses e WHERE e.trip_id=t.id),0) AS total,
		       t.created_at,t.workflow_step,
		       (t.status='submitted' AND t.user_id<>$3 AND NOT EXISTS (
		         SELECT 1 FROM workflow_instance wi WHERE wi.workspace_id=client_workspace_id(t.org_id)
		           AND wi.subject='travel_trip' AND wi.record_id=t.id AND wi.state IN ('pending','sent_back','escalated')
		       ) AND (
		         (t.workflow_step>0 AND workflow_approver_matches(t.org_id,'travel',t.workflow_step,$3,t.user_id))
		         OR (t.workflow_step=0 AND $7 AND org_in_subtree(t.org_id,$1))
		       )) AS can_approve
		FROM travel_trips t JOIN users u ON u.id=t.user_id
		WHERE org_in_subtree(t.org_id,$1)
		  AND (NOT $2 OR t.user_id=$3)
		  AND ($4::text='' OR t.status::text=$4)
		ORDER BY t.created_at DESC LIMIT $5 OFFSET $6`,
		p.OrgID, scopeOwn, p.UserID, q.Get("status"), pg.Limit, pg.Offset, legacyApprover)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, uid uuid.UUID
		var uname, title, status string
		var dest *string
		var sd, ed, at time.Time
		var total float64
		var step int
		var canApprove bool
		if err := rows.Scan(&id, &uid, &uname, &title, &dest, &sd, &ed, &status, &total, &at, &step, &canApprove); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "user_id": uid, "user_name": uname,
			"title": title, "destination": dest, "start_date": sd, "end_date": ed,
			"status": status, "total_amount": total, "created_at": at,
			"workflow_step": step, "can_approve": canApprove})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) tripHistory(r *http.Request, orgID uuid.UUID, tripID string) []map[string]any {
	history := []map[string]any{}
	rows, err := h.DB.Query(r.Context(), `SELECT ah.id,ah.step_order,ah.step_label,ah.actor_id,u.name,ah.action,ah.remarks,ah.created_at
		FROM approval_history ah LEFT JOIN users u ON u.id=ah.actor_id
		WHERE ah.workspace_id=client_workspace_id($1) AND ah.entity_type='travel' AND ah.entity_id=$2::uuid
		ORDER BY ah.created_at`, orgID, tripID)
	if err != nil {
		return history
	}
	defer rows.Close()
	for rows.Next() {
		var id, actorID *uuid.UUID
		var step int
		var label, actorName, remarks *string
		var action string
		var createdAt time.Time
		if rows.Scan(&id, &step, &label, &actorID, &actorName, &action, &remarks, &createdAt) == nil {
			history = append(history, map[string]any{"id": id, "step_order": step, "step_label": label,
				"actor_id": actorID, "actor_name": actorName, "action": action, "remarks": remarks, "created_at": createdAt})
		}
	}
	return history
}

// GetTrip returns one trip with bills, current workflow state and audit trail.
func (h *Handler) GetTrip(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var uid, orgID uuid.UUID
	var title, status string
	var dest *string
	var sd, ed time.Time
	var approver *uuid.UUID
	var approvedAt *time.Time
	var approvalRemarks *string
	var step int
	err := h.DB.QueryRow(r.Context(), `
		SELECT user_id,org_id,title,destination,start_date,end_date,status::text,
		       approved_by,approved_at,approval_remarks,workflow_step
		FROM travel_trips WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID).
		Scan(&uid, &orgID, &title, &dest, &sd, &ed, &status, &approver, &approvedAt, &approvalRemarks, &step)
	if errors.Is(err, pgx.ErrNoRows) {
		services.Error(w, r, services.NotFound("trip not found"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	workflowAllowed := false
	if step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'travel',$2,$3,$4)`, orgID, step, p.UserID, uid).Scan(&workflowAllowed)
	}
	if p.Role.IsFieldStaff() && uid != p.UserID && !workflowAllowed {
		services.Error(w, r, services.Forbidden("not your trip or approval"))
		return
	}
	expenses := []map[string]any{}
	rows, err := h.DB.Query(r.Context(), `SELECT id,type::text,amount,spent_on,note,receipt_key
		FROM expenses WHERE trip_id=$1 ORDER BY spent_on,created_at`, id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var eid uuid.UUID
		var typ string
		var amt float64
		var spent time.Time
		var note, receipt *string
		if err := rows.Scan(&eid, &typ, &amt, &spent, &note, &receipt); err != nil {
			services.Error(w, r, err)
			return
		}
		expenses = append(expenses, map[string]any{"id": eid, "type": typ, "amount": amt,
			"spent_on": spent, "note": note, "receipt_key": receipt})
	}
	canApprove := status == "submitted" && uid != p.UserID && (workflowAllowed || (step == 0 && legacyTripApprover(p.Role)))
	services.JSON(w, http.StatusOK, map[string]any{
		"id": id, "user_id": uid, "title": title, "destination": dest,
		"start_date": sd, "end_date": ed, "status": status, "expenses": expenses,
		"approved_by": approver, "approved_at": approvedAt, "approval_remarks": approvalRemarks,
		"workflow_step": step, "can_approve": canApprove, "approval_history": h.tripHistory(r, orgID, id),
	})
}

// AddTripExpense attaches a bill to a draft or previously rejected trip owned
// by the caller. Rejected trips return to draft when corrected with a new bill.
func (h *Handler) AddTripExpense(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	tripID := services.IDFromPath(r, "id")
	var req struct {
		Type       string  `json:"type"`
		Amount     float64 `json:"amount"`
		SpentOn    string  `json:"spent_on"`
		Note       *string `json:"note"`
		ReceiptKey *string `json:"receipt_key"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if !tripExpenseTypes[req.Type] {
		services.Error(w, r, services.BadRequest("type must be flight|train|bus|hotel|food|toll|other"))
		return
	}
	if req.Amount <= 0 {
		services.Error(w, r, services.BadRequest("amount must be > 0"))
		return
	}
	if req.SpentOn == "" {
		req.SpentOn = time.Now().Format("2006-01-02")
	}
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		INSERT INTO expenses (org_id,trip_id,user_id,type,amount,receipt_key,note,spent_on)
		SELECT t.org_id,t.id,t.user_id,$2,$3,$4,$5,$6::date FROM travel_trips t
		WHERE t.id=$1 AND t.user_id=$7 AND t.status IN ('draft','rejected') RETURNING id`,
		tripID, req.Type, req.Amount, req.ReceiptKey, req.Note, req.SpentOn, p.UserID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		services.Error(w, r, services.NotFound("editable trip not found (or already submitted)"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id})
}

// SubmitTrip resolves the first applicable travel rule from the bill total.
func (h *Handler) SubmitTrip(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	tripID := services.IDFromPath(r, "id")
	var step int
	central := false
	err := h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		var total float64
		if err := tx.QueryRow(r.Context(), `SELECT COALESCE(sum(e.amount),0) FROM travel_trips t
			JOIN expenses e ON e.trip_id=t.id WHERE t.id=$1 AND t.org_id=$2 AND t.user_id=$3
			AND t.status IN ('draft','rejected') GROUP BY t.id`, tripID, p.OrgID, p.UserID).Scan(&total); err != nil {
			return err
		}
		if err := tx.QueryRow(r.Context(), `UPDATE travel_trips t SET status='submitted',submitted_at=now(),
			approved_by=NULL,approved_at=NULL,approval_remarks=NULL,workflow_step=COALESCE((
				SELECT min(wr.step_order) FROM workflow_rules wr WHERE wr.org_id=t.org_id AND wr.request_type='travel'
				AND wr.is_active AND (wr.min_amount IS NULL OR wr.min_amount<=$4)),0)
			WHERE t.id=$1 AND t.org_id=$2 AND t.user_id=$3 AND t.status IN ('draft','rejected') RETURNING workflow_step`,
			tripID, p.OrgID, p.UserID, total).Scan(&step); err != nil {
			return err
		}
		_, err := tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action)
			VALUES(client_workspace_id($1),$1,'travel',$2::uuid,0,'Travel submitted',$3,'submitted')`, p.OrgID, tripID, p.UserID)
		if err != nil {
			return err
		}
		central, err = startCentralWorkflow(r.Context(), tx, p.OrgID, "travel_trip", uuid.MustParse(tripID), p.UserID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		services.Error(w, r, services.Conflict("trip not found, already submitted, or has no bills"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !central {
		h.notifyCurrentApprovers(r, p.OrgID, p.UserID, "travel", step, "Travel approval requested",
			fmt.Sprintf("Travel trip %s was submitted for your review", tripID), "/trips?trip_id="+tripID)
	}
	services.JSON(w, http.StatusOK, map[string]any{"status": "submitted", "workflow_step": step})
}

// DecideTrip executes either the configured current step or the legacy single
// approval. Role, named-user, reporting-manager and unit-manager rules share
// the same resolver used by claims and leave.
func (h *Handler) DecideTrip(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Action  string  `json:"action"`
		Remarks *string `json:"remarks"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Action != "approve" && req.Action != "reject" {
		services.Error(w, r, services.BadRequest("action must be approve|reject"))
		return
	}
	tripID := services.IDFromPath(r, "id")
	managed, err := centralWorkflowOpen(r.Context(), h.DB, p.OrgID, "travel_trip", tripID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if managed {
		services.Error(w, r, services.Conflict("this trip is managed by the central approval inbox"))
		return
	}
	var owner, orgID uuid.UUID
	var step int
	var amount float64
	err = h.DB.QueryRow(r.Context(), `SELECT t.user_id,t.org_id,t.workflow_step,COALESCE(sum(e.amount),0)
		FROM travel_trips t LEFT JOIN expenses e ON e.trip_id=t.id
		WHERE t.id=$1 AND org_in_subtree(t.org_id,$2) AND t.status='submitted' GROUP BY t.id`, tripID, p.OrgID).
		Scan(&owner, &orgID, &step, &amount)
	if err != nil {
		services.Error(w, r, services.Conflict("trip is not pending approval"))
		return
	}
	if owner == p.UserID {
		services.Error(w, r, services.Forbidden("you cannot approve your own trip"))
		return
	}
	allowed := false
	if step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'travel',$2,$3,$4)`, orgID, step, p.UserID, owner).Scan(&allowed)
	} else {
		allowed = legacyTripApprover(p.Role)
	}
	if !allowed {
		services.Error(w, r, services.Forbidden("you are not the approver for the current workflow step"))
		return
	}
	newStatus, nextStep := "rejected", 0
	if req.Action == "approve" {
		newStatus = "approved"
		var next *int
		if step > 0 {
			_ = h.DB.QueryRow(r.Context(), `SELECT min(step_order) FROM workflow_rules
				WHERE org_id=$1 AND request_type='travel' AND is_active AND step_order>$2
				AND (min_amount IS NULL OR min_amount<=$3)`, orgID, step, amount).Scan(&next)
		}
		if next != nil {
			newStatus, nextStep = "submitted", *next
		}
	}
	var label *string
	if step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT label FROM workflow_rules WHERE org_id=$1 AND request_type='travel' AND step_order=$2 AND is_active`, orgID, step).Scan(&label)
	}
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		tag, err := tx.Exec(r.Context(), `UPDATE travel_trips SET status=$3::trip_status,workflow_step=$4,
			approved_by=$5,approved_at=now(),approval_remarks=$6 WHERE id=$1 AND org_id=$2 AND status='submitted' AND workflow_step=$7`,
			tripID, orgID, newStatus, nextStep, p.UserID, req.Remarks, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("trip is no longer pending this workflow step")
		}
		_, err = tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action,remarks)
			VALUES(client_workspace_id($1),$1,'travel',$2::uuid,$3,$4,$5,$6,$7)`, orgID, tripID, step, label, p.UserID,
			map[bool]string{true: "approved", false: "rejected"}[req.Action == "approve"], req.Remarks)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if id, err := uuid.Parse(tripID); err == nil {
		h.DB.Audit(r.Context(), orgID, p.UserID, "travel_trip", id, "workflow_"+req.Action, fmt.Sprintf(`{"step":%d}`, step), fmt.Sprintf(`{"next":%d}`, nextStep))
		h.notify(r, orgID, owner, "approval", "Travel "+newStatus, fmt.Sprintf("Workflow step %d was decided", step), "/trips")
		if nextStep > 0 {
			h.notifyCurrentApprovers(r, orgID, owner, "travel", nextStep, "Travel approval requested",
				fmt.Sprintf("Travel trip advanced to workflow step %d", nextStep), "/trips?trip_id="+tripID)
		}
	}
	services.JSON(w, http.StatusOK, map[string]any{"status": newStatus, "completed_step": step, "next_step": nextStep})
}

// ReceiptSign returns a pre-signed PUT URL for uploading a bill/receipt.
func (h *Handler) ReceiptSign(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	if h.Blob == nil {
		services.Error(w, r, services.BadRequest("receipt storage is not configured"))
		return
	}
	var req struct {
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if strings.TrimSpace(req.Filename) == "" {
		services.Error(w, r, services.BadRequest("filename is required"))
		return
	}
	if req.ContentType == "" {
		req.ContentType = "application/octet-stream"
	}
	safe := strings.Map(func(c rune) rune {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			return c
		}
		return '_'
	}, req.Filename)
	key := fmt.Sprintf("receipts/%s/%s/%s-%s", p.OrgID, p.UserID, uuid.NewString()[:8], safe)
	url, err := h.Blob.UploadURL(r.Context(), key, req.ContentType)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"upload_url": url, "receipt_key": key})
}
