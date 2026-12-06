// Package handler — policies.go: claim policy masters and the evaluation
// that enforces spend caps at claim submission time.
package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"expense/services"
)

// Policy is one spend cap row from claim_policies.
type Policy struct {
	ID          uuid.UUID
	ExpenseType string
	Period      string // daily | monthly | per_claim
	Limit       float64
	HardBlock   bool
	Active      bool
}

// rootOrg walks the org parent chain to the company root (shared masters).
func (h *Handler) rootOrg(ctx context.Context, orgID uuid.UUID) (uuid.UUID, error) {
	var root uuid.UUID
	err := h.DB.QueryRow(ctx, `
		WITH RECURSIVE up AS (
			SELECT id, parent_id FROM organizations WHERE id = $1
			UNION ALL
			SELECT o.id, o.parent_id FROM organizations o JOIN up u ON o.id = u.parent_id
		) SELECT id FROM up WHERE parent_id IS NULL LIMIT 1`, orgID).Scan(&root)
	return root, err
}

// ListPolicies returns the active policy catalog for the caller's company.
func (h *Handler) ListPolicies(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	rows, err := h.DB.Query(r.Context(), `
		SELECT id, expense_type::text, period::text, limit_amount, hard_block, is_active
		FROM claim_policies WHERE org_id = $1 ORDER BY expense_type, period`, root)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var pol Policy
		if err := rows.Scan(&pol.ID, &pol.ExpenseType, &pol.Period, &pol.Limit, &pol.HardBlock, &pol.Active); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": pol.ID, "expense_type": pol.ExpenseType,
			"period": pol.Period, "limit_amount": pol.Limit, "hard_block": pol.HardBlock,
			"is_active": pol.Active})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// UpsertPolicy creates or updates a policy (unique per type+period).
func (h *Handler) UpsertPolicy(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var req struct {
		ExpenseType string  `json:"expense_type"`
		Period      string  `json:"period"`
		LimitAmount float64 `json:"limit_amount"`
		HardBlock   bool    `json:"hard_block"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.ExpenseType == "" || req.Period == "" || req.LimitAmount <= 0 {
		services.Error(w, r, services.BadRequest("expense_type, period and a positive limit_amount are required"))
		return
	}
	var id uuid.UUID
	err = h.DB.QueryRow(r.Context(), `
		INSERT INTO claim_policies (org_id, expense_type, period, limit_amount, hard_block)
		VALUES ($1, $2::expense_type, $3::policy_period, $4, $5)
		ON CONFLICT (org_id, expense_type, period) DO UPDATE
		  SET limit_amount = EXCLUDED.limit_amount, hard_block = EXCLUDED.hard_block,
		      is_active = true, updated_at = now()
		RETURNING id`,
		root, req.ExpenseType, req.Period, req.LimitAmount, req.HardBlock).Scan(&id)
	if err != nil {
		services.Error(w, r, services.BadRequest("invalid expense_type or period"))
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id})
}

// TogglePolicy activates/deactivates a policy row.
func (h *Handler) TogglePolicy(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE claim_policies SET is_active = NOT is_active, updated_at = now()
		WHERE id = $1 AND org_id = $2`,
		services.IDFromPath(r, "id"), root)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("policy not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true})
}

// PolicyBreach describes one exceeded cap at submission time.
type PolicyBreach struct {
	ExpenseType string  `json:"expense_type"`
	Period      string  `json:"period"`
	Window      string  `json:"window"` // evaluated date range
	Limit       float64 `json:"limit"`
	Used        float64 `json:"used"` // including this claim
	HardBlock   bool    `json:"hard_block"`
}

// EvaluatePolicies checks the claim's items against the policy catalog and
// returns breaches (nil when everything is within limits).
func (h *Handler) EvaluatePolicies(ctx context.Context, orgID, claimID, userID uuid.UUID) ([]PolicyBreach, error) {
	root, err := h.rootOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	// Active policies for types present in this claim.
	polRows, err := h.DB.Query(ctx, `
		SELECT cp.id, cp.expense_type::text, cp.period::text, cp.limit_amount, cp.hard_block
		FROM claim_policies cp
		WHERE cp.org_id = $1 AND cp.is_active
		  AND cp.expense_type IN (
		      SELECT e.type FROM claim_items ci JOIN expenses e ON e.id = ci.expense_id
		      WHERE ci.claim_id = $2)`, root, claimID)
	if err != nil {
		return nil, err
	}
	policies := []Policy{}
	for polRows.Next() {
		var pol Policy
		if err := polRows.Scan(&pol.ID, &pol.ExpenseType, &pol.Period, &pol.Limit, &pol.HardBlock); err != nil {
			polRows.Close()
			return nil, err
		}
		policies = append(policies, pol)
	}
	polRows.Close()
	if len(policies) == 0 {
		return nil, nil
	}

	// Claim items with their effective day (visit day or spent_on).
	items, err := h.DB.Query(ctx, `
		SELECT e.type::text, COALESCE(dl.day, e.spent_on)::date, e.amount
		FROM claim_items ci
		JOIN expenses e ON e.id = ci.expense_id
		LEFT JOIN visits v ON v.id = e.visit_id
		LEFT JOIN daily_logs dl ON dl.id = v.daily_log_id
		WHERE ci.claim_id = $1`, claimID)
	if err != nil {
		return nil, err
	}
	type item struct {
		day    time.Time
		amount float64
	}
	byType := map[string][]item{}
	for items.Next() {
		var typ string
		var day time.Time
		var amount float64
		if err := items.Scan(&typ, &day, &amount); err != nil {
			items.Close()
			return nil, err
		}
		byType[typ] = append(byType[typ], item{day, amount})
	}
	items.Close()

	breaches := []PolicyBreach{}
	for _, pol := range policies {
		// Bucket this claim's items by policy window.
		type window struct {
			from, to time.Time
			sum      float64
		}
		wins := map[string]*window{}
		for _, it := range byType[pol.ExpenseType] {
			var key string
			var from, to time.Time
			switch pol.Period {
			case "daily":
				key = it.day.Format("2006-01-02")
				from, to = it.day, it.day
			case "monthly":
				key = it.day.Format("2006-01")
				from = time.Date(it.day.Year(), it.day.Month(), 1, 0, 0, 0, 0, time.UTC)
				to = from.AddDate(0, 1, -1)
			default: // per_claim
				key = "claim"
			}
			w, ok := wins[key]
			if !ok {
				w = &window{from: from, to: to}
				if key == "claim" {
					// filled from the claim period below
				}
				wins[key] = w
			}
			w.sum += it.amount
		}
		for key, w := range wins {
			if w.sum == 0 {
				continue
			}
			// Past usage: same type+window in other non-rejected claims.
			var from, to time.Time
			if key == "claim" {
				if err := h.DB.QueryRow(ctx,
					`SELECT period_start, period_end FROM claims WHERE id = $1`, claimID).
					Scan(&from, &to); err != nil {
					return nil, err
				}
			} else {
				from, to = w.from, w.to
			}
			var past float64
			if err := h.DB.QueryRow(ctx, `
				SELECT COALESCE(SUM(e.amount), 0)
				FROM expenses e
				JOIN claim_items ci ON ci.expense_id = e.id
				JOIN claims c ON c.id = ci.claim_id AND c.id <> $3
				LEFT JOIN visits v ON v.id = e.visit_id
				LEFT JOIN daily_logs dl ON dl.id = v.daily_log_id
				WHERE e.org_id = $1 AND e.user_id = $2
				  AND e.type = $4::expense_type
				  AND c.status IN ('submitted','tier1_approved','tier2_approved')
				  AND COALESCE(dl.day, e.spent_on) BETWEEN $5::date AND $6::date`,
				orgID, userID, claimID, pol.ExpenseType, from, to).Scan(&past); err != nil {
				return nil, err
			}
			used := past + w.sum
			if used > pol.Limit {
				breaches = append(breaches, PolicyBreach{
					ExpenseType: pol.ExpenseType, Period: pol.Period,
					Window: fmt.Sprintf("%s → %s", from.Format("2006-01-02"), to.Format("2006-01-02")),
					Limit:  pol.Limit, Used: used, HardBlock: pol.HardBlock,
				})
			}
		}
	}
	return breaches, nil
}
