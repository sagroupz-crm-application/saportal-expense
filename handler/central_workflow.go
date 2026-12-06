package handler

import (
	"context"

	"github.com/google/uuid"

	"expense/services"
)

// startCentralWorkflow creates a version-pinned central instance when an active
// definition exists. A NULL result deliberately selects the legacy module flow.
func startCentralWorkflow(ctx context.Context, q services.Querier, orgID uuid.UUID, subject string, recordID, requesterID uuid.UUID) (bool, error) {
	var instanceID *uuid.UUID
	if err := q.QueryRow(ctx, `SELECT start_workflow_instance($1,$2,$3,$4)`, orgID, subject, recordID, requesterID).Scan(&instanceID); err != nil {
		return false, err
	}
	return instanceID != nil, nil
}

func centralWorkflowOpen(ctx context.Context, q services.Querier, orgID uuid.UUID, subject, recordID string) (bool, error) {
	var open bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_instance
		WHERE workspace_id=client_workspace_id($1) AND subject=$2 AND record_id=$3::uuid
		  AND state IN ('pending','sent_back','escalated'))`, orgID, subject, recordID).Scan(&open)
	return open, err
}
