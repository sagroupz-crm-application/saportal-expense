package handler

import (
	"net/http"

	"github.com/google/uuid"
)

// notifyCurrentApprovers uses the same resolver as the business decision APIs.
func (h *Handler) notifyCurrentApprovers(r *http.Request, orgID, ownerID uuid.UUID, requestType string, step int, title, body, link string) {
	if step <= 0 {
		roles := []string{"manager", "lead"}
		if requestType == "travel" {
			roles = []string{"manager", "lead", "hr_admin", "super_admin"}
		}
		h.notifyRoleApprovers(r, orgID, ownerID, roles, title, body, link)
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT u.id FROM users u
		WHERE u.is_active AND org_in_subtree(u.org_id,$1)
		  AND workflow_approver_matches($1,$2,$3,u.id,$4)`, orgID, requestType, step, ownerID)
	if err != nil {
		return
	}
	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		h.notify(r, orgID, id, "approval", title, body, link)
	}
}

func (h *Handler) notifyRoleApprovers(r *http.Request, orgID, ownerID uuid.UUID, roles []string, title, body, link string) {
	_, _ = h.DB.Exec(r.Context(), `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		SELECT $1,u.id,'approval',$4,$5,$6 FROM users u
		WHERE u.is_active AND org_in_subtree(u.org_id,$1) AND u.id<>$2 AND u.role::text=ANY($3)`,
		orgID, ownerID, roles, title, body, link)
}
