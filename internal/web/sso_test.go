package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fenixstarlord/replicant/internal/emergency"
	"github.com/fenixstarlord/replicant/internal/oidcauth"
	"github.com/fenixstarlord/replicant/internal/oidcauth/oidctest"
	"github.com/fenixstarlord/replicant/internal/store"
)

const (
	testOrigin        = "https://replicant.test"
	testDomain        = "studio.example"
	emergencyPassword = "correct horse battery staple"
)

func account(name string) oidctest.Identity {
	return oidctest.Identity{Subject: "sub-" + name, Email: name + "@" + testDomain, HostedDomain: testDomain}
}

// ssoEnv is a server with SSO, a mock Google, and a disposable database.
type ssoEnv struct {
	t     *testing.T
	s     *Server
	st    *store.Store
	idp   *oidctest.Provider
	cfg   Config
	creds emergency.Credentials
	now   time.Time // application clock
	log   *bytes.Buffer
}

func newSSOEnv(t *testing.T, mode SSOMode) *ssoEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "replicant.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &ssoEnv{t: t, st: st, idp: oidctest.New(), now: time.Now(), log: &bytes.Buffer{}}
	t.Cleanup(e.idp.Close)
	p, err := oidcauth.New(oidcauth.Config{Issuer: e.idp.URL, ClientID: e.idp.ClientID, ClientSecret: e.idp.ClientSecret,
		RedirectURL: testOrigin + CallbackPath, HostedDomain: testDomain})
	if err != nil {
		t.Fatal(err)
	}
	if e.creds, err = emergency.New(emergencyPassword, e.now); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "emergency.json")
	if err := e.creds.Save(file); err != nil {
		t.Fatal(err)
	}
	e.cfg = Config{Password: "hunter2", DataDir: dir, Version: "test", SSO: &SSOConfig{Mode: mode, Origin: testOrigin, Provider: p,
		Domain: testDomain, MaxUsers: 3, Access: store.Access{Invitations: true}, SessionIdle: time.Hour, SessionMax: 24 * time.Hour, EmergencyFile: file,
		Now: func() time.Time { return e.now }}}
	e.restart()
	return e
}

// restart builds a new server on the same database with the current config.
func (e *ssoEnv) restart() {
	e.t.Helper()
	s, err := New(context.Background(), e.st, e.cfg, slog.New(slog.NewTextHandler(e.log, nil)))
	if err != nil {
		e.t.Fatal(err)
	}
	e.s = s
}

func (e *ssoEnv) invite(name string) {
	e.t.Helper()
	if _, err := e.st.Invite(context.Background(), name+"@"+testDomain, name, testDomain, "host", 3, e.now); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ssoEnv) users() []store.User {
	e.t.Helper()
	us, err := e.st.ListUsers(context.Background(), e.now)
	if err != nil {
		e.t.Fatal(err)
	}
	return us
}

// audited reports whether the log has an event with these fields.
func (e *ssoEnv) audited(kind, id, action, outcome, detail string) bool {
	e.t.Helper()
	evs, err := e.st.ListAudit(context.Background(), 1000)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, v := range evs {
		if v.ActorKind == kind && v.ActorID == id && v.Action == action && v.Outcome == outcome && v.Detail == detail {
			return true
		}
	}
	return false
}

// browser keeps cookies like one browser profile.
type browser struct {
	e       *ssoEnv
	cookies map[string]string
}

func (e *ssoEnv) browser() *browser { return &browser{e: e, cookies: map[string]string{}} }

func (b *browser) do(method, target string, form url.Values, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	req.Host = "replicant.test"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	for k, v := range b.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	rec := httptest.NewRecorder()
	b.e.s.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	return rec
}

func (b *browser) get(target string) *httptest.ResponseRecorder { return b.do("GET", target, nil) }

// authorize runs the sign-in up to Google's redirect and returns the
// callback the browser would request.
func (b *browser) authorize(id oidctest.Identity, next string) (callback string) {
	b.e.t.Helper()
	b.e.idp.SignInAs(id)
	rec := b.get("/auth/google/login?next=" + url.QueryEscape(next))
	if rec.Code != 303 || !strings.HasPrefix(rec.Header().Get("Location"), b.e.idp.URL+"/authorize?") {
		b.e.t.Fatalf("login start: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(rec.Header().Get("Location"))
	if err != nil {
		b.e.t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, testOrigin+CallbackPath+"?") {
		b.e.t.Fatalf("callback = %q", loc)
	}
	return strings.TrimPrefix(loc, testOrigin)
}

// signIn completes a sign-in and returns where the browser ended up.
func (b *browser) signIn(id oidctest.Identity) string {
	b.e.t.Helper()
	return b.get(b.authorize(id, "/drives")).Header().Get("Location")
}

func (b *browser) loggedIn() bool { return b.get("/drives").Code == 200 }

func (b *browser) emergency(password, code string) *httptest.ResponseRecorder {
	return b.do("POST", "/login/emergency", url.Values{"password": {password}, "code": {code}})
}

func (e *ssoEnv) owner(name string) (*browser, string) {
	e.t.Helper()
	e.invite(name)
	b := e.browser()
	if to := b.signIn(account(name)); to != "/drives" {
		e.t.Fatalf("%s: signed in to %q", name, to)
	}
	for _, u := range e.users() {
		if u.Email == name+"@"+testDomain {
			return b, u.ID
		}
	}
	e.t.Fatal("no user row")
	return nil, ""
}

func TestSSOInvitedOwners(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	seen := map[string]bool{}
	for _, name := range []string{"ana", "ben", "cleo"} {
		b, id := e.owner(name)
		seen[id] = true
		// Equal access: every page and administrative action, for each owner.
		for _, p := range []string{"/drives", "/search", "/history", "/settings", "/settings/api-keys", "/settings/owners", "/export.csv", "/api/drives", "/api/me"} {
			if rec := b.get(p); rec.Code != 200 {
				t.Errorf("%s GET %s = %d", name, p, rec.Code)
			}
		}
		if rec := b.do("POST", "/drives/groups", url.Values{"name": {"Set " + name}}); rec.Code != 303 {
			t.Errorf("%s create group = %d", name, rec.Code)
		}
		if rec := b.do("POST", "/settings/tokens", url.Values{"name": {"mac " + name}}); rec.Code != 200 {
			t.Errorf("%s create key = %d", name, rec.Code)
		}
		if body := b.get("/drives").Body.String(); !strings.Contains(body, "Signed in as "+name) || !strings.Contains(body, "Log out") {
			t.Errorf("%s is not identified in the header", name)
		}
		if !e.audited(store.ActorUser, id, "group.create", "success", "") || !e.audited(store.ActorUser, id, "api_key.create", "success", "") {
			t.Errorf("%s: actions not attributed", name)
		}
	}
	b := e.browser()
	b.signIn(account("ana"))
	if !strings.Contains(b.get("/settings/owners").Body.String(), "after 1h without use and 24h at most") {
		t.Error("session limits not shown")
	}
	if len(seen) != 3 {
		t.Errorf("distinct owners = %d", len(seen))
	}
}

func TestSSODenied(t *testing.T) {
	wrong := account("ana")
	wrong.HostedDomain = "other.example"
	personal := oidctest.Identity{Subject: "p", Email: "ana@gmail.com"}
	spoof := oidctest.Identity{Subject: "p2", Email: "ana@" + testDomain} // right suffix, no organization
	unverified := account("ana")
	unverified.Unverified = true
	set := func(k string, v any) func(map[string]any) { return func(c map[string]any) { c[k] = v } }
	for _, tt := range []struct {
		name   string
		id     oidctest.Identity
		mutate func(map[string]any)
		reason string
		detail string
	}{
		{"uninvited colleague", account("sam"), nil, "denied", "not_invited"},
		{"personal account", personal, nil, "denied", "wrong_domain"},
		{"personal account with a studio address", spoof, nil, "denied", "wrong_domain"},
		{"other organization", wrong, nil, "denied", "wrong_domain"},
		{"unverified email", unverified, nil, "denied", "email_unverified"},
		{"wrong audience", account("ana"), set("aud", "other-app"), "failed", "token_rejected"},
		{"wrong issuer", account("ana"), set("iss", "https://evil.example"), "failed", "token_rejected"},
		{"wrong nonce", account("ana"), set("nonce", "x"), "failed", "nonce_mismatch"},
		{"expired token", account("ana"), set("exp", 1), "failed", "token_expired"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newSSOEnv(t, SSOEnforced)
			e.invite("ana")
			e.idp.Mutate(tt.mutate)
			b := e.browser()
			if to := b.signIn(tt.id); to != "/login?reason="+tt.reason {
				t.Errorf("ended at %q", to)
			}
			if len(b.cookies) != 0 || b.loggedIn() || b.get("/api/drives").Code != 401 {
				t.Errorf("a denied sign-in left a session: %v", b.cookies)
			}
			if n := len(e.users()); n != 0 {
				t.Errorf("users = %d", n)
			}
			if !e.audited(store.ActorAnonymous, "", "google.login", "denied", tt.detail) {
				t.Error("denial not audited")
			}
			// The page is the same for every policy denial.
			if body := b.get("/login?reason=" + tt.reason).Body.String(); strings.Contains(body, tt.detail) || !strings.Contains(body, "Sign in with Google") {
				t.Error("login page is wrong or reveals the reason")
			}
		})
	}
}

func TestSSOCallbackAbuse(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	e.invite("ana")
	expired := "/login?reason=expired"

	// Another browser cannot finish this sign-in (login CSRF, stolen URL).
	victim, attacker := e.browser(), e.browser()
	cb := victim.authorize(account("ana"), "/")
	if to := attacker.get(cb).Header().Get("Location"); to != expired {
		t.Errorf("other browser: %q", to)
	}
	if to := victim.get(cb).Header().Get("Location"); to != expired {
		t.Errorf("state usable after misuse: %q", to)
	}
	// Replay after success.
	cb = victim.authorize(account("ana"), "/")
	cookie := victim.cookies["__Host-replicant_oidc"]
	if to := victim.get(cb).Header().Get("Location"); to != "/" {
		t.Fatalf("sign-in: %q", to)
	}
	replay := e.browser()
	replay.cookies["__Host-replicant_oidc"] = cookie
	if to := replay.get(cb).Header().Get("Location"); to != expired || replay.loggedIn() {
		t.Errorf("replay: %q", to)
	}
	// Too slow.
	slow := e.browser()
	cb = slow.authorize(account("ana"), "/")
	e.now = e.now.Add(11 * time.Minute)
	if to := slow.get(cb).Header().Get("Location"); to != expired {
		t.Errorf("stale callback: %q", to)
	}
	// The person pressed Cancel.
	c := e.browser()
	state := func() string { u, _ := url.Parse(c.authorize(account("ana"), "/")); return u.Query().Get("state") }()
	if to := c.get(CallbackPath + "?error=access_denied&state=" + state).Header().Get("Location"); to != "/login?reason=cancelled" {
		t.Errorf("cancel: %q", to)
	}
	if !e.audited(store.ActorAnonymous, "", "google.login", "cancelled", "") {
		t.Error("cancellation not audited separately")
	}
	if to := e.browser().get(CallbackPath).Header().Get("Location"); to != expired {
		t.Errorf("bare callback: %q", to)
	}
}

func TestSSONoOpenRedirect(t *testing.T) {
	for next, want := range map[string]string{
		"/browse/1/a b?x=1": "/browse/1/a b?x=1", "/": "/", "": "/", "drives": "/", "//evil.example": "/", "///evil.example": "/", "/\\evil.example": "/",
		"https://evil.example": "/", "javascript:alert(1)": "/", "/\t/evil.example": "/", "/%zz": "/",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", next, got, want)
		}
	}
	e := newSSOEnv(t, SSOOptional)
	e.invite("ana")
	b := e.browser()
	if to := b.get(b.authorize(account("ana"), "//evil.example/x")).Header().Get("Location"); to != "/" {
		t.Errorf("google: redirected to %q", to)
	}
	rec := e.browser().do("POST", "/login", url.Values{"password": {"hunter2"}, "next": {"//evil.example"}})
	if to := rec.Header().Get("Location"); to != "/" {
		t.Errorf("password: redirected to %q", to)
	}
	// The page a person asked for survives the trip, query included.
	if to := e.browser().get("/search?q=a&iso_min=800").Header().Get("Location"); to != "/login?next="+url.QueryEscape("/search?q=a&iso_min=800") {
		t.Errorf("login redirect = %q", to)
	}
}

func TestSSOEmailChanges(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	_, id := e.owner("ana")
	renamed := account("ana")
	renamed.Email = "ana.smith@" + testDomain
	b := e.browser()
	if to := b.signIn(renamed); to != "/drives" {
		t.Fatalf("renamed: %q", to)
	}
	if us := e.users(); len(us) != 1 || us[0].ID != id || us[0].Email != renamed.Email {
		t.Errorf("identity not preserved: %+v", us)
	}
	for _, email := range []string{"ana@" + testDomain, renamed.Email} {
		stranger := oidctest.Identity{Subject: "someone-else", Email: email, HostedDomain: testDomain}
		if to := e.browser().signIn(stranger); to != "/login?reason=denied" {
			t.Errorf("reassigned %s: %q", email, to)
		}
	}
	if len(e.users()) != 1 {
		t.Error("duplicate identity")
	}
}

func TestSSODisableAndRevoke(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	ana, anaID := e.owner("ana")
	ben, benID := e.owner("ben")
	ben2 := e.browser()
	ben2.signIn(account("ben"))

	if rec := ana.do("POST", "/settings/owners/"+benID+"/sign-out", nil); rec.Code != 303 {
		t.Fatalf("sign out = %d", rec.Code)
	}
	if ben.loggedIn() || ben2.loggedIn() || ben.get("/api/drives").Code != 401 {
		t.Error("revoked sessions still work")
	}
	ben.signIn(account("ben"))
	if !ben.loggedIn() {
		t.Fatal("ben should be able to sign in again")
	}
	ben.do("POST", "/settings/tokens", url.Values{"name": {"ben mac"}})
	rec := ana.do("POST", "/settings/owners/"+benID+"/disable", nil)
	if !strings.Contains(rec.Header().Get("Location"), "ben+mac") {
		t.Errorf("offboarding does not point out his key: %q", rec.Header().Get("Location"))
	}
	if ben.loggedIn() {
		t.Error("disabled owner kept a session")
	}
	if to := ben.signIn(account("ben")); to != "/login?reason=denied" {
		t.Errorf("disabled owner: %q", to)
	}
	if !e.audited(store.ActorUser, anaID, "owner.disable", "success", "") || !e.audited(store.ActorAnonymous, "", "google.login", "denied", "disabled") {
		t.Error("offboarding not audited")
	}
	if to := ana.do("POST", "/settings/owners/"+anaID+"/disable", nil).Header().Get("Location"); !strings.Contains(to, "err=") || !ana.loggedIn() {
		t.Error("an owner disabled their own access")
	}
	ana.do("POST", "/settings/owners/"+benID+"/enable", nil)
	if to := ben.signIn(account("ben")); to != "/drives" {
		t.Errorf("re-enabled owner: %q", to)
	}
}

func TestSSOSessionLifecycle(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	b, _ := e.owner("ana")
	const name = "__Host-replicant_sso"
	first := b.cookies[name]
	b.signIn(account("ana"))
	if b.cookies[name] == first {
		t.Error("session not rotated on authentication")
	}
	old := e.browser()
	old.cookies[name] = first
	if old.loggedIn() {
		t.Error("the replaced session still works")
	}

	// Attributes, and no plain token in the database.
	rec := b.get(b.authorize(account("ana"), "/"))
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && (!c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Domain != "" || c.Path != "/") {
			t.Errorf("cookie = %+v", c)
		}
	}
	var n int
	e.st.DB.QueryRow(`SELECT count(*) FROM web_sessions WHERE token_hash = ?`, b.cookies[name]).Scan(&n)
	if n != 0 {
		t.Error("session token stored in the clear")
	}

	// Logout ends the session on the server, not just the cookie.
	kept := b.cookies[name]
	if rec := b.do("POST", "/logout", nil); rec.Header().Get("Location") != "/login" || b.cookies[name] != "" {
		t.Error("logout did not clear the cookie")
	}
	b.cookies[name] = kept
	if b.loggedIn() {
		t.Error("session survived logout")
	}

	// Idle: polling does not keep it alive, using the site does.
	delete(b.cookies, name)
	b.signIn(account("ana"))
	for range 4 {
		e.now = e.now.Add(40 * time.Minute)
		if !b.loggedIn() {
			t.Fatal("active session ended early")
		}
	}
	e.now = e.now.Add(40 * time.Minute)
	if rec := b.do("GET", "/history/bar", nil, "HX-Request", "true"); rec.Code != 200 {
		t.Fatalf("poll = %d", rec.Code)
	}
	e.now = e.now.Add(30 * time.Minute)
	rec = b.do("GET", "/history/bar", nil, "HX-Request", "true")
	if rec.Code != 401 || rec.Header().Get("HX-Redirect") != "/login" {
		t.Errorf("idle session: %d %v", rec.Code, rec.Header())
	}
	// Absolute.
	b.signIn(account("ana"))
	for i := range 25 {
		e.now = e.now.Add(time.Hour - time.Minute)
		if !b.loggedIn() {
			if i < 23 {
				t.Errorf("ended after %d hours", i)
			}
			return
		}
	}
	t.Error("no absolute limit")
}

func TestSSOCrossSiteWrites(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	b, _ := e.owner("ana")
	for _, h := range [][]string{
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-site", "Origin", "https://other-app.studio.example"},
		{"Sec-Fetch-Site", "", "Origin", "https://evil.example"},
	} {
		if rec := b.do("POST", "/drives/groups", url.Values{"name": {"x"}}, h...); rec.Code != 403 {
			t.Errorf("%v = %d", h, rec.Code)
		}
	}
	// A proxy that rewrites Host does not break our own forms.
	if rec := b.do("POST", "/drives/groups", url.Values{"name": {"ok"}}, "Sec-Fetch-Site", "", "Origin", testOrigin); rec.Code != 303 {
		t.Errorf("own origin = %d", rec.Code)
	}
	if h := b.get("/drives").Header(); h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("headers = %v", h)
	}
}

func (e *ssoEnv) bearer(method, path, token string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.s.ServeHTTP(rec, req)
	return rec
}

func TestSSOMachines(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	// A key from before SSO.
	key, id, err := e.st.CreateToken(context.Background(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if rec := e.bearer("POST", "/api/scans", key, testBundle(t)); rec.Code != 201 {
		t.Fatalf("scan = %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{"/api/drives", "/api/me", "/api/drive-profiles", "/export.csv"} {
		if rec := e.bearer("GET", p, key, nil); rec.Code != 200 {
			t.Errorf("GET %s = %d", p, rec.Code)
		}
	}
	if rec := e.bearer("POST", "/api/activity", key, []byte(`{"host":"mac","root":"/Volumes/X"}`)); rec.Code != 201 {
		t.Errorf("activity = %d", rec.Code)
	}
	evs, _ := e.st.ListAudit(context.Background(), 1)
	if v := evs[0]; v.ActorKind != store.ActorMachine || v.ActorID != "1" || id != 1 || v.ActorLabel != "laptop" || v.Action != "scan.submit" || v.Target != "scan:1" {
		t.Errorf("audit = %+v", v)
	}
	// A key is not a person.
	for _, p := range []string{"/settings/owners/invite", "/settings/tokens", "/settings/tokens/1/revoke"} {
		if rec := e.bearer("POST", p, key, nil); rec.Code != 403 {
			t.Errorf("POST %s with a key = %d", p, rec.Code)
		}
	}

	// A bad key never falls back to the browser's session.
	b, _ := e.owner("ana")
	for _, auth := range []string{"Bearer replicant_bogus", "Bearer ", "Basic YTpi"} {
		for _, p := range []string{"/api/drives", "/drives"} {
			rec := b.do("GET", p, nil, "Authorization", auth)
			var body map[string]string
			if rec.Code != 401 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["error"] == "" {
				t.Errorf("%q on %s = %d %.80s", auth, p, rec.Code, rec.Body)
			}
		}
	}
	// No credentials: JSON for the API, never a redirect to Google.
	for _, c := range [][2]string{{"GET", "/api/drives"}, {"POST", "/api/scans"}, {"PUT", "/api/drive-profiles"}, {"PUT", "/api/activity/1"}} {
		rec := e.browser().do(c[0], c[1], nil)
		if rec.Code != 401 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%v = %d %s", c, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	// Identity headers from a proxy or a client mean nothing.
	if rec := e.browser().do("GET", "/api/me", nil, "X-Forwarded-User", "ana@studio.example", "X-Forwarded-Email", "ana@studio.example", "Remote-User", "ana"); rec.Code != 401 {
		t.Errorf("forged identity headers = %d", rec.Code)
	}
}

func TestEmergencyAccess(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	e.idp.Close() // Google is gone
	b := e.browser()
	if to := b.get("/auth/google/login").Header().Get("Location"); to != "/login?reason=unavailable" {
		t.Errorf("google login with Google down: %q", to)
	}
	if rec := b.emergency("hunter2", e.creds.Code(e.now)); rec.Code != 401 || b.loggedIn() {
		t.Errorf("the shared password worked as the emergency password: %d", rec.Code)
	}
	if rec := b.emergency(emergencyPassword, "000000"); rec.Code != 401 {
		t.Errorf("wrong code = %d", rec.Code)
	}
	code := e.creds.Code(e.now)
	if rec := b.emergency(emergencyPassword, code); rec.Code != 303 {
		t.Fatalf("emergency login = %d", rec.Code)
	}
	if !b.loggedIn() || !strings.Contains(b.get("/drives").Body.String(), "Emergency access") {
		t.Error("no marked emergency session")
	}
	if rec := e.browser().emergency(emergencyPassword, code); rec.Code != 401 {
		t.Errorf("code replay = %d", rec.Code)
	}
	// It can let an owner back in.
	if to := b.do("POST", "/settings/owners/invite", url.Values{"email": {"ana@studio.example"}}).Header().Get("Location"); !strings.Contains(to, "msg=") {
		t.Errorf("invite from emergency: %q", to)
	}
	if !e.audited(store.ActorEmergency, "", "emergency.login", "success", "") || !e.audited(store.ActorAnonymous, "", "emergency.login", "denied", "bad_credentials") ||
		!e.audited(store.ActorEmergency, "", "owner.invite", "success", "") {
		t.Error("emergency use not audited")
	}
	if len(e.users()) != 0 {
		t.Error("the emergency account became an owner")
	}
	// Shorter idle limit than an owner's session.
	e.now = e.now.Add(31 * time.Minute)
	if b.loggedIn() {
		t.Error("emergency session outlived its idle limit")
	}
}

func TestEmergencyThrottleAndAlert(t *testing.T) {
	alerts := make(chan string, 50)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		alerts <- string(raw)
	}))
	defer hook.Close()
	e := newSSOEnv(t, SSOEnforced)
	e.cfg.SSO.AlertURL = hook.URL + "/secret-path"
	e.restart()
	next := func() string {
		select {
		case a := <-alerts:
			return a
		case <-time.After(5 * time.Second):
			t.Fatal("no alert")
			return ""
		}
	}
	b := e.browser()
	for range emergencyAttempts {
		if rec := b.emergency("wrong", "123456"); rec.Code != 401 {
			t.Fatalf("attempt = %d", rec.Code)
		}
		if a := next(); !strings.Contains(a, `"outcome":"denied"`) || strings.Contains(a, "wrong") {
			t.Fatalf("alert = %s", a)
		}
	}
	// Locked, even for the right credentials and after a restart.
	e.restart()
	if rec := b.emergency(emergencyPassword, e.creds.Code(e.now)); rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Errorf("locked = %d", rec.Code)
	}
	if a := next(); !strings.Contains(a, "throttled") {
		t.Errorf("alert = %s", a)
	}
	if !e.audited(store.ActorAnonymous, "", "emergency.login", "throttled", "") {
		t.Error("throttled attempt not audited")
	}
	// Host command.
	if err := e.st.ResetEmergencyFailures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := b.emergency(emergencyPassword, e.creds.Code(e.now)); rec.Code != 303 {
		t.Errorf("after unlock = %d", rec.Code)
	}
	if a := next(); !strings.Contains(a, "success") {
		t.Errorf("alert = %s", a)
	}
	// And the lock opens by itself.
	for range emergencyAttempts {
		e.browser().emergency("wrong", "123456")
	}
	e.now = e.now.Add(emergencyWindow + time.Second)
	if rec := e.browser().emergency(emergencyPassword, e.creds.Code(e.now)); rec.Code != 303 {
		t.Errorf("after the window = %d", rec.Code)
	}
	if strings.Contains(e.log.String(), "secret-path") {
		t.Error("webhook URL in the log")
	}
}

// Off, optional, enforced, and back, on one database.
func TestSSOStagesAndRollback(t *testing.T) {
	e := newSSOEnv(t, SSOOptional)
	sso := e.cfg.SSO
	login := func(b *browser) *httptest.ResponseRecorder {
		return b.do("POST", "/login", url.Values{"password": {"hunter2"}})
	}
	off := func() { e.cfg.SSO = nil; e.restart() }

	off()
	shared := e.browser()
	if login(shared); !shared.loggedIn() {
		t.Fatal("SSO off: shared password broken")
	}
	for _, p := range []string{"/auth/google/login", CallbackPath, "/login/emergency", "/settings/owners"} {
		if rec := shared.get(p); rec.Code != 404 {
			t.Errorf("SSO off: %s = %d", p, rec.Code)
		}
	}
	if body := e.browser().get("/login").Body.String(); strings.Contains(body, "Google") || strings.Contains(body, "mergency") {
		t.Error("SSO off: login page changed")
	}
	key, _, _ := e.st.CreateToken(context.Background(), "laptop")
	e.bearer("POST", "/api/scans", key, testBundle(t))

	e.cfg.SSO = sso
	e.restart()
	// The key behind older cookies is in older backups, so they end here.
	if shared.loggedIn() {
		t.Error("optional: a cookie from before SSO still works")
	}
	login(shared)
	e.restart()
	if !shared.loggedIn() {
		t.Error("optional: password login broken, or ended by a plain restart")
	}
	if rec := shared.get("/settings/owners"); rec.Code != 403 {
		t.Errorf("optional: shared password on Owners = %d", rec.Code)
	}
	if rec := shared.do("POST", "/settings/owners/invite", url.Values{"email": {"x@studio.example"}}); rec.Code != 403 {
		t.Errorf("optional: shared password can invite: %d", rec.Code)
	}
	shared.do("POST", "/drives/groups", url.Values{"name": {"g"}})
	if !e.audited(store.ActorSharedPassword, "", "group.create", "success", "") {
		t.Error("shared-password activity must stay unattributed")
	}
	ana, anaID := e.owner("ana")
	if !ana.loggedIn() {
		t.Fatal("optional: Google sign-in broken")
	}

	sso.Mode = SSOEnforced
	e.restart()
	if shared.loggedIn() || shared.get("/api/drives").Code != 401 {
		t.Error("enforced: shared-password session still works")
	}
	signed := e.browser() // correctly signed with today's key, still not accepted
	signed.cookies[sessionCookie] = e.s.newSessionValue(time.Now())
	if signed.loggedIn() {
		t.Error("enforced: a shared-password cookie is accepted")
	}
	if rec := login(e.browser()); rec.Code != 403 {
		t.Errorf("enforced: password login = %d", rec.Code)
	}
	if strings.Contains(e.browser().get("/login").Body.String(), `name="password"`) {
		t.Error("enforced: password form shown")
	}
	if !ana.loggedIn() {
		t.Error("enforced: individual session dropped")
	}

	off()
	if ana.loggedIn() {
		t.Error("rollback: individual session still works")
	}
	if shared.loggedIn() {
		t.Error("rollback: retired shared-password cookie came back to life")
	}
	if login(shared); !shared.loggedIn() {
		t.Error("rollback: password login broken")
	}
	if rec := e.bearer("GET", "/api/drives", key, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Drive1") {
		t.Errorf("rollback: catalog = %d %s", rec.Code, rec.Body)
	}

	e.cfg.SSO = sso
	e.restart()
	if ana.loggedIn() || shared.loggedIn() {
		t.Error("forward again: an old session came back")
	}
	ana.signIn(account("ana"))
	if us := e.users(); len(us) != 1 || us[0].ID != anaID || !ana.loggedIn() {
		t.Error("identity mapping lost in rollback")
	}
}

func TestSSOCannotBeOpen(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	e.cfg.Open = true
	if _, err := New(context.Background(), e.st, e.cfg, nil); err == nil {
		t.Error("open mode accepted together with SSO")
	}
	e.cfg.Open, e.cfg.Password = false, ""
	if _, err := New(context.Background(), e.st, e.cfg, nil); err != nil {
		t.Errorf("enforced mode should not need the shared password: %v", err)
	}
	e.cfg.SSO.Origin = "http://replicant.test"
	if _, err := New(context.Background(), e.st, e.cfg, nil); err == nil {
		t.Error("plain http accepted")
	}
}

// Host administration has no HTTP surface, whoever is asking.
func TestOwnersCannotTouchHostSecrets(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	b, _ := e.owner("ana")
	before, _ := os.ReadFile(e.cfg.SSO.EmergencyFile)
	for _, p := range []string{"/settings/owners/emergency", "/settings/owners/emergency/init", "/settings/owners/emergency/credentials", "/settings/emergency", "/settings/sso"} {
		for _, m := range []string{"GET", "POST", "PUT"} {
			if rec := b.do(m, p, url.Values{"password": {"new password for everyone"}}); rec.Code != 404 && rec.Code != 405 {
				t.Errorf("%s %s = %d", m, p, rec.Code)
			}
		}
	}
	if after, _ := os.ReadFile(e.cfg.SSO.EmergencyFile); !bytes.Equal(before, after) {
		t.Error("emergency credentials changed over HTTP")
	}
	// Backups can be downloaded, so they must not hold login secrets.
	b.do("POST", "/settings/backup", nil)
	names := e.s.listBackups()
	if len(names) != 1 {
		t.Fatalf("backups = %v", names)
	}
	raw := b.get("/settings/backup/" + names[0]).Body.Bytes()
	for _, s := range []string{e.creds.TOTPSecret, e.creds.PasswordHash, b.cookies["__Host-replicant_sso"], e.idp.ClientSecret} {
		if len(raw) == 0 || bytes.Contains(raw, []byte(s)) {
			t.Error("backup is empty or contains a login secret")
		}
	}
	for _, p := range []string{"/settings/backup/..%2femergency.json", "/settings/backup/emergency.json"} {
		if rec := b.get(p); rec.Code == 200 {
			t.Errorf("%s served", p)
		}
	}
}

// Nothing secret reaches the log or the audit table.
func TestSSOLogsAreClean(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	e.invite("ana")
	b := e.browser()
	cb := b.authorize(account("ana"), "/drives")
	b.get(cb)
	q := func() url.Values { u, _ := url.Parse(cb); return u.Query() }()
	form := e.idp.LastTokenRequest()
	b.emergency(emergencyPassword, e.creds.Code(e.now))
	b.get(CallbackPath + "?code=late-code&state=late-state")
	var dump strings.Builder
	evs, _ := e.st.ListAudit(context.Background(), 1000)
	json.NewEncoder(&dump).Encode(evs) //nolint:errcheck
	all := e.log.String() + dump.String()
	for name, s := range map[string]string{"code": q.Get("code"), "state": q.Get("state"), "verifier": form.Get("code_verifier"), "client secret": e.idp.ClientSecret,
		"session": b.cookies["__Host-replicant_sso"], "password": emergencyPassword, "late code": "late-code", "late state": "late-state"} {
		if s == "" || strings.Contains(all, s) {
			t.Errorf("%s is empty or was logged", name)
		}
	}
}

var routeRE = regexp.MustCompile(`"((?:POST|PUT|PATCH|DELETE) /[^"]+)"`)

// Every state-changing route must be named in the audit table and refuse
// anonymous requests.
func TestEveryWriteRouteIsNamed(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	public := map[string]bool{"POST /login": true, "POST /logout": true, "POST /login/emergency": true}
	files, _ := filepath.Glob("*.go")
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range routeRE.FindAllStringSubmatch(string(src), -1) {
			p := m[1]
			if public[p] {
				continue
			}
			n++
			if auditActions[p] == "" && !auditSkip[p] {
				t.Errorf("%s has no audit action", p)
			}
			method, path, _ := strings.Cut(p, " ")
			path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "1")
			if rec := e.browser().do(method, path, nil); rec.Code != 401 && rec.Header().Get("Location") != "/login" {
				t.Errorf("%s without a session = %d", p, rec.Code)
			}
		}
	}
	if n < 20 {
		t.Errorf("only %d routes found", n)
	}
}

// lockDB holds the write lock, as a large ingest does.
func (e *ssoEnv) lockDB() (unlock func()) {
	e.t.Helper()
	c, err := e.st.DB.Conn(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := c.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		e.t.Fatal(err)
	}
	return func() {
		c.ExecContext(context.Background(), "ROLLBACK") //nolint:errcheck
		c.Close()
	}
}

func TestSSOWhileIngesting(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	b, _ := e.owner("ana")
	e.now = e.now.Add(2 * time.Minute) // due for a touch
	unlock := e.lockDB()
	start := time.Now()
	if rec := b.get("/drives"); rec.Code != 200 {
		t.Errorf("page during an ingest = %d %s", rec.Code, rec.Body)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("page took %v", d)
	}
	// Shorten the wait for the lock on the one other connection.
	e.st.DB.SetMaxOpenConns(2)
	if _, err := e.st.DB.Exec("PRAGMA busy_timeout = 50"); err != nil {
		t.Fatal(err)
	}
	// Right and wrong credentials look the same while nothing can be counted.
	x := e.browser()
	bad := x.emergency("wrong", "000000")
	good := x.emergency(emergencyPassword, e.creds.Code(e.now))
	if bad.Code != 503 || good.Code != 503 || bad.Body.String() != good.Body.String() || x.loggedIn() {
		t.Errorf("emergency during an ingest: wrong = %d, right = %d", bad.Code, good.Code)
	}
	unlock()
	if rec := x.emergency(emergencyPassword, e.creds.Code(e.now)); rec.Code != 303 {
		t.Errorf("emergency afterwards = %d", rec.Code)
	}
	// Activity is recorded again.
	b.get("/drives")
	e.now = e.now.Add(59 * time.Minute)
	if !b.loggedIn() {
		t.Error("activity after the ingest was not recorded")
	}
}

// A key must not turn a backup into a login, in any mode.
func TestBackupCannotForgeSessions(t *testing.T) {
	e := newSSOEnv(t, SSOOptional)
	ctx := context.Background()
	key, _, _ := e.st.CreateToken(ctx, "k")
	forge := func(secret, epoch string) *browser {
		b := e.browser()
		b.cookies[sessionCookie] = (&Server{secret: withEpoch([]byte(secret), epoch)}).newSessionValue(time.Now())
		return b
	}
	read := func(st *store.Store) (secret, epoch string) {
		secret, _ = st.GetSetting(ctx, secretSetting)
		epoch, _ = st.GetSetting(ctx, legacyEpochSetting)
		return secret, epoch
	}
	if !forge(read(e.st)).loggedIn() {
		t.Fatal("the forgery in this test does not work, so it proves nothing")
	}
	e.bearer("POST", "/settings/backup", key, nil)
	names := e.s.listBackups()
	if len(names) != 1 {
		t.Fatalf("backups = %v", names)
	}
	p := filepath.Join(t.TempDir(), "b.db")
	if err := os.WriteFile(p, e.bearer("GET", "/settings/backup/"+names[0], key, nil).Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	secret, epoch := read(b)
	if secret != "" || forge(secret, epoch).loggedIn() {
		t.Error("a backup is enough to log in")
	}
	// A backup from before SSO has the key of that time.
	sso := e.cfg.SSO
	e.cfg.SSO = nil
	e.restart()
	old := forge(read(e.st))
	if !old.loggedIn() {
		t.Fatal("off: forgery broken")
	}
	e.cfg.SSO = sso
	e.restart()
	if old.loggedIn() {
		t.Error("the key from before SSO still signs cookies")
	}
}

func TestDisabledOwnerLeavesNoInvitations(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	ana, _ := e.owner("ana")
	mal, malID := e.owner("mal")
	mal.do("POST", "/settings/owners/invite", url.Values{"email": {"alt@" + testDomain}})
	ana.do("POST", "/settings/owners/"+malID+"/disable", nil)
	if to := e.browser().signIn(account("alt")); to != "/login?reason=denied" {
		t.Errorf("invited by a disabled owner: signed in to %q", to)
	}
}

func TestAuditIgnoresRepeatedNoise(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	b := e.browser()
	for range 20 {
		b.do("POST", "/login", url.Values{"password": {"x"}})
		b.get(CallbackPath + "?state=x&code=y")
		e.bearer("GET", "/api/drives", "replicant_bad", nil)
	}
	count := func() map[string]int {
		n := map[string]int{}
		evs, err := e.st.ListAudit(context.Background(), 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range evs {
			n[v.Action]++
		}
		return n
	}
	if n := count(); n["password.login"] != 1 || n["google.login"] != 1 || n["api_key.use"] != 1 {
		t.Errorf("stored = %v", n)
	}
	// A real Google account that is refused is always worth a row.
	for range 2 {
		b.signIn(account("eve"))
	}
	if n := count(); n["google.login"] != 3 {
		t.Errorf("refused accounts stored = %v", n)
	}
	e.now = e.now.Add(noiseWindow)
	b.do("POST", "/login", url.Values{"password": {"x"}})
	if n := count(); n["password.login"] != 2 {
		t.Errorf("after the window = %v", n)
	}
}

func TestSafeNextLength(t *testing.T) {
	if got := safeNext("/search?q=" + strings.Repeat("a", 5000)); got != "/" {
		t.Errorf("kept %d bytes", len(got))
	}
}

func (e *ssoEnv) allow(names ...string) {
	e.t.Helper()
	m := map[string]string{}
	for _, n := range names {
		m[n+"@"+testDomain] = strings.ToUpper(n)
	}
	e.cfg.SSO.Access = store.Access{Allowed: m}
	e.restart()
}

func TestSSOAllowlist(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	e.allow()
	if to := e.browser().signIn(account("ana")); to != "/login?reason=denied" {
		t.Errorf("empty list: %q", to)
	}
	e.allow("ana", "ben")
	ana, ben := e.browser(), e.browser()
	if to := ana.signIn(account("ana")); to != "/drives" {
		t.Fatalf("allowed: %q", to)
	}
	eve := e.browser()
	if to := eve.signIn(account("eve")); to != "/login?reason=denied" || len(eve.cookies) != 0 || len(e.users()) != 1 {
		t.Errorf("unlisted colleague: %q, cookies %v, users %d", to, eve.cookies, len(e.users()))
	}
	if !e.audited(store.ActorAnonymous, "", "google.login", "denied", "not_allowed") {
		t.Error("refusal not audited")
	}
	body := ana.get("/settings/owners").Body.String()
	if !strings.Contains(body, "ANA") || !strings.Contains(body, "ben@"+testDomain) || strings.Contains(body, "/settings/owners/invite") {
		t.Error("Owners page: want both addresses and no invitations")
	}
	// Nobody can add people over HTTP, the emergency account included.
	em := e.browser()
	if rec := em.emergency(emergencyPassword, e.creds.Code(e.now)); rec.Code != 303 {
		t.Fatalf("emergency = %d", rec.Code)
	}
	for _, b := range []*browser{ana, em} {
		if rec := b.do("POST", "/settings/owners/invite", url.Values{"email": {"eve@" + testDomain}}); rec.Code != 404 && rec.Code != 405 {
			t.Errorf("invite = %d", rec.Code)
		}
	}
	ben.signIn(account("ben"))

	// Removal ends the session at the restart, and coming back needs a login.
	e.allow("ana")
	if ben.loggedIn() || !ana.loggedIn() {
		t.Error("removal: want ben out and ana in")
	}
	if to := e.browser().signIn(account("ben")); to != "/login?reason=denied" {
		t.Errorf("removed: %q", to)
	}
	if !strings.Contains(ana.get("/settings/owners").Body.String(), "not on the allowlist") {
		t.Error("Owners page does not flag an unlisted owner")
	}
	e.allow("ana", "ben")
	if ben.loggedIn() {
		t.Error("an old session came back with the address")
	}
	if to := ben.signIn(account("ben")); to != "/drives" || len(e.users()) != 2 {
		t.Errorf("back on the list: %q, %d users", to, len(e.users()))
	}
	// The request check does not depend on the restart.
	e.cfg.SSO.Access = store.Access{Allowed: map[string]string{"ana@" + testDomain: ""}}
	if ben.loggedIn() {
		t.Error("an unlisted owner's session is accepted")
	}
	e.allow("ana", "ben")

	// Disabled stays disabled while on the list, across restarts.
	benID := ""
	for _, u := range e.users() {
		if u.Email == "ben@"+testDomain {
			benID = u.ID
		}
	}
	ana.do("POST", "/settings/owners/"+benID+"/disable", nil)
	e.allow("ana")
	e.allow("ana", "ben")
	if to := e.browser().signIn(account("ben")); to != "/login?reason=denied" {
		t.Errorf("disabled but listed: %q", to)
	}
	// Owners who left the list do not take the seats of those on it.
	e.allow("ana", "cat", "dan")
	for _, n := range []string{"cat", "dan"} {
		if to := e.browser().signIn(account(n)); to != "/drives" {
			t.Errorf("%s: %q", n, to)
		}
	}
	e.allow("ana", "ben")
	if to := ana.do("POST", "/settings/owners/"+benID+"/enable", nil).Header().Get("Location"); !strings.Contains(to, "msg=") {
		t.Errorf("enable while cat and dan are off the list: %q", to)
	}
	if to := e.browser().signIn(account("ben")); to != "/drives" {
		t.Errorf("enabled again: %q", to)
	}
}

func TestAllowlistConfig(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	bad := func(name string, a store.Access) {
		cfg := e.cfg
		sso := *cfg.SSO
		sso.Access = a
		cfg.SSO = &sso
		if _, err := New(context.Background(), e.st, cfg, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	bad("both modes", store.Access{Invitations: true, Allowed: map[string]string{"a@x": ""}})
	bad("too many", store.Access{Allowed: map[string]string{"a@x": "", "b@x": "", "c@x": "", "d@x": ""}})
}
