package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/fenixstarlord/replicant/internal/emergency"
	"github.com/fenixstarlord/replicant/internal/oidcauth"
	"github.com/fenixstarlord/replicant/internal/store"
	"github.com/fenixstarlord/replicant/internal/web"
)

const (
	defaultMaxOwners   = 3
	defaultSessionIdle = 12 * time.Hour
	defaultSessionMax  = 7 * 24 * time.Hour
	maxSessionMax      = 30 * 24 * time.Hour
)

// loadSSO reads the REPLICANT_SSO_* environment. It returns nil when SSO is
// off, which is the default, and refuses anything half configured: a typo
// must not quietly leave the shared password as the only gate.
func loadSSO(getenv func(string) string) (*web.SSOConfig, error) {
	mode := web.SSOMode(getenv("REPLICANT_SSO"))
	switch mode {
	case "", "off":
		return nil, nil
	case web.SSOOptional, web.SSOEnforced:
	default:
		return nil, fmt.Errorf("REPLICANT_SSO must be off, optional or enforced, got %q", mode)
	}
	if getenv("REPLICANT_GOOGLE_CLIENT_SECRET") != "" {
		return nil, errors.New("put the Google client secret in a file and set REPLICANT_GOOGLE_CLIENT_SECRET_FILE; it is not read from the environment")
	}
	need := func(key string) (string, error) {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("REPLICANT_SSO=%s needs %s", mode, key)
	}
	origin, err1 := need("REPLICANT_SSO_URL")
	domain, err2 := need("REPLICANT_SSO_DOMAIN")
	clientID, err3 := need("REPLICANT_GOOGLE_CLIENT_ID")
	secretFile, err4 := need("REPLICANT_GOOGLE_CLIENT_SECRET_FILE")
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		return nil, err
	}
	if err := checkOrigin(origin); err != nil {
		return nil, err
	}
	secret, err := readSecret("REPLICANT_GOOGLE_CLIENT_SECRET_FILE", secretFile)
	if err != nil {
		return nil, err
	}
	alertURL := ""
	if f := getenv("REPLICANT_ALERT_WEBHOOK_FILE"); f != "" {
		if alertURL, err = readSecret("REPLICANT_ALERT_WEBHOOK_FILE", f); err != nil {
			return nil, err
		}
		if u, err := url.Parse(alertURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, errors.New("REPLICANT_ALERT_WEBHOOK_FILE does not contain an http(s) URL")
		}
	}
	idle, err1 := duration(getenv, "REPLICANT_SESSION_IDLE", defaultSessionIdle)
	limit, err2 := duration(getenv, "REPLICANT_SESSION_MAX", defaultSessionMax)
	owners, err3 := maxOwners(getenv)
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	if idle < time.Minute || limit < idle || limit > maxSessionMax {
		return nil, fmt.Errorf("session limits must satisfy 1m <= REPLICANT_SESSION_IDLE (%s) <= REPLICANT_SESSION_MAX (%s) <= %s", idle, limit, maxSessionMax)
	}
	domain = strings.ToLower(domain)
	access, err := loadAccess(getenv, domain)
	if err != nil {
		return nil, err
	}
	if len(access.Allowed) > owners {
		return nil, fmt.Errorf("REPLICANT_GOOGLE_ALLOWED_EMAILS has %d addresses, more than REPLICANT_SSO_MAX_OWNERS (%d)", len(access.Allowed), owners)
	}
	p, err := oidcauth.New(oidcauth.Config{Issuer: oidcauth.GoogleIssuer, ClientID: clientID, ClientSecret: secret,
		RedirectURL: origin + web.CallbackPath, HostedDomain: domain})
	if err != nil {
		return nil, err
	}
	return &web.SSOConfig{Mode: mode, Origin: origin, Provider: p, Domain: domain, MaxUsers: owners, Access: access, SessionIdle: idle, SessionMax: limit,
		EmergencyFile: emergencyFile(getenv), AlertURL: alertURL}, nil
}

// loadAccess reads who may sign in. The default is a fixed allowlist, and an
// empty one lets nobody in. Invitations are a separate mode, not an
// exception to the list.
func loadAccess(getenv func(string) string, domain string) (store.Access, error) {
	list := strings.TrimSpace(getenv("REPLICANT_GOOGLE_ALLOWED_EMAILS"))
	switch mode := getenv("REPLICANT_GOOGLE_ACCESS_MODE"); mode {
	case "", "allowlist":
	case "invitation":
		if list != "" {
			return store.Access{}, errors.New("REPLICANT_GOOGLE_ALLOWED_EMAILS is not used with REPLICANT_GOOGLE_ACCESS_MODE=invitation; remove one of them")
		}
		return store.Access{Invitations: true}, nil
	default:
		return store.Access{}, fmt.Errorf("REPLICANT_GOOGLE_ACCESS_MODE must be allowlist or invitation, got %q", mode)
	}
	allowed := map[string]string{}
	for i, item := range strings.Split(list, ",") {
		if strings.TrimSpace(item) == "" {
			continue // also a trailing comma
		}
		addr, name, _ := strings.Cut(item, ":")
		email, err := store.NormalizeEmail(addr, domain)
		if err == nil && strings.ContainsAny(name, "@;") { // a wrong separator must not hide an entry
			err = errors.New("the display name contains another address")
		}
		if err != nil {
			return store.Access{}, fmt.Errorf("REPLICANT_GOOGLE_ALLOWED_EMAILS, entry %d: %w; write address:Display Name, separated by commas", i+1, err)
		}
		if _, dup := allowed[email]; dup {
			return store.Access{}, fmt.Errorf("REPLICANT_GOOGLE_ALLOWED_EMAILS, entry %d: address listed twice", i+1)
		}
		allowed[email] = strings.TrimSpace(name)
	}
	return store.Access{Allowed: allowed}, nil
}

func checkOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || origin != u.Scheme+"://"+u.Host || strings.ToLower(origin) != origin {
		return fmt.Errorf("REPLICANT_SSO_URL must be a bare lower-case origin such as https://replicant.example.com (no path or trailing slash), got %q", origin)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname()+":0")) {
		return fmt.Errorf("REPLICANT_SSO_URL must start with https:// (http is only for localhost), got %q", origin)
	}
	return nil
}

// readSecret reads a one-line secret. Errors name the variable, not the value.
func readSecret(key, path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w (this process runs as uid %d)", key, err, os.Getuid())
	}
	v := strings.TrimSpace(string(raw))
	if v == "" || strings.ContainsAny(v, "\r\n") {
		return "", fmt.Errorf("%s: the file must hold exactly one line", key)
	}
	return v, nil
}

func duration(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: use a duration such as 12h or 30m, got %q", key, v)
	}
	return d, nil
}

func maxOwners(getenv func(string) string) (int, error) {
	v := getenv("REPLICANT_SSO_MAX_OWNERS")
	if v == "" {
		return defaultMaxOwners, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("REPLICANT_SSO_MAX_OWNERS must be a positive number, got %q", v)
	}
	return n, nil
}

func emergencyFile(getenv func(string) string) string {
	if v := getenv("REPLICANT_EMERGENCY_FILE"); v != "" {
		return v
	}
	return filepath.Join(dataDir(), "emergency.json")
}

// checkSSOReady refuses to enforce SSO without working emergency access, and
// warns about anything else that would lock people out.
func checkSSOReady(ctx context.Context, st *store.Store, cfg *web.SSOConfig, log *slog.Logger) error {
	if _, err := emergency.Load(cfg.EmergencyFile); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = errors.New("no emergency credentials; create them with `replicant-server emergency init`")
		}
		if cfg.Mode == web.SSOEnforced {
			return fmt.Errorf("REPLICANT_SSO=enforced: %w", err)
		}
		log.Warn("emergency access is not available", "err", err)
	}
	active, pending, unlisted, err := seats(ctx, st, cfg.Access)
	if err != nil {
		return err
	}
	access := "allowlist"
	switch {
	case cfg.Access.Invitations:
		access = "invitation"
		if active+pending == 0 {
			log.Warn("nobody can sign in with Google yet; run `replicant-server owner invite <email>`")
		}
	case len(cfg.Access.Allowed) == 0:
		log.Warn("REPLICANT_GOOGLE_ALLOWED_EMAILS is empty: nobody can sign in with Google")
	}
	if unlisted > 0 {
		log.Warn("some active owners are not on the allowlist and cannot sign in; disable them and review their API keys (`replicant-server owner list`)", "count", unlisted)
	}
	if cfg.AlertURL == "" {
		log.Warn("REPLICANT_ALERT_WEBHOOK_FILE is not set: emergency logins are only in the audit log")
	}
	log.Info("individual sign-in is on", "mode", cfg.Mode, "url", cfg.Origin, "callback", cfg.Origin+web.CallbackPath,
		"domain", cfg.Domain, "access", access, "allowed", len(cfg.Access.Allowed), "owners", active, "invitations", pending)
	return nil
}

func seats(ctx context.Context, st *store.Store, access store.Access) (active, pending, unlisted int, err error) {
	users, err := st.ListUsers(ctx, time.Now())
	if err != nil {
		return 0, 0, 0, err
	}
	for _, u := range users {
		if u.Active() {
			active++
			if !access.Permits(u.Email) {
				unlisted++
			}
		}
	}
	inv, err := st.ListInvitations(ctx, time.Now())
	return active, len(inv), unlisted, err
}

// auditHost records a command run on the server. Whoever ran it had shell
// access to the host; Replicant cannot tell which administrator it was.
func auditHost(ctx context.Context, st *store.Store, action, target string) error {
	return st.Audit(ctx, store.AuditEvent{At: time.Now(), RequestID: rand.Text(), ActorKind: store.ActorHost, Action: action,
		Outcome: store.OutcomeSuccess, Target: target})
}

// withStore runs a command against the database.
func withStore(f func(cmd *cobra.Command, st *store.Store, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		st, err := openStore()
		if err != nil {
			return err
		}
		defer st.Close()
		return f(cmd, st, args)
	}
}

func newOwnerCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "owner", Short: "Manage who may sign in with Google"}
	var name string
	domain := func() (string, error) {
		if d := strings.TrimSpace(os.Getenv("REPLICANT_SSO_DOMAIN")); d != "" {
			return d, nil
		}
		return "", errors.New("set REPLICANT_SSO_DOMAIN to the approved Workspace domain")
	}
	invite := &cobra.Command{
		Use: "invite <email>", Short: "Let one Google Workspace account become an owner (valid 7 days, once; invitation mode only)", Args: cobra.ExactArgs(1),
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, args []string) error {
			d, err := domain()
			if err != nil {
				return err
			}
			if access, err := loadAccess(os.Getenv, d); err != nil {
				return err
			} else if !access.Invitations {
				return errors.New("access is a fixed list: add the address to REPLICANT_GOOGLE_ALLOWED_EMAILS and restart (invitations need REPLICANT_GOOGLE_ACCESS_MODE=invitation)")
			}
			limit, err := maxOwners(os.Getenv)
			if err != nil {
				return err
			}
			id, err := st.Invite(cmd.Context(), args[0], name, d, "host", limit, time.Now())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "invitation %d created for %s; it can be used once in the next 7 days\n", id, args[0])
			return auditHost(cmd.Context(), st, "owner.invite", fmt.Sprintf("invitation:%d", id))
		}),
	}
	invite.Flags().StringVar(&name, "name", "", "display name")
	cmd.AddCommand(invite)
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List owners, allowed addresses and pending invitations", Args: cobra.NoArgs,
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, _ []string) error {
			users, err := st.ListUsers(cmd.Context(), time.Now())
			if err != nil {
				return err
			}
			inv, err := st.ListInvitations(cmd.Context(), time.Now())
			if err != nil {
				return err
			}
			// Listing works before SSO is configured, so no domain is fine.
			access := store.Access{Invitations: true}
			if d, err := domain(); err == nil {
				if access, err = loadAccess(os.Getenv, d); err != nil {
					return err
				}
			}
			waiting := maps.Clone(access.Allowed)
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tEMAIL\tSTATUS\tSESSIONS")
			for _, u := range users {
				status := "active"
				if !u.Active() {
					status = "disabled"
				} else if !access.Permits(u.Email) {
					status = "not on the allowlist"
				}
				delete(waiting, u.Email)
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", u.ID, u.Name, u.Email, status, u.Sessions)
			}
			for _, email := range slices.Sorted(maps.Keys(waiting)) {
				fmt.Fprintf(w, "-\t%s\t%s\tallowed, not signed in yet\t\n", waiting[email], email)
			}
			for _, i := range inv {
				status := "invited until " + i.ExpiresAt.Local().Format("2006-01-02 15:04")
				if i.UserID != "" {
					status = "relink of " + i.UserID + ", " + status
				}
				fmt.Fprintf(w, "invitation %d\t%s\t%s\t%s\t\n", i.ID, i.Name, i.Email, status)
			}
			return w.Flush()
		}),
	})
	cmd.AddCommand(&cobra.Command{
		Use: "disable <owner-id>", Short: "Withdraw access and end all sessions at once", Args: cobra.ExactArgs(1),
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, args []string) error {
			if err := st.DisableUser(cmd.Context(), args[0], time.Now()); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "disabled; all sessions ended")
			keys, err := st.TokensCreatedBy(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			for _, k := range keys {
				fmt.Fprintf(cmd.OutOrStdout(), "still valid: API key %d (%s), created by this owner; revoke with `replicant-server token revoke %d`\n", k.ID, k.Name, k.ID)
			}
			return auditHost(cmd.Context(), st, "owner.disable", "user:"+args[0])
		}),
	})
	cmd.AddCommand(&cobra.Command{
		Use: "enable <owner-id>", Short: "Restore access for a disabled owner", Args: cobra.ExactArgs(1),
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, args []string) error {
			limit, err := maxOwners(os.Getenv)
			if err != nil {
				return err
			}
			if os.Getenv("REPLICANT_GOOGLE_ACCESS_MODE") != "invitation" {
				limit = math.MaxInt // the allowlist is the limit
			}
			if err := st.EnableUser(cmd.Context(), args[0], limit, time.Now()); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "enabled; they need to sign in again")
			return auditHost(cmd.Context(), st, "owner.enable", "user:"+args[0])
		}),
	})
	signOut := &cobra.Command{
		Use: "sign-out <owner-id>|--all", Short: "End every session of an owner, or of everyone", Args: cobra.MaximumNArgs(1),
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, args []string) error {
			all, _ := cmd.Flags().GetBool("all")
			if all == (len(args) == 1) {
				return errors.New("name one owner, or use --all")
			}
			var n int64
			var err error
			target := "everyone"
			if all {
				n, err = st.RevokeAllSessions(cmd.Context(), time.Now())
			} else {
				target = "user:" + args[0]
				n, err = st.RevokeUserSessions(cmd.Context(), args[0], time.Now())
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%d session(s) ended\n", n)
			return auditHost(cmd.Context(), st, "owner.sign_out", target)
		}),
	}
	cmd.AddCommand(signOut)
	signOut.Flags().Bool("all", false, "everyone, emergency sessions included")
	cmd.AddCommand(&cobra.Command{
		Use: "revoke-invite <invitation-id>", Short: "Withdraw a pending invitation", Args: cobra.ExactArgs(1),
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invitation id must be a number: %w", err)
			}
			if err := st.RevokeInvitation(cmd.Context(), id, time.Now()); err != nil {
				return fmt.Errorf("no pending invitation %d", id)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "revoked")
			return auditHost(cmd.Context(), st, "invitation.revoke", fmt.Sprintf("invitation:%d", id))
		}),
	})
	cmd.AddCommand(&cobra.Command{
		Use: "relink <owner-id> <email>", Short: "Let a recreated Google account take over an owner's existing identity", Args: cobra.ExactArgs(2),
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, args []string) error {
			d, err := domain()
			if err != nil {
				return err
			}
			id, err := st.Relink(cmd.Context(), args[0], args[1], d, "host", time.Now())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "invitation %d created: the next sign-in as %s replaces the Google account of %s\n", id, args[1], args[0])
			if access, err := loadAccess(os.Getenv, d); err == nil && !access.Permits(args[1]) {
				fmt.Fprintln(cmd.OutOrStdout(), "that address is not on the allowlist yet; add it to REPLICANT_GOOGLE_ALLOWED_EMAILS and restart")
			}
			return auditHost(cmd.Context(), st, "owner.relink", "user:"+args[0])
		}),
	})
	return cmd
}

func newEmergencyCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "emergency", Short: "Manage the local emergency account"}
	var replace bool
	initCmd := &cobra.Command{
		Use: "init", Short: "Set the emergency password and authenticator", Args: cobra.NoArgs,
		Long: "Asks for a password, shows an authenticator secret once, and checks a code before writing the\n" +
			"credentials file (REPLICANT_EMERGENCY_FILE, default emergency.json in the data directory).\n" +
			"With --replace, the old password, authenticator and emergency sessions stop working.",
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, _ []string) error {
			path := emergencyFile(os.Getenv)
			if _, err := os.Stat(path); err == nil && !replace {
				return fmt.Errorf("%s exists; use --replace to set new credentials", path)
			}
			if err := initEmergency(cmd.InOrStdin(), cmd.ErrOrStderr(), path); err != nil {
				return err
			}
			if _, err := st.RevokeEmergencySessions(cmd.Context(), time.Now()); err != nil {
				return err
			}
			if err := st.ResetEmergencyFailures(cmd.Context()); err != nil {
				return err
			}
			return auditHost(cmd.Context(), st, "emergency.credentials", "")
		}),
	}
	initCmd.Flags().BoolVar(&replace, "replace", false, "replace existing credentials")
	cmd.AddCommand(initCmd)
	cmd.AddCommand(&cobra.Command{
		Use: "unlock", Short: "Clear the lockout after too many failed attempts", Args: cobra.NoArgs,
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, _ []string) error {
			if err := st.ResetEmergencyFailures(cmd.Context()); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "unlocked")
			return auditHost(cmd.Context(), st, "emergency.unlock", "")
		}),
	})
	return cmd
}

// initEmergency prompts for the credentials and writes them once the
// authenticator is known to work.
func initEmergency(in io.Reader, out io.Writer, path string) error {
	lines := bufio.NewReader(in)
	read := func(prompt string, hide bool) (string, error) {
		fmt.Fprint(out, prompt)
		if f, ok := in.(*os.File); ok && hide && term.IsTerminal(int(f.Fd())) {
			b, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(out)
			return string(b), err
		}
		s, err := lines.ReadString('\n')
		if err != nil && s == "" {
			return "", err
		}
		return strings.TrimRight(s, "\r\n"), nil
	}
	pass, err := read(fmt.Sprintf("Emergency password (%d characters or more): ", emergency.MinPasswordLength), true)
	if err != nil {
		return err
	}
	creds, err := emergency.New(pass, time.Now())
	if err != nil {
		return err
	}
	again, err := read("Repeat it: ", true)
	if err != nil {
		return err
	}
	if again != pass {
		return errors.New("the passwords do not match")
	}
	fmt.Fprintf(out, "\nAdd this to the authenticator of BOTH administrators now. It is not shown again.\n\n  secret  %s\n  link    %s\n\n",
		creds.TOTPSecret, creds.EnrollmentURI("emergency"))
	code, err := read("Current 6-digit code: ", false)
	if err != nil {
		return err
	}
	if !creds.CheckTOTP(code, time.Now()) {
		return errors.New("that code is not right; nothing was saved. Check the clock on this server and the phone, then run init again")
	}
	if err := creds.Save(path); err != nil {
		return err
	}
	fmt.Fprintf(out, "saved to %s\n", path)
	return nil
}

func newAuditCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use: "audit", Short: "Show recent security events, newest first", Args: cobra.NoArgs,
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, _ []string) error {
			events, err := st.ListAudit(cmd.Context(), limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			fmt.Fprintln(w, "TIME\tACTOR\tID\tACTION\tOUTCOME\tTARGET\tDETAIL\tREQUEST")
			for _, e := range events {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.At.Format(time.RFC3339), e.ActorKind, e.ActorID, e.Action, e.Outcome, e.Target, e.Detail, e.RequestID)
			}
			return w.Flush()
		}),
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "how many events")
	return cmd
}

// newSSOCmd checks the configuration without starting the server or
// contacting Google.
func newSSOCmd() *cobra.Command {
	return &cobra.Command{
		Use: "sso-check", Short: "Validate the SSO settings and print the callback URL to register", Args: cobra.NoArgs,
		RunE: withStore(func(cmd *cobra.Command, st *store.Store, _ []string) error {
			cfg, err := loadSSO(os.Getenv)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if cfg == nil {
				fmt.Fprintln(out, "REPLICANT_SSO is off: shared password only")
				return nil
			}
			if os.Getenv("REPLICANT_AUTH") == "open" {
				return errors.New("REPLICANT_AUTH=open cannot be combined with REPLICANT_SSO")
			}
			fmt.Fprintf(out, "mode          %s\nurl           %s\ncallback      %s\ndomain        %s\nsession       idle %s, at most %s\nowner seats   %d\n",
				cfg.Mode, cfg.Origin, cfg.Origin+web.CallbackPath, cfg.Domain, cfg.SessionIdle, cfg.SessionMax, cfg.MaxUsers)
			return checkSSOReady(cmd.Context(), st, cfg, slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil)))
		}),
	}
}
