// Package login runs the interactive Claude Code OAuth flow: it starts a local
// callback server, sends the user to the authorization URL (opening a browser
// unless disabled), waits for the redirect, and exchanges the code for tokens.
package login

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/tggo/cerber/internal/auth/antigravity"
	"github.com/tggo/cerber/internal/auth/claude"
	"github.com/tggo/cerber/internal/auth/xai"
	"github.com/tggo/cerber/internal/provider"
)

// Options configures a Claude login.
type Options struct {
	Port      int                // callback port (default 54545)
	NoBrowser bool               // print the URL instead of opening a browser
	HTTP      provider.HTTPDoer  // token-exchange client (default http.DefaultClient)
	OpenURL   func(string) error // browser opener (default OS opener); injectable for tests
	Out       io.Writer          // user-facing messages
	In        io.Reader          // pasted callback URL / code (nil = paste disabled)
	Now       func() time.Time   // clock (for token expiry)
	Timeout   time.Duration      // how long to wait for the callback (default 5m)
	// PollInterval overrides the device-flow poll interval (Grok) or the
	// onboardUser poll wait (Antigravity). 0 = default. Mainly for tests.
	PollInterval time.Duration
}

type callback struct {
	code  string
	state string
	err   string
}

// Claude runs the OAuth flow and returns the obtained tokens.
func Claude(ctx context.Context, opt Options) (claude.Tokens, error) {
	if opt.Port == 0 {
		opt.Port = claude.DefaultCallbackPort
	}
	if opt.HTTP == nil {
		opt.HTTP = http.DefaultClient
	}
	if opt.OpenURL == nil {
		opt.OpenURL = openBrowser
	}
	if opt.Out == nil {
		opt.Out = io.Discard
	}
	if opt.Timeout == 0 {
		opt.Timeout = 5 * time.Minute
	}

	pkce, err := claude.NewPKCE()
	if err != nil {
		return claude.Tokens{}, err
	}
	state, err := claude.NewState()
	if err != nil {
		return claude.Tokens{}, err
	}

	authURL := claude.BuildAuthURL(state, pkce, opt.Port)
	cb, err := awaitCallback(ctx, opt, "/callback", authURL)
	if err != nil {
		return claude.Tokens{}, err
	}
	if cb.state != "" && cb.state != state {
		return claude.Tokens{}, fmt.Errorf("login: state mismatch (possible CSRF)")
	}
	return claude.Exchange(ctx, opt.HTTP, cb.code, state, pkce.Verifier, opt.Port, opt.Now)
}

// AntigravityResult is a finished Antigravity login: tokens, the account email
// and the Cloud Code project the subscription is served from.
type AntigravityResult struct {
	Tokens    antigravity.Tokens
	Email     string
	ProjectID string
}

// Antigravity runs the Google authorization-code flow with the Antigravity
// client (loopback callback on opt.Port, default 51121, or a pasted redirect
// URL), then looks up the email and discovers the Cloud Code project.
// baseURL is the Cloud Code origin used for project discovery.
func Antigravity(ctx context.Context, opt Options, client antigravity.Client, baseURL string) (AntigravityResult, error) {
	if opt.Port == 0 {
		opt.Port = antigravity.CallbackPort
	}
	if opt.HTTP == nil {
		opt.HTTP = http.DefaultClient
	}
	if opt.OpenURL == nil {
		opt.OpenURL = openBrowser
	}
	if opt.Out == nil {
		opt.Out = io.Discard
	}
	if opt.Timeout == 0 {
		opt.Timeout = 5 * time.Minute
	}
	state, err := antigravity.NewState()
	if err != nil {
		return AntigravityResult{}, err
	}
	cb, err := awaitCallback(ctx, opt, antigravity.CallbackPath, antigravity.BuildAuthURL(client, state, opt.Port))
	if err != nil {
		return AntigravityResult{}, err
	}
	// Google always echoes state, so a missing one is as suspect as a wrong one.
	if cb.state != state {
		return AntigravityResult{}, fmt.Errorf("login: state mismatch (possible CSRF)")
	}
	tok, err := antigravity.Exchange(ctx, opt.HTTP, client, cb.code, opt.Port, opt.Now)
	if err != nil {
		return AntigravityResult{}, err
	}
	if tok.RefreshToken == "" {
		return AntigravityResult{}, fmt.Errorf("login: Google returned no refresh token")
	}
	email, err := antigravity.FetchEmail(ctx, opt.HTTP, tok.AccessToken)
	if err != nil {
		return AntigravityResult{}, err
	}
	fmt.Fprintf(opt.Out, "Signed in as %s; discovering the Cloud Code project...\n", email)
	project, err := antigravity.DiscoverProject(ctx, opt.HTTP, baseURL, tok.AccessToken, opt.PollInterval)
	if err != nil {
		return AntigravityResult{}, err
	}
	return AntigravityResult{Tokens: tok, Email: email, ProjectID: project}, nil
}

// awaitCallback serves the loopback redirect on path (and, when opt.In is set,
// accepts a pasted redirect URL), shows/opens authURL, and returns the first
// authorization result. It checks error/code but not state — the caller owns
// the state it generated.
func awaitCallback(ctx context.Context, opt Options, path, authURL string) (callback, error) {
	results := make(chan callback, 1)

	// The local callback server is a convenience, not a requirement: when the
	// port is taken (or we run headless) the user can still paste the redirect
	// URL, so a bind failure is only fatal if there is no stdin to paste into.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opt.Port))
	if err != nil {
		if opt.In == nil {
			return callback{}, fmt.Errorf("login: callback port %d unavailable: %w", opt.Port, err)
		}
		fmt.Fprintf(opt.Out, "(callback port %d unavailable: %v — paste the redirect URL instead)\n", opt.Port, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		cb := callback{code: q.Get("code"), state: q.Get("state"), err: q.Get("error")}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if cb.err != "" || cb.code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<h1>cerber: login failed</h1><p>You can close this tab.</p>")
		} else {
			_, _ = io.WriteString(w, "<h1>cerber: login successful</h1><p>You can close this tab and return to the terminal.</p>")
		}
		select {
		case results <- cb:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if ln != nil {
		go func() { _ = srv.Serve(ln) }()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
	}
	if opt.In != nil {
		go readPastedCallback(opt.In, opt.Out, results)
	}

	if opt.NoBrowser {
		fmt.Fprintf(opt.Out, "Open this URL in your browser to authorize cerber:\n\n  %s\n\n", authURL)
	} else {
		fmt.Fprintf(opt.Out, "Opening your browser to authorize cerber...\nIf it doesn't open, visit:\n\n  %s\n\n", authURL)
		if err := opt.OpenURL(authURL); err != nil {
			fmt.Fprintf(opt.Out, "(could not open browser automatically: %v)\n", err)
		}
	}

	if opt.In != nil {
		fmt.Fprintf(opt.Out, "After authorizing, the browser is redirected to localhost. If that redirect\ndoes not reach cerber, paste the URL from the address bar here and press Enter:\n\n> ")
	}

	select {
	case <-ctx.Done():
		return callback{}, ctx.Err()
	case <-time.After(opt.Timeout):
		return callback{}, fmt.Errorf("login: timed out waiting for callback after %s", opt.Timeout)
	case cb := <-results:
		if cb.err != "" {
			return callback{}, fmt.Errorf("login: authorization error: %s", cb.err)
		}
		if cb.code == "" {
			return callback{}, fmt.Errorf("login: no authorization code received")
		}
		return cb, nil
	}
}

// readPastedCallback reads lines until one parses as an authorization result and
// hands it to results. Garbage lines are reported and skipped so a mistyped
// paste does not abort a login that is still waiting.
func readPastedCallback(in io.Reader, out io.Writer, results chan<- callback) {
	sc := bufio.NewScanner(in)
	// Redirect URLs carry long codes; the 64KiB default is plenty but the
	// 4KiB starting buffer would grow needlessly per line.
	sc.Buffer(make([]byte, 0, 8192), 64*1024)
	for sc.Scan() {
		cb, ok := parseCallbackInput(sc.Text())
		if !ok {
			fmt.Fprintf(out, "(not a callback URL or code — paste the whole localhost URL)\n> ")
			continue
		}
		select {
		case results <- cb:
		default:
		}
		return
	}
}

// parseCallbackInput accepts what the user can realistically paste: the full
// localhost redirect URL, a bare "?code=...&state=..." query, the "code#state"
// pair Anthropic shows when the redirect is blocked, or a lone code.
func parseCallbackInput(line string) (callback, bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return callback{}, false
	}
	if i := strings.Index(s, "?"); i >= 0 && (strings.Contains(s, "://") || strings.HasPrefix(s, "?")) {
		u, err := url.Parse(s)
		if err != nil {
			return callback{}, false
		}
		q := u.Query()
		cb := callback{code: q.Get("code"), state: q.Get("state"), err: q.Get("error")}
		if cb.code == "" && cb.err == "" {
			return callback{}, false
		}
		return cb, true
	}
	if strings.Contains(s, "://") {
		// A URL that carries no query at all cannot describe a result.
		return callback{}, false
	}
	if code, state, found := strings.Cut(s, "#"); found {
		if code == "" {
			return callback{}, false
		}
		return callback{code: code, state: state}, true
	}
	if strings.ContainsAny(s, " \t") {
		return callback{}, false
	}
	return callback{code: s}, true
}

// Grok runs the xAI / Grok Build OAuth device flow: it shows the user a
// verification URL + code, then polls the token endpoint until authorized. No
// local callback server is needed (works headless/remote). Returns the tokens.
func Grok(ctx context.Context, opt Options) (xai.Tokens, error) {
	if opt.HTTP == nil {
		opt.HTTP = http.DefaultClient
	}
	if opt.OpenURL == nil {
		opt.OpenURL = openBrowser
	}
	if opt.Out == nil {
		opt.Out = io.Discard
	}
	if opt.Timeout == 0 {
		opt.Timeout = 5 * time.Minute
	}

	dc, err := xai.StartDevice(ctx, opt.HTTP)
	if err != nil {
		return xai.Tokens{}, err
	}
	visit := dc.VerificationURIComplete
	if visit == "" {
		visit = dc.VerificationURI
	}
	fmt.Fprintf(opt.Out, "To authorize cerber with your Grok (SuperGrok / X Premium+) account:\n\n  1. Open: %s\n  2. Enter code: %s\n\n", dc.VerificationURI, dc.UserCode)
	if !opt.NoBrowser {
		if err := opt.OpenURL(visit); err != nil {
			fmt.Fprintf(opt.Out, "(could not open browser automatically: %v)\n", err)
		}
	}
	fmt.Fprintf(opt.Out, "Waiting for authorization...\n")

	deadline := time.After(opt.Timeout)
	interval := time.Duration(dc.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if opt.PollInterval > 0 {
		interval = opt.PollInterval
	}
	for {
		select {
		case <-ctx.Done():
			return xai.Tokens{}, ctx.Err()
		case <-deadline:
			return xai.Tokens{}, fmt.Errorf("login: timed out waiting for Grok authorization after %s", opt.Timeout)
		case <-time.After(interval):
		}
		tok, err := xai.PollToken(ctx, opt.HTTP, dc.DeviceCode, opt.Now)
		switch {
		case err == nil:
			return tok, nil
		case errors.Is(err, xai.ErrAuthorizationPending):
			// keep waiting
		case errors.Is(err, xai.ErrSlowDown):
			interval += 5 * time.Second
		default:
			return xai.Tokens{}, err
		}
	}
}

// openBrowser opens url in the default browser for the current OS.
func openBrowser(url string) error {
	var cmd string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		cmd = "open"
		args = []string{url}
	case "windows":
		cmd = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", url}
	default:
		cmd = "xdg-open"
		args = []string{url}
	}
	return exec.Command(cmd, args...).Start()
}
