// Package routes — routes.go: leaves service endpoint registrations.
package routes

import (
	"net/http"

	"leaves/handler"
	"leaves/services"
)

// New builds the HTTP mux with all leaves routes wired.
func New(h *handler.Handler, jwtm *services.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Health("leaves"))
	mux.HandleFunc("GET /openapi.yaml", OpenAPI)

	authed := func(next http.Handler) http.Handler {
		return Authn(jwtm)(RequireFeature(h.DB, "leaves")(next))
	}
	masters := RequireRole(services.RoleHRAdmin, services.RoleManager)
	approvers := RequireRole(services.RoleManager, services.RoleLead)
	hrApprovers := RequireRole(services.RoleHRAdmin, services.RoleSuperAdmin)

	// masters
	mux.Handle("GET /api/v1/leaves/types", authed(http.HandlerFunc(h.ListTypes)))
	mux.Handle("POST /api/v1/leaves/types", authed(masters(http.HandlerFunc(h.CreateType))))
	mux.Handle("PATCH /api/v1/leaves/types/{id}", authed(masters(http.HandlerFunc(h.PatchType))))
	mux.Handle("POST /api/v1/leaves/types/{id}/toggle", authed(masters(http.HandlerFunc(h.ToggleType))))
	mux.Handle("GET /api/v1/leaves/holidays", authed(http.HandlerFunc(h.ListHolidays)))
	mux.Handle("POST /api/v1/leaves/holidays", authed(masters(http.HandlerFunc(h.CreateHoliday))))
	mux.Handle("DELETE /api/v1/leaves/holidays/{id}", authed(masters(http.HandlerFunc(h.DeleteHoliday))))

	// balances + requests
	mux.Handle("GET /api/v1/leaves/balances", authed(http.HandlerFunc(h.Balances)))
	mux.Handle("POST /api/v1/leaves/requests", authed(http.HandlerFunc(h.CreateRequest)))
	mux.Handle("GET /api/v1/leaves/requests", authed(http.HandlerFunc(h.ListRequests)))
	mux.Handle("PATCH /api/v1/leaves/requests/{id}", authed(http.HandlerFunc(h.PatchRequest)))
	mux.Handle("POST /api/v1/leaves/requests/{id}/cancel", authed(http.HandlerFunc(h.CancelRequest)))
	mux.Handle("GET /api/v1/leaves/pending", authed(http.HandlerFunc(h.Pending)))
	mux.Handle("POST /api/v1/leaves/requests/{id}/workflow", authed(http.HandlerFunc(h.ConfiguredLeaveDecision)))
	mux.Handle("GET /api/v1/leaves/requests/{id}/history", authed(http.HandlerFunc(h.RequestApprovalHistory)))
	mux.Handle("POST /api/v1/leaves/requests/{id}/lead", authed(approvers(http.HandlerFunc(h.RequestLeadDecision))))
	mux.Handle("POST /api/v1/leaves/requests/{id}/hr", authed(hrApprovers(http.HandlerFunc(h.RequestHRDecision))))

	// regularizations (attendance fixes)
	mux.Handle("POST /api/v1/leaves/regularizations", authed(http.HandlerFunc(h.CreateReg)))
	mux.Handle("GET /api/v1/leaves/regularizations", authed(http.HandlerFunc(h.ListRegs)))
	mux.Handle("POST /api/v1/leaves/regularizations/{id}/lead", authed(approvers(http.HandlerFunc(h.RegLeadDecision))))
	mux.Handle("POST /api/v1/leaves/regularizations/{id}/hr", authed(hrApprovers(http.HandlerFunc(h.RegHRDecision))))

	return Chain(mux, Logger, CORS)
}
