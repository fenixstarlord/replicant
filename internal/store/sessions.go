package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

// Session kinds.
const (
	SessionUser      = "user"
	SessionEmergency = "emergency"
)

// Session is an authenticated web session. User is set for SessionUser.
type Session struct {
	ID        int64
	Kind      string
	User      User
	ExpiresAt time.Time
}

// ErrNoSession covers every reason a session token is not accepted.
var ErrNoSession = errors.New("no active session")

// CreateSession starts a session and returns its token, which is stored only
// as a hash. A disabled owner gets ErrUserDisabled.
func (s *Store) CreateSession(ctx context.Context, kind, userID string, ttl time.Duration, now time.Time) (token string, err error) {
	raw := make([]byte, 32)
	rand.Read(raw) //nolint:errcheck // never fails since Go 1.24
	token = base64.RawURLEncoding.EncodeToString(raw)
	res, err := s.DB.ExecContext(ctx, `INSERT INTO web_sessions(token_hash, kind, user_id, created_at, last_seen_at, expires_at)
		SELECT ?, ?, ?, ?, ?, ? WHERE ? = 'emergency' OR EXISTS (SELECT 1 FROM users WHERE id = ? AND disabled_at IS NULL)`,
		hashToken(token), kind, nullStr(userID), ts(now), ts(now), ts(now.Add(ttl)), kind, userID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrUserDisabled
	}
	return token, nil
}

// ResolveSession checks a session token: known, not revoked, within both
// limits, and belonging to an owner who is still active. touch counts the
// request as activity; background polling must not. Emergency sessions use
// the shorter of the two idle limits.
func (s *Store) ResolveSession(ctx context.Context, token string, idle, emergencyIdle time.Duration, touch bool, now time.Time) (Session, error) {
	var ss Session
	var seen, expires string
	var revoked, disabled sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT w.id, w.kind, w.last_seen_at, w.expires_at, w.revoked_at,
		coalesce(u.id, ''), coalesce(u.name, ''), coalesce(u.email, ''), u.disabled_at
		FROM web_sessions w LEFT JOIN users u ON u.id = w.user_id WHERE w.token_hash = ?`, hashToken(token)).
		Scan(&ss.ID, &ss.Kind, &seen, &expires, &revoked, &ss.User.ID, &ss.User.Name, &ss.User.Email, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	if ss.Kind == SessionEmergency {
		idle = min(idle, emergencyIdle)
	}
	last, err1 := time.Parse(time.RFC3339, seen)
	ss.ExpiresAt, err = time.Parse(time.RFC3339, expires)
	if err != nil || err1 != nil || revoked.Valid || disabled.Valid || !now.Before(ss.ExpiresAt) || now.Sub(last) >= idle {
		return Session{}, ErrNoSession
	}
	if touch && now.Sub(last) >= min(time.Minute, idle/4) {
		if _, err := s.DB.ExecContext(ctx, `UPDATE web_sessions SET last_seen_at = ? WHERE id = ?`, ts(now), ss.ID); err != nil {
			return Session{}, err
		}
	}
	return ss, nil
}

// RevokeSession ends the session of one token, if it exists.
func (s *Store) RevokeSession(ctx context.Context, token string, now time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE web_sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`, ts(now), hashToken(token))
	return err
}

// RevokeUserSessions ends all sessions of one owner.
func (s *Store) RevokeUserSessions(ctx context.Context, userID string, now time.Time) (int64, error) {
	return s.revokeSessions(ctx, now, `user_id = ?`, userID)
}

// RevokeEmergencySessions ends all break-glass sessions.
func (s *Store) RevokeEmergencySessions(ctx context.Context, now time.Time) (int64, error) {
	return s.revokeSessions(ctx, now, `kind = 'emergency'`)
}

// RevokeAllSessions ends every individual and emergency session.
func (s *Store) RevokeAllSessions(ctx context.Context, now time.Time) (int64, error) {
	return s.revokeSessions(ctx, now, `1 = 1`)
}

func (s *Store) revokeSessions(ctx context.Context, now time.Time, where string, args ...any) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE web_sessions SET revoked_at = ? WHERE revoked_at IS NULL AND `+where, append([]any{ts(now)}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EmergencySessions counts break-glass sessions that have not ended.
func (s *Store) EmergencySessions(ctx context.Context, now time.Time) (n int, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM web_sessions WHERE kind = 'emergency' AND revoked_at IS NULL AND expires_at > ?`, ts(now)).Scan(&n)
	return n, err
}

// PruneSessions deletes sessions that expired more than 30 days ago.
func (s *Store) PruneSessions(ctx context.Context, now time.Time) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_at < ?`, ts(now.Add(-30*24*time.Hour)))
	return err
}
