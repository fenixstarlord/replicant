package emergency

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const password = "correct horse battery staple"

func TestTOTPVectors(t *testing.T) {
	// RFC 6238 appendix B (SHA-1), truncated to 6 digits.
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 20000000000: "353130"} {
		if got := totp(secret, unix/totpPeriod); got != want {
			t.Errorf("totp(%d) = %s, want %s", unix, got, want)
		}
	}
}

func TestCredentials(t *testing.T) {
	now := time.Now()
	if _, err := New("too short", now); err == nil {
		t.Error("short password accepted")
	}
	c, err := New(password, now)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "emergency.json")
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode())
	}
	if raw, _ := os.ReadFile(p); strings.Contains(string(raw), password) {
		t.Error("plain password on disk")
	}
	c, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	step, ok := c.Check(password, c.Code(now), 0, now)
	if !ok {
		t.Fatal("valid credentials refused")
	}
	for name, try := range map[string]struct {
		pass, code string
		last       int64
		at         time.Time
	}{
		"wrong password": {"wrong horse battery staple", c.Code(now), 0, now},
		"wrong code":     {password, "abcdef", 0, now},
		"no code":        {password, "", 0, now},
		"replayed code":  {password, c.Code(now), step, now},
		"old code":       {password, c.Code(now), 0, now.Add(5 * time.Minute)},
	} {
		if _, ok := c.Check(try.pass, try.code, try.last, try.at); ok {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestLoadRejectsBrokenFiles(t *testing.T) {
	for _, body := range []string{"", "not json", "{}", `{"password_hash":"$argon2id$v=19$m=65536,t=3,p=4$AAAA$AAAA"}`, `{"password_hash":"hunter2","totp_secret":"AAAA"}`} {
		p := filepath.Join(t.TempDir(), "e.json")
		os.WriteFile(p, []byte(body), 0o600)
		if _, err := Load(p); err == nil {
			t.Errorf("accepted %q", body)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Error("error leaks file content")
		}
	}
}
