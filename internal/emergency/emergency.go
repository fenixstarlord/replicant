// Package emergency holds the credentials of the one local break-glass
// account: an argon2id password hash and a TOTP secret, in a file of their
// own. They are kept out of the catalog database on purpose, because
// database backups can be downloaded from the web UI.
package emergency

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 TOTP as authenticator apps implement it
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// MinPasswordLength is enforced when the credentials are created.
const MinPasswordLength = 16

// Argon2id parameters for new hashes (RFC 9106's second recommendation).
const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 4
)

// Credentials is the content of the credentials file.
type Credentials struct {
	Version      int       `json:"version"`
	PasswordHash string    `json:"password_hash"`
	TOTPSecret   string    `json:"totp_secret"` // base32
	CreatedAt    time.Time `json:"created_at"`
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// New creates credentials for a password with a fresh TOTP secret.
func New(password string, now time.Time) (Credentials, error) {
	if len([]rune(password)) < MinPasswordLength {
		return Credentials{}, fmt.Errorf("the emergency password needs at least %d characters", MinPasswordLength)
	}
	salt, secret := make([]byte, 16), make([]byte, 20)
	rand.Read(salt)   //nolint:errcheck // never fails since Go 1.24
	rand.Read(secret) //nolint:errcheck
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, 32)
	return Credentials{
		Version: 1,
		PasswordHash: fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
			base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)),
		TOTPSecret: b32.EncodeToString(secret), CreatedAt: now.UTC(),
	}, nil
}

// Load reads and validates a credentials file. A missing file is reported as
// fs.ErrNotExist. Errors never include file content.
func Load(path string) (Credentials, error) {
	var c Credentials
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return Credentials{}, errors.New("emergency credentials file is not valid JSON")
	}
	if _, _, _, err := parseHash(c.PasswordHash); err != nil {
		return Credentials{}, err
	}
	if s, err := b32.DecodeString(c.TOTPSecret); err != nil || len(s) < 16 {
		return Credentials{}, errors.New("emergency credentials file has no usable TOTP secret")
	}
	return c, nil
}

// Save writes the file atomically, readable by the owner only.
func (c Credentials) Save(path string) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".emergency-*") // created 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type argonParams struct {
	time, memory uint32
	threads      uint8
}

func parseHash(s string) (p argonParams, salt, key []byte, err error) {
	bad := errors.New("emergency credentials file has no usable password hash")
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return p, nil, nil, bad
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil {
		return p, nil, nil, bad
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	key, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(key) < 16 || p.time == 0 || p.threads == 0 || p.memory > 1<<20 {
		return p, nil, nil, bad
	}
	return p, salt, key, nil
}

// Check verifies a password and TOTP code together, without telling which
// one was wrong. A code from time step lastStep or earlier has been used
// already and is refused. It returns the step to remember.
func (c Credentials) Check(password, code string, lastStep int64, now time.Time) (step int64, ok bool) {
	p, salt, key, err := parseHash(c.PasswordHash)
	if err != nil {
		return 0, false
	}
	got := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, uint32(len(key)))
	passOK := subtle.ConstantTimeCompare(got, key) == 1
	step, codeOK := c.matchTOTP(code, lastStep, now)
	return step, passOK && codeOK
}

// CheckTOTP verifies a code alone, to confirm enrolment.
func (c Credentials) CheckTOTP(code string, now time.Time) bool {
	_, ok := c.matchTOTP(code, 0, now)
	return ok
}

const totpPeriod = 30

func (c Credentials) matchTOTP(code string, lastStep int64, now time.Time) (int64, bool) {
	secret, err := b32.DecodeString(c.TOTPSecret)
	if err != nil {
		return 0, false
	}
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	cur := now.Unix() / totpPeriod
	for _, s := range []int64{cur, cur - 1, cur + 1} { // allow for clock drift
		if s > lastStep && subtle.ConstantTimeCompare([]byte(totp(secret, s)), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

// Code returns the TOTP code for a moment. Used by tests and enrolment.
func (c Credentials) Code(now time.Time) string {
	secret, _ := b32.DecodeString(c.TOTPSecret)
	return totp(secret, now.Unix()/totpPeriod)
}

// totp is RFC 6238 with SHA-1, 30 seconds and 6 digits.
func totp(secret []byte, step int64) string {
	mac := hmac.New(sha1.New, secret)
	binary.Write(mac, binary.BigEndian, uint64(step)) //nolint:errcheck // hash writes never fail
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000)
}

// EnrollmentURI is the otpauth:// link for an authenticator app.
func (c Credentials) EnrollmentURI(label string) string {
	v := url.Values{"secret": {c.TOTPSecret}, "issuer": {"Replicant"}}
	return "otpauth://totp/" + url.PathEscape("Replicant:"+label) + "?" + v.Encode()
}
