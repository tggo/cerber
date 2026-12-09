package login

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tggo/cerber/internal/auth/antigravity"
	"github.com/tggo/cerber/internal/provider/mocks"

	"github.com/stretchr/testify/mock"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func tokenResp() *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(
		`{"access_token":"acc","refresh_token":"ref","expires_in":3600,"account":{"email_address":"u@e.com"}}`))}
}

func TestClaude_FullFlow(t *testing.T) {
	port := freePort(t)
	doer := mocks.NewHTTPDoer(t)
	doer.EXPECT().Do(mock.Anything).Return(tokenResp(), nil)

	open := func(u string) error {
		pu, _ := url.Parse(u)
		state := pu.Query().Get("state")
		go func() {
			// Simulate the browser hitting the callback after authorization.
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/callback?code=abc&state=%s", port, state))
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}

	tok, err := Claude(context.Background(), Options{
		Port: port, HTTP: doer, OpenURL: open, Out: io.Discard,
		Timeout: 5 * time.Second, Now: func() time.Time { return time.Unix(1000, 0) },
	})
	if err != nil {
		t.Fatalf("Claude: %v", err)
	}
	if tok.AccessToken != "acc" || tok.Email != "u@e.com" {
		t.Errorf("tokens = %+v", tok)
	}
}

func TestClaude_NoBrowserPrintsURL(t *testing.T) {
	port := freePort(t)
	doer := mocks.NewHTTPDoer(t)
	doer.EXPECT().Do(mock.Anything).Return(tokenResp(), nil)
	var out strings.Builder

	// In no-browser mode, fire the callback ourselves once the server is up.
	go func() {
		time.Sleep(100 * time.Millisecond)
		// state is unknown here; in no-browser the server still accepts a matching
		// state only, so parse it from the printed URL.
		printed := out.String()
		i := strings.Index(printed, "state=")
		if i < 0 {
			return
		}
		state := strings.Fields(printed[i+6:])[0]
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/callback?code=abc&state=%s", port, state))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	tok, err := Claude(context.Background(), Options{
		Port: port, NoBrowser: true, HTTP: doer, Out: &out, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Claude: %v", err)
	}
	if tok.AccessToken != "acc" {
		t.Errorf("token = %+v", tok)
	}
	if !strings.Contains(out.String(), "claude.ai/oauth/authorize") {
		t.Errorf("URL not printed: %s", out.String())
	}
}

func TestClaude_CallbackError(t *testing.T) {
	port := freePort(t)
	open := func(u string) error {
		go func() {
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/callback?error=access_denied", port))
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}
	_, err := Claude(context.Background(), Options{Port: port, OpenURL: open, Out: io.Discard, Timeout: 5 * time.Second})
	if err == nil {
		t.Fatal("expected authorization error")
	}
}

func TestClaude_Timeout(t *testing.T) {
	port := freePort(t)
	_, err := Claude(context.Background(), Options{
		Port: port, Out: io.Discard, OpenURL: func(string) error { return nil },
		Timeout: 50 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout, got %v", err)
	}
}

func TestClaude_ContextCancelled(t *testing.T) {
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Claude(ctx, Options{Port: port, Out: io.Discard, OpenURL: func(string) error { return nil }, Timeout: time.Second}); err == nil {
		t.Fatal("expected context error")
	}
}

func TestClaude_PortInUse(t *testing.T) {
	port := freePort(t)
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := Claude(context.Background(), Options{Port: port, Out: io.Discard, OpenURL: func(string) error { return nil }}); err == nil {
		t.Fatal("expected port-in-use error")
	}
}

func TestGrok_DeviceFlow(t *testing.T) {
	doer := mocks.NewHTTPDoer(t)
	calls := 0
	doer.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		calls++
		body := func(s string) *http.Response {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s)), Header: http.Header{}}
		}
		switch {
		case strings.Contains(r.URL.String(), "/device/code"):
			return body(`{"device_code":"dev","user_code":"AAAA-BBBB","verification_uri":"https://accounts.x.ai/oauth2/device","interval":1,"expires_in":900}`), nil
		default: // token endpoint: pending once, then success
			if calls == 2 {
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"authorization_pending"}`)), Header: http.Header{}}, nil
			}
			return body(`{"access_token":"at","refresh_token":"rt","expires_in":3600}`), nil
		}
	})
	var out strings.Builder
	tok, err := Grok(context.Background(), Options{
		HTTP: doer, OpenURL: func(string) error { return nil }, Out: &out,
		PollInterval: time.Millisecond, Now: func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		t.Fatalf("Grok: %v", err)
	}
	if tok.AccessToken != "at" || tok.RefreshToken != "rt" {
		t.Errorf("tok = %+v", tok)
	}
	if !strings.Contains(out.String(), "AAAA-BBBB") {
		t.Errorf("user code not shown: %s", out.String())
	}
}

func TestParseCallbackInput(t *testing.T) {
	tests := []struct {
		name               string
		in                 string
		wantOK             bool
		code, state, cbErr string
	}{
		{name: "full url", in: "http://localhost:54545/callback?code=abc&state=xyz", wantOK: true, code: "abc", state: "xyz"},
		{name: "url with surrounding space", in: "  http://127.0.0.1:54545/callback?code=abc&state=xyz \n", wantOK: true, code: "abc", state: "xyz"},
		{name: "bare query", in: "?code=abc&state=xyz", wantOK: true, code: "abc", state: "xyz"},
		{name: "url carrying error", in: "http://localhost:54545/callback?error=access_denied", wantOK: true, cbErr: "access_denied"},
		{name: "url without code or error", in: "http://localhost:54545/callback?foo=bar", wantOK: false},
		{name: "url without query", in: "http://localhost:54545/callback", wantOK: false},
		{name: "code#state pair", in: "abc#xyz", wantOK: true, code: "abc", state: "xyz"},
		{name: "empty code in pair", in: "#xyz", wantOK: false},
		{name: "bare code", in: "abc", wantOK: true, code: "abc"},
		{name: "empty", in: "   ", wantOK: false},
		{name: "prose is not a code", in: "paste it here", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cb, ok := parseCallbackInput(tt.in)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if cb.code != tt.code || cb.state != tt.state || cb.err != tt.cbErr {
				t.Errorf("got %+v, want code=%q state=%q err=%q", cb, tt.code, tt.state, tt.cbErr)
			}
		})
	}
}

// pasteOnOpen returns an OpenURL func that writes lines into w once the auth URL
// is known, simulating a user pasting the redirect back into the terminal. The
// final line carries the real state so the CSRF check passes.
func pasteOnOpen(t *testing.T, w io.WriteCloser, port int, prefix ...string) func(string) error {
	t.Helper()
	return func(u string) error {
		pu, err := url.Parse(u)
		if err != nil {
			return err
		}
		state := pu.Query().Get("state")
		go func() {
			defer w.Close()
			for _, line := range prefix {
				_, _ = io.WriteString(w, line+"\n")
			}
			_, _ = fmt.Fprintf(w, "http://localhost:%d/callback?code=abc&state=%s\n", port, state)
		}()
		return nil
	}
}

func TestClaude_PastedURL(t *testing.T) {
	port := freePort(t)
	doer := mocks.NewHTTPDoer(t)
	doer.EXPECT().Do(mock.Anything).Return(tokenResp(), nil)
	pr, pw := io.Pipe()
	var out strings.Builder

	tok, err := Claude(context.Background(), Options{
		Port: port, HTTP: doer, In: pr, Out: &out,
		OpenURL: pasteOnOpen(t, pw, port), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Claude: %v", err)
	}
	if tok.AccessToken != "acc" {
		t.Errorf("token = %+v", tok)
	}
	if !strings.Contains(out.String(), "paste the URL") {
		t.Errorf("no paste prompt in output: %s", out.String())
	}
}

func TestClaude_PastedURLAfterGarbage(t *testing.T) {
	port := freePort(t)
	doer := mocks.NewHTTPDoer(t)
	doer.EXPECT().Do(mock.Anything).Return(tokenResp(), nil)
	pr, pw := io.Pipe()
	var out strings.Builder

	tok, err := Claude(context.Background(), Options{
		Port: port, HTTP: doer, In: pr, Out: &out,
		OpenURL: pasteOnOpen(t, pw, port, "", "oops wrong thing"),
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Claude: %v", err)
	}
	if tok.AccessToken != "acc" {
		t.Errorf("token = %+v", tok)
	}
	if !strings.Contains(out.String(), "not a callback URL") {
		t.Errorf("garbage line not reported: %s", out.String())
	}
}

func TestClaude_PortInUseFallsBackToPaste(t *testing.T) {
	port := freePort(t)
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	doer := mocks.NewHTTPDoer(t)
	doer.EXPECT().Do(mock.Anything).Return(tokenResp(), nil)
	var out strings.Builder

	// A bare code (no state) is accepted: there is no redirect to compare against.
	tok, err := Claude(context.Background(), Options{
		Port: port, NoBrowser: true, HTTP: doer, In: strings.NewReader("abc\n"), Out: &out,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Claude: %v", err)
	}
	if tok.AccessToken != "acc" {
		t.Errorf("token = %+v", tok)
	}
	if !strings.Contains(out.String(), "unavailable") {
		t.Errorf("port fallback not reported: %s", out.String())
	}
}

func TestAntigravity_Flow(t *testing.T) {
	client := antigravity.Client{ID: "cid", Secret: "sec"}
	body := func(s string) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(s))}
	}
	tests := []struct {
		name      string
		replies   []string
		badState  bool
		wantErr   bool
		wantEmail string
	}{
		{name: "ok", replies: []string{
			`{"access_token":"a","refresh_token":"r","expires_in":3600}`,
			`{"email":"alice@example.com"}`,
			`{"cloudaicompanionProject":"proj-1"}`,
		}, wantEmail: "alice@example.com"},
		{name: "no refresh token", replies: []string{`{"access_token":"a"}`}, wantErr: true},
		{name: "state mismatch", badState: true, wantErr: true},
		{name: "exchange fails", replies: []string{`{}`}, wantErr: true},
		{name: "email fails", replies: []string{`{"access_token":"a","refresh_token":"r"}`, `{}`}, wantErr: true},
		{name: "project fails", replies: []string{`{"access_token":"a","refresh_token":"r"}`, `{"email":"alice@example.com"}`, `x`}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := freePort(t)
			doer := mocks.NewHTTPDoer(t)
			i := 0
			if len(tt.replies) > 0 {
				doer.EXPECT().Do(mock.Anything).RunAndReturn(func(*http.Request) (*http.Response, error) {
					r := body(tt.replies[i])
					i++
					return r, nil
				})
			}
			open := func(u string) error {
				pu, _ := url.Parse(u)
				state := pu.Query().Get("state")
				if tt.badState {
					state = "forged"
				}
				go func() {
					resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/oauth-callback?code=abc&state=%s", port, state))
					if err == nil {
						_ = resp.Body.Close()
					}
				}()
				return nil
			}
			res, err := Antigravity(context.Background(), Options{
				Port: port, HTTP: doer, OpenURL: open, Timeout: 5 * time.Second, PollInterval: time.Millisecond,
			}, client, "https://cc.example")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if !tt.wantErr && (res.Email != tt.wantEmail || res.ProjectID != "proj-1" || res.Tokens.RefreshToken != "r") {
				t.Errorf("res = %+v", res)
			}
		})
	}
}

func TestAntigravity_DefaultsTimeout(t *testing.T) {
	// Default port may be busy on a dev box; a paste reader keeps the bind
	// failure non-fatal, and a cancelled context ends the wait.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Antigravity(ctx, Options{NoBrowser: true, In: strings.NewReader("")}, antigravity.Client{ID: "i", Secret: "s"}, "")
	if err == nil {
		t.Fatal("expected context error")
	}
}
