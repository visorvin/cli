// Copyright 2026 Visor. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/visorvin/cli/internal/config"
	"github.com/visorvin/cli/internal/login"
)

const (
	defaultAuthURL      = "https://mcp.visor.vin"
	loginRequestTimeout = 30 * time.Second

	// Exit codes for sign-ins that ended without a key. A declined or
	// invalid sign-in exits with the auth code, 4.
	exitLoginExpired = 8
	exitLoginTimeout = 9
)

type loginOptions struct {
	email     string
	noBrowser bool
	noWait    bool
	timeout   time.Duration
}

// giveUp is when to stop waiting for approval.
func (o loginOptions) giveUp(now time.Time, claim login.Claim) time.Time {
	if o.timeout > 0 {
		return now.Add(o.timeout)
	}
	return claim.ExpiresAt
}

// loginRuntime is what login needs from the machine it runs on. Tests swap in
// a fake clock and a recorded browser.
type loginRuntime struct {
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error
	openBrowser func(link string) error
}

func systemLoginRuntime() loginRuntime {
	return loginRuntime{now: time.Now, sleep: sleepContext, openBrowser: openBrowser}
}

// newAuthLoginCmd is `visor auth login`.
func newAuthLoginCmd(flags *rootFlags) *cobra.Command {
	return buildLoginCmd(flags, systemLoginRuntime())
}

// newLoginCmd is `visor login`, the same command at the top level. visor-mcp
// mirrors top-level commands as tools, and a sign-in needs a person and a
// browser, so this one is hidden from it.
func newLoginCmd(flags *rootFlags) *cobra.Command {
	cmd := buildLoginCmd(flags, systemLoginRuntime())
	cmd.Annotations = map[string]string{"mcp:hidden": "true"}
	return cmd
}

func buildLoginCmd(flags *rootFlags, rt loginRuntime) *cobra.Command {
	var opts loginOptions
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in through your browser and store an API key",
		Example: `  visor login
  visor login --email you@example.com
  visor login --agent --no-wait
  visor login --agent --timeout 90s`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLogin(cmd, flags, opts, rt)
		},
	}
	cmd.Flags().StringVar(&opts.email, "email", "", "Email address you will sign in with")
	cmd.Flags().BoolVar(&opts.noBrowser, "no-browser", false, "Print the link without opening a browser")
	cmd.Flags().BoolVar(&opts.noWait, "no-wait", false, "Report the sign-in without waiting; run login again to finish")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 0, "How long to wait for approval, for example 90s (default: until the code expires)")
	cmd.MarkFlagsMutuallyExclusive("no-wait", "timeout")
	return cmd
}

func runLogin(cmd *cobra.Command, flags *rootFlags, opts loginOptions, rt loginRuntime) error {
	if opts.timeout < 0 {
		return usageErr(errors.New("--timeout must not be negative"))
	}
	if dryRunOK(flags) {
		fmt.Fprintf(cmd.ErrOrStderr(), "POST %s/agent/identity\n\n(dry run - no request sent)\n", strings.TrimRight(authServerURL(), "/"))
		return nil
	}
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return configErr(err)
	}
	client := &login.Client{
		AuthURL:   authServerURL(),
		HTTP:      &http.Client{Timeout: loginRequestTimeout},
		UserAgent: "visor-cli/" + version,
		Now:       rt.now,
		Sleep:     rt.sleep,
	}
	pending := pendingLoginFile(cfg)
	out := loginOutput{w: cmd.OutOrStdout(), asJSON: isScripted(flags)}

	claim, resumed := pending.Load(rt.now())
	if !resumed {
		claim, err = startLogin(cmd.Context(), client, pending, opts.email)
		if err != nil {
			return err
		}
	}
	out.pending(claim, rt.now())
	if !resumed && !out.asJSON && !opts.noBrowser {
		// The link is already on screen, so a browser that will not open
		// costs nothing.
		_ = rt.openBrowser(claim.VerificationURIComplete)
	}
	if !opts.noWait {
		out.waiting()
	}

	var result login.Result
	switch {
	case opts.noWait && !resumed:
		// A sign-in that was only just started cannot have been approved yet.
		result = login.Result{Status: login.Pending}
	case opts.noWait:
		result, err = client.Check(cmd.Context(), claim)
	default:
		result, err = client.Await(cmd.Context(), claim, opts.giveUp(rt.now(), claim))
	}
	if err != nil {
		return apiErr(fmt.Errorf("checking the sign-in: %w", err))
	}
	if result.Status == login.Pending {
		if opts.noWait {
			out.notWaiting()
			return nil
		}
		return &cliError{code: exitLoginTimeout, err: errors.New("timed out waiting for approval; the sign-in is still pending. Run 'visor login' again to keep waiting")}
	}

	_ = pending.Delete()
	if result.Status != login.Approved {
		out.ended(result.Status)
		return loginEndedErr(result.Status)
	}
	configPath, err := storeAPIKey(flags, result.APIKey)
	if err != nil {
		return err
	}
	out.approved(configPath)
	return nil
}

// startLogin asks for a new claim and saves it before anyone is told about
// it, so a run that is cut off while waiting can still be resumed.
func startLogin(ctx context.Context, client *login.Client, pending login.PendingFile, email string) (login.Claim, error) {
	hostname, _ := os.Hostname()
	claim, err := client.Start(ctx, loginClientName(hostname), email)
	if err != nil {
		return login.Claim{}, loginStartErr(err)
	}
	if err := pending.Save(claim); err != nil {
		return login.Claim{}, configErr(fmt.Errorf("saving the pending sign-in: %w", err))
	}
	return claim, nil
}

func loginStartErr(err error) error {
	var refusal *login.ServerError
	if !errors.As(err, &refusal) {
		return apiErr(fmt.Errorf("starting the sign-in: %w", err))
	}
	switch {
	case refusal.Code == "invalid_login_hint":
		return usageErr(fmt.Errorf("the authorization server did not accept --email: %s", refusal.Description))
	case refusal.HTTPStatus == http.StatusTooManyRequests:
		msg := "too many sign-in attempts; wait before trying again"
		if refusal.RetryAfter != "" {
			msg += " (Retry-After: " + refusal.RetryAfter + ")"
		}
		return rateLimitErr(errors.New(msg))
	}
	return apiErr(fmt.Errorf("starting the sign-in: %w", err))
}

// loginEndedErr is the error for a sign-in that ended without a key.
func loginEndedErr(status login.Status) error {
	switch status {
	case login.Denied:
		return authErr(errors.New("the sign-in was declined in the browser"))
	case login.Expired:
		return &cliError{code: exitLoginExpired, err: errors.New("the sign-in code expired before it was approved. Run 'visor login' again for a new code")}
	}
	return authErr(errors.New("this sign-in is no longer valid: it was already used or was revoked. Run 'visor login' again"))
}

// isScripted reports whether a program rather than a person is driving the
// command: no browser, no prompts, JSON output.
func isScripted(flags *rootFlags) bool {
	return flags.asJSON || flags.agent || flags.noInput || flags.yes
}

func authServerURL() string {
	if v := os.Getenv("VISOR_AUTH_URL"); v != "" {
		return v
	}
	return defaultAuthURL
}

// pendingLoginFile is named after the config file it will fill, so two
// config files in one directory never finish each other's sign-in.
func pendingLoginFile(cfg *config.Config) login.PendingFile {
	return login.PendingFile(cfg.Path + ".pending-login.json")
}

// pendingLoginHint tells a person how to finish a sign-in that is waiting on
// them. auth status and doctor both show it.
func pendingLoginHint(claim login.Claim) string {
	return fmt.Sprintf("approve code %s at %s, then run 'visor login' again", claim.UserCode, claim.VerificationURIComplete)
}

// loginClientName is how this machine is named on the approval page. The
// server rejects names that contain "visor", so a hostname that does is left
// out.
func loginClientName(hostname string) string {
	name := "CLI on " + hostname
	if hostname == "" || strings.Contains(strings.ToLower(hostname), "visor") {
		name = "CLI"
	}
	if runes := []rune(name); len(runes) > 80 {
		name = string(runes[:80])
	}
	return name
}

// loginOutput reports a sign-in to a person as text, or to a program as one
// JSON object per line. The JSON field names are a public contract.
type loginOutput struct {
	w      io.Writer
	asJSON bool
}

func (o loginOutput) pending(claim login.Claim, now time.Time) {
	if o.asJSON {
		o.emit(struct {
			Status                  login.Status `json:"status"`
			VerificationURI         string       `json:"verification_uri"`
			VerificationURIComplete string       `json:"verification_uri_complete"`
			UserCode                string       `json:"user_code"`
			ExpiresIn               int          `json:"expires_in"`
		}{login.Pending, claim.VerificationURI, claim.VerificationURIComplete, claim.UserCode, claim.ExpiresIn(now)})
		return
	}
	fmt.Fprintf(o.w, "Sign in to Visor by opening this link in your browser:\n\n  %s\n\n", claim.VerificationURIComplete)
	fmt.Fprintf(o.w, "Check that the page shows this code: %s\n", claim.UserCode)
	fmt.Fprintf(o.w, "The code expires at %s.\n\n", claim.ExpiresAt.Local().Format("3:04 PM"))
}

func (o loginOutput) waiting() {
	if !o.asJSON {
		fmt.Fprintln(o.w, "Waiting for approval...")
	}
}

func (o loginOutput) notWaiting() {
	if !o.asJSON {
		fmt.Fprintln(o.w, "After you approve, run 'visor login' again to finish signing in.")
	}
}

func (o loginOutput) approved(configPath string) {
	note := ""
	if os.Getenv("VISOR_API_KEY") != "" {
		note = "VISOR_API_KEY is set and takes precedence over the stored key"
	}
	if o.asJSON {
		o.emit(struct {
			Status     login.Status `json:"status"`
			ConfigPath string       `json:"config_path"`
			Note       string       `json:"note,omitempty"`
		}{login.Approved, configPath, note})
		return
	}
	fmt.Fprintf(o.w, "Signed in. API key stored in %s\n", configPath)
	if note != "" {
		fmt.Fprintf(o.w, "Note: %s.\n", note)
	}
}

// ended reports a sign-in that finished without a key. A person reads the
// reason in the error that follows.
func (o loginOutput) ended(status login.Status) {
	if o.asJSON {
		o.emit(struct {
			Status login.Status `json:"status"`
		}{status})
	}
}

func (o loginOutput) emit(event any) {
	enc := json.NewEncoder(o.w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(event)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// openBrowser opens link in the default browser. It does not try when the
// session has no screen to show one on: over SSH, or on Linux with no display.
func openBrowser(link string) error {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return errors.New("no browser over SSH")
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", link).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", link).Start()
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return errors.New("no display")
	}
	return exec.Command("xdg-open", link).Start()
}
