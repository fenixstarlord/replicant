package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
)

// InviteTTL is how long an invitation can be claimed.
const InviteTTL = 7 * 24 * time.Hour

// Errors of the identity functions. Sign-in callers must show the same
// message for ErrNotInvited, ErrNotAllowed, ErrAddressBound and
// ErrUserDisabled.
var (
	ErrNotInvited   = errors.New("not invited")
	ErrUserDisabled = errors.New("access is disabled")
	ErrNotAllowed   = errors.New("address is not on the allowlist")
	ErrAddressBound = errors.New("address belongs to another owner")
	ErrUserLimit    = errors.New("every owner seat is taken; disable someone or revoke an invitation first")
	ErrInvalidEmail = errors.New("not a valid email address in the approved domain")
	ErrEmailInUse   = errors.New("that address belongs to an active owner or has a pending invitation")
	ErrNoSuchUser   = errors.New("no such owner")
)

// Access says how a Google account becomes and stays an owner. The zero value
// lets nobody in.
type Access struct {
	// Allowed is the fixed list: lower-case address to display name.
	Allowed map[string]string
	// Invitations replaces the list with one-use invitations.
	Invitations bool
}

// Permits reports whether an owner with this address may be signed in.
func (a Access) Permits(email string) bool {
	_, ok := a.Allowed[strings.ToLower(email)]
	return ok || a.Invitations
}

// User is an individual owner.
type User struct {
	ID          string
	Name        string
	Email       string
	CreatedAt   time.Time
	LastLoginAt *time.Time
	DisabledAt  *time.Time
	Sessions    int // active web sessions
}

// Label is what to call the person in the UI.
func (u User) Label() string {
	if u.Name != "" {
		return u.Name
	}
	return u.Email
}

// Active reports whether the person may use the application.
func (u User) Active() bool { return u.DisabledAt == nil }

// Invitation is a pending invitation.
type Invitation struct {
	ID        int64
	Email     string
	Name      string
	UserID    string // set when it re-links an existing owner
	CreatedAt time.Time
	ExpiresAt time.Time
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func parseTS(s sql.NullString) *time.Time {
	if !s.Valid {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s.String)
	if err != nil {
		return nil
	}
	return &t
}

// writeTx runs f in a transaction that holds the write lock from the start,
// so checks made inside it cannot be invalidated by another writer.
func (s *Store) writeTx(ctx context.Context, f func(c *sql.Conn) error) error {
	c, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	err = f(c)
	if err == nil {
		_, err = c.ExecContext(ctx, `COMMIT`)
	}
	if err != nil {
		// The connection goes back to the pool; never leave it mid-transaction.
		c.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`) //nolint:errcheck
	}
	return err
}

// NormalizeEmail lower-cases an address and checks that it is a bare
// address in domain.
func NormalizeEmail(email, domain string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || domain == "" || !strings.HasSuffix(email, "@"+strings.ToLower(domain)) {
		return "", ErrInvalidEmail
	}
	return email, nil
}

// checkSeat fails when active owners plus open invitations for new ones
// already fill the limit.
func checkSeat(ctx context.Context, c *sql.Conn, limit int, now time.Time) error {
	var n int
	err := c.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM users WHERE disabled_at IS NULL) +
		(SELECT count(*) FROM invitations WHERE user_id IS NULL AND claimed_at IS NULL AND revoked_at IS NULL AND expires_at > ?)`, ts(now)).Scan(&n)
	if err == nil && n >= limit {
		return ErrUserLimit
	}
	return err
}

// Invite lets the holder of email sign in once and become an owner.
func (s *Store) Invite(ctx context.Context, email, name, domain, by string, limit int, now time.Time) (id int64, err error) {
	return s.invite(ctx, email, name, "", domain, by, limit, now)
}

// Relink authorizes a new provider account for an existing active owner,
// for when their Google account had to be recreated. Claiming it replaces
// the old binding and ends their sessions; the owner's ID stays.
func (s *Store) Relink(ctx context.Context, userID, email, domain, by string, now time.Time) (id int64, err error) {
	return s.invite(ctx, email, "", userID, domain, by, 0, now)
}

func (s *Store) invite(ctx context.Context, email, name, userID, domain, by string, limit int, now time.Time) (id int64, err error) {
	if email, err = NormalizeEmail(email, domain); err != nil {
		return 0, err
	}
	err = s.writeTx(ctx, func(c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `UPDATE invitations SET revoked_at = ? WHERE email = ? AND claimed_at IS NULL AND revoked_at IS NULL AND expires_at <= ?`,
			ts(now), email, ts(now)); err != nil {
			return err
		}
		if userID != "" {
			var n int
			if err := c.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ? AND disabled_at IS NULL`, userID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrNoSuchUser
			}
		} else if err := checkSeat(ctx, c, limit, now); err != nil {
			return err
		}
		var taken int
		if err := c.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM users WHERE email = ? AND disabled_at IS NULL AND id != ?) +
			(SELECT count(*) FROM invitations WHERE email = ? AND claimed_at IS NULL AND revoked_at IS NULL)`, email, userID, email).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return ErrEmailInUse
		}
		res, err := c.ExecContext(ctx, `INSERT INTO invitations(email, name, user_id, created_at, created_by, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			email, strings.TrimSpace(name), nullStr(userID), ts(now), by, ts(now.Add(InviteTTL)))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// RevokeInvitation withdraws a pending invitation.
func (s *Store) RevokeInvitation(ctx context.Context, id int64, now time.Time) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE invitations SET revoked_at = ? WHERE id = ? AND claimed_at IS NULL AND revoked_at IS NULL`, ts(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ListInvitations returns invitations that can still be claimed.
func (s *Store) ListInvitations(ctx context.Context, now time.Time) ([]Invitation, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, email, name, coalesce(user_id, ''), created_at, expires_at FROM invitations
		WHERE claimed_at IS NULL AND revoked_at IS NULL AND expires_at > ? ORDER BY id`, ts(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invitation
	for rows.Next() {
		var i Invitation
		var created, expires string
		if err := rows.Scan(&i.ID, &i.Email, &i.Name, &i.UserID, &created, &expires); err != nil {
			return nil, err
		}
		i.CreatedAt, _ = time.Parse(time.RFC3339, created)
		i.ExpiresAt, _ = time.Parse(time.RFC3339, expires)
		out = append(out, i)
	}
	return out, rows.Err()
}

// SignIn resolves a validated provider identity to an owner. A bound
// identity decides who someone is, whatever their email says now.
//
// With an allowlist, the current email must be on it at every sign-in. The
// first sign-in binds the address to its owner; a different Google account
// with the same address is refused, unless the server's administrator
// relinked it. With invitations, an unknown identity needs a pending one for
// its email, which is used up in the same transaction.
func (s *Store) SignIn(ctx context.Context, issuer, subject, email string, access Access, now time.Time) (userID string, claimed bool, err error) {
	if issuer == "" || subject == "" || email == "" {
		return "", false, ErrNotInvited
	}
	email = strings.ToLower(email)
	if !access.Permits(email) {
		return "", false, ErrNotAllowed
	}
	err = s.writeTx(ctx, func(c *sql.Conn) error {
		var disabled sql.NullString
		err := c.QueryRowContext(ctx, `SELECT u.id, u.disabled_at FROM user_identities i JOIN users u ON u.id = i.user_id
			WHERE i.issuer = ? AND i.subject = ?`, issuer, subject).Scan(&userID, &disabled)
		if err == nil {
			if disabled.Valid {
				return ErrUserDisabled
			}
			if _, err := c.ExecContext(ctx, `UPDATE users SET email = ?, name = coalesce(nullif(?, ''), name), last_login_at = ? WHERE id = ?`,
				email, access.Allowed[email], ts(now), userID); err != nil {
				return err
			}
			return bindAddress(ctx, c, email, userID, access, now)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		var invite int64
		var name string
		var relink sql.NullString
		err = c.QueryRowContext(ctx, `SELECT id, name, user_id FROM invitations
			WHERE email = ? AND claimed_at IS NULL AND revoked_at IS NULL AND expires_at > ? AND (? OR user_id IS NOT NULL)`,
			email, ts(now), access.Invitations).Scan(&invite, &name, &relink)
		if errors.Is(err, sql.ErrNoRows) {
			if access.Invitations {
				return ErrNotInvited
			}
			name, err = access.Allowed[email], nil
		}
		if err != nil {
			return err
		}
		claimed = true
		if relink.Valid {
			userID = relink.String
			res, err := c.ExecContext(ctx, `UPDATE users SET email = ?, last_login_at = ? WHERE id = ? AND disabled_at IS NULL`, email, ts(now), userID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return ErrUserDisabled
			}
			if _, err := c.ExecContext(ctx, `DELETE FROM user_identities WHERE user_id = ?`, userID); err != nil {
				return err
			}
			if _, err := c.ExecContext(ctx, `UPDATE web_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, ts(now), userID); err != nil {
				return err
			}
		} else {
			raw := make([]byte, 16)
			rand.Read(raw) //nolint:errcheck // never fails since Go 1.24
			userID = "usr_" + hex.EncodeToString(raw)
			if _, err := c.ExecContext(ctx, `INSERT INTO users(id, name, email, created_at, last_login_at) VALUES (?, ?, ?, ?, ?)`,
				userID, name, email, ts(now), ts(now)); err != nil {
				return err
			}
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO user_identities(issuer, subject, user_id, created_at) VALUES (?, ?, ?, ?)`,
			issuer, subject, userID, ts(now)); err != nil {
			return err
		}
		if err := bindAddress(ctx, c, email, userID, access, now); err != nil || invite == 0 {
			return err
		}
		_, err = c.ExecContext(ctx, `UPDATE invitations SET claimed_at = ?, claimed_by = ? WHERE id = ?`, ts(now), userID, invite)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return userID, claimed, nil
}

// bindAddress records that email belongs to an owner. On an allowlist an
// address never changes hands; an invitation is a deliberate reassignment.
func bindAddress(ctx context.Context, c *sql.Conn, email, userID string, access Access, now time.Time) error {
	if !access.Invitations {
		var owner string
		err := c.QueryRowContext(ctx, `SELECT user_id FROM owner_addresses WHERE email = ?`, email).Scan(&owner)
		if err == nil && owner != userID {
			return ErrAddressBound
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	_, err := c.ExecContext(ctx, `INSERT INTO owner_addresses(email, user_id, created_at) VALUES (?, ?, ?)
		ON CONFLICT(email) DO UPDATE SET user_id = excluded.user_id`, email, userID, ts(now))
	return err
}

// ListUsers returns every owner, active ones first.
func (s *Store) ListUsers(ctx context.Context, now time.Time) ([]User, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, email, created_at, last_login_at, disabled_at,
		(SELECT count(*) FROM web_sessions w WHERE w.user_id = users.id AND w.revoked_at IS NULL AND w.expires_at > ?)
		FROM users ORDER BY disabled_at IS NOT NULL, created_at, id`, ts(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var created string
		var login, disabled sql.NullString
		if err := rows.Scan(&u.ID, &u.Name, &u.Email, &created, &login, &disabled, &u.Sessions); err != nil {
			return nil, err
		}
		u.CreatedAt, _ = time.Parse(time.RFC3339, created)
		u.LastLoginAt, u.DisabledAt = parseTS(login), parseTS(disabled)
		out = append(out, u)
	}
	return out, rows.Err()
}

// DisableUser withdraws access and ends the person's sessions at once.
// Their identity stays bound, so nobody else can take it over. Open
// invitations for or by them are withdrawn, so they leave no way back in.
func (s *Store) DisableUser(ctx context.Context, id string, now time.Time) error {
	return s.writeTx(ctx, func(c *sql.Conn) error {
		res, err := c.ExecContext(ctx, `UPDATE users SET disabled_at = coalesce(disabled_at, ?) WHERE id = ?`, ts(now), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNoSuchUser
		}
		if _, err := c.ExecContext(ctx, `UPDATE invitations SET revoked_at = ? WHERE (user_id = ? OR created_by = ?) AND claimed_at IS NULL AND revoked_at IS NULL`, ts(now), id, id); err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, `UPDATE web_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, ts(now), id)
		return err
	})
}

// EnableUser restores access. The person has to sign in again.
func (s *Store) EnableUser(ctx context.Context, id string, limit int, now time.Time) error {
	return s.writeTx(ctx, func(c *sql.Conn) error {
		var disabled sql.NullString
		err := c.QueryRowContext(ctx, `SELECT disabled_at FROM users WHERE id = ?`, id).Scan(&disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchUser
		}
		if err != nil || !disabled.Valid {
			return err
		}
		if err := checkSeat(ctx, c, limit, now); err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, `UPDATE users SET disabled_at = NULL WHERE id = ?`, id)
		return err
	})
}

// TokensCreatedBy lists the API keys an owner minted, for offboarding.
func (s *Store) TokensCreatedBy(ctx context.Context, userID string) ([]Token, error) {
	all, err := s.ListTokens(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	var out []Token
	for _, t := range all {
		if userID != "" && t.CreatedBy == userID {
			out = append(out, t)
		}
	}
	return out, nil
}
