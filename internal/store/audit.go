package store

import (
	"context"
	"strconv"
	"time"
)

// Actor kinds in the audit log. Only ActorUser names an individual;
// shared-password activity is never attributed to anyone.
const (
	ActorUser           = "user"
	ActorEmergency      = "emergency"
	ActorMachine        = "machine"
	ActorSharedPassword = "shared_password"
	ActorHost           = "host" // replicant-server commands on the server
	ActorAnonymous      = "anonymous"
)

// Audit outcomes.
const (
	OutcomeSuccess   = "success"
	OutcomeDenied    = "denied"
	OutcomeCancelled = "cancelled"
	OutcomeThrottled = "throttled"
	OutcomeFailed    = "failed"
)

// ActionEmergencyLogin is the audit action the emergency throttle counts.
const ActionEmergencyLogin = "emergency.login"

// AuditEvent is one security-relevant event. It holds IDs and short codes
// only: no credentials, no query strings, no media names or paths.
type AuditEvent struct {
	ID         int64
	At         time.Time
	RequestID  string
	ActorKind  string
	ActorID    string
	ActorLabel string
	Action     string
	Outcome    string
	Target     string
	Detail     string

	UserLabel string // resolved for display when reading
}

// Audit appends an event.
func (s *Store) Audit(ctx context.Context, e AuditEvent) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO audit_log(at, request_id, actor_kind, actor_id, actor_label, action, outcome, target, detail)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, ts(e.At), e.RequestID, e.ActorKind, e.ActorID, e.ActorLabel, e.Action, e.Outcome, e.Target, e.Detail)
	return err
}

// ListAudit returns the newest events first.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEvent, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id, a.at, a.request_id, a.actor_kind, a.actor_id, a.actor_label, a.action, a.outcome, a.target, a.detail,
		coalesce(nullif(u.name, ''), u.email, '') FROM audit_log a LEFT JOIN users u ON a.actor_kind = 'user' AND u.id = a.actor_id
		ORDER BY a.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEvent
	for rows.Next() {
		var e AuditEvent
		var at string
		if err := rows.Scan(&e.ID, &at, &e.RequestID, &e.ActorKind, &e.ActorID, &e.ActorLabel, &e.Action, &e.Outcome, &e.Target, &e.Detail, &e.UserLabel); err != nil {
			return nil, err
		}
		e.At, _ = time.Parse(time.RFC3339, at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// The last audit event the emergency throttle ignores.
const emergencyFloorSetting = "emergency_throttle_floor"

// EmergencyFailures counts refused emergency logins since a time, leaving
// out those before the last success or unlock.
func (s *Store) EmergencyFailures(ctx context.Context, since time.Time) (n int, err error) {
	v, err := s.GetSetting(ctx, emergencyFloorSetting)
	if err != nil {
		return 0, err
	}
	floor, _ := strconv.ParseInt(v, 10, 64)
	err = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action = ? AND outcome = ? AND at > ? AND id > ?`,
		ActionEmergencyLogin, OutcomeDenied, ts(since), floor).Scan(&n)
	return n, err
}

// ResetEmergencyFailures makes the throttle forget earlier failures. The
// audit log keeps them.
func (s *Store) ResetEmergencyFailures(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO settings(key, value) SELECT ?, CAST(coalesce(max(id), 0) AS TEXT) FROM audit_log WHERE true
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, emergencyFloorSetting)
	return err
}
