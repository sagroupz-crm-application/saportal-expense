package routes

import (
	"net/http"

	"expense/services"
)

// RequireFeature blocks expenses, travel and claims only when the workspace's
// claims flag is explicitly the JSON boolean false.
func RequireFeature(db *services.Pool, feature string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := services.FromContext(r.Context())
			if !ok {
				services.Error(w, r, services.Unauthorized("unauthenticated"))
				return
			}
			var enabled bool
			if err := db.QueryRow(r.Context(), `SELECT COALESCE(settings->'features'->$2,'true'::jsonb) <> 'false'::jsonb
				FROM client_workspaces WHERE id=client_workspace_id($1)`, p.OrgID, feature).Scan(&enabled); err != nil {
				services.Error(w, r, err)
				return
			}
			if !enabled {
				services.Error(w, r, services.Forbidden(feature+" is disabled for this client workspace"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
