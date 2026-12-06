package handler

import (
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// notifyCurrentApprovers resolves configured approvers with the same database
// function used by the decision endpoint, including named users and managers.
func (h *Handler) notifyCurrentApprovers(r *http.Request, orgID, ownerID uuid.UUID, step int, title, body, link string) {
	if step <= 0 {
		h.notifyRoleApprovers(r, orgID, ownerID, []string{"manager", "lead"}, title, body, link)
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT u.id FROM users u
		WHERE u.is_active AND org_in_subtree(u.org_id,$1)
		  AND workflow_approver_matches($1,'leave',$2,u.id,$3)`, orgID, step, ownerID)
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
		h.notify(r, id, "approval", title, body, link)
	}
}

func (h *Handler) notifyRoleApprovers(r *http.Request, orgID, ownerID uuid.UUID, roles []string, title, body, link string) {
	_, _ = h.DB.Exec(r.Context(), `INSERT INTO notifications(org_id,user_id,kind,title,body,link)
		SELECT $1,u.id,'approval',$4,$5,$6 FROM users u
		WHERE u.is_active AND org_in_subtree(u.org_id,$1) AND u.id<>$2 AND u.role::text=ANY($3)`,
		orgID, ownerID, roles, title, body, link)
}

func leaveApprovalLink(id uuid.UUID) string {
	return fmt.Sprintf("/leaves?request_id=%s", id)
}
