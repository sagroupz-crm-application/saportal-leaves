package handler

import (
	"fmt"
	"github.com/google/uuid"
	"leaves/services"
	"net/http"
)

// ConfiguredLeaveDecision is the role-independent endpoint for rules that
// name a specific employee, reporting manager or unit manager as approver.
func (h *Handler) ConfiguredLeaveDecision(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Action  string  `json:"action"`
		Remarks *string `json:"remarks"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Action != "approve" && req.Action != "reject" {
		services.Error(w, r, services.BadRequest("action must be approve or reject"))
		return
	}
	if !h.configuredLeaveDecision(w, r, p, req.Action, req.Remarks) {
		services.Error(w, r, services.Conflict("leave request has no configured workflow step"))
	}
}

// configuredLeaveDecision executes client-defined ordered steps. Legacy
// requests (workflow_step=0) continue through the original lead → HR flow.
func (h *Handler) configuredLeaveDecision(w http.ResponseWriter, r *http.Request, p services.Principal, action string, remarks *string) bool {
	id := services.IDFromPath(r, "id")
	managed, err := centralWorkflowOpen(r.Context(), h.DB, p.OrgID, "leave_request", id)
	if err != nil {
		services.Error(w, r, err)
		return true
	}
	if managed {
		services.Error(w, r, services.Conflict("this leave request is managed by the central approval inbox"))
		return true
	}
	var step int
	var owner, org uuid.UUID
	err = h.DB.QueryRow(r.Context(), `SELECT workflow_step,user_id,org_id FROM leave_requests WHERE id=$1 AND org_in_subtree(org_id,$2)`, id, p.OrgID).Scan(&step, &owner, &org)
	if err != nil || step == 0 {
		return false
	}
	var allowed bool
	_ = h.DB.QueryRow(r.Context(), `SELECT workflow_approver_matches($1,'leave',$2,$3,$4)`, org, step, p.UserID, owner).Scan(&allowed)
	if !allowed {
		services.Error(w, r, services.Forbidden("you are not the approver for the current workflow step"))
		return true
	}
	var label *string
	_ = h.DB.QueryRow(r.Context(), `SELECT label FROM workflow_rules WHERE org_id=$1 AND request_type='leave' AND step_order=$2 AND is_active`, org, step).Scan(&label)
	status := "rejected"
	nextStep := 0
	if action == "approve" {
		var next *int
		_ = h.DB.QueryRow(r.Context(), `SELECT min(step_order) FROM workflow_rules WHERE org_id=$1 AND request_type='leave' AND is_active AND step_order>$2`, org, step).Scan(&next)
		if next != nil {
			status = "pending_lead"
			nextStep = *next
		} else {
			status = "approved"
		}
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE leave_requests SET status=$3::leave_status,workflow_step=$4,
		lead_by=CASE WHEN $3='approved' THEN lead_by ELSE $5 END,lead_at=CASE WHEN $3='approved' THEN lead_at ELSE now() END,
		hr_by=CASE WHEN $3='approved' THEN $5 ELSE hr_by END,hr_at=CASE WHEN $3='approved' THEN now() ELSE hr_at END,
		remarks=$6,updated_at=now() WHERE id=$1 AND org_in_subtree(org_id,$2) AND workflow_step=$7 AND status IN ('pending_lead','pending_hr')`, id, p.OrgID, status, nextStep, p.UserID, remarks, step)
	if err != nil {
		services.Error(w, r, err)
		return true
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("leave request is no longer pending this step"))
		return true
	}
	requestID, _ := uuid.Parse(id)
	_, _ = h.DB.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action,remarks)
		VALUES(client_workspace_id($1),$1,'leave',$2,$3,$4,$5,$6,$7)`, org, requestID, step, label, p.UserID, map[string]string{"approve": "approved", "reject": "rejected"}[action], remarks)
	h.notify(r, owner, "leave_status", "Leave "+status, fmt.Sprintf("Your leave request workflow step %d was %s", step, status), "/leaves")
	if nextStep > 0 {
		h.notifyCurrentApprovers(r, org, owner, nextStep, "Leave approval requested",
			fmt.Sprintf("Leave request advanced to workflow step %d", nextStep), leaveApprovalLink(requestID))
	}
	services.JSON(w, http.StatusOK, map[string]any{"status": status, "completed_step": step, "next_step": nextStep})
	return true
}
