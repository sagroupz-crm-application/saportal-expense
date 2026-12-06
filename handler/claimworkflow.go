package handler

import (
	"expense/services"
	"fmt"
	"github.com/google/uuid"
	"net/http"
)

type claimDecisionRequest struct {
	Approve bool    `json:"approve"`
	Remarks *string `json:"remarks"`
	Items   []struct {
		ItemID  uuid.UUID `json:"item_id"`
		Approve bool      `json:"approve"`
		Remarks *string   `json:"remarks"`
	} `json:"items"`
	Action string `json:"action"`
}

func (h *Handler) ConfiguredClaimDecision(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req claimDecisionRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Action != "" {
		req.Approve = req.Action == "approve"
		if req.Action != "approve" && req.Action != "reject" {
			services.Error(w, r, services.BadRequest("action must be approve or reject"))
			return
		}
	}
	if !h.configuredClaimDecision(w, r, p, req) {
		services.Error(w, r, services.Conflict("claim has no configured workflow step"))
	}
}

func (h *Handler) configuredClaimDecision(w http.ResponseWriter, r *http.Request, p services.Principal, req claimDecisionRequest) bool {
	id := services.IDFromPath(r, "id")
	managed, err := centralWorkflowOpen(r.Context(), h.DB, p.OrgID, "expense_claim", id)
	if err != nil {
		services.Error(w, r, err)
		return true
	}
	if managed {
		services.Error(w, r, services.Conflict("this claim is managed by the central approval inbox"))
		return true
	}
	var step int
	var owner, org uuid.UUID
	var amount float64
	var oldStatus string
	err = h.DB.QueryRow(r.Context(), `SELECT workflow_step,user_id,org_id,total_amount,status::text FROM claims c
		WHERE c.id=$1 AND client_workspace_id(c.org_id)=client_workspace_id($2)
		  AND (org_in_subtree(c.org_id,$2) OR (c.workflow_step>0 AND workflow_approver_matches(c.org_id,'claim',c.workflow_step,$3,c.user_id)))`,
		id, p.OrgID, p.UserID).Scan(&step, &owner, &org, &amount, &oldStatus)
	if err != nil || step == 0 {
		return false
	}
	if owner == p.UserID {
		services.Error(w, r, services.Forbidden("you cannot approve your own claim"))
		return true
	}
	var allowed bool
	_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'claim',$2,$3,$4)`, org, step, p.UserID, owner).Scan(&allowed)
	if !allowed {
		services.Error(w, r, services.Forbidden("you are not the approver for the current workflow step"))
		return true
	}
	var label *string
	_ = h.DB.QueryRow(r.Context(), `SELECT label FROM workflow_rules WHERE org_id=$1 AND request_type='claim' AND step_order=$2 AND is_active`, org, step).Scan(&label)
	status := "rejected"
	nextStep := 0
	if req.Approve {
		var next *int
		_ = h.DB.QueryRow(r.Context(), `SELECT min(step_order) FROM workflow_rules WHERE org_id=$1 AND request_type='claim' AND is_active AND step_order>$2 AND (min_amount IS NULL OR min_amount<=$3)`, org, step, amount).Scan(&next)
		if next != nil {
			status = "submitted"
			nextStep = *next
		} else {
			status = "tier2_approved"
		}
	}
	claimID, _ := uuid.Parse(id)
	err = h.DB.OrgTx(r.Context(), org, p.UserID, func(tx services.Querier) error {
		for _, it := range req.Items {
			decision := "rejected"
			if it.Approve {
				decision = "approved"
			}
			if _, err := tx.Exec(r.Context(), `UPDATE claim_items SET decision=$3,remarks=$4 WHERE id=$1 AND claim_id=$2`, it.ItemID, claimID, decision, it.Remarks); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(r.Context(), `UPDATE claims c SET total_amount=COALESCE((SELECT sum(e.amount) FROM claim_items ci JOIN expenses e ON e.id=ci.expense_id
			WHERE ci.claim_id=c.id AND ci.decision<>'rejected'),0) WHERE c.id=$1`, claimID); err != nil {
			return err
		}
		tag, err := tx.Exec(r.Context(), `UPDATE claims SET status=$3::claim_status,workflow_step=$4,
			tier1_by=CASE WHEN $3='tier2_approved' THEN tier1_by ELSE $5 END,tier1_at=CASE WHEN $3='tier2_approved' THEN tier1_at ELSE now() END,
			tier2_by=CASE WHEN $3='tier2_approved' THEN $5 ELSE tier2_by END,tier2_at=CASE WHEN $3='tier2_approved' THEN now() ELSE tier2_at END,
			tier2_remarks=COALESCE($6,tier2_remarks),updated_at=now() WHERE id=$1 AND org_id=$2 AND workflow_step=$7 AND status IN ('submitted','tier1_approved')`, claimID, org, status, nextStep, p.UserID, req.Remarks, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("claim is no longer pending this workflow step")
		}
		_, err = tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action,remarks)
			VALUES(client_workspace_id($1),$1,'claim',$2,$3,$4,$5,$6,$7)`, org, claimID, step, label, p.UserID, map[bool]string{true: "approved", false: "rejected"}[req.Approve], req.Remarks)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return true
	}
	title := "Claim " + status
	if status == "tier2_approved" {
		title = "Claim approved for payment"
	}
	h.notify(r, org, owner, "claim_status", title, fmt.Sprintf("Workflow step %d was decided", step), "/claims/"+id)
	if nextStep > 0 {
		h.notifyCurrentApprovers(r, org, owner, "claim", nextStep, "Claim approval requested",
			fmt.Sprintf("Claim advanced to workflow step %d", nextStep), "/claims/"+id)
	}
	h.DB.Audit(r.Context(), org, p.UserID, "claim", claimID, "workflow_"+status, `{"step":`+fmt.Sprint(step)+`}`, `{"next":`+fmt.Sprint(nextStep)+`}`)
	services.JSON(w, http.StatusOK, map[string]any{"status": status, "completed_step": step, "next_step": nextStep})
	return true
}
