// Package handler — handler.go: leave types & holidays masters, dynamic
// balances, leave requests and attendance regularizations with two-tier
// (lead → hr) approval. Balances are computed on the fly: accrual pro-rated
// by months elapsed in the year minus approved days — no materialized state,
// no scheduled jobs, so changing accrual rules applies retroactively.
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"leaves/services"
)

// Handler bundles dependencies shared by every HTTP handler.
type Handler struct{ DB *services.Pool }

// rootOrg walks the organization parent chain up to the company root.
// Leave masters (types, holidays) live only there, so every subtree shares
// one catalog instead of duplicating it per sub-organization.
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

// businessDays counts the leave type's configured working days and excludes
// mandatory company holidays. ISO weekdays: Monday=1 … Sunday=7.
func (h *Handler) businessDays(ctx context.Context, orgID, typeID uuid.UUID, from, to string) (float64, error) {
	root, err := h.rootOrg(ctx, orgID)
	if err != nil {
		return 0, err
	}
	var n float64
	err = h.DB.QueryRow(ctx, `
		SELECT COALESCE(count(*), 0)
		FROM generate_series($1::date, $2::date, interval '1 day') AS d
		WHERE EXTRACT(ISODOW FROM d)::int = ANY(COALESCE((
		      SELECT working_days FROM leave_types WHERE id = $4 AND org_id = $3
		  ), ARRAY[1,2,3,4,5,6]))
		  AND NOT EXISTS (
		      SELECT 1 FROM holidays hl
		      WHERE hl.org_id = $3 AND hl.day = d::date AND NOT hl.is_optional)`,
		from, to, root, typeID).Scan(&n)
	return n, err
}

// ---- leave types (master) --------------------------------------------------

// ListTypes returns active leave types and their complete runtime policy.
func (h *Handler) ListTypes(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	includeAll := r.URL.Query().Get("all") == "1" && (p.Role == services.RoleHRAdmin || p.Role == services.RoleManager || p.Role == services.RoleSuperAdmin)
	rows, err := h.DB.Query(r.Context(), `
		SELECT id,name,code,accrual_per_year,carry_forward,max_carry,is_active,accrual_mode,
		       notice_days,min_days,max_consecutive_days,allow_negative,working_days,session_options
		FROM leave_types WHERE org_id=$1 AND ($2 OR is_active) ORDER BY name`, root, includeAll)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var name, code, mode string
		var acc, maxCarry, minDays float64
		var cf, active, negative bool
		var notice int
		var maxConsecutive *int
		var working []int
		var sessions json.RawMessage
		if err := rows.Scan(&id, &name, &code, &acc, &cf, &maxCarry, &active, &mode, &notice, &minDays, &maxConsecutive, &negative, &working, &sessions); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "name": name, "code": code, "accrual_per_year": acc, "carry_forward": cf, "max_carry": maxCarry, "is_active": active,
			"accrual_mode": mode, "notice_days": notice, "min_days": minDays, "max_consecutive_days": maxConsecutive, "allow_negative": negative, "working_days": working, "session_options": sessions})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

type typeRequest struct {
	Name                string   `json:"name"`
	Code                string   `json:"code"`
	AccrualPerYr        float64  `json:"accrual_per_year"`
	CarryForward        bool     `json:"carry_forward"`
	MaxCarry            float64  `json:"max_carry"`
	AccrualMode         string   `json:"accrual_mode"`
	NoticeDays          *int     `json:"notice_days"`
	MinDays             *float64 `json:"min_days"`
	MaxConsecutiveDays  *int     `json:"max_consecutive_days"`
	ClearMaxConsecutive bool     `json:"clear_max_consecutive_days"`
	AllowNegative       *bool    `json:"allow_negative"`
	WorkingDays         []int    `json:"working_days"`
	SessionOptions      []string `json:"session_options"`
}

func (h *Handler) CreateType(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req typeRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Name == "" || req.Code == "" {
		services.Error(w, r, services.BadRequest("name and code are required"))
		return
	}
	cfg, err := normalizeLeaveType(req)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var id uuid.UUID
	err = h.DB.QueryRow(r.Context(), `INSERT INTO leave_types(org_id,name,code,accrual_per_year,carry_forward,max_carry,accrual_mode,notice_days,min_days,max_consecutive_days,allow_negative,working_days,session_options)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`, root, req.Name, req.Code, req.AccrualPerYr, req.CarryForward, req.MaxCarry, cfg.AccrualMode, cfg.NoticeDays, cfg.MinDays, cfg.MaxConsecutive, cfg.AllowNegative, cfg.WorkingDays, cfg.SessionOptions).Scan(&id)
	if err != nil {
		services.Error(w, r, services.Conflict("type code already exists"))
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (h *Handler) PatchType(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	var req typeRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if req.AccrualMode != "" && req.AccrualMode != "monthly" && req.AccrualMode != "annual" {
		services.Error(w, r, services.BadRequest("accrual_mode must be monthly or annual"))
		return
	}
	var sessions any
	if len(req.SessionOptions) > 0 {
		b, _ := json.Marshal(req.SessionOptions)
		sessions = string(b)
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE leave_types SET name=CASE WHEN $3='' THEN name ELSE $3 END,
		accrual_per_year=$4,carry_forward=$5,max_carry=$6,accrual_mode=COALESCE(NULLIF($7,''),accrual_mode),
		notice_days=COALESCE($8,notice_days),min_days=COALESCE($9,min_days),max_consecutive_days=CASE WHEN $14 THEN NULL ELSE COALESCE($10,max_consecutive_days) END,
		allow_negative=COALESCE($11,allow_negative),working_days=COALESCE($12,working_days),session_options=COALESCE($13,session_options),updated_at=now()
		WHERE id=$1 AND org_id=$2`, id, root, req.Name, req.AccrualPerYr, req.CarryForward, req.MaxCarry, req.AccrualMode, req.NoticeDays, req.MinDays, req.MaxConsecutiveDays, req.AllowNegative, req.WorkingDays, sessions, req.ClearMaxConsecutive)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("leave type not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true})
}

// ToggleType flips is_active so historic requests keep their type reference.
func (h *Handler) ToggleType(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE leave_types SET is_active = NOT is_active, updated_at = now()
		WHERE id = $1 AND org_id = $2`, id, root)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("leave type not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"updated": true})
}

// ---- holidays (master) -----------------------------------------------------

// ListHolidays returns holidays for a year (default current).
func (h *Handler) ListHolidays(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	year := r.URL.Query().Get("year")
	if year == "" {
		year = time.Now().Format("2006")
	}
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	rows, err := h.DB.Query(r.Context(), `
		SELECT id, day, name, is_optional
		FROM holidays
		WHERE org_id = $1 AND EXTRACT(YEAR FROM day) = $2::int
		ORDER BY day`, root, year)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var day time.Time
		var name string
		var opt bool
		if err := rows.Scan(&id, &day, &name, &opt); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "day": day, "name": name, "is_optional": opt})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out, "year": year})
}

// CreateHoliday adds a holiday (day + name + optional flag).
func (h *Handler) CreateHoliday(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Day        string `json:"day"`
		Name       string `json:"name"`
		IsOptional bool   `json:"is_optional"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Day == "" || req.Name == "" {
		services.Error(w, r, services.BadRequest("day and name are required"))
		return
	}
	var id uuid.UUID
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	err = h.DB.QueryRow(r.Context(), `
		INSERT INTO holidays (org_id, day, name, is_optional)
		VALUES ($1, $2::date, $3, $4) RETURNING id`,
		root, req.Day, req.Name, req.IsOptional).Scan(&id)
	if err != nil {
		services.Error(w, r, services.Conflict("holiday already exists on that day"))
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id})
}

// DeleteHoliday removes a holiday by id.
func (h *Handler) DeleteHoliday(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	tag, err := h.DB.Exec(r.Context(), `
		DELETE FROM holidays WHERE id = $1 AND org_id = $2`, id, root)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("holiday not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- balances ---------------------------------------------------------------

// Balances returns annual/monthly accrual, capped carry-forward, approved
// consumption and pending reservations using the active client policy.
func (h *Handler) Balances(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	userID := p.UserID
	if q := r.URL.Query().Get("user_id"); q != "" {
		if p.Role.IsFieldStaff() && q != p.UserID.String() {
			services.Error(w, r, services.Forbidden("you can only view your own leave balance"))
			return
		}
		parsed, err := uuid.Parse(q)
		if err != nil {
			services.Error(w, r, services.BadRequest("invalid user_id"))
			return
		}
		var valid bool
		if err := h.DB.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND workspace_id=client_workspace_id($2))`, parsed, p.OrgID).Scan(&valid); err != nil || !valid {
			services.Error(w, r, services.NotFound("user not found in your workspace"))
			return
		}
		userID = parsed
	}
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT lt.id,lt.name,lt.code,
		CASE WHEN lt.accrual_mode='annual' THEN lt.accrual_per_year ELSE ROUND(lt.accrual_per_year*LEAST(12,EXTRACT(MONTH FROM CURRENT_DATE)::int)/12,1) END AS accrued,
		CASE WHEN lt.carry_forward THEN LEAST(lt.max_carry,GREATEST(lt.accrual_per_year-COALESCE((SELECT sum(prev.days) FROM leave_requests prev
			WHERE prev.leave_type_id=lt.id AND prev.user_id=$2 AND prev.status='approved' AND EXTRACT(YEAR FROM prev.from_day)=EXTRACT(YEAR FROM CURRENT_DATE)-1),0),0)) ELSE 0 END AS carried,
		COALESCE((SELECT sum(lr.days) FROM leave_requests lr WHERE lr.leave_type_id=lt.id AND lr.user_id=$2 AND lr.status='approved'
			AND EXTRACT(YEAR FROM lr.from_day)=EXTRACT(YEAR FROM CURRENT_DATE)),0) AS used,
		COALESCE((SELECT sum(pending.days) FROM leave_requests pending WHERE pending.leave_type_id=lt.id AND pending.user_id=$2 AND pending.status IN ('pending_lead','pending_hr')
			AND EXTRACT(YEAR FROM pending.from_day)=EXTRACT(YEAR FROM CURRENT_DATE)),0) AS reserved
		FROM leave_types lt WHERE lt.org_id=$1 AND lt.is_active ORDER BY lt.name`, root, userID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var name, code string
		var accrued, carried, used, reserved float64
		if err := rows.Scan(&id, &name, &code, &accrued, &carried, &used, &reserved); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"type_id": id, "name": name, "code": code, "accrued": accrued, "carried": carried, "used": used, "reserved": reserved, "available": accrued + carried - used - reserved})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out, "user_id": userID})
}

// ---- leave requests ----------------------------------------------------------

const requestSelect = `
	SELECT lr.id, lr.user_id, u.name, u.employee_code, lt.id, lt.name, lt.code,
	       lr.from_day, lr.to_day, lr.session::text, lr.days, lr.reason,
	       lr.status::text, lr.lead_by, l.name, lr.lead_at, lr.hr_by, h.name, lr.hr_at,
	       lr.remarks, lr.workflow_step, lr.created_at, lr.custom_fields, wi.id, wi.state
	FROM leave_requests lr
	JOIN users u ON u.id = lr.user_id
	JOIN leave_types lt ON lt.id = lr.leave_type_id
	LEFT JOIN users l ON l.id = lr.lead_by
	LEFT JOIN users h ON h.id = lr.hr_by
	LEFT JOIN workflow_instance wi ON wi.workspace_id=client_workspace_id(lr.org_id)
	 AND wi.subject='leave_request' AND wi.record_id=lr.id
	 AND wi.state IN ('pending','sent_back','escalated')`

type requestRow struct {
	id, userID, typeID                  uuid.UUID
	userName, empCode, typeName, typeCd string
	fromDay, toDay                      time.Time
	session, status                     string
	days, createdUnix                   float64
	reason, remarks                     *string
	leadBy, hrBy                        *uuid.UUID
	leadName, hrName                    *string
	leadAt, hrAt                        *time.Time
	workflowStep                        int
	createdAt                           time.Time
	customFields                        json.RawMessage
	workflowID                          *uuid.UUID
	workflowState                       *string
}

func scanRequests(rows interface {
	Next() bool
	Scan(...any) error
}) ([]requestRow, error) {
	out := []requestRow{}
	for rows.Next() {
		var a requestRow
		if err := rows.Scan(&a.id, &a.userID, &a.userName, &a.empCode, &a.typeID, &a.typeName,
			&a.typeCd, &a.fromDay, &a.toDay, &a.session, &a.days, &a.reason, &a.status,
			&a.leadBy, &a.leadName, &a.leadAt, &a.hrBy, &a.hrName, &a.hrAt, &a.remarks,
			&a.workflowStep, &a.createdAt, &a.customFields, &a.workflowID, &a.workflowState); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func requestJSON(a requestRow) map[string]any {
	return map[string]any{
		"id": a.id, "user_id": a.userID, "user_name": a.userName,
		"employee_code": a.empCode, "leave_type_id": a.typeID, "leave_type": a.typeName,
		"type_code": a.typeCd, "from_day": a.fromDay, "to_day": a.toDay,
		"session": a.session, "days": a.days, "reason": a.reason, "status": a.status,
		"lead_by": a.leadBy, "lead_approver": a.leadName, "lead_at": a.leadAt,
		"hr_by": a.hrBy, "hr_approver": a.hrName, "hr_at": a.hrAt,
		"remarks": a.remarks, "workflow_step": a.workflowStep, "created_at": a.createdAt,
		"custom_fields": a.customFields, "workflow_instance_id": a.workflowID, "workflow_state": a.workflowState,
	}
}

// CreateRequest books leave: days are computed server-side from business
// days (Sundays & holidays excluded) × session fraction.
func (h *Handler) CreateRequest(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		LeaveTypeID  uuid.UUID      `json:"leave_type_id"`
		FromDay      string         `json:"from_day"`
		ToDay        string         `json:"to_day"`
		Session      string         `json:"session"` // full | first_half | second_half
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
	bd, err := h.businessDays(r.Context(), p.OrgID, req.LeaveTypeID, req.FromDay, req.ToDay)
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
	root, err := h.rootOrg(r.Context(), p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if err := h.validateLeaveRequest(r.Context(), root, p.UserID, req.LeaveTypeID, req.FromDay, req.ToDay, req.Session, days); err != nil {
		services.Error(w, r, err)
		return
	}
	var id uuid.UUID
	step := 0
	central := false
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(tx services.Querier) error {
		if err := tx.QueryRow(r.Context(), `INSERT INTO leave_requests(org_id,user_id,leave_type_id,from_day,to_day,session,days,reason,custom_fields,workflow_step)
			VALUES($1,$2,$3,$4::date,$5::date,$6::leave_session,$7,NULLIF($8,''),COALESCE($9,'{}'::jsonb),COALESCE((SELECT min(wr.step_order) FROM workflow_rules wr
			WHERE wr.org_id=$1 AND wr.request_type='leave' AND wr.is_active),0)) RETURNING id,workflow_step`,
			p.OrgID, p.UserID, req.LeaveTypeID, req.FromDay, req.ToDay, req.Session, days, req.Reason, req.CustomFields).Scan(&id, &step); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `INSERT INTO approval_history(workspace_id,org_id,entity_type,entity_id,step_order,step_label,actor_id,action,remarks)
			VALUES(client_workspace_id($1),$1,'leave',$2,0,'Request submitted',$3,'submitted',$4)`, p.OrgID, id, p.UserID, req.Reason); err != nil {
			return err
		}
		central, err = startCentralWorkflow(r.Context(), tx, p.OrgID, "leave_request", id, p.UserID)
		return err
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !central {
		h.notifyCurrentApprovers(r, p.OrgID, p.UserID, step, "Leave approval requested",
			fmt.Sprintf("%s requested %.1f day(s) of leave from %s to %s", p.Email, days, req.FromDay, req.ToDay), leaveApprovalLink(id))
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id, "days": days, "status": "pending_lead"})
}

// ListRequests returns leave requests with filters; field staff see own only.
func (h *Handler) ListRequests(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	q := r.URL.Query()
	scopeOwn := p.Role.IsFieldStaff()
	rows, err := h.DB.Query(r.Context(), requestSelect+`
		WHERE org_in_subtree(lr.org_id, $1)
		  AND (NOT $2 OR lr.user_id = $3)
		  AND ($4::text = '' OR lr.user_id = $4::uuid)
		  AND ($5::text = '' OR lr.leave_type_id = $5::uuid)
		  AND ($6::text = '' OR lr.status::text = $6)
		  AND ($7::text = '' OR lr.from_day >= $7::date)
		  AND ($8::text = '' OR lr.from_day <= $8::date)
		ORDER BY lr.from_day DESC, u.name LIMIT $9 OFFSET $10`,
		p.OrgID, scopeOwn, p.UserID, q.Get("user_id"), q.Get("leave_type_id"),
		q.Get("status"), q.Get("from"), q.Get("to"), pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	list, err := scanRequests(rows)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	out := []map[string]any{}
	for _, a := range list {
		out = append(out, requestJSON(a))
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

// CancelRequest lets the owner withdraw a still-pending request.
func (h *Handler) CancelRequest(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	id := services.IDFromPath(r, "id")
	managed, err := centralWorkflowOpen(r.Context(), h.DB, p.OrgID, "leave_request", id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if managed {
		services.Error(w, r, services.Conflict("withdraw this request from the central workflow history"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE leave_requests SET status = 'cancelled', updated_at = now()
		WHERE id = $1 AND user_id = $2 AND status IN ('pending_lead', 'pending_hr')`,
		id, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("request not pending or not yours"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

// Pending returns only records the caller may decide. Configured workflows
// support any explicitly assigned user; legacy queues remain manager/HR only.
func (h *Handler) Pending(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	stage := "pending_hr"
	if p.Role == services.RoleManager || p.Role == services.RoleLead {
		stage = "pending_lead"
	}
	canViewLegacy := p.Role == services.RoleManager || p.Role == services.RoleLead ||
		p.Role == services.RoleHRAdmin || p.Role == services.RoleSuperAdmin
	rows, err := h.DB.Query(r.Context(), requestSelect+`
		WHERE org_in_subtree(lr.org_id, $1)
		  AND NOT EXISTS (SELECT 1 FROM workflow_instance wi WHERE wi.workspace_id=client_workspace_id(lr.org_id)
		    AND wi.subject='leave_request' AND wi.record_id=lr.id AND wi.state IN ('pending','sent_back','escalated'))
		  AND (($4 AND lr.workflow_step = 0 AND lr.status = $2::leave_status)
		    OR (lr.workflow_step > 0 AND lr.status IN ('pending_lead','pending_hr')
		        AND workflow_approver_matches(lr.org_id,'leave',lr.workflow_step,$3,lr.user_id)))
		ORDER BY lr.from_day, u.name`, p.OrgID, stage, p.UserID, canViewLegacy)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	reqs, err := scanRequests(rows)
	rows.Close()
	if err != nil {
		services.Error(w, r, err)
		return
	}
	outReqs := []map[string]any{}
	for _, a := range reqs {
		outReqs = append(outReqs, requestJSON(a))
	}

	rrows, err := h.DB.Query(r.Context(), regSelect+`
		WHERE org_in_subtree(rg.org_id, $1) AND $3 AND rg.status = $2::leave_status
		ORDER BY rg.day, u.name`, p.OrgID, stage, canViewLegacy)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	regs, err := scanRegs(rrows)
	rrows.Close()
	if err != nil {
		services.Error(w, r, err)
		return
	}
	outRegs := []map[string]any{}
	for _, a := range regs {
		outRegs = append(outRegs, regJSON(a))
	}
	services.JSON(w, http.StatusOK, map[string]any{
		"stage": stage, "requests": outReqs, "regularizations": outRegs})
}

// RequestLeadDecision: pending_lead → pending_hr (approve) or rejected.
func (h *Handler) RequestLeadDecision(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, "leave_requests", "pending_lead", "lead")
}

// RequestHRDecision: pending_hr → approved or rejected.
func (h *Handler) RequestHRDecision(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, "leave_requests", "pending_hr", "hr")
}

// RegLeadDecision / RegHRDecision are the regularization counterparts.
func (h *Handler) RegLeadDecision(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, "regularizations", "pending_lead", "lead")
}

func (h *Handler) RegHRDecision(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, "regularizations", "pending_hr", "hr")
}

// decide applies a two-tier approval step to either table.
func (h *Handler) decide(w http.ResponseWriter, r *http.Request, table, stage, tier string) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Action  string  `json:"action"` // approve | reject
		Remarks *string `json:"remarks"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Action != "approve" && req.Action != "reject" {
		services.Error(w, r, services.BadRequest("action must be approve|reject"))
		return
	}
	if table == "leave_requests" {
		managed, err := centralWorkflowOpen(r.Context(), h.DB, p.OrgID, "leave_request", services.IDFromPath(r, "id"))
		if err != nil {
			services.Error(w, r, err)
			return
		}
		if managed {
			services.Error(w, r, services.Conflict("this leave request is managed by the central approval inbox"))
			return
		}
		if h.configuredLeaveDecision(w, r, p, req.Action, req.Remarks) {
			return
		}
	}
	next := "rejected"
	if req.Action == "approve" {
		if tier == "lead" {
			next = "pending_hr"
		} else {
			next = "approved"
		}
	}
	tag, err := h.DB.Exec(r.Context(), `
		UPDATE `+table+` SET status = $3::leave_status,
		       `+tier+`_by = $4, `+tier+`_at = now(), remarks = $5, updated_at = now()
		WHERE id = $1 AND status = $6::leave_status
		  AND org_in_subtree(org_id, $2) AND user_id <> $4`,
		services.IDFromPath(r, "id"), p.OrgID, next, p.UserID, req.Remarks, stage)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("record not pending your approval (or it is your own)"))
		return
	}
	// Notify the employee about the decision (in-app + email via mailer).
	kind := "Leave"
	if table == "regularizations" {
		kind = "Regularization"
	}
	var owner uuid.UUID
	var day string
	dayColumn := "day"
	if table == "leave_requests" {
		dayColumn = "from_day"
	}
	if err := h.DB.QueryRow(r.Context(),
		`SELECT user_id, to_char(`+dayColumn+`, 'DD Mon YYYY') FROM `+table+` WHERE id = $1`,
		services.IDFromPath(r, "id")).Scan(&owner, &day); err == nil {
		title := fmt.Sprintf("%s %s: %s", kind, next, day)
		body := fmt.Sprintf("Decided by %s (%s tier)", p.Email, tier)
		if req.Remarks != nil && *req.Remarks != "" {
			body += " — " + *req.Remarks
		}
		h.notify(r, owner, "leave_status", title, body, "/leaves")
		if table == "leave_requests" && next == "pending_hr" {
			requestID, _ := uuid.Parse(services.IDFromPath(r, "id"))
			h.notifyRoleApprovers(r, p.OrgID, owner, []string{"hr_admin", "super_admin"}, "Leave HR approval requested",
				fmt.Sprintf("Leave starting %s was approved by the lead and awaits HR review", day), leaveApprovalLink(requestID))
		}
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": next})
}

// notify inserts an in-app notification; the notification service mailer
// forwards 'leave_status' / 'attendance_approval' / 'approval' kinds by email.
func (h *Handler) notify(r *http.Request, userID uuid.UUID, kind, title, body, link string) {
	p, _ := services.FromContext(r.Context())
	_, _ = h.DB.Exec(r.Context(), `
		INSERT INTO notifications (org_id, user_id, kind, title, body, link)
		VALUES ($1,$2,$3,$4,$5,$6)`, p.OrgID, userID, kind, title, body, link)
}

// ---- regularizations ----------------------------------------------------------

const regSelect = `
	SELECT rg.id, rg.user_id, u.name, u.employee_code, rg.day, rg.check_in_at, rg.check_out_at,
	       rg.work_mode::text, rg.reason, rg.status::text,
	       rg.lead_by, l.name, rg.lead_at, rg.hr_by, h.name, rg.hr_at, rg.remarks, rg.created_at
	FROM regularizations rg
	JOIN users u ON u.id = rg.user_id
	LEFT JOIN users l ON l.id = rg.lead_by
	LEFT JOIN users h ON h.id = rg.hr_by`

type regRow struct {
	id, userID                      uuid.UUID
	userName, empCode, mode, status string
	day, createdAt                  time.Time
	inAt, outAt, leadAt, hrAt       *time.Time
	reason, remarks                 *string
	leadBy, hrBy                    *uuid.UUID
	leadName, hrName                *string
}

func scanRegs(rows interface {
	Next() bool
	Scan(...any) error
}) ([]regRow, error) {
	out := []regRow{}
	for rows.Next() {
		var a regRow
		if err := rows.Scan(&a.id, &a.userID, &a.userName, &a.empCode, &a.day,
			&a.inAt, &a.outAt, &a.mode, &a.reason, &a.status,
			&a.leadBy, &a.leadName, &a.leadAt, &a.hrBy, &a.hrName, &a.hrAt,
			&a.remarks, &a.createdAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func regJSON(a regRow) map[string]any {
	return map[string]any{
		"id": a.id, "user_id": a.userID, "user_name": a.userName,
		"employee_code": a.empCode, "day": a.day,
		"check_in_at": a.inAt, "check_out_at": a.outAt, "work_mode": a.mode,
		"reason": a.reason, "status": a.status,
		"lead_by": a.leadBy, "lead_approver": a.leadName, "lead_at": a.leadAt,
		"hr_by": a.hrBy, "hr_approver": a.hrName, "hr_at": a.hrAt,
		"remarks": a.remarks, "created_at": a.createdAt,
	}
}

// CreateReg files a regularization for a missed/incorrect attendance day.
func (h *Handler) CreateReg(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Day        string  `json:"day"`
		CheckInAt  *string `json:"check_in_at"`
		CheckOutAt *string `json:"check_out_at"`
		WorkMode   string  `json:"work_mode"`
		Reason     string  `json:"reason"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Day == "" || req.Reason == "" {
		services.Error(w, r, services.BadRequest("day and reason are required"))
		return
	}
	if req.WorkMode == "" {
		req.WorkMode = "office"
	}
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		INSERT INTO regularizations
		    (org_id, user_id, day, check_in_at, check_out_at, work_mode, reason)
		VALUES ($1, $2, $3::date, $4::timestamptz, $5::timestamptz, $6::work_mode, $7)
		ON CONFLICT (user_id, day) DO NOTHING
		RETURNING id`,
		p.OrgID, p.UserID, req.Day, req.CheckInAt, req.CheckOutAt, req.WorkMode, req.Reason).Scan(&id)
	if err == pgx.ErrNoRows {
		services.Error(w, r, services.Conflict("a regularization already exists for that day"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"id": id, "status": "pending_lead"})
}

// ListRegs lists regularizations with filters; field staff see own only.
func (h *Handler) ListRegs(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	q := r.URL.Query()
	scopeOwn := p.Role.IsFieldStaff()
	rows, err := h.DB.Query(r.Context(), regSelect+`
		WHERE org_in_subtree(rg.org_id, $1)
		  AND (NOT $2 OR rg.user_id = $3)
		  AND ($4::text = '' OR rg.user_id = $4::uuid)
		  AND ($5::text = '' OR rg.status::text = $5)
		  AND ($6::text = '' OR rg.day >= $6::date)
		  AND ($7::text = '' OR rg.day <= $7::date)
		ORDER BY rg.day DESC, u.name LIMIT $8 OFFSET $9`,
		p.OrgID, scopeOwn, p.UserID, q.Get("user_id"), q.Get("status"),
		q.Get("from"), q.Get("to"), pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	list, err := scanRegs(rows)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	out := []map[string]any{}
	for _, a := range list {
		out = append(out, regJSON(a))
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}
