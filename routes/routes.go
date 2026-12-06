// Package routes — routes.go: expense service endpoint registrations.
package routes

import (
	"net/http"

	"expense/handler"
	"expense/services"
)

// New builds the HTTP mux with all expense routes wired.
func New(h *handler.Handler, jwtm *services.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Health("expense"))
	mux.HandleFunc("GET /openapi.yaml", OpenAPI)

	authed := func(next http.Handler) http.Handler {
		return Authn(jwtm)(RequireFeature(h.DB, "claims")(next))
	}
	tier1 := RequireRole(services.RoleManager, services.RoleLead)
	tier2 := RequireRole(services.RoleHRAdmin)

	mux.Handle("POST /api/v1/expenses", authed(http.HandlerFunc(h.CreateExpense)))
	mux.Handle("GET /api/v1/expenses", authed(http.HandlerFunc(h.ListExpenses)))
	mux.Handle("POST /api/v1/expenses/manual", authed(http.HandlerFunc(h.CreateManualExpense)))
	mux.Handle("POST /api/v1/expenses/bulk", authed(http.HandlerFunc(h.CreateBulkExpenses)))
	mux.Handle("GET /api/v1/expenses/rates", authed(http.HandlerFunc(h.ListExpenseRates)))
	mux.Handle("DELETE /api/v1/expenses/{id}", authed(http.HandlerFunc(h.DeleteExpense)))
	mux.Handle("POST /api/v1/expenses/receipt-sign", authed(http.HandlerFunc(h.ReceiptSign)))
	mux.Handle("GET /api/v1/expenses/recurring", authed(http.HandlerFunc(h.ListRecurringExpenses)))
	mux.Handle("POST /api/v1/expenses/recurring", authed(http.HandlerFunc(h.CreateRecurringExpense)))
	mux.Handle("POST /api/v1/expenses/recurring/{id}/state", authed(http.HandlerFunc(h.SetRecurringExpenseState)))

	mux.Handle("POST /api/v1/trips", authed(http.HandlerFunc(h.CreateTrip)))
	mux.Handle("GET /api/v1/trips", authed(http.HandlerFunc(h.ListTrips)))
	mux.Handle("GET /api/v1/trips/{id}", authed(http.HandlerFunc(h.GetTrip)))
	mux.Handle("POST /api/v1/trips/{id}/expenses", authed(http.HandlerFunc(h.AddTripExpense)))
	mux.Handle("POST /api/v1/trips/{id}/submit", authed(http.HandlerFunc(h.SubmitTrip)))
	mux.Handle("POST /api/v1/trips/{id}/decision", authed(http.HandlerFunc(h.DecideTrip)))

	mux.Handle("POST /api/v1/claims", authed(http.HandlerFunc(h.GenerateClaim)))
	mux.Handle("GET /api/v1/claims", authed(http.HandlerFunc(h.ListClaims)))
	mux.Handle("GET /api/v1/claims/{id}", authed(http.HandlerFunc(h.GetClaim)))
	mux.Handle("POST /api/v1/claims/{id}/comments", authed(http.HandlerFunc(h.AddClaimComment)))
	mux.Handle("POST /api/v1/claims/{id}/submit", authed(http.HandlerFunc(h.SubmitClaim)))
	mux.Handle("POST /api/v1/claims/{id}/tier1-decision", authed(tier1(http.HandlerFunc(h.Tier1Decision))))
	mux.Handle("POST /api/v1/claims/{id}/tier2-decision", authed(tier2(http.HandlerFunc(h.Tier2Decision))))
	mux.Handle("POST /api/v1/claims/{id}/workflow-decision", authed(http.HandlerFunc(h.ConfiguredClaimDecision)))
	mux.Handle("GET /api/v1/claims/{id}/export", authed(tier2(http.HandlerFunc(h.ExportClaim))))
	mux.Handle("POST /api/v1/claims/{id}/payment", authed(tier2(http.HandlerFunc(h.SetPayment))))
	mux.Handle("GET /api/v1/claims/policies", authed(http.HandlerFunc(h.ListPolicies)))
	mux.Handle("POST /api/v1/claims/policies", authed(tier2(http.HandlerFunc(h.UpsertPolicy))))
	mux.Handle("POST /api/v1/claims/policies/{id}/toggle", authed(tier2(http.HandlerFunc(h.TogglePolicy))))

	return Chain(mux, Logger, CORS, ClientIP)
}
