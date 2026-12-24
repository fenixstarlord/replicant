package store

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	iss    = "https://accounts.google.com"
	domain = "studio.example"
)

func fileStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var invited = Access{Invitations: true}

func mustInvite(t *testing.T, s *Store, email string) {
	t.Helper()
	if _, err := s.Invite(context.Background(), email, "", domain, "host", 3, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestInviteAndSignIn(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	s := fileStore(t)

	if _, _, err := s.SignIn(ctx, iss, "colleague", "sam@studio.example", invited, now); !errors.Is(err, ErrNotInvited) {
		t.Fatalf("uninvited: %v", err)
	}
	if us, _ := s.ListUsers(ctx, now); len(us) != 0 {
		t.Fatal("a denied sign-in created an account")
	}

	mustInvite(t, s, " Ana@Studio.example ")
	id, claimed, err := s.SignIn(ctx, iss, "ana", "ANA@studio.example", invited, now)
	if err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	// The email was renamed; the subject, and so the person, is the same.
	again, claimed, err := s.SignIn(ctx, iss, "ana", "ana.b@studio.example", invited, now)
	if err != nil || claimed || again != id {
		t.Fatalf("rename: %s %v %v, want %s", again, claimed, err, id)
	}
	us, _ := s.ListUsers(ctx, now)
	if len(us) != 1 || us[0].Email != "ana.b@studio.example" {
		t.Errorf("users = %+v", us)
	}
	// Either address now held by another account gets nothing: the
	// invitation was used, and email never identifies anyone.
	for _, email := range []string{"ana@studio.example", "ana.b@studio.example"} {
		if _, _, err := s.SignIn(ctx, iss, "newcomer", email, invited, now); !errors.Is(err, ErrNotInvited) {
			t.Errorf("reassigned %s: %v", email, err)
		}
	}
	// The same subject from another issuer is another account.
	if _, _, err := s.SignIn(ctx, "https://evil.example", "ana", "ana@studio.example", invited, now); !errors.Is(err, ErrNotInvited) {
		t.Errorf("other issuer: %v", err)
	}
}

func TestInvitationRules(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	s := fileStore(t)
	for _, bad := range []string{"", "ana", "ana@other.example", "ana@evilstudio.example", "Ana <ana@studio.example>", "ana@studio.example.evil.example"} {
		if _, err := s.Invite(ctx, bad, "", domain, "host", 3, now); !errors.Is(err, ErrInvalidEmail) {
			t.Errorf("Invite(%q) = %v", bad, err)
		}
	}
	mustInvite(t, s, "a@studio.example")
	if _, err := s.Invite(ctx, "a@studio.example", "", domain, "host", 3, now); !errors.Is(err, ErrEmailInUse) {
		t.Errorf("duplicate: %v", err)
	}
	mustInvite(t, s, "b@studio.example")
	mustInvite(t, s, "c@studio.example")
	if _, err := s.Invite(ctx, "d@studio.example", "", domain, "host", 3, now); !errors.Is(err, ErrUserLimit) {
		t.Errorf("fourth seat: %v", err)
	}
	inv, _ := s.ListInvitations(ctx, now)
	if err := s.RevokeInvitation(ctx, inv[0].ID, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SignIn(ctx, iss, "a", "a@studio.example", invited, now); !errors.Is(err, ErrNotInvited) {
		t.Errorf("revoked invitation: %v", err)
	}
	late := now.Add(InviteTTL)
	if _, _, err := s.SignIn(ctx, iss, "b", "b@studio.example", invited, late); !errors.Is(err, ErrNotInvited) {
		t.Errorf("expired invitation: %v", err)
	}
	if _, err := s.Invite(ctx, "b@studio.example", "", domain, "host", 3, late); err != nil {
		t.Errorf("re-invite after expiry: %v", err)
	}
}

// Many callbacks race for one invitation; exactly one may win.
func TestInvitationClaimedOnce(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	s := fileStore(t)
	mustInvite(t, s, "a@studio.example")
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 8 {
		wg.Go(func() {
			_, _, err := s.SignIn(ctx, iss, string(rune('a'+i)), "a@studio.example", invited, now)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else if !errors.Is(err, ErrNotInvited) {
				t.Errorf("loser got %v", err)
			}
		})
	}
	wg.Wait()
	if us, _ := s.ListUsers(ctx, now); won != 1 || len(us) != 1 {
		t.Errorf("winners = %d, users = %d", won, len(us))
	}
}

func TestDisableEnableRelink(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	s := fileStore(t)
	mustInvite(t, s, "a@studio.example")
	id, _, err := s.SignIn(ctx, iss, "old", "a@studio.example", invited, now)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.CreateSession(ctx, iss, "old", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DisableUser(ctx, id, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveSession(ctx, tok, time.Hour, time.Hour, true, now); !errors.Is(err, ErrNoSession) {
		t.Errorf("session survived disabling: %v", err)
	}
	if _, _, err := s.SignIn(ctx, iss, "old", "a@studio.example", invited, now); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("disabled sign-in: %v", err)
	}
	if _, err := s.CreateSession(ctx, iss, "old", time.Hour, now); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("session for a disabled owner: %v", err)
	}
	// Inviting the address again does not revive the disabled account.
	mustInvite(t, s, "a@studio.example")
	if _, _, err := s.SignIn(ctx, iss, "old", "a@studio.example", invited, now); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("disabled sign-in with a new invitation: %v", err)
	}
	inv, _ := s.ListInvitations(ctx, now)
	s.RevokeInvitation(ctx, inv[0].ID, now)

	if err := s.EnableUser(ctx, id, 3, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveSession(ctx, tok, time.Hour, time.Hour, true, now); !errors.Is(err, ErrNoSession) {
		t.Error("enabling revived an old session")
	}
	// Relink: a new subject for the same person, then the old one is out.
	if _, err := s.Relink(ctx, id, "a@studio.example", domain, "host", now); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.SignIn(ctx, iss, "new", "a@studio.example", invited, now)
	if err != nil || got != id {
		t.Fatalf("relink: %s %v", got, err)
	}
	// Also when the old account was between sign-in and session at that moment.
	if _, err := s.CreateSession(ctx, iss, "old", time.Hour, now); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("session for a replaced identity: %v", err)
	}
	if _, err := s.CreateSession(ctx, iss, "new", time.Hour, now); err != nil {
		t.Errorf("session after relink: %v", err)
	}
	if _, _, err := s.SignIn(ctx, iss, "old", "a@studio.example", invited, now); !errors.Is(err, ErrNotInvited) {
		t.Errorf("old binding after relink: %v", err)
	}
	if _, err := s.Relink(ctx, "usr_nope", "x@studio.example", domain, "host", now); !errors.Is(err, ErrNoSuchUser) {
		t.Errorf("relink unknown: %v", err)
	}
}

func TestSessionLimits(t *testing.T) {
	ctx, now := context.Background(), time.Now().Truncate(time.Second)
	s := fileStore(t)
	idle := 10 * time.Minute
	tok, err := s.CreateEmergencySession(ctx, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(at time.Duration, touch bool) bool {
		_, err := s.ResolveSession(ctx, tok, time.Hour, idle, touch, now.Add(at))
		return err == nil
	}
	if !ok(9*time.Minute, true) || !ok(18*time.Minute, false) {
		t.Fatal("active session refused")
	}
	if ok(19*time.Minute, true) {
		t.Error("polling at 18m kept an idle session alive")
	}
	if _, err := s.DB.Exec(`UPDATE web_sessions SET last_seen_at = ?`, ts(now.Add(55*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if !ok(59*time.Minute, false) || ok(time.Hour, false) {
		t.Error("absolute limit ignored")
	}
}

// Nothing that could log someone in may travel with backups, not even as
// leftover bytes in the file.
func TestBackupHasNoLoginSecrets(t *testing.T) {
	ctx := context.Background()
	s := fileStore(t)
	tok, err := s.CreateEmergencySession(ctx, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.SetSetting(ctx, "session_secret", "cookie-signing-key"), s.SetSetting(ctx, "public_url", "kept")); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "b.db")
	if err := s.Backup(ctx, p); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("cookie-signing-key")) || bytes.Contains(raw, []byte(hashToken(tok))) {
		t.Error("login secret in the backup file")
	}
	b, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var n int
	if err := b.DB.QueryRow(`SELECT count(*) FROM web_sessions`).Scan(&n); err != nil || n != 0 {
		t.Errorf("sessions in backup = %d, %v", n, err)
	}
	if v, err := b.GetSetting(ctx, "public_url"); v != "kept" {
		t.Errorf("other settings lost: %q %v", v, err)
	}
	if err := s.Backup(ctx, p); !errors.Is(err, fs.ErrExist) {
		t.Errorf("backup over an existing file: %v", err)
	}
	if left, _ := filepath.Glob(p + ".tmp*"); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestAllowlistSignIn(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	s := fileStore(t)
	list := func(emails ...string) Access {
		a := Access{Allowed: map[string]string{}}
		for _, e := range emails {
			a.Allowed[e] = "Name of " + e
		}
		return a
	}
	in := func(sub, email string, a Access) (string, error) {
		id, _, err := s.SignIn(ctx, iss, sub, email, a, now)
		return id, err
	}
	const ana, ben, renamed = "ana@studio.example", "ben@studio.example", "ana.b@studio.example"

	// The zero value and an empty list let nobody in, invited or not.
	mustInvite(t, s, ana)
	for _, a := range []Access{{}, list(), list(ben)} {
		if _, err := in("1", ana, a); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%v: %v", a, err)
		}
	}
	id, err := in("1", "ANA@studio.example", list(ana, ben))
	if err != nil {
		t.Fatal(err)
	}
	us, _ := s.ListUsers(ctx, now)
	if len(us) != 1 || us[0].Name != "Name of "+ana || us[0].Email != ana {
		t.Fatalf("users = %+v", us)
	}
	if inv, _ := s.ListInvitations(ctx, now); len(inv) != 1 {
		t.Error("an allowlist sign-in used up an ordinary invitation")
	}
	// Off the list, on it again: the same person.
	if _, err := in("1", ana, list(ben)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("removed address: %v", err)
	}
	if got, err := in("1", ana, list(ana)); err != nil || got != id {
		t.Errorf("back on the list: %s %v", got, err)
	}
	// Renamed in Google: refused until the list says so, then the same ID.
	if _, err := in("1", renamed, list(ana)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("rename without a list change: %v", err)
	}
	if got, err := in("1", renamed, list(renamed)); err != nil || got != id {
		t.Errorf("rename: %s %v", got, err)
	}
	// A new Google account with either address is not that person, nor a new one.
	for _, email := range []string{ana, renamed} {
		if _, err := in("2", email, list(ana, renamed)); !errors.Is(err, ErrAddressBound) {
			t.Errorf("reused %s: %v", email, err)
		}
	}
	// Nor can another owner's account move onto it.
	benID, err := in("3", ben, list(ben))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in("3", ana, list(ana, ben)); !errors.Is(err, ErrAddressBound) {
		t.Errorf("owner taking another's address: %v", err)
	}
	if us, _ := s.ListUsers(ctx, now); len(us) != 2 {
		t.Errorf("users = %+v", us)
	}
	// Disabling outranks the list.
	if err := s.DisableUser(ctx, benID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := in("3", ben, list(ben)); !errors.Is(err, ErrUserDisabled) {
		t.Errorf("disabled: %v", err)
	}
	// A recreated account needs a relink and a place on the list.
	if _, err := s.Relink(ctx, id, renamed, "studio.example", "host", now); err != nil {
		t.Fatal(err)
	}
	if _, err := in("4", renamed, list(ben)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("relink bypassed the list: %v", err)
	}
	if got, err := in("4", renamed, list(renamed)); err != nil || got != id {
		t.Errorf("relink: %s %v", got, err)
	}
	if _, err := in("1", renamed, list(renamed)); !errors.Is(err, ErrAddressBound) {
		t.Errorf("replaced account: %v", err)
	}
}

func TestAllowlistBoundOnce(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	s := fileStore(t)
	a := Access{Allowed: map[string]string{"ana@studio.example": ""}}
	var wg sync.WaitGroup
	var won atomic.Int32
	for i := range 8 {
		wg.Go(func() {
			if _, _, err := s.SignIn(ctx, iss, string(rune('a'+i)), "ana@studio.example", a, now); err == nil {
				won.Add(1)
			}
		})
	}
	wg.Wait()
	if us, _ := s.ListUsers(ctx, now); won.Load() != 1 || len(us) != 1 {
		t.Errorf("winners = %d, users = %d", won.Load(), len(us))
	}
}
