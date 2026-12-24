package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/fenixstarlord/replicant/internal/emergency"
	"github.com/fenixstarlord/replicant/internal/store"
)

// Refused attempts allowed per window before the form locks. The count is
// for the account, not per address: behind a proxy every visitor shares one
// address, and forwarded addresses can be forged.
const (
	emergencyAttempts = 10
	emergencyWindow   = 15 * time.Minute
	totpStepSetting   = "emergency_totp_step"
)

func (s *Server) handleEmergencyForm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.renderEmergency(w, r, http.StatusOK, "")
}

func (s *Server) renderEmergency(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
	}
	s.render(w, r, "emergency", map[string]any{"Title": "Emergency access", "Error": msg, "Origin": s.cfg.SSO.Origin})
}

// handleEmergencyLogin works without Google and without the internet: it
// needs only the credentials file and the database.
func (s *Server) handleEmergencyLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	outcome, err := s.emergencyAttempt(r)
	switch {
	case err != nil || outcome == store.OutcomeFailed:
		// Says nothing about the credentials: an attempt that could not be
		// recorded, and so not counted, must not reveal whether it was right.
		w.Header().Set("Retry-After", "30")
		s.renderEmergency(w, r, http.StatusServiceUnavailable, "Replicant is busy, so the login could not be checked. Try again in half a minute with a new code.")
		return
	case outcome == store.OutcomeThrottled:
		w.Header().Set("Retry-After", strconv.Itoa(int(emergencyWindow.Seconds())))
		s.renderEmergency(w, r, http.StatusTooManyRequests, "Too many attempts. Wait 15 minutes, or unlock on the server.")
		return
	case outcome != store.OutcomeSuccess:
		s.renderEmergency(w, r, http.StatusUnauthorized, "Emergency login failed.")
		return
	}
	ttl := min(emergencyMax, s.cfg.SSO.SessionMax)
	if err := s.startSession(w, r, ttl, func(now time.Time) (string, error) {
		return s.store.CreateEmergencySession(r.Context(), ttl, now)
	}); err != nil {
		s.fail(w, r, err, "start session")
		return
	}
	http.Redirect(w, r, "/settings/owners", http.StatusSeeOther)
}

// emergencyAttempt checks, records and reports one attempt, one at a time:
// parallel guesses must each see the audit row of the one before, and cannot
// use a code twice. The error means the attempt could not be recorded.
func (s *Server) emergencyAttempt(r *http.Request) (outcome string, err error) {
	s.sso.emergencyMu.Lock()
	defer s.sso.emergencyMu.Unlock()
	outcome, detail := s.tryEmergency(r)
	var who Identity // a refused attempt is anonymous
	if outcome == store.OutcomeSuccess {
		who.Auth = "emergency"
	}
	err = s.audit(r, who, store.AuditEvent{Action: store.ActionEmergencyLogin, Outcome: outcome, Detail: detail})
	s.sso.alerts.emergency(s.log, outcome, s.cfg.SSO.Now())
	return outcome, err
}

// tryEmergency checks the credentials. The caller holds emergencyMu.
func (s *Server) tryEmergency(r *http.Request) (outcome, detail string) {
	ctx, now := r.Context(), s.cfg.SSO.Now()
	n, err := s.store.EmergencyFailures(ctx, now.Add(-emergencyWindow))
	if err != nil {
		s.log.Error("emergency throttle", "err", err)
		return store.OutcomeFailed, "internal"
	}
	if n >= emergencyAttempts {
		return store.OutcomeThrottled, ""
	}
	// Read on every attempt, so new credentials work without a restart.
	creds, err := emergency.Load(s.cfg.SSO.EmergencyFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.Error("emergency credentials", "err", err)
		}
		return store.OutcomeDenied, "not_configured"
	}
	v, err := s.store.GetSetting(ctx, totpStepSetting)
	if err != nil {
		return store.OutcomeFailed, "internal"
	}
	last, _ := strconv.ParseInt(v, 10, 64)
	step, ok := creds.Check(r.PostFormValue("password"), r.PostFormValue("code"), last, now)
	if !ok {
		return store.OutcomeDenied, "bad_credentials"
	}
	if err = s.store.SetSetting(ctx, totpStepSetting, strconv.FormatInt(step, 10)); err == nil {
		err = s.store.ResetEmergencyFailures(ctx)
	}
	if err != nil {
		s.log.Error("emergency login", "err", err)
		return store.OutcomeFailed, "internal"
	}
	return store.OutcomeSuccess, ""
}

// alerter posts emergency logins to a webhook. The JSON has a "text" field,
// which Slack-compatible receivers show as is.
type alerter struct {
	url       string
	client    *http.Client
	slots     chan struct{}
	throttled time.Time // guarded by emergencyMu
}

func newAlerter(url string) *alerter {
	return &alerter{url: url, slots: make(chan struct{}, 4), client: &http.Client{Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// emergency sends in the background: with the internet down, the login must
// not wait for it. The audit log has the event either way.
func (a *alerter) emergency(log *slog.Logger, outcome string, now time.Time) {
	if a.url == "" {
		return
	}
	if outcome == store.OutcomeThrottled {
		if now.Sub(a.throttled) < emergencyWindow {
			return
		}
		a.throttled = now
	}
	body, _ := json.Marshal(map[string]string{"app": "replicant", "event": store.ActionEmergencyLogin, "outcome": outcome,
		"time": now.UTC().Format(time.RFC3339), "text": "Replicant: emergency login " + outcome + " at " + now.UTC().Format(time.RFC3339)})
	select {
	case a.slots <- struct{}{}:
	default:
		log.Error("emergency alert dropped: earlier alerts are still being sent")
		return
	}
	go func() {
		defer func() { <-a.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
		if err != nil {
			log.Error("emergency alert: bad webhook URL") // the URL is a secret
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := a.client.Do(req)
		if err != nil {
			log.Error("emergency alert could not be delivered")
			return
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			log.Error("emergency alert refused", "status", resp.StatusCode)
		}
	}()
}
