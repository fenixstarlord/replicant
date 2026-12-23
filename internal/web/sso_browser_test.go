//go:build browser

package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/fenixstarlord/replicant/internal/oidcauth"
	"github.com/fenixstarlord/replicant/internal/oidcauth/oidctest"
)

// TestSSOInBrowser drives the sign-in flow in Chromium against the mock
// provider. It needs node with playwright:
//
//	go test -tags browser -run Browser ./internal/web
//
// Set SCREENSHOTS to a folder to keep pictures of each page.
func TestSSOInBrowser(t *testing.T) {
	e := newSSOEnv(t, SSOEnforced)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /test/code", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, e.creds.Code(time.Now())) })
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.s.ServeHTTP(w, r) }))
	tls := httptest.NewTLSServer(mux) // stands in for the reverse proxy
	defer tls.Close()
	plain := httptest.NewServer(mux) // the container port, as seen through an SSH tunnel
	defer plain.Close()

	u, _ := url.Parse(tls.URL)
	origin := "https://localhost:" + u.Port()
	p, err := oidcauth.New(oidcauth.Config{Issuer: e.idp.URL, ClientID: e.idp.ClientID, ClientSecret: e.idp.ClientSecret,
		RedirectURL: origin + CallbackPath, HostedDomain: testDomain})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.SSO.Origin, e.cfg.SSO.Provider, e.cfg.SSO.Now = origin, p, time.Now
	e.restart()
	e.invite("ana")
	e.idp.Choices(account("ana"), account("sam"), oidctest.Identity{Subject: "g", Email: "ana@gmail.com"})

	cmd := exec.Command("node", "testdata/sso_browser.js")
	pu, _ := url.Parse(plain.URL)
	cmd.Env = append(os.Environ(), "ORIGIN="+origin, "TUNNEL=http://localhost:"+pu.Port(), "EMERGENCY_PASSWORD="+emergencyPassword)
	out, err := cmd.CombinedOutput()
	t.Log(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
}
