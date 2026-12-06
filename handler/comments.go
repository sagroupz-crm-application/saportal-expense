// Package handler — comments.go: claim discussion for employees and reviewers.
package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"expense/services"
)

// AddClaimComment adds an immutable, timestamped discussion entry. Access
// follows claim visibility: owner, organization reviewer or current approver.
func (h *Handler) AddClaimComment(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Body string `json:"body"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	req.Body = strings.TrimSpace(req.Body)
	if req.Body == "" || utf8.RuneCountInString(req.Body) > 4000 {
		services.Error(w, r, services.BadRequest("comment must contain 1..4000 characters"))
		return
	}

	claimID := services.IDFromPath(r, "id")
	var ownerID, claimOrgID uuid.UUID
	var workflowStep int
	err := h.DB.QueryRow(r.Context(), `
		SELECT c.user_id,c.org_id,c.workflow_step FROM claims c
		WHERE c.id=$1 AND (
			c.user_id=$3 OR org_in_subtree(c.org_id,$2) OR
			(c.workflow_step>0 AND workflow_approver_matches(c.org_id,'claim',c.workflow_step,$3,c.user_id))
		)`, claimID, p.OrgID, p.UserID).Scan(&ownerID, &claimOrgID, &workflowStep)
	if errors.Is(err, pgx.ErrNoRows) {
		services.Error(w, r, services.NotFound("claim not found"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if p.Role.IsFieldStaff() && ownerID != p.UserID {
		var allowed bool
		if workflowStep > 0 {
			_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'claim',$2,$3,$4)`,
				claimOrgID, workflowStep, p.UserID, ownerID).Scan(&allowed)
		}
		if !allowed {
			services.Error(w, r, services.Forbidden("not your claim or approval"))
			return
		}
	}

	var id uuid.UUID
	var createdAt time.Time
	if err := h.DB.QueryRow(r.Context(), `
		INSERT INTO claim_comments(org_id,claim_id,user_id,body)
		VALUES($1,$2,$3,$4) RETURNING id,created_at`, claimOrgID, claimID, p.UserID, req.Body).
		Scan(&id, &createdAt); err != nil {
		services.Error(w, r, err)
		return
	}
	if ownerID != p.UserID {
		h.notify(r, claimOrgID, ownerID, "claim_status", "New claim comment",
			fmt.Sprintf("A reviewer commented on claim %s", claimID), "/claims/"+claimID)
	}
	services.JSON(w, http.StatusCreated, map[string]any{
		"id": id, "claim_id": claimID, "user_id": p.UserID, "user_email": p.Email,
		"body": req.Body, "created_at": createdAt,
	})
}
