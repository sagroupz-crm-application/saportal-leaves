package handler

import (
	"net/http"
	"time"

	"github.com/google/uuid"
	"leaves/services"
)

// RequestApprovalHistory returns the immutable leave workflow timeline to the
// owner, administrators, or a configured approver for that request.
func (h *Handler) RequestApprovalHistory(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var owner uuid.UUID
	var step int
	if err := h.DB.QueryRow(r.Context(), `SELECT user_id,workflow_step FROM leave_requests WHERE id=$1::uuid AND org_in_subtree(org_id,$2)`, id, p.OrgID).Scan(&owner, &step); err != nil {
		services.Error(w, r, services.NotFound("leave request not found"))
		return
	}
	allowed := owner == p.UserID || !p.Role.IsFieldStaff()
	if !allowed && step > 0 {
		_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'leave',$2,$3,$4)`, p.OrgID, step, p.UserID, owner).Scan(&allowed)
	}
	if !allowed {
		services.Error(w, r, services.Forbidden("not your leave request or approval"))
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT ah.id,ah.step_order,ah.step_label,ah.actor_id,u.name,ah.action,ah.remarks,ah.created_at
		FROM approval_history ah LEFT JOIN users u ON u.id=ah.actor_id
		WHERE ah.workspace_id=client_workspace_id($1) AND ah.entity_type='leave' AND ah.entity_id=$2::uuid ORDER BY ah.created_at`, p.OrgID, id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var historyID, actorID *uuid.UUID
		var stepOrder int
		var label, actorName, remarks *string
		var action string
		var createdAt time.Time
		if err := rows.Scan(&historyID, &stepOrder, &label, &actorID, &actorName, &action, &remarks, &createdAt); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": historyID, "step_order": stepOrder, "step_label": label, "actor_id": actorID, "actor_name": actorName, "action": action, "remarks": remarks, "created_at": createdAt})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}
