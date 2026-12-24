package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fenixstarlord/replicant/internal/oidcauth"
	"github.com/fenixstarlord/replicant/internal/store"
)

// SSOMode is how far the move to individual sign-in has gone.
type SSOMode string

const (
	// SSOOptional offers Google sign-in next to the shared password.
	SSOOptional SSOMode = "optional"
	// SSOEnforced accepts Google and the emergency account only.
	SSOEnforced SSOMode = "enforced"
)

// CallbackPath is the path of the redirect URI registered with Google.
const CallbackPath = "/auth/google/callback"

// Emergency sessions are short whatever the configured limits are.
const (
	emergencyIdle = 30 * time.Minute
	emergencyMax  = 4 * time.Hour
)

// SSOConfig turns on individual sign-in.
type SSOConfig struct {
	Mode          SSOMode
	Origin        string // canonical browser-facing origin, e.g. https://replicant.example
	Provider      *oidcauth.Provider
	Domain        string // approved Workspace domain, for invitations
	MaxUsers      int    // owner seats
	Access        store.Access
	SessionIdle   time.Duration
	SessionMax    time.Duration
	EmergencyFile string // credentials written by `replicant-server emergency init`
	AlertURL      string // webhook told about emergency logins; optional
	Now           func() time.Time
}

// Seats is the limit for re-enabling an owner. An allowlist is its own
// limit: owners who left it must not block the ones on it.
func (c *SSOConfig) Seats() int {
	if c.Access.Invitations {
		return c.MaxUsers
	}
	return math.MaxInt
}

// ssoState is what SSO needs at run time.
type ssoState struct {
	cfg    *SSOConfig
	txns   *oidcauth.Transactions
	csrf   *http.CrossOriginProtection
	secure bool
	alerts *alerter

	emergencyMu sync.Mutex // one emergency attempt at a time

	noiseMu sync.Mutex
	noise   map[string]time.Time // anonymous refusals last stored in the audit log
}

func newSSOState(cfg *SSOConfig) (*ssoState, error) {
	if cfg.Mode != SSOOptional && cfg.Mode != SSOEnforced {
		return nil, fmt.Errorf("unknown SSO mode %q", cfg.Mode)
	}
	if cfg.Provider == nil || cfg.Domain == "" || cfg.MaxUsers < 1 || cfg.SessionIdle <= 0 || cfg.SessionMax < cfg.SessionIdle || cfg.EmergencyFile == "" {
		return nil, errors.New("incomplete SSO configuration")
	}
	if cfg.Access.Invitations && len(cfg.Access.Allowed) > 0 {
		return nil, errors.New("SSO uses either an allowlist or invitations, not both")
	}
	if len(cfg.Access.Allowed) > cfg.MaxUsers {
		return nil, fmt.Errorf("the SSO allowlist has %d addresses, more than the limit of %d owners", len(cfg.Access.Allowed), cfg.MaxUsers)
	}
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Host == "" || cfg.Origin != u.Scheme+"://"+u.Host {
		return nil, fmt.Errorf("the SSO URL must be a bare origin such as https://replicant.example, got %q", cfg.Origin)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil, fmt.Errorf("the SSO URL must be https (http only for localhost), got %q", cfg.Origin)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	csrf := http.NewCrossOriginProtection()
	// A reverse proxy may rewrite Host, so name our own origin explicitly.
	if err := csrf.AddTrustedOrigin(cfg.Origin); err != nil {
		return nil, err
	}
	return &ssoState{cfg: cfg, csrf: csrf, secure: u.Scheme == "https", alerts: newAlerter(cfg.AlertURL), noise: map[string]time.Time{},
		txns: oidcauth.NewTransactions(10*time.Minute, 1000, cfg.Now)}, nil
}

func isLoopbackHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

// guard sets security headers and refuses cross-site writes. It reports
// whether the request may continue.
func (st *ssoState) guard(w http.ResponseWriter, r *http.Request) bool {
	h := w.Header()
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	// Browsers cannot attach a bearer token across origins without CORS,
	// which this server never grants.
	if r.Header.Get("Authorization") != "" {
		return true
	}
	if err := st.csrf.Check(r); err != nil {
		writeError(w, http.StatusForbidden, "cross-origin request refused")
		return false
	}
	return true
}

// Cookie names. The __Host- prefix makes browsers insist on Secure, Path=/
// and no Domain, so no sibling application can set or receive them.
func (st *ssoState) cookieName(base string) string {
	if st.secure {
		return "__Host-" + base
	}
	return base // http://localhost development only
}

func (st *ssoState) sessionCookie() string { return st.cookieName("replicant_sso") }
func (st *ssoState) txnCookie() string     { return st.cookieName("replicant_oidc") }

func (st *ssoState) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: st.secure, SameSite: http.SameSiteLaxMode})
}

func (s *Server) ssoRoutes() {
	m := s.mux
	auth := func(h http.HandlerFunc) http.Handler { return s.requireAuth(s.humansOnly(h)) }
	m.HandleFunc("GET /auth/google/login", s.handleGoogleLogin)
	m.HandleFunc("GET "+CallbackPath, s.handleGoogleCallback)
	m.HandleFunc("GET /login/emergency", s.handleEmergencyForm)
	m.HandleFunc("POST /login/emergency", s.handleEmergencyLogin)
	m.Handle("GET /settings/owners", auth(s.handleOwners))
	if s.cfg.SSO.Access.Invitations {
		m.Handle("POST /settings/owners/invite", auth(s.handleOwnerInvite))
		m.Handle("POST /settings/owners/invitations/{id}/revoke", auth(s.handleInvitationRevoke))
	}
	m.Handle("POST /settings/owners/{user}/disable", auth(s.handleOwnerDisable))
	m.Handle("POST /settings/owners/{user}/enable", auth(s.handleOwnerEnable))
	m.Handle("POST /settings/owners/{user}/sign-out", auth(s.handleOwnerSignOut))
	m.Handle("POST /settings/owners/emergency/sign-out", auth(s.handleEmergencySignOut))
}

// humansOnly admits identified owners and the emergency account, so neither
// an API key nor the shared password can manage who has access.
func (s *Server) humansOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, _ := IdentityFrom(r.Context()); !id.Human() {
			http.Error(w, "Sign in with your own Google account to manage owners.", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// noMachines keeps API keys from minting or revoking API keys once SSO is on.
func (s *Server) noMachines(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, _ := IdentityFrom(r.Context()); s.sso != nil && id.Auth == "token" {
			writeError(w, http.StatusForbidden, "API keys cannot manage API keys")
			return
		}
		next(w, r)
	}
}

const (
	legacyEpochSetting = "session_epoch"
	legacyRevoked      = "session_epoch_mode" // SSO mode the epoch was made for
)

// prepareSessions handles mode changes at startup. Turning SSO on or
// changing its mode retires every shared-password cookie for good, also after
// a rollback: on entering enforcement because they must stop working, and on
// entering optional because older backups contain the key that signs them.
// Turning SSO off ends every individual session.
func prepareSessions(ctx context.Context, st *store.Store, cfg *SSOConfig) error {
	if cfg == nil {
		_, err := st.RevokeAllSessions(ctx, time.Now())
		return errors.Join(err, st.SetSetting(ctx, legacyRevoked, ""))
	}
	if err := st.PruneSessions(ctx, time.Now()); err != nil {
		return err
	}
	if err := endUnlisted(ctx, st, cfg); err != nil {
		return err
	}
	if mode, err := st.GetSetting(ctx, legacyRevoked); err != nil || mode == string(cfg.Mode) {
		return err
	}
	raw := make([]byte, 16)
	rand.Read(raw) //nolint:errcheck // never fails since Go 1.24
	// The epoch covers a key set with REPLICANT_SESSION_SECRET. Dropping the
	// stored key (a new one is generated) also covers going back to a release
	// that knows nothing about epochs.
	if err := errors.Join(st.SetSetting(ctx, legacyEpochSetting, hex.EncodeToString(raw)), st.SetSetting(ctx, secretSetting, "")); err != nil {
		return err
	}
	return st.SetSetting(ctx, legacyRevoked, string(cfg.Mode))
}

// endUnlisted ends the sessions of owners who are no longer on the
// allowlist, so putting an address back later does not revive them.
func endUnlisted(ctx context.Context, st *store.Store, cfg *SSOConfig) error {
	users, err := st.ListUsers(ctx, time.Now())
	if err != nil {
		return err
	}
	for _, u := range users {
		if u.Sessions == 0 || cfg.Access.Permits(u.Email) {
			continue
		}
		if _, err := st.RevokeUserSessions(ctx, u.ID, time.Now()); err != nil {
			return err
		}
		if err := st.Audit(ctx, store.AuditEvent{At: time.Now(), RequestID: rand.Text(), ActorKind: store.ActorHost,
			Action: "owner.sign_out", Outcome: store.OutcomeSuccess, Target: "user:" + u.ID, Detail: "not_allowed"}); err != nil {
			return err
		}
	}
	return nil
}

// withEpoch derives the cookie signing key for the current epoch. Without
// one, which is every server that never enforced SSO, the key is unchanged.
func withEpoch(secret []byte, epoch string) []byte {
	if epoch == "" {
		return secret
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("epoch:" + epoch))
	return mac.Sum(nil)
}

// backgroundPoll recognizes the status bar and history table refreshing
// themselves. They must not count as someone using the application.
func backgroundPoll(r *http.Request) bool {
	return r.URL.Path == "/history/bar" || (r.URL.Path == "/history" && r.Header.Get("HX-Request") != "")
}

// sessionIdentity resolves the individual or emergency session cookie.
func (s *Server) sessionIdentity(r *http.Request) (Identity, error) {
	c, err := r.Cookie(s.sso.sessionCookie())
	if err != nil || c.Value == "" {
		return Identity{}, errUnauthenticated
	}
	ss, err := s.store.ResolveSession(r.Context(), c.Value, s.cfg.SSO.SessionIdle, emergencyIdle, !backgroundPoll(r), s.cfg.SSO.Now())
	if errors.Is(err, store.ErrNoSession) {
		return Identity{}, errUnauthenticated
	}
	if err != nil {
		return Identity{}, err
	}
	if ss.Kind == store.SessionEmergency {
		return Identity{Auth: "emergency", UserName: "Emergency access"}, nil
	}
	if !s.cfg.SSO.Access.Permits(ss.User.Email) {
		return Identity{}, errUnauthenticated
	}
	return Identity{Auth: "session", UserID: ss.User.ID, UserName: ss.User.Label()}, nil
}

// refuse answers an unauthenticated request in the cases SSO treats
// differently, and reports whether it did.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, err error) bool {
	if r.Header.Get("Authorization") != "" {
		s.audit(r, Identity{}, store.AuditEvent{Action: "api_key.use", Outcome: store.OutcomeDenied, Detail: "invalid_key"})
		return false
	}
	if !errors.Is(err, errUnauthenticated) {
		s.log.Error("authenticate", "err", err)
		writeError(w, http.StatusInternalServerError, "could not check the session")
		return true
	}
	if r.Header.Get("HX-Request") != "" {
		// A fragment request cannot follow a redirect to a full page; tell
		// htmx to leave the page, which also clears it from the screen.
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusUnauthorized)
		return true
	}
	return false
}

// startSession replaces whatever session the browser had with the one create
// makes.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, ttl time.Duration, create func(now time.Time) (string, error)) error {
	now := s.cfg.SSO.Now()
	if c, err := r.Cookie(s.sso.sessionCookie()); err == nil {
		if err := s.store.RevokeSession(r.Context(), c.Value, now); err != nil {
			return err
		}
	}
	tok, err := create(now)
	if err != nil {
		return err
	}
	clearSession(w) // drop a shared-password cookie as well
	s.sso.setCookie(w, s.sso.sessionCookie(), tok, int(ttl.Seconds()))
	return nil
}

// endSession revokes the browser's session on the server at logout.
func (s *Server) endSession(w http.ResponseWriter, r *http.Request) error {
	if s.sso == nil {
		return nil
	}
	c, err := r.Cookie(s.sso.sessionCookie())
	if err != nil {
		return nil
	}
	if id, err := s.sessionIdentity(r); err == nil {
		s.audit(r, id, store.AuditEvent{Action: "logout", Outcome: store.OutcomeSuccess})
	}
	if err := s.store.RevokeSession(r.Context(), c.Value, s.cfg.SSO.Now()); err != nil {
		return err
	}
	s.sso.setCookie(w, s.sso.sessionCookie(), "", -1)
	return nil
}

// Messages for the login page. They never say whether an account exists, is
// disabled, or belongs to the wrong organization.
var loginMessages = map[string]string{
	"denied":      "This Google account doesn't have access to Replicant. Use your studio account, or ask an owner for access.",
	"cancelled":   "Google sign-in was cancelled.",
	"expired":     "That sign-in attempt expired or was already used. Please try again.",
	"unavailable": "Google sign-in is unavailable right now. Try again in a moment.",
	"failed":      "Google sign-in didn't complete. Please try again.",
}

func (s *Server) ssoLoginData(data map[string]any, r *http.Request) {
	if s.sso == nil {
		return
	}
	// Always start on the canonical origin, where the cookies live and
	// Google will send the browser back.
	data["GoogleURL"] = s.cfg.SSO.Origin + "/auth/google/login?next=" + url.QueryEscape(data["Next"].(string))
	data["Enforced"] = s.cfg.SSO.Mode == SSOEnforced
	data["Notice"] = loginMessages[r.URL.Query().Get("reason")]
}

func (s *Server) handleGoogleLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	t, browser := s.sso.txns.Begin(safeNext(r.URL.Query().Get("next")))
	to, err := s.cfg.SSO.Provider.AuthURL(t)
	if err != nil {
		s.sso.txns.Take(t.State, browser)
		s.audit(r, Identity{}, store.AuditEvent{Action: "google.login", Outcome: store.OutcomeFailed, Detail: string(oidcauth.ReasonOf(err))})
		http.Redirect(w, r, "/login?reason=unavailable", http.StatusSeeOther)
		return
	}
	s.sso.setCookie(w, s.sso.txnCookie(), browser, 600)
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// Redirecting in every case takes the code and state out of the address
	// bar and history.
	done := func(reason, outcome, detail, userID string) {
		s.audit(r, Identity{UserID: userID}, store.AuditEvent{Action: "google.login", Outcome: outcome, Detail: detail})
		http.Redirect(w, r, "/login?reason="+reason, http.StatusSeeOther)
	}
	q := r.URL.Query()
	browser := ""
	if c, err := r.Cookie(s.sso.txnCookie()); err == nil {
		browser = c.Value
	}
	s.sso.setCookie(w, s.sso.txnCookie(), "", -1)
	t, ok := s.sso.txns.Take(q.Get("state"), browser)
	if !ok {
		done("expired", store.OutcomeDenied, "invalid_state", "")
		return
	}
	if e := q.Get("error"); e != "" {
		if e == "access_denied" {
			done("cancelled", store.OutcomeCancelled, "", "")
		} else {
			done("failed", store.OutcomeFailed, "provider_error", "")
		}
		return
	}
	claims, err := s.cfg.SSO.Provider.Exchange(r.Context(), q.Get("code"), t)
	if err != nil {
		switch reason := oidcauth.ReasonOf(err); reason {
		case oidcauth.ReasonUnavailable:
			done("unavailable", store.OutcomeFailed, string(reason), "")
		case oidcauth.ReasonWrongDomain, oidcauth.ReasonEmailUnverified:
			done("denied", store.OutcomeDenied, string(reason), "")
		default:
			done("failed", store.OutcomeDenied, string(reason), "")
		}
		return
	}
	userID, claimed, err := s.store.SignIn(r.Context(), claims.Issuer, claims.Subject, claims.Email, s.cfg.SSO.Access, s.cfg.SSO.Now())
	switch {
	case errors.Is(err, store.ErrNotInvited):
		done("denied", store.OutcomeDenied, "not_invited", "")
		return
	case errors.Is(err, store.ErrNotAllowed):
		done("denied", store.OutcomeDenied, "not_allowed", "")
		return
	case errors.Is(err, store.ErrAddressBound):
		done("denied", store.OutcomeDenied, "address_of_other_owner", "")
		return
	case errors.Is(err, store.ErrUserDisabled):
		done("denied", store.OutcomeDenied, "disabled", "")
		return
	case err != nil:
		s.log.Error("sign in", "err", err)
		done("failed", store.OutcomeFailed, "internal", "")
		return
	}
	id := Identity{Auth: "session", UserID: userID}
	if claimed {
		s.audit(r, id, store.AuditEvent{Action: "owner.bind", Outcome: store.OutcomeSuccess, Target: "user:" + userID})
	}
	// No session without a record of it.
	if err := s.audit(r, id, store.AuditEvent{Action: "google.login", Outcome: store.OutcomeSuccess}); err != nil {
		http.Redirect(w, r, "/login?reason=failed", http.StatusSeeOther)
		return
	}
	ttl := s.cfg.SSO.SessionMax
	if err := s.startSession(w, r, ttl, func(now time.Time) (string, error) {
		return s.store.CreateSession(r.Context(), claims.Issuer, claims.Subject, ttl, now)
	}); err != nil {
		s.log.Error("start session", "err", err)
		done("failed", store.OutcomeFailed, "internal", userID)
		return
	}
	http.Redirect(w, r, t.Next, http.StatusSeeOther)
}

// ownersPage goes back to the Owners page with a message.
func ownersPage(w http.ResponseWriter, r *http.Request, key, msg string) {
	http.Redirect(w, r, "/settings/owners?"+key+"="+url.QueryEscape(msg), http.StatusSeeOther)
}

// ownerError shows the errors a person can act on and hides the rest.
func (s *Server) ownerError(w http.ResponseWriter, r *http.Request, err error, what string) {
	for _, known := range []error{store.ErrUserLimit, store.ErrInvalidEmail, store.ErrEmailInUse, store.ErrNoSuchUser} {
		if errors.Is(err, known) {
			ownersPage(w, r, "err", strings.ToUpper(known.Error()[:1])+known.Error()[1:]+".")
			return
		}
	}
	s.fail(w, r, err, what)
}

func (s *Server) handleOwners(w http.ResponseWriter, r *http.Request) {
	ctx, now := r.Context(), s.cfg.SSO.Now()
	users, err := s.store.ListUsers(ctx, now)
	if err != nil {
		s.fail(w, r, err, "owners")
		return
	}
	invites, err := s.store.ListInvitations(ctx, now)
	if err != nil {
		s.fail(w, r, err, "invitations")
		return
	}
	emergency, err := s.store.EmergencySessions(ctx, now)
	if err != nil {
		s.fail(w, r, err, "emergency sessions")
		return
	}
	events, err := s.store.ListAudit(ctx, 100)
	if err != nil {
		s.fail(w, r, err, "audit log")
		return
	}
	access := s.cfg.SSO.Access
	unlisted := map[string]bool{} // by owner ID
	waiting := maps.Clone(access.Allowed)
	for _, u := range users {
		unlisted[u.ID] = !access.Permits(u.Email)
		delete(waiting, u.Email)
	}
	s.render(w, r, "owners", map[string]any{"Title": "Owners", "Invite": access.Invitations, "Unlisted": unlisted, "Waiting": waiting, "Users": users, "Invitations": invites, "Domain": s.cfg.SSO.Domain,
		"MaxUsers": s.cfg.SSO.MaxUsers, "EmergencySessions": emergency, "Events": events,
		"SessionMax": s.cfg.SSO.SessionMax, "SessionIdle": s.cfg.SSO.SessionIdle,
		"Message": r.URL.Query().Get("msg"), "Error": r.URL.Query().Get("err")})
}

func (s *Server) handleOwnerInvite(w http.ResponseWriter, r *http.Request) {
	me, _ := IdentityFrom(r.Context())
	by := me.UserID
	if by == "" {
		by = "emergency"
	}
	id, err := s.store.Invite(r.Context(), r.FormValue("email"), r.FormValue("name"), s.cfg.SSO.Domain, by, s.cfg.SSO.MaxUsers, s.cfg.SSO.Now())
	if err != nil {
		s.ownerError(w, r, err, "invite")
		return
	}
	auditTarget(r, "invitation", id)
	ownersPage(w, r, "msg", "Invited. They can now sign in with Google at "+s.cfg.SSO.Origin+" within 7 days.")
}

func (s *Server) handleInvitationRevoke(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.RevokeInvitation(r.Context(), id, s.cfg.SSO.Now()); err != nil {
		s.fail(w, r, err, "revoke invitation")
		return
	}
	ownersPage(w, r, "msg", "Invitation revoked.")
}

func (s *Server) handleOwnerDisable(w http.ResponseWriter, r *http.Request) {
	user := r.PathValue("user")
	if me, _ := IdentityFrom(r.Context()); me.UserID == user {
		ownersPage(w, r, "err", "You can't disable your own access. Ask another owner.")
		return
	}
	if err := s.store.DisableUser(r.Context(), user, s.cfg.SSO.Now()); err != nil {
		s.ownerError(w, r, err, "disable owner")
		return
	}
	keys, err := s.store.TokensCreatedBy(r.Context(), user)
	if err != nil {
		s.fail(w, r, err, "tokens")
		return
	}
	msg := "Access disabled, all sessions ended, and any open invitations they sent withdrawn."
	if !s.cfg.SSO.Access.Invitations {
		msg = "Access disabled and all sessions ended. Also take them off the allowlist in the server settings."
	}
	if len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.Name
		}
		msg += " They created these API keys, which still work until you revoke them: " + strings.Join(names, ", ") + "."
	}
	ownersPage(w, r, "msg", msg)
}

func (s *Server) handleOwnerEnable(w http.ResponseWriter, r *http.Request) {
	if err := s.store.EnableUser(r.Context(), r.PathValue("user"), s.cfg.SSO.Seats(), s.cfg.SSO.Now()); err != nil {
		s.ownerError(w, r, err, "enable owner")
		return
	}
	ownersPage(w, r, "msg", "Access restored. They need to sign in again.")
}

func (s *Server) handleOwnerSignOut(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store.RevokeUserSessions(r.Context(), r.PathValue("user"), s.cfg.SSO.Now()); err != nil {
		s.fail(w, r, err, "sign out owner")
		return
	}
	ownersPage(w, r, "msg", "Signed out everywhere.")
}

func (s *Server) handleEmergencySignOut(w http.ResponseWriter, r *http.Request) {
	if _, err := s.store.RevokeEmergencySessions(r.Context(), s.cfg.SSO.Now()); err != nil {
		s.fail(w, r, err, "end emergency sessions")
		return
	}
	ownersPage(w, r, "msg", "Emergency sessions ended.")
}
