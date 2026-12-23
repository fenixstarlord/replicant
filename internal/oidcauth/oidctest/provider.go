// Package oidctest is a local OpenID Connect provider for tests. It behaves
// like Google's endpoints as far as the code flow goes: one-use codes, S256
// PKCE, client authentication and RS256 ID tokens. Identities are synthetic.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"
)

// Identity is a synthetic Google account.
type Identity struct {
	Subject      string
	Email        string
	Unverified   bool
	HostedDomain string
}

type grant struct {
	id        Identity
	nonce     string
	challenge string
	redirect  string
}

// Provider is a running mock.
type Provider struct {
	*httptest.Server
	ClientID     string
	ClientSecret string

	key *rsa.PrivateKey

	mu       sync.Mutex
	current  Identity
	choices  []Identity
	mutate   func(claims map[string]any)
	badKey   bool
	codes    map[string]grant
	lastAuth url.Values
	lastForm url.Values
	nextCode int
}

// New starts a provider. Close it when done.
func New() *Provider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	p := &Provider{ClientID: "test-client", ClientSecret: "test-secret", key: key, codes: map[string]grant{}}
	m := http.NewServeMux()
	m.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	m.HandleFunc("GET /keys", p.keys)
	m.HandleFunc("GET /authorize", p.authorize)
	m.HandleFunc("POST /token", p.token)
	p.Server = httptest.NewServer(m)
	return p
}

// SignInAs sets the account the next authorization uses.
func (p *Provider) SignInAs(id Identity) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current = id
}

// Choices makes /authorize show an account chooser, for browser tests.
func (p *Provider) Choices(ids ...Identity) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.choices = ids
}

// Mutate edits the claims of every ID token issued from now on; nil resets.
func (p *Provider) Mutate(f func(claims map[string]any)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mutate = f
}

// ForgeSignature signs tokens with a key that is not published.
func (p *Provider) ForgeSignature(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.badKey = on
}

// LastAuthRequest returns the parameters of the last authorization request.
func (p *Provider) LastAuthRequest() url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastAuth
}

// LastTokenRequest returns the form of the last token request.
func (p *Provider) LastTokenRequest() url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastForm
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func (p *Provider) discovery(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
		"jwks_uri": p.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (p *Provider) keys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
		"n": b64(p.key.N.Bytes()), "e": b64(big.NewInt(int64(p.key.E)).Bytes())}}})
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAuth = q
	if q.Get("client_id") != p.ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	id := p.current
	if len(p.choices) > 0 {
		pick := q.Get("pick")
		if pick == "" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<h1>Mock Google: choose an account</h1>")
			for i, c := range p.choices {
				q.Set("pick", fmt.Sprint(i))
				fmt.Fprintf(w, `<p><a href="/authorize?%s">%s</a></p>`, html.EscapeString(q.Encode()), html.EscapeString(c.Email))
			}
			return
		}
		for i, c := range p.choices {
			if fmt.Sprint(i) == pick {
				id = c
			}
		}
	}
	p.nextCode++
	code := fmt.Sprintf("code-%d", p.nextCode)
	p.codes[code] = grant{id: id, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	u, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	u.RawQuery = url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	r.ParseForm() //nolint:errcheck
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastForm = r.PostForm
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != p.ClientID || secret != p.ClientSecret {
		writeJSON(w, 401, map[string]string{"error": "invalid_client"})
		return
	}
	code := r.PostForm.Get("code")
	g, ok := p.codes[code]
	delete(p.codes, code)
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || g.redirect != r.PostForm.Get("redirect_uri") || b64(sum[:]) != g.challenge {
		writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	now := time.Now()
	claims := map[string]any{"iss": p.URL, "aud": p.ClientID, "azp": p.ClientID, "sub": g.id.Subject, "email": g.id.Email,
		"email_verified": !g.id.Unverified, "nonce": g.nonce, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if g.id.HostedDomain != "" {
		claims["hd"] = g.id.HostedDomain
	}
	if p.mutate != nil {
		p.mutate(claims)
	}
	writeJSON(w, 200, map[string]any{"access_token": "mock", "token_type": "Bearer", "expires_in": 3600, "id_token": p.sign(claims)})
}

func (p *Provider) sign(claims map[string]any) string {
	key := p.key
	if p.badKey {
		key, _ = rsa.GenerateKey(rand.Reader, 2048)
	}
	body, _ := json.Marshal(claims)
	msg := b64([]byte(`{"alg":"RS256","kid":"k1","typ":"JWT"}`)) + "." + b64(body)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return msg + "." + b64(sig)
}
