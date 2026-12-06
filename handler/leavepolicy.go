package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"leaves/services"
)

type leaveTypeConfig struct {
	AccrualMode    string
	NoticeDays     int
	MinDays        float64
	MaxConsecutive *int
	AllowNegative  bool
	WorkingDays    []int
	SessionOptions string
}

func normalizeLeaveType(req typeRequest) (leaveTypeConfig, error) {
	c := leaveTypeConfig{AccrualMode: req.AccrualMode, MinDays: 0.5, WorkingDays: []int{1, 2, 3, 4, 5, 6}, SessionOptions: `["full","first_half","second_half"]`}
	if c.AccrualMode == "" {
		c.AccrualMode = "monthly"
	}
	if c.AccrualMode != "monthly" && c.AccrualMode != "annual" {
		return c, services.BadRequest("accrual_mode must be monthly or annual")
	}
	if req.NoticeDays != nil {
		c.NoticeDays = *req.NoticeDays
	}
	if c.NoticeDays < 0 {
		return c, services.BadRequest("notice_days cannot be negative")
	}
	if req.MinDays != nil {
		c.MinDays = *req.MinDays
	}
	if c.MinDays < 0 {
		return c, services.BadRequest("min_days cannot be negative")
	}
	c.MaxConsecutive = req.MaxConsecutiveDays
	if c.MaxConsecutive != nil && *c.MaxConsecutive < 1 {
		return c, services.BadRequest("max_consecutive_days must be positive")
	}
	if req.AllowNegative != nil {
		c.AllowNegative = *req.AllowNegative
	}
	if len(req.WorkingDays) > 0 {
		c.WorkingDays = req.WorkingDays
	}
	seen := map[int]bool{}
	for _, d := range c.WorkingDays {
		if d < 1 || d > 7 || seen[d] {
			return c, services.BadRequest("working_days must contain unique ISO weekdays from 1 to 7")
		}
		seen[d] = true
	}
	if len(c.WorkingDays) == 0 {
		return c, services.BadRequest("select at least one working day")
	}
	if len(req.SessionOptions) > 0 {
		for _, s := range req.SessionOptions {
			if s != "full" && s != "first_half" && s != "second_half" {
				return c, services.BadRequest("unsupported leave session: " + s)
			}
		}
		b, _ := json.Marshal(req.SessionOptions)
		c.SessionOptions = string(b)
	}
	return c, nil
}

// availableLeave calculates current entitlement + capped previous-year carry
// minus approved and pending consumption. The same calculation drives both the
// balance API and request validation, preventing contradictory UI/API results.
func (h *Handler) availableLeave(ctx context.Context, root, userID, typeID uuid.UUID) (float64, error) {
	var available float64
	err := h.DB.QueryRow(ctx, `WITH policy AS (
		SELECT lt.*,CASE WHEN lt.accrual_mode='annual' THEN lt.accrual_per_year
			ELSE ROUND(lt.accrual_per_year*LEAST(12,EXTRACT(MONTH FROM CURRENT_DATE)::int)/12,1) END AS current_accrual,
		CASE WHEN lt.carry_forward THEN LEAST(lt.max_carry,GREATEST(lt.accrual_per_year-COALESCE((
			SELECT sum(prev.days) FROM leave_requests prev WHERE prev.leave_type_id=lt.id AND prev.user_id=$2
			AND prev.status='approved' AND EXTRACT(YEAR FROM prev.from_day)=EXTRACT(YEAR FROM CURRENT_DATE)-1),0),0)) ELSE 0 END AS carried
		FROM leave_types lt WHERE lt.id=$3 AND lt.org_id=$1)
		SELECT p.current_accrual+p.carried-COALESCE((
			SELECT sum(lr.days) FROM leave_requests lr WHERE lr.leave_type_id=p.id AND lr.user_id=$2
			AND lr.status IN ('approved','pending_lead','pending_hr') AND EXTRACT(YEAR FROM lr.from_day)=EXTRACT(YEAR FROM CURRENT_DATE)),0)
		FROM policy p`, root, userID, typeID).Scan(&available)
	return available, err
}

func (h *Handler) validateLeaveRequest(ctx context.Context, root, userID, typeID uuid.UUID, from, to, session string, days float64) error {
	var notice int
	var minDays float64
	var maxConsecutive *int
	var allowNegative bool
	var sessions json.RawMessage
	if err := h.DB.QueryRow(ctx, `SELECT notice_days,min_days,max_consecutive_days,allow_negative,session_options
		FROM leave_types WHERE id=$1 AND org_id=$2 AND is_active`, typeID, root).Scan(&notice, &minDays, &maxConsecutive, &allowNegative, &sessions); err != nil {
		return services.BadRequest("leave type not found or inactive")
	}
	var allowed []string
	_ = json.Unmarshal(sessions, &allowed)
	found := false
	for _, s := range allowed {
		if s == session {
			found = true
		}
	}
	if !found {
		return services.BadRequest("this session is disabled for the selected leave type")
	}
	if days < minDays {
		return services.BadRequest(fmt.Sprintf("minimum request is %.1f working day(s)", minDays))
	}
	if maxConsecutive != nil && days > float64(*maxConsecutive) {
		return services.BadRequest(fmt.Sprintf("maximum consecutive leave is %d working day(s)", *maxConsecutive))
	}
	var tooSoon bool
	if err := h.DB.QueryRow(ctx, `SELECT $1::date < CURRENT_DATE + $2::int`, from, notice).Scan(&tooSoon); err != nil {
		return err
	} else if tooSoon {
		return services.BadRequest(fmt.Sprintf("this leave type requires %d day(s) notice", notice))
	}
	var overlap bool
	if err := h.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM leave_requests WHERE user_id=$1
		AND status IN ('approved','pending_lead','pending_hr') AND daterange(from_day,to_day,'[]') && daterange($2::date,$3::date,'[]'))`, userID, from, to).Scan(&overlap); err == nil && overlap {
		return services.Conflict("an active leave request already overlaps this date range")
	}
	if !allowNegative {
		available, err := h.availableLeave(ctx, root, userID, typeID)
		if err != nil {
			return err
		}
		if days > available {
			return services.BadRequest(fmt.Sprintf("insufficient leave balance: %.1f day(s) available", available))
		}
	}
	return nil
}
