package web

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fenixstarlord/replicant/internal/oidcauth"
	"github.com/fenixstarlord/replicant/internal/store"
)

// auditActions names every audited route. Anything that changes state is
// audited; a write route missing here is still recorded, under its pattern,
// and TestEveryWriteRouteIsNamed fails.
var auditActions = map[string]string{
	"POST /api/scans":                               "scan.submit",
	"PUT /api/drive-profiles":                       "drive_profile.save",
	"POST /drives/{id}":                             "drive.edit",
	"POST /drives/{id}/rename":                      "drive.rename",
	"POST /drives/{id}/group":                       "drive.move",
	"POST /drives/groups":                           "group.create",
	"POST /drives/groups/{id}/delete":               "group.delete",
	"POST /settings/view":                           "settings.default_view",
	"POST /settings/address":                        "settings.address",
	"POST /settings/jobs":                           "server_scan.create",
	"POST /settings/jobs/{id}":                      "server_scan.edit",
	"POST /settings/jobs/{id}/run":                  "server_scan.run",
	"POST /settings/jobs/{id}/delete":               "server_scan.delete",
	"POST /settings/tokens":                         "api_key.create",
	"POST /settings/tokens/{id}/revoke":             "api_key.revoke",
	"POST /settings/upload":                         "scan.submit",
	"POST /settings/backup":                         "backup.create",
	"GET /settings/backup/{name}":                   "backup.download",
	"POST /settings/owners/invite":                  "owner.invite",
	"POST /settings/owners/invitations/{id}/revoke": "invitation.revoke",
	"POST /settings/owners/{user}/disable":          "owner.disable",
	"POST /settings/owners/{user}/enable":           "owner.enable",
	"POST /settings/owners/{user}/sign-out":         "owner.sign_out",
	"POST /settings/owners/emergency/sign-out":      "emergency.sign_out",
}

// Scan progress is reported every few seconds and has its own table.
var auditSkip = map[string]bool{"POST /api/activity": true, "PUT /api/activity/{id}": true}

type auditKeyType struct{}

// auditTarget lets a handler name what it created, e.g. ("scan", 12).
func auditTarget(r *http.Request, kind string, id int64) {
	if p, ok := r.Context().Value(auditKeyType{}).(*string); ok {
		*p = kind + ":" + strconv.FormatInt(id, 10)
	}
}

// routeTarget derives the target from the IDs in the path. Backup names are
// timestamps; everything else is a row ID.
func routeTarget(r *http.Request) string {
	kind := "item"
	switch p := r.Pattern; {
	case strings.Contains(p, "/groups/"):
		kind = string(taxonomyFrom(r))
	case strings.Contains(p, "/drives/"):
		kind = "drive"
	case strings.Contains(p, "/jobs/"):
		kind = "server_scan"
	case strings.Contains(p, "/tokens/"):
		kind = "token"
	case strings.Contains(p, "/invitations/"):
		kind = "invitation"
	case strings.Contains(p, "/backup/"):
		return "backup"
	}
	if u := r.PathValue("user"); u != "" {
		return "user:" + clip(u, 40)
	}
	if id := r.PathValue("id"); id != "" {
		if _, err := strconv.ParseInt(id, 10, 64); err == nil {
			return kind + ":" + id
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController and MaxBytesReader see through.
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// serveAudited runs a handler and records what it did, by whom.
func (s *Server) serveAudited(w http.ResponseWriter, r *http.Request, id Identity, next http.Handler) {
	action, named := auditActions[r.Pattern]
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if auditSkip[r.Pattern] || (read && !named) {
		next.ServeHTTP(w, r)
		return
	}
	if !named {
		action = r.Pattern
	}
	target := ""
	rec := &statusRecorder{ResponseWriter: w}
	r2 := r.WithContext(context.WithValue(r.Context(), auditKeyType{}, &target))
	next.ServeHTTP(rec, r2)
	if target == "" {
		target = routeTarget(r2)
	}
	outcome := store.OutcomeSuccess
	switch {
	case rec.status == http.StatusForbidden:
		outcome = store.OutcomeDenied
	case rec.status >= 400, strings.Contains(w.Header().Get("Location"), "err="):
		outcome = store.OutcomeFailed
	}
	s.audit(r, id, store.AuditEvent{Action: action, Outcome: outcome, Target: target})
}

// audit records an event and mirrors it to the server log. It does nothing
// with SSO off, where nobody is individually identified. The server log gets
// every event, the database only one of a run of repeated anonymous refusals.
func (s *Server) audit(r *http.Request, id Identity, e store.AuditEvent) error {
	if s.sso == nil {
		return nil
	}
	e.At, e.RequestID = s.cfg.SSO.Now(), rand.Text()
	switch {
	case id.UserID != "":
		e.ActorKind, e.ActorID = store.ActorUser, id.UserID
	case id.Auth == "emergency":
		e.ActorKind = store.ActorEmergency
	case id.Auth == "token":
		e.ActorKind, e.ActorID, e.ActorLabel = store.ActorMachine, fmt.Sprint(id.TokenID), id.TokenName
	case id.Auth == "session":
		e.ActorKind = store.ActorSharedPassword
	default:
		e.ActorKind = store.ActorAnonymous
	}
	var err error
	if !s.repeatedNoise(e) {
		// The event outlives a client that hung up.
		err = s.store.Audit(context.WithoutCancel(r.Context()), e)
	}
	log := s.log.Info
	if e.Outcome != store.OutcomeSuccess {
		log = s.log.Warn
	}
	log("audit", "request_id", e.RequestID, "actor_kind", e.ActorKind, "actor_id", e.ActorID, "action", e.Action,
		"outcome", e.Outcome, "target", e.Target, "detail", e.Detail)
	if err != nil {
		s.log.Error("audit write failed", "request_id", e.RequestID, "err", err)
	}
	return err
}

// noiseWindow is how often the same anonymous refusal is stored.
const noiseWindow = 10 * time.Minute

// repeatedNoise reports whether an event is an anonymous refusal like one
// stored a moment ago. Anyone who can reach the server can cause those, and
// storing each would bury real events and fill the disk. Refused emergency
// credentials are always stored, because the throttle counts them (and stops
// them), and so are refusals of a real Google account.
func (s *Server) repeatedNoise(e store.AuditEvent) bool {
	if e.ActorKind != store.ActorAnonymous || e.Outcome == store.OutcomeSuccess ||
		(e.Action == store.ActionEmergencyLogin && e.Outcome == store.OutcomeDenied) {
		return false
	}
	switch e.Detail {
	case "not_invited", "not_allowed", "address_of_other_owner", "disabled", string(oidcauth.ReasonWrongDomain), string(oidcauth.ReasonEmailUnverified):
		return false
	}
	key := e.Action + " " + e.Outcome + " " + e.Detail // a small fixed set
	s.sso.noiseMu.Lock()
	defer s.sso.noiseMu.Unlock()
	if last, ok := s.sso.noise[key]; ok && e.At.Sub(last) < noiseWindow {
		return true
	}
	s.sso.noise[key] = e.At
	return false
}
