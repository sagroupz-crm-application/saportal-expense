// Package services — audit.go: fire-and-forget audit trail writer.
// Callers pass old/new states as already-marshalled JSON strings ("" = null);
// failures are logged, never propagated — auditing must not break business flows.
package services

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
)

// Audit appends one row to audit_logs. entity examples: "user", "role",
// "opportunity", "claim", "attendance", "beat_plan", "visit".
func (p *Pool) Audit(ctx context.Context, orgID, actorID uuid.UUID, entity string, entityID uuid.UUID, action, oldJSON, newJSON string) {
	_, err := p.Exec(ctx,
		`INSERT INTO audit_logs (org_id, entity, entity_id, action, actor_id, old_val, new_val, ip_address)
		 VALUES ($1, $2, $3, $4, $5, NULLIF($6,'')::jsonb, NULLIF($7,'')::jsonb, NULLIF($8,'')::inet)`,
		orgID, entity, entityID, action, actorID, RedactAuditJSON(oldJSON), RedactAuditJSON(newJSON), ClientIPFromContext(ctx))
	if err != nil {
		slog.Warn("audit write failed", "entity", entity, "id", entityID, "err", err)
	}
}
