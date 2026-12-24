package oidcauth

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fenixstarlord/replicant/internal/oidcauth/oidctest"
)

var owner = oidctest.Identity{Subject: "sub-1", Email: "Ana@Studio.example", HostedDomain: "studio.example"}

func newProvider(t *testing.T, m *oidctest.Provider) *Provider {
	t.Helper()
	p, err := New(Config{Issuer: m.URL, ClientID: m.ClientID, ClientSecret: m.ClientSecret,
		RedirectURL: "https://app.test/auth/google/callback", HostedDomain: "studio.example"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// authorize plays the browser: it follows the auth URL to the callback and
// returns the code.
func authorize(t *testing.T, authURL string) string {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("no code in %q (status %d)", resp.Header.Get("Location"), resp.StatusCode)
	}
	return loc.Query().Get("code")
}

func TestExchangeClaims(t *testing.T) {
	m := oidctest.New()
	defer m.Close()
	set := func(k string, v any) func(map[string]any) {
		return func(c map[string]any) {
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
	}
	for _, tt := range []struct {
		name   string
		mutate func(map[string]any)
		forge  bool
		want   Reason
	}{
		{"valid", nil, false, ""},
		{"forged signature", nil, true, ReasonTokenRejected},
		{"wrong issuer", set("iss", "https://evil.example"), false, ReasonTokenRejected},
		{"wrong audience", set("aud", "another-client"), false, ReasonTokenRejected},
		{"expired", set("exp", time.Now().Add(-time.Minute).Unix()), false, ReasonTokenExpired},
		{"wrong nonce", set("nonce", "other"), false, ReasonNonce},
		{"missing nonce", set("nonce", nil), false, ReasonNonce},
		{"wrong azp", set("azp", "another-client"), false, ReasonAuthorizedParty},
		{"several audiences without azp", func(c map[string]any) { c["aud"] = []string{"test-client", "other"}; delete(c, "azp") }, false, ReasonAuthorizedParty},
		{"several audiences with azp", func(c map[string]any) { c["aud"] = []string{"test-client", "other"} }, false, ""},
		{"no subject", set("sub", nil), false, ReasonNoSubject},
		{"unverified email", set("email_verified", false), false, ReasonEmailUnverified},
		{"missing email_verified", set("email_verified", nil), false, ReasonEmailUnverified},
		{"email_verified as string", set("email_verified", "true"), false, ReasonTokenRejected},
		{"missing email", set("email", nil), false, ReasonEmailUnverified},
		{"personal account (no hd)", set("hd", nil), false, ReasonWrongDomain},
		{"other organization", set("hd", "other.example"), false, ReasonWrongDomain},
		{"lookalike domain", set("hd", "studio.example.evil.example"), false, ReasonWrongDomain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newProvider(t, m)
			m.SignInAs(owner)
			m.Mutate(tt.mutate)
			m.ForgeSignature(tt.forge)
			txn, _ := NewTransactions(time.Minute, 10, nil).Begin("/")
			u, err := p.AuthURL(txn)
			if err != nil {
				t.Fatal(err)
			}
			c, err := p.Exchange(context.Background(), authorize(t, u), txn)
			if ReasonOf(err) != tt.want || (err == nil) != (tt.want == "") {
				t.Fatalf("err = %v, want reason %q", err, tt.want)
			}
			if err == nil && (c.Subject != "sub-1" || c.Issuer != m.URL || c.Email != "ana@studio.example") {
				t.Errorf("claims = %+v", c)
			}
		})
	}
}

func TestAuthRequestAndPKCE(t *testing.T) {
	m := oidctest.New()
	defer m.Close()
	p := newProvider(t, m)
	m.SignInAs(owner)
	txn, _ := NewTransactions(time.Minute, 10, nil).Begin("/")
	u, err := p.AuthURL(txn)
	if err != nil {
		t.Fatal(err)
	}
	q := func() url.Values { x, _ := url.Parse(u); return x.Query() }()
	if q.Get("scope") != "openid email" || q.Get("code_challenge_method") != "S256" || q.Get("access_type") != "" || q.Get("response_type") != "code" {
		t.Errorf("auth request = %v", q)
	}
	if strings.Contains(u, txn.Verifier) || strings.Contains(u, m.ClientSecret) {
		t.Error("verifier or client secret leaked into the browser URL")
	}
	// A stolen code is useless without the verifier.
	bad := txn
	bad.Verifier = strings.Repeat("x", 43)
	if _, err := p.Exchange(context.Background(), authorize(t, u), bad); ReasonOf(err) != ReasonExchangeFailed {
		t.Errorf("wrong verifier: %v", err)
	}
	// Codes are one-use.
	code := authorize(t, u)
	if _, err := p.Exchange(context.Background(), code, txn); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exchange(context.Background(), code, txn); ReasonOf(err) != ReasonExchangeFailed {
		t.Errorf("replayed code: %v", err)
	}
}

func TestProviderDownThenUp(t *testing.T) {
	m := oidctest.New()
	p := newProvider(t, m)
	m.Close()
	if _, err := p.AuthURL(Transaction{}); ReasonOf(err) != ReasonUnavailable {
		t.Errorf("err = %v, want unavailable", err)
	}
}

func TestTransactions(t *testing.T) {
	now := time.Now()
	s := NewTransactions(time.Minute, 2, func() time.Time { return now })
	a, browser := s.Begin("/a")
	if _, ok := s.Take(a.State, "another browser"); ok {
		t.Error("accepted another browser")
	}
	if _, ok := s.Take(a.State, browser); ok {
		t.Error("state survived a failed attempt")
	}
	b, browser := s.Begin("/b")
	if got, ok := s.Take(b.State, browser); !ok || got.Next != "/b" {
		t.Error("valid attempt refused")
	}
	if _, ok := s.Take(b.State, browser); ok {
		t.Error("replay accepted")
	}
	c, browser := s.Begin("/c")
	now = now.Add(time.Minute)
	if _, ok := s.Take(c.State, browser); ok {
		t.Error("expired attempt accepted")
	}
	if _, ok := s.Take("", ""); ok {
		t.Error("empty state accepted")
	}
	for range 5 {
		s.Begin("/")
		now = now.Add(time.Second)
	}
	if len(s.byKey) != 2 {
		t.Errorf("pending = %d, want the cap of 2", len(s.byKey))
	}
}
