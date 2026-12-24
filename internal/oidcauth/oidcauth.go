// Package oidcauth proves who signed in with an OpenID Connect provider
// (Google Workspace in practice). It knows nothing about Replicant: it takes
// a client configuration, runs the authorization code flow with S256 PKCE,
// and returns validated claims. Deciding whether that person may use the
// application is the caller's job.
package oidcauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// GoogleIssuer is Google's canonical issuer. Google may also send it without
// the scheme; identities are always stored under this form.
const GoogleIssuer = "https://accounts.google.com"

// Config describes one OAuth client.
type Config struct {
	Issuer       string // canonical issuer, used for discovery and as identity key
	ClientID     string
	ClientSecret string
	RedirectURL  string // exact registered callback
	HostedDomain string // approved Workspace domain; the hd claim must equal it

	HTTPClient *http.Client     // optional; default has a 10 s timeout
	Now        func() time.Time // optional; for tests
}

// Claims is a validated identity. Issuer and Subject together are the
// permanent key; Email is only what the account is called today.
type Claims struct {
	Issuer  string
	Subject string
	Email   string // lower case
}

// Reason is a short machine-readable failure code, safe to log.
type Reason string

// Reasons returned in Error.
const (
	ReasonUnavailable     Reason = "provider_unavailable"
	ReasonExchangeFailed  Reason = "exchange_failed"
	ReasonNoIDToken       Reason = "no_id_token"
	ReasonTokenRejected   Reason = "token_rejected" // signature, issuer, audience
	ReasonTokenExpired    Reason = "token_expired"
	ReasonNonce           Reason = "nonce_mismatch"
	ReasonAuthorizedParty Reason = "authorized_party_mismatch"
	ReasonNoSubject       Reason = "no_subject"
	ReasonEmailUnverified Reason = "email_unverified"
	ReasonWrongDomain     Reason = "wrong_domain"
)

// Error is a failed sign-in. It deliberately carries no provider response,
// code, or token, so it can be logged as is.
type Error struct{ Reason Reason }

func (e *Error) Error() string { return "oidc sign-in failed: " + string(e.Reason) }

func fail(r Reason) error { return &Error{Reason: r} }

// ReasonOf extracts the failure code from an error, or "" for others.
func ReasonOf(err error) Reason {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

// Provider runs sign-ins against one issuer. Discovery is lazy, so the
// application starts, and other login methods work, with the provider down.
type Provider struct {
	cfg Config

	mu   sync.Mutex
	disc *oidc.Provider
}

// New validates the configuration. It makes no network calls.
func New(cfg Config) (*Provider, error) {
	for name, v := range map[string]string{"issuer": cfg.Issuer, "client ID": cfg.ClientID, "client secret": cfg.ClientSecret,
		"redirect URL": cfg.RedirectURL, "hosted domain": cfg.HostedDomain} {
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("oidc: %s is required", name)
		}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Provider{cfg: cfg}, nil
}

// discover returns the provider metadata, fetching it once.
func (p *Provider) discover() (*oidc.Provider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disc != nil {
		return p.disc, nil
	}
	// Not the request's context: the key set outlives the request. The HTTP
	// client's timeout bounds it.
	d, err := oidc.NewProvider(oidc.ClientContext(context.Background(), p.cfg.HTTPClient), p.cfg.Issuer)
	if err != nil {
		return nil, fail(ReasonUnavailable)
	}
	p.disc = d
	return d, nil
}

func (p *Provider) oauth(d *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{ClientID: p.cfg.ClientID, ClientSecret: p.cfg.ClientSecret, RedirectURL: p.cfg.RedirectURL,
		Endpoint: d.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "email"}}
}

// AuthURL returns where to send the browser for a transaction.
func (p *Provider) AuthURL(t Transaction) (string, error) {
	d, err := p.discover()
	if err != nil {
		return "", err
	}
	return p.oauth(d).AuthCodeURL(t.State,
		oidc.Nonce(t.Nonce),
		oauth2.S256ChallengeOption(t.Verifier),
		oauth2.SetAuthURLParam("prompt", "select_account"),
		// Only narrows Google's account chooser. The hd claim is what counts.
		oauth2.SetAuthURLParam("hd", p.cfg.HostedDomain)), nil
}

// Exchange trades an authorization code for validated claims.
func (p *Provider) Exchange(ctx context.Context, code string, t Transaction) (Claims, error) {
	d, err := p.discover()
	if err != nil {
		return Claims{}, err
	}
	ctx = oidc.ClientContext(ctx, p.cfg.HTTPClient)
	tok, err := p.oauth(d).Exchange(ctx, code, oauth2.VerifierOption(t.Verifier))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && re.Response != nil && re.Response.StatusCode < 500 {
			return Claims{}, fail(ReasonExchangeFailed)
		}
		return Claims{}, fail(ReasonUnavailable)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Claims{}, fail(ReasonNoIDToken)
	}
	return p.verify(ctx, d, raw, t.Nonce)
}

func (p *Provider) verify(ctx context.Context, d *oidc.Provider, raw, nonce string) (Claims, error) {
	// Signature, issuer, audience and expiry are checked by the library.
	idt, err := d.Verifier(&oidc.Config{ClientID: p.cfg.ClientID, SupportedSigningAlgs: []string{oidc.RS256}, Now: p.cfg.Now}).Verify(ctx, raw)
	if err != nil {
		var exp *oidc.TokenExpiredError
		if errors.As(err, &exp) {
			return Claims{}, fail(ReasonTokenExpired)
		}
		return Claims{}, fail(ReasonTokenRejected)
	}
	if nonce == "" || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 {
		return Claims{}, fail(ReasonNonce)
	}
	var c struct {
		AuthorizedParty string `json:"azp"`
		Email           string `json:"email"`
		EmailVerified   bool   `json:"email_verified"`
		HostedDomain    string `json:"hd"`
	}
	if err := idt.Claims(&c); err != nil {
		return Claims{}, fail(ReasonTokenRejected)
	}
	switch {
	// azp must name this client whenever present, and must be present when
	// the token has other audiences.
	case c.AuthorizedParty != "" && c.AuthorizedParty != p.cfg.ClientID,
		c.AuthorizedParty == "" && slices.ContainsFunc(idt.Audience, func(a string) bool { return a != p.cfg.ClientID }):
		return Claims{}, fail(ReasonAuthorizedParty)
	case idt.Subject == "":
		return Claims{}, fail(ReasonNoSubject)
	case c.HostedDomain != p.cfg.HostedDomain:
		return Claims{}, fail(ReasonWrongDomain)
	case c.Email == "" || !c.EmailVerified:
		return Claims{}, fail(ReasonEmailUnverified)
	}
	return Claims{Issuer: p.cfg.Issuer, Subject: idt.Subject, Email: strings.ToLower(c.Email)}, nil
}

// Transaction is one login attempt between the redirect to the provider and
// the callback.
type Transaction struct {
	State    string
	Nonce    string
	Verifier string
	Next     string // local path to return to; validated by the caller

	browser string
	expires time.Time
}

// Transactions holds login attempts in memory. Each is short-lived, bound to
// the browser that started it, and usable once. A restart drops them, which
// costs a user one extra click.
type Transactions struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu    sync.Mutex
	byKey map[string]Transaction
}

// NewTransactions returns a store. now may be nil.
func NewTransactions(ttl time.Duration, maxPending int, now func() time.Time) *Transactions {
	if now == nil {
		now = time.Now
	}
	return &Transactions{ttl: ttl, max: maxPending, now: now, byKey: map[string]Transaction{}}
}

// Begin starts an attempt. The caller sets browser as a cookie and must
// present it again to Take.
func (s *Transactions) Begin(next string) (t Transaction, browser string) {
	t = Transaction{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(),
		Next: strings.Clone(next), // may be a slice of a much larger request line

		browser: random(), expires: s.now().Add(s.ttl)}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	oldest := ""
	for k, v := range s.byKey {
		if !now.Before(v.expires) {
			delete(s.byKey, k)
		} else if oldest == "" || v.expires.Before(s.byKey[oldest].expires) {
			oldest = k
		}
	}
	if len(s.byKey) >= s.max {
		delete(s.byKey, oldest)
	}
	s.byKey[t.State] = t
	return t, t.browser
}

// Take consumes the attempt for state. It fails if the attempt is unknown,
// already used, expired, or was started by another browser; in every case
// the state cannot be tried again.
func (s *Transactions) Take(state, browser string) (Transaction, bool) {
	s.mu.Lock()
	t, ok := s.byKey[state]
	delete(s.byKey, state)
	s.mu.Unlock()
	if !ok || !s.now().Before(t.expires) || subtle.ConstantTimeCompare([]byte(t.browser), []byte(browser)) != 1 {
		return Transaction{}, false
	}
	return t, true
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b) //nolint:errcheck // never fails since Go 1.24
	return base64.RawURLEncoding.EncodeToString(b)
}
