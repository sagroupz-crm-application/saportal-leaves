package handler

import (
	"net/http"

	"github.com/google/uuid"

	"leaves/services"
)

// PatchRequest revises a request that the central workflow sent back to its
// owner. The native leave row remains rejected until the owner explicitly
// resubmits the pinned workflow instance from the failed approval step.
func (h *Handler) PatchRequest(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var req struct {
		LeaveTypeID  uuid.UUID      `json:"leave_type_id"`
		FromDay      string         `json:"from_day"`
		ToDay        string         `json:"to_day"`
		Session      string         `json:"session"`
		Reason       string         `json:"reason"`
		CustomFields map[string]any `json:"custom_fields"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.LeaveTypeID == uuid.Nil || req.FromDay == "" || req.ToDay == "" {
		services.Error(w, r, services.BadRequest("leave_type_id, from_day and to_day are required"))
		return
	}
	if req.Session == "" {
		req.Session = "full"
	}
	if req.Session != "full" && req.Session != "first_half" && req.Session != "second_half" {
		services.Error(w, r, services.BadRequest("session must be full|first_half|second_half"))
		return
	}

	// Checking both ownership and the central state prevents this endpoint from
	// becoming a way to reopen or alter legacy, approved, or withdrawn leave.
	var orgID uuid.UUID
	if err := h.DB.QueryRow(r.Context(), `SELECT lr.org_id
		FROM leave_requests lr
		JOIN workflow_instance wi ON wi.workspace_id=client_workspace_id(lr.org_id)
		 AND wi.subject='leave_request' AND wi.record_id=lr.id
		WHERE lr.id=$1 AND lr.user_id=$2 AND lr.status='rejected'
		  AND wi.workspace_id=client_workspace_id($3) AND wi.state='sent_back'`,
		id, p.UserID, p.OrgID).Scan(&orgID); err != nil {
		services.Error(w, r, services.Conflict("only your own centrally sent-back leave request can be edited"))
		return
	}
	root, err := h.rootOrg(r.Context(), orgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	bd, err := h.businessDays(r.Context(), orgID, req.LeaveTypeID, req.FromDay, req.ToDay)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	mult := 1.0
	if req.Session != "full" {
		mult = 0.5
	}
	days := bd * mult
	if days <= 0 {
		services.Error(w, r, services.BadRequest("range contains no working days"))
		return
	}
	if err := h.validateLeaveRequest(r.Context(), root, p.UserID, req.LeaveTypeID, req.FromDay, req.ToDay, req.Session, days); err != nil {
		services.Error(w, r, err)
		return
	}

	err = h.DB.OrgTx(r.Context(), orgID, p.UserID, func(tx services.Querier) error {
		tag, err := tx.Exec(r.Context(), `UPDATE leave_requests SET
			leave_type_id=$3,from_day=$4::date,to_day=$5::date,session=$6::leave_session,
			days=$7,reason=NULLIF($8,''),custom_fields=COALESCE($9,'{}'::jsonb),updated_at=now()
			WHERE id=$1 AND user_id=$2 AND status='rejected'
			  AND EXISTS (SELECT 1 FROM workflow_instance wi
			    WHERE wi.workspace_id=client_workspace_id(leave_requests.org_id)
			      AND wi.subject='leave_request' AND wi.record_id=leave_requests.id AND wi.state='sent_back')`,
			id, p.UserID, req.LeaveTypeID, req.FromDay, req.ToDay, req.Session, days, req.Reason, req.CustomFields)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return services.Conflict("leave request changed; reload it before editing")
		}
		_, err = tx.Exec(r.Context(), `INSERT INTO workflow_event(workspace_id,org_id,instance_id,event_type,actor_id,payload)
			SELECT wi.workspace_id,wi.org_id,wi.id,'record.updated',$2,jsonb_build_object(
				'leave_type_id',$3::text,'from_day',$4::text,'to_day',$5::text,'session',$6::text,'days',$7::numeric,'reason',NULLIF($8,''))
			FROM workflow_instance wi
			WHERE wi.workspace_id=client_workspace_id($9) AND wi.subject='leave_request'
			  AND wi.record_id=$1::uuid AND wi.state='sent_back'`,
			id, p.UserID, req.LeaveTypeID, req.FromDay, req.ToDay, req.Session, days, req.Reason, orgID)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{
		"updated": true, "id": id, "days": days, "status": "rejected", "workflow_state": "sent_back",
		"message": "Changes saved. Resubmit from My requests when ready.",
	})
}
