// Copyright 2026 Visor. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/visorvin/cli/internal/config"
)

const (
	testClaimToken = "vis_claim_never_print_me"
	testAPIKey     = "vis_live_never_print_me"
	testUserCode   = "BCDF-GHJK"
	testVerifyURI  = "https://visor.vin/connect"
	testVerifyLink = "https://visor.vin/connect?code=BCDF-GHJK"
)

// reply is one scripted answer from the fake authorization server.
type reply struct {
	status     int
	body       string
	retryAfter string
	drop       bool // close the connection without answering
}

var (
	replyPending     = reply{status: 400, body: `{"error":"authorization_pending","error_description":"Waiting for approval."}`}
	replySlowDown    = reply{status: 400, body: `{"error":"slow_down","error_description":"Polling too fast."}`}
	replyDenied      = reply{status: 400, body: `{"error":"access_denied","error_description":"The request was declined."}`}
	replyExpired     = reply{status: 400, body: `{"error":"expired_token","error_description":"The code expired."}`}
	replyInvalid     = reply{status: 400, body: `{"error":"invalid_grant","error_description":"Already redeemed."}`}
	replyUnavailable = reply{status: 503, body: `{"error":"temporarily_unavailable","error_description":"Try again."}`}
	replyDropped     = reply{drop: true}
	replyApproved    = reply{status: 200, body: `{"access_token":"` + testAPIKey + `","token_type":"Bearer","scope":"inventory.read dealers.read usage.read","credential_type":"api_key"}`}
)

// loginTest runs the login command against a fake authorization server, a
// fake clock and a recorded browser. The server answers each check with the
// next scripted reply and repeats the last one.
type loginTest struct {
	t          *testing.T
	configPath string
	now        time.Time
	slept      []time.Duration
	opened     []string
	stderr     string

	mu         sync.Mutex
	startReply *reply // nil issues a claim
	starts     []map[string]any
	checks     []url.Values
	replies    []reply
}

func newLoginTest(t *testing.T, replies ...reply) *loginTest {
	t.Helper()
	lt := &loginTest{
		t:          t,
		configPath: filepath.Join(t.TempDir(), "visor", "config.toml"),
		now:        time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC),
		replies:    replies,
	}
	srv := httptest.NewServer(http.HandlerFunc(lt.serve))
	t.Cleanup(srv.Close)
	t.Setenv("VISOR_AUTH_URL", srv.URL)
	t.Setenv("VISOR_API_KEY", "")
	return lt
}

func (lt *loginTest) serve(w http.ResponseWriter, r *http.Request) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if r.Method != http.MethodPost {
		lt.t.Errorf("%s %s: want POST", r.Method, r.URL.Path)
	}

	switch r.URL.Path {
	case "/agent/identity":
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			lt.t.Errorf("start Content-Type = %q, want application/json", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			lt.t.Errorf("start body is not JSON: %v", err)
		}
		lt.starts = append(lt.starts, body)
		if lt.startReply != nil {
			lt.send(w, *lt.startReply)
			return
		}
		lt.send(w, reply{status: 200, body: `{
			"registration_id": "reg_1", "registration_type": "service_auth", "client_id": "client_1",
			"claim_token": "` + testClaimToken + `", "claim_token_expires": "2026-12-16T20:15:00.000Z",
			"post_claim_scopes": ["inventory.read", "dealers.read", "usage.read"],
			"token_endpoint": "http://` + r.Host + `/token",
			"claim": {"user_code": "` + testUserCode + `", "verification_uri": "` + testVerifyURI + `",
				"verification_uri_complete": "` + testVerifyLink + `", "expires_in": 900, "interval": 5}
		}`})
	case "/token":
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			lt.t.Errorf("check Content-Type = %q, want application/x-www-form-urlencoded", got)
		}
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		lt.checks = append(lt.checks, form)
		next := lt.replies[0]
		if len(lt.replies) > 1 {
			lt.replies = lt.replies[1:]
		}
		lt.send(w, next)
	default:
		lt.t.Errorf("unexpected request to %s", r.URL.Path)
	}
}

func (lt *loginTest) send(w http.ResponseWriter, rep reply) {
	if rep.drop {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if rep.retryAfter != "" {
		w.Header().Set("Retry-After", rep.retryAfter)
	}
	w.WriteHeader(rep.status)
	_, _ = io.WriteString(w, rep.body)
}

// run executes login and returns what it wrote to stdout.
func (lt *loginTest) run(flags rootFlags, args ...string) (string, error) {
	lt.t.Helper()
	flags.configPath = lt.configPath
	cmd := buildLoginCmd(&flags, loginRuntime{
		now: func() time.Time { return lt.now },
		sleep: func(_ context.Context, d time.Duration) error {
			if d > 0 {
				lt.slept = append(lt.slept, d)
				lt.now = lt.now.Add(d)
			}
			return nil
		},
		openBrowser: func(link string) error {
			lt.opened = append(lt.opened, link)
			return nil
		},
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true // as the root command does for the whole tree
	err := cmd.Execute()
	lt.stderr = stderr.String()

	shown := stdout.String() + lt.stderr
	if err != nil {
		shown += err.Error()
	}
	for _, secret := range []string{testAPIKey, testClaimToken} {
		if strings.Contains(shown, secret) {
			lt.t.Fatalf("login printed the secret %q:\n%s", secret, shown)
		}
	}
	return stdout.String(), err
}

func (lt *loginTest) pendingPath() string {
	return lt.configPath + ".pending-login.json"
}

func (lt *loginTest) hasPendingFile() bool {
	_, err := os.Stat(lt.pendingPath())
	return err == nil
}

func (lt *loginTest) storedKey() string {
	lt.t.Helper()
	cfg, err := config.Load(lt.configPath)
	if err != nil {
		lt.t.Fatalf("loading config: %v", err)
	}
	return cfg.AccessToken
}

func (lt *loginTest) wantSlept(want ...time.Duration) {
	lt.t.Helper()
	if !reflect.DeepEqual(lt.slept, want) {
		lt.t.Fatalf("slept %v, want %v", lt.slept, want)
	}
}

// events parses scripted output: one JSON object per line.
func events(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("output line is not a JSON object: %q\nfull output:\n%s", line, stdout)
		}
		out = append(out, event)
	}
	return out
}

func wantExit(t *testing.T, err error, code int) {
	t.Helper()
	if err == nil {
		t.Fatalf("login succeeded, want exit code %d", code)
	}
	if got := ExitCode(err); got != code {
		t.Fatalf("exit code = %d, want %d (error: %v)", got, code, err)
	}
}

const s = time.Second

func TestLoginStoresTheKeyAfterApproval(t *testing.T) {
	lt := newLoginTest(t, replyPending, replyPending, replyApproved)

	stdout, err := lt.run(rootFlags{})
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}

	for _, want := range []string{testVerifyLink, testUserCode, "Signed in. API key stored in " + lt.configPath} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output is missing %q:\n%s", want, stdout)
		}
	}
	if got := lt.storedKey(); got != testAPIKey {
		t.Errorf("stored key = %q, want the key the server issued", got)
	}
	if lt.hasPendingFile() {
		t.Error("the pending sign-in was not deleted after approval")
	}
	if !reflect.DeepEqual(lt.opened, []string{testVerifyLink}) {
		t.Errorf("browser opened %v, want the complete verification link once", lt.opened)
	}
	lt.wantSlept(5*s, 5*s, 5*s)

	start := lt.starts[0]
	name, _ := start["client_name"].(string)
	if start["type"] != "service_auth" || !strings.HasPrefix(name, "CLI") || strings.Contains(strings.ToLower(name), "visor") {
		t.Errorf("start request = %v, want type service_auth and a client name starting with CLI that omits \"visor\"", start)
	}
	if _, sent := start["login_hint"]; sent {
		t.Errorf("start request sent login_hint without --email: %v", start)
	}
	check := lt.checks[0]
	if check.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || check.Get("device_code") != testClaimToken || check.Get("client_id") != "client_1" {
		t.Errorf("check request = %v", check)
	}
}

func TestLoginScriptedModesPrintOneJSONObjectPerState(t *testing.T) {
	modes := map[string]rootFlags{
		"--json":     {asJSON: true},
		"--agent":    {agent: true},
		"--no-input": {noInput: true},
		"--yes":      {yes: true},
	}
	for name, flags := range modes {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t, replyPending, replyApproved)

			stdout, err := lt.run(flags)
			if err != nil {
				t.Fatalf("login failed: %v", err)
			}

			want := []map[string]any{
				{
					"status":                    "pending",
					"verification_uri":          testVerifyURI,
					"verification_uri_complete": testVerifyLink,
					"user_code":                 testUserCode,
					"expires_in":                float64(900),
				},
				{"status": "approved", "config_path": lt.configPath},
			}
			if got := events(t, stdout); !reflect.DeepEqual(got, want) {
				t.Errorf("events = %v\nwant     %v", got, want)
			}
			if len(lt.opened) != 0 {
				t.Errorf("scripted login opened a browser: %v", lt.opened)
			}
		})
	}
}

func TestLoginEndsWithoutAKey(t *testing.T) {
	cases := []struct {
		name     string
		reply    reply
		status   string
		exitCode int
	}{
		{"declined", replyDenied, "denied", 4},
		{"expired", replyExpired, "expired", exitLoginExpired},
		{"already redeemed", replyInvalid, "invalid", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lt := newLoginTest(t, tc.reply)

			stdout, err := lt.run(rootFlags{asJSON: true})

			wantExit(t, err, tc.exitCode)
			got := events(t, stdout)
			if last := got[len(got)-1]; !reflect.DeepEqual(last, map[string]any{"status": tc.status}) {
				t.Errorf("result event = %v, want status %q alone", last, tc.status)
			}
			if lt.storedKey() != "" {
				t.Error("a key was stored")
			}
			if lt.hasPendingFile() {
				t.Error("the pending sign-in was not deleted")
			}
		})
	}
}

func TestLoginStopsWhenTheCodeRunsOut(t *testing.T) {
	lt := newLoginTest(t, replyPending)

	_, err := lt.run(rootFlags{asJSON: true})

	wantExit(t, err, exitLoginExpired)
	// 900 seconds at one check every 5: the last check is at 895.
	if len(lt.checks) != 179 {
		t.Errorf("made %d checks, want 179", len(lt.checks))
	}
	if lt.hasPendingFile() {
		t.Error("the expired sign-in was not deleted")
	}
}

func TestLoginSlowDownLengthensTheInterval(t *testing.T) {
	lt := newLoginTest(t, replySlowDown, replyPending, replyApproved)

	if _, err := lt.run(rootFlags{asJSON: true}); err != nil {
		t.Fatalf("login failed: %v", err)
	}
	lt.wantSlept(5*s, 10*s, 10*s)
}

func TestLoginRetriesWhenTheServerCannotAnswer(t *testing.T) {
	lt := newLoginTest(t, replyUnavailable, replyDropped, replyPending, replyApproved)

	if _, err := lt.run(rootFlags{asJSON: true}); err != nil {
		t.Fatalf("login failed: %v", err)
	}
	// Each failure in a row doubles the wait; an answer resets it.
	lt.wantSlept(5*s, 10*s, 20*s, 5*s)
	if lt.storedKey() != testAPIKey {
		t.Error("the key was not stored")
	}
}

func TestLoginNoWaitThenResume(t *testing.T) {
	lt := newLoginTest(t, replyPending, replyApproved)

	// First run: start the sign-in and leave.
	stdout, err := lt.run(rootFlags{asJSON: true}, "--no-wait")
	if err != nil {
		t.Fatalf("login --no-wait failed: %v", err)
	}
	first := events(t, stdout)
	if len(first) != 1 || first[0]["status"] != "pending" {
		t.Fatalf("events = %v, want one pending event", first)
	}
	if len(lt.checks) != 0 {
		t.Errorf("--no-wait checked a sign-in it had only just started")
	}
	info, err := os.Stat(lt.pendingPath())
	if err != nil {
		t.Fatalf("--no-wait did not save the pending sign-in: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("pending sign-in file mode = %o, want 600", perm)
	}

	// Second run, still not waiting: one check, still pending, still success.
	lt.now = lt.now.Add(60 * s)
	stdout, err = lt.run(rootFlags{asJSON: true}, "--no-wait")
	if err != nil {
		t.Fatalf("second login --no-wait failed: %v", err)
	}
	second := events(t, stdout)
	if len(second) != 1 || second[0]["user_code"] != testUserCode || second[0]["verification_uri_complete"] != testVerifyLink || second[0]["expires_in"] != float64(840) {
		t.Errorf("events = %v, want the same code and link with 840 seconds left", second)
	}
	if len(lt.checks) != 1 || !lt.hasPendingFile() {
		t.Errorf("made %d checks (want 1); pending file kept = %v (want true)", len(lt.checks), lt.hasPendingFile())
	}

	// Third run: resume, find it approved, store the key.
	stdout, err = lt.run(rootFlags{asJSON: true})
	if err != nil {
		t.Fatalf("resumed login failed: %v", err)
	}
	third := events(t, stdout)
	if len(third) != 2 || third[0]["user_code"] != testUserCode || third[1]["status"] != "approved" {
		t.Errorf("events = %v, want the same pending code and then approved", third)
	}
	if len(lt.starts) != 1 {
		t.Errorf("started %d sign-ins, want the first one resumed", len(lt.starts))
	}
	lt.wantSlept() // a resumed sign-in is checked right away
	if lt.storedKey() != testAPIKey || lt.hasPendingFile() {
		t.Errorf("stored key set = %v (want true); pending file kept = %v (want false)", lt.storedKey() == testAPIKey, lt.hasPendingFile())
	}
}

func TestLoginPendingSignInBelongsToOneConfigFile(t *testing.T) {
	lt := newLoginTest(t, replyApproved)

	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
		t.Fatalf("login --no-wait failed: %v", err)
	}
	// A second config file in the same directory, as --config or VISOR_CONFIG would name.
	lt.configPath = filepath.Join(filepath.Dir(lt.configPath), "work.toml")
	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
		t.Fatalf("login --no-wait with a second config failed: %v", err)
	}

	if len(lt.starts) != 2 || len(lt.checks) != 0 {
		t.Errorf("started %d sign-ins and made %d checks; want the second config to start its own and check nothing", len(lt.starts), len(lt.checks))
	}
	if lt.storedKey() != "" {
		t.Error("the second config file took the key from the first one's sign-in")
	}
}

func TestLoginKeepsTheClaimOutOfALooselyPermissionedFile(t *testing.T) {
	lt := newLoginTest(t, replyPending)
	dir := filepath.Dir(lt.pendingPath())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lt.pendingPath(), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
		t.Fatalf("login --no-wait failed: %v", err)
	}

	info, err := os.Stat(lt.pendingPath())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("pending sign-in file mode = %o, want 600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("found %d files beside the config, want only the pending sign-in", len(entries))
	}
}

func TestLoginTimeoutKeepsThePendingSignIn(t *testing.T) {
	lt := newLoginTest(t, replyPending)

	stdout, err := lt.run(rootFlags{asJSON: true}, "--timeout", "12s")

	wantExit(t, err, exitLoginTimeout)
	lt.wantSlept(5*s, 5*s)
	if got := events(t, stdout); len(got) != 1 || got[0]["status"] != "pending" {
		t.Errorf("events = %v, want only the pending event", got)
	}
	if !lt.hasPendingFile() {
		t.Fatal("the pending sign-in was deleted on timeout")
	}

	_, err = lt.run(rootFlags{asJSON: true}, "--timeout", "1s")
	wantExit(t, err, exitLoginTimeout)
	if len(lt.starts) != 1 {
		t.Errorf("started %d sign-ins, want the timed-out one resumed", len(lt.starts))
	}
}

func TestLoginStartsOverAfterAPendingSignInExpires(t *testing.T) {
	lt := newLoginTest(t, replyPending)

	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
		t.Fatalf("login --no-wait failed: %v", err)
	}
	lt.now = lt.now.Add(901 * s)
	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
		t.Fatalf("login --no-wait failed: %v", err)
	}

	if len(lt.starts) != 2 {
		t.Errorf("started %d sign-ins, want a new one after the first expired", len(lt.starts))
	}
}

func TestLoginSendsEmailAsLoginHint(t *testing.T) {
	lt := newLoginTest(t, replyPending)

	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait", "--email", "driver@example.com"); err != nil {
		t.Fatalf("login failed: %v", err)
	}
	if got := lt.starts[0]["login_hint"]; got != "driver@example.com" {
		t.Errorf("login_hint = %v, want the --email value", got)
	}
}

func TestLoginStartFailures(t *testing.T) {
	cases := []struct {
		name     string
		reply    reply
		exitCode int
		message  string
	}{
		{"rate limited", reply{status: 429, body: `{"error":"rate_limited","error_description":"Too many requests."}`, retryAfter: "30"}, 7, "Retry-After: 30"},
		{"bad email", reply{status: 400, body: `{"error":"invalid_login_hint","error_description":"That is not an email address."}`}, 2, "--email"},
		{"unavailable", reply{status: 503, body: `{"error":"temporarily_unavailable","error_description":"Try again shortly."}`}, 5, "Try again shortly."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lt := newLoginTest(t, replyPending)
			lt.startReply = &tc.reply

			stdout, err := lt.run(rootFlags{asJSON: true})

			wantExit(t, err, tc.exitCode)
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("error = %q, want it to mention %q", err, tc.message)
			}
			if stdout != "" || lt.hasPendingFile() {
				t.Errorf("a failed start left output %q or a pending file", stdout)
			}
		})
	}
}

func TestLoginRejectsAStartResponseWithAnUnsafeLink(t *testing.T) {
	lt := newLoginTest(t, replyPending)
	lt.startReply = &reply{status: 200, body: `{
		"client_id": "client_1", "claim_token": "` + testClaimToken + `", "token_endpoint": "https://mcp.visor.vin/token",
		"claim": {"user_code": "` + testUserCode + `", "verification_uri": "` + testVerifyURI + `",
			"verification_uri_complete": "file:///Applications/Calculator.app", "expires_in": 900, "interval": 5}
	}`}

	_, err := lt.run(rootFlags{})

	wantExit(t, err, 5)
	if len(lt.opened) != 0 || lt.hasPendingFile() {
		t.Errorf("an unsafe link was opened (%v) or saved (pending file = %v)", lt.opened, lt.hasPendingFile())
	}
}

func TestLoginCheckFailuresKeepThePendingSignIn(t *testing.T) {
	cases := []struct {
		name    string
		reply   reply
		args    []string
		message string
	}{
		// --no-wait makes one check, so there is no later attempt to retry in.
		{"server down during a single check", replyUnavailable, []string{"--no-wait"}, "HTTP 503"},
		{"refusal the CLI does not know", reply{status: 400, body: `{"error":"invalid_client","error_description":"Unknown client."}`}, nil, "invalid_client"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lt := newLoginTest(t, tc.reply)
			if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
				t.Fatalf("login --no-wait failed: %v", err)
			}
			lt.now = lt.now.Add(30 * s)

			_, err := lt.run(rootFlags{asJSON: true}, tc.args...)

			wantExit(t, err, 5)
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("error = %q, want it to mention %q", err, tc.message)
			}
			if !lt.hasPendingFile() {
				t.Error("the pending sign-in was deleted; a later run could not resume it")
			}
		})
	}
}

func TestLoginSaysWhenTheEnvironmentKeyStillWins(t *testing.T) {
	lt := newLoginTest(t, replyApproved)
	t.Setenv("VISOR_API_KEY", "key-from-the-environment")

	stdout, err := lt.run(rootFlags{asJSON: true})
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}

	got := events(t, stdout)
	if note, _ := got[len(got)-1]["note"].(string); !strings.Contains(note, "VISOR_API_KEY") {
		t.Errorf("approved event = %v, want a note that VISOR_API_KEY takes precedence", got[len(got)-1])
	}
	if lt.storedKey() != testAPIKey {
		t.Error("the environment key was saved in place of the key the server issued")
	}
}

func TestLoginHumanModeBrowserRules(t *testing.T) {
	t.Run("--no-browser", func(t *testing.T) {
		lt := newLoginTest(t, replyApproved)
		if _, err := lt.run(rootFlags{}, "--no-browser"); err != nil {
			t.Fatalf("login failed: %v", err)
		}
		if len(lt.opened) != 0 {
			t.Errorf("--no-browser opened %v", lt.opened)
		}
	})
	t.Run("resumed sign-in", func(t *testing.T) {
		lt := newLoginTest(t, replyApproved)
		stdout, err := lt.run(rootFlags{}, "--no-wait")
		if err != nil {
			t.Fatalf("login --no-wait failed: %v", err)
		}
		if !strings.Contains(stdout, "run 'visor login' again") {
			t.Errorf("--no-wait did not say how to finish:\n%s", stdout)
		}
		lt.now = lt.now.Add(30 * s)
		stdout, err = lt.run(rootFlags{})
		if err != nil {
			t.Fatalf("resumed login failed: %v", err)
		}
		if !strings.Contains(stdout, testVerifyLink) || !strings.Contains(stdout, testUserCode) {
			t.Errorf("resumed login did not print the link and code again:\n%s", stdout)
		}
		if len(lt.opened) != 1 {
			t.Errorf("browser opened %d times, want once for the first run only", len(lt.opened))
		}
	})
}

func TestAuthStatusAndLogoutKnowAboutAPendingSignIn(t *testing.T) {
	lt := newLoginTest(t, replyPending)
	lt.now = time.Now() // auth status reads the real clock
	if _, err := lt.run(rootFlags{asJSON: true}, "--no-wait"); err != nil {
		t.Fatalf("login --no-wait failed: %v", err)
	}
	authStatus := func(flags rootFlags) string {
		flags.configPath = lt.configPath
		var out bytes.Buffer
		cmd := newAuthStatusCmd(&flags)
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(nil)
		cmd.SilenceUsage = true
		wantExit(t, cmd.Execute(), 4) // signed out
		return out.String()
	}

	if got := authStatus(rootFlags{}); !strings.Contains(got, testUserCode) || !strings.Contains(got, testVerifyLink) || strings.Contains(got, testClaimToken) {
		t.Errorf("auth status should show the pending code and link, never the claim token:\n%s", got)
	}

	out := authStatus(rootFlags{asJSON: true})
	var envelope struct {
		PendingLogin map[string]any `json:"pending_login"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil {
		t.Fatalf("auth status --json: %v\n%s", err, out)
	}
	want := map[string]any{"user_code": testUserCode, "verification_uri": testVerifyURI, "verification_uri_complete": testVerifyLink}
	for key, value := range want {
		if envelope.PendingLogin[key] != value {
			t.Errorf("pending_login.%s = %v, want %v", key, envelope.PendingLogin[key], value)
		}
	}
	if _, ok := envelope.PendingLogin["expires_in"].(float64); !ok || len(envelope.PendingLogin) != 4 {
		t.Errorf("pending_login = %v, want exactly user_code, both links and expires_in", envelope.PendingLogin)
	}

	logout := newAuthLogoutCmd(&rootFlags{configPath: lt.configPath})
	logout.SetOut(io.Discard)
	logout.SetArgs(nil)
	if err := logout.Execute(); err != nil {
		t.Fatalf("auth logout failed: %v", err)
	}
	if lt.hasPendingFile() {
		t.Error("auth logout left the pending sign-in behind")
	}
}

func TestLoginIsAvailableAtTheTopLevelAndUnderAuth(t *testing.T) {
	for _, path := range [][]string{{"login"}, {"auth", "login"}} {
		cmd, _, err := RootCmd().Find(path)
		if err != nil || cmd.Name() != "login" {
			t.Errorf("visor %s did not resolve to the login command (got %q, err %v)", strings.Join(path, " "), cmd.Name(), err)
		}
	}
}

func TestLoginClientNameNeverContainsVisor(t *testing.T) {
	cases := map[string]string{
		"build-01":               "CLI on build-01",
		"":                       "CLI",
		"Visor-MBP.local":        "CLI",
		"supervisor-7":           "CLI",
		strings.Repeat("h", 200): "CLI on " + strings.Repeat("h", 73),
		strings.Repeat("é", 200): "CLI on " + strings.Repeat("é", 73),
	}
	for hostname, want := range cases {
		if got := loginClientName(hostname); got != want {
			t.Errorf("loginClientName(%q) = %q, want %q", hostname, got, want)
		}
	}
}
