package main

import (
	"bufio"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fenixstarlord/replicant/internal/emergency"
	"github.com/fenixstarlord/replicant/internal/store"
	"github.com/fenixstarlord/replicant/internal/web"
)

func ssoEnv(t *testing.T) map[string]string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(f, []byte("s3cr3t-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{"REPLICANT_SSO": "enforced", "REPLICANT_SSO_URL": "https://replicant.example.com", "REPLICANT_SSO_DOMAIN": "Example.com",
		"REPLICANT_GOOGLE_CLIENT_ID": "id", "REPLICANT_GOOGLE_CLIENT_SECRET_FILE": f,
		"REPLICANT_GOOGLE_ALLOWED_EMAILS": " Ana@example.com:Ana B , ben@example.com,"}
}

func TestLoadSSO(t *testing.T) {
	cfg, err := loadSSO(func(string) string { return "" })
	if cfg != nil || err != nil {
		t.Fatalf("SSO must be off by default: %v %v", cfg, err)
	}
	env := ssoEnv(t)
	cfg, err = loadSSO(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != web.SSOEnforced || cfg.Domain != "example.com" || cfg.MaxUsers != 3 || cfg.SessionIdle != 12*time.Hour || cfg.SessionMax != 168*time.Hour {
		t.Errorf("cfg = %+v", cfg)
	}

	want := map[string]string{"ana@example.com": "Ana B", "ben@example.com": ""}
	if cfg.Access.Invitations || !maps.Equal(cfg.Access.Allowed, want) {
		t.Errorf("access = %+v", cfg.Access)
	}
	if a, err := loadAccess(func(string) string { return "" }, "example.com"); err != nil || a.Invitations || a.Permits("ana@example.com") {
		t.Errorf("no settings must mean an empty allowlist: %+v %v", a, err)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	os.WriteFile(empty, nil, 0o600)
	for name, change := range map[string][2]string{
		"typo in mode":       {"REPLICANT_SSO", "enforce"},
		"wrong case":         {"REPLICANT_SSO", "ON"},
		"no url":             {"REPLICANT_SSO_URL", ""},
		"plain http":         {"REPLICANT_SSO_URL", "http://replicant.example.com"},
		"trailing slash":     {"REPLICANT_SSO_URL", "https://replicant.example.com/"},
		"path":               {"REPLICANT_SSO_URL", "https://replicant.example.com/app"},
		"no domain":          {"REPLICANT_SSO_DOMAIN", ""},
		"no client":          {"REPLICANT_GOOGLE_CLIENT_ID", ""},
		"no secret file":     {"REPLICANT_GOOGLE_CLIENT_SECRET_FILE", ""},
		"missing secret":     {"REPLICANT_GOOGLE_CLIENT_SECRET_FILE", "/nonexistent"},
		"empty secret":       {"REPLICANT_GOOGLE_CLIENT_SECRET_FILE", empty},
		"secret in env":      {"REPLICANT_GOOGLE_CLIENT_SECRET", "s3cr3t-value"},
		"bad duration":       {"REPLICANT_SESSION_IDLE", "12"},
		"idle over max":      {"REPLICANT_SESSION_IDLE", "200h"},
		"endless session":    {"REPLICANT_SESSION_MAX", "9000h"},
		"typo in access":     {"REPLICANT_GOOGLE_ACCESS_MODE", "allow"},
		"list and invites":   {"REPLICANT_GOOGLE_ACCESS_MODE", "invitation"},
		"other domain":       {"REPLICANT_GOOGLE_ALLOWED_EMAILS", "ana@other.example:Ana"},
		"wildcard":           {"REPLICANT_GOOGLE_ALLOWED_EMAILS", "@example.com"},
		"wrong separator":    {"REPLICANT_GOOGLE_ALLOWED_EMAILS", "ana@example.com:Ana;ben@example.com:Ben;cat"},
		"listed twice":       {"REPLICANT_GOOGLE_ALLOWED_EMAILS", "ana@example.com:Ana,Ana@Example.com:B"},
		"over the limit":     {"REPLICANT_GOOGLE_ALLOWED_EMAILS", "a@example.com,b@example.com,c@example.com,d@example.com"},
		"no seats":           {"REPLICANT_SSO_MAX_OWNERS", "0"},
		"missing alert file": {"REPLICANT_ALERT_WEBHOOK_FILE", "/nonexistent"},
		"alert is not a URL": {"REPLICANT_ALERT_WEBHOOK_FILE", env["REPLICANT_GOOGLE_CLIENT_SECRET_FILE"]},
	} {
		_, err := loadSSO(func(k string) string {
			if k == change[0] {
				return change[1]
			}
			return env[k]
		})
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: error leaks the secret: %v", name, err)
		}
	}
}

func TestEnforcedNeedsEmergencyAccess(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	file := filepath.Join(t.TempDir(), "emergency.json")
	cfg := &web.SSOConfig{Mode: web.SSOEnforced, EmergencyFile: file}
	if err := checkSSOReady(t.Context(), st, cfg, log); err == nil || !strings.Contains(err.Error(), "emergency init") {
		t.Errorf("enforced without emergency credentials: %v", err)
	}
	cfg.Mode = web.SSOOptional
	if err := checkSSOReady(t.Context(), st, cfg, log); err != nil {
		t.Errorf("optional: %v", err)
	}
}

func TestInitEmergency(t *testing.T) {
	const pass = "a long enough password"
	path := filepath.Join(t.TempDir(), "emergency.json")
	run := func(second string, code func(secret string) string) error {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan error, 1)
		go func() { err := initEmergency(inR, outW, path); outW.Close(); inR.Close(); done <- err }()
		go func() {
			io.WriteString(inW, pass+"\n"+second+"\n") //nolint:errcheck
		}()
		sc := bufio.NewScanner(outR)
		re := regexp.MustCompile(`secret\s+([A-Z2-7]+)`)
		for sc.Scan() {
			if m := re.FindStringSubmatch(sc.Text()); m != nil {
				go io.WriteString(inW, code(m[1])+"\n") //nolint:errcheck
			}
			if strings.Contains(sc.Text(), pass) {
				t.Error("password echoed")
			}
		}
		return <-done
	}
	good := func(secret string) string { return emergency.Credentials{TOTPSecret: secret}.Code(time.Now()) }
	if err := run("something else entirely", good); err == nil {
		t.Error("mismatched passwords accepted")
	}
	if err := run(pass, func(string) string { return "nope" }); err == nil {
		t.Error("unconfirmed authenticator accepted")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("credentials written after a failed init")
	}
	if err := run(pass, good); err != nil {
		t.Fatal(err)
	}
	c, err := emergency.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Check(pass, c.Code(time.Now()), 0, time.Now()); !ok {
		t.Error("saved credentials do not work")
	}
}
