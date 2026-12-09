package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"

	authagy "github.com/tggo/cerber/internal/auth/antigravity"
	"github.com/tggo/cerber/internal/config"
	"github.com/tggo/cerber/internal/credential"
	"github.com/tggo/cerber/internal/provider"
	"github.com/tggo/cerber/internal/provider/mocks"
)

var t0 = time.Unix(10_000, 0)

func store(t *testing.T, creds ...config.Credential) *credential.Store {
	t.Helper()
	s, err := credential.NewStore(creds)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func oauth(name, proj string, exp time.Time) config.Credential {
	return config.Credential{Type: config.CredentialOAuth, Name: name, AccessToken: "at-" + name, RefreshToken: "rt-" + name, ExpiresAt: exp, ProjectID: proj}
}

func resp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func newP(s *credential.Store, d provider.HTTPDoer, refresh RefreshFunc, persist PersistFunc) *Provider {
	p := New("https://cc.example/", s, d, refresh, persist)
	p.now = func() time.Time { return t0 }
	return p
}

const okInner = `{"candidates":[{"content":{"parts":[{"text":"pong"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1}}`

const chatBody = `{"model":"gemini-3-pro","messages":[{"role":"user","content":"hi"}]}`

func TestChat_NonStream(t *testing.T) {
	d := mocks.NewHTTPDoer(t)
	var env map[string]any
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://cc.example/v1internal:generateContent" {
			t.Errorf("url = %s", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer at-a" || r.Header.Get("User-Agent") != authagy.UserAgent {
			t.Errorf("headers = %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &env)
		return resp(200, `{"response":`+okInner+`,"traceId":"x"}`), nil
	})
	p := newP(store(t, oauth("a", "proj-1", t0.Add(time.Hour))), d, nil, nil)
	out, err := p.Chat(context.Background(), []byte(chatBody), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out.Body)
	if !strings.Contains(string(b), `"content":"pong"`) || out.Credential != "a" {
		t.Errorf("out = %s cred=%s", b, out.Credential)
	}
	if env["model"] != "gemini-3-pro" || env["project"] != "proj-1" || env["requestType"] != "agent" || !strings.HasPrefix(env["requestId"].(string), "agent-") {
		t.Errorf("envelope = %v", env)
	}
	inner := env["request"].(map[string]any)
	if _, ok := inner["contents"]; !ok || !strings.HasPrefix(inner["sessionId"].(string), "-") {
		t.Errorf("inner = %v", inner)
	}
	if p.Name() != "antigravity" || p.BaseURL() != "https://cc.example" {
		t.Error("name/baseurl")
	}
}

func TestChat_Stream(t *testing.T) {
	d := mocks.NewHTTPDoer(t)
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://cc.example/v1internal:streamGenerateContent?alt=sse" {
			t.Errorf("url = %s", r.URL)
		}
		return resp(200, "data: {\"response\":"+okInner+"}\n\n"), nil
	})
	p := newP(store(t, oauth("a", "p", time.Time{})), d, nil, nil)
	out, err := p.Chat(context.Background(), []byte(chatBody), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out.Body)
	if !strings.Contains(string(b), "pong") || !strings.Contains(string(b), "[DONE]") {
		t.Errorf("stream = %s", b)
	}
}

func TestChat_Errors(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		reply      *http.Response
		wantStatus int
		wantErr    bool
		badReq     bool
	}{
		{name: "untranslatable", body: `{`, badReq: true, wantErr: true},
		{name: "upstream 500 relayed", body: chatBody, reply: resp(500, `boom`), wantStatus: 500},
		{name: "bad envelope", body: chatBody, reply: resp(200, `{"traceId":"x"}`), wantErr: true},
		{name: "bad json", body: chatBody, reply: resp(200, `x`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := mocks.NewHTTPDoer(t)
			if tt.reply != nil {
				d.EXPECT().Do(mock.Anything).Return(tt.reply, nil)
			}
			p := newP(store(t, oauth("a", "p", time.Time{})), d, nil, nil)
			out, err := p.Chat(context.Background(), []byte(tt.body), false, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			var bad *provider.BadRequestError
			if errors.As(err, &bad) != tt.badReq {
				t.Errorf("bad request = %v", err)
			}
			if tt.wantStatus != 0 && out.Status != tt.wantStatus {
				t.Errorf("status = %d", out.Status)
			}
		})
	}
}

func TestChat_RefreshesNearExpiryAndPersists(t *testing.T) {
	d := mocks.NewHTTPDoer(t)
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer new" {
			t.Errorf("auth = %s", r.Header.Get("Authorization"))
		}
		return resp(200, `{"response":`+okInner+`}`), nil
	})
	var persisted string
	refresh := func(_ context.Context, rt string) (credential.OAuthTokens, error) {
		if rt != "rt-a" {
			t.Errorf("refresh token = %s", rt)
		}
		return credential.OAuthTokens{AccessToken: "new", ExpiresAt: t0.Add(time.Hour)}, nil
	}
	p := newP(store(t, oauth("a", "p", t0.Add(time.Minute))), d, refresh, func(name string, tok credential.OAuthTokens) { persisted = name + ":" + tok.AccessToken })
	if _, err := p.Chat(context.Background(), []byte(chatBody), false, nil); err != nil {
		t.Fatal(err)
	}
	if persisted != "a:new" {
		t.Errorf("persisted = %q", persisted)
	}
}

func TestChat_401ForcesRefreshAndRetries(t *testing.T) {
	d := mocks.NewHTTPDoer(t)
	calls := 0
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return resp(401, `{}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer new" {
			t.Errorf("retry auth = %s", r.Header.Get("Authorization"))
		}
		return resp(200, `{"response":`+okInner+`}`), nil
	})
	refresh := func(context.Context, string) (credential.OAuthTokens, error) {
		return credential.OAuthTokens{AccessToken: "new", ExpiresAt: t0.Add(time.Hour)}, nil
	}
	p := newP(store(t, oauth("a", "p", t0.Add(time.Hour))), d, refresh, nil)
	out, err := p.Chat(context.Background(), []byte(chatBody), false, nil)
	if err != nil || out.Status != 200 || calls != 2 {
		t.Fatalf("out=%v err=%v calls=%d", out, err, calls)
	}
}

func TestChat_RefreshFailureRotates(t *testing.T) {
	d := mocks.NewHTTPDoer(t)
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer at-b" {
			t.Errorf("used %s", r.Header.Get("Authorization"))
		}
		return resp(200, `{"response":`+okInner+`}`), nil
	})
	refresh := func(_ context.Context, rt string) (credential.OAuthTokens, error) {
		return credential.OAuthTokens{}, errors.New("invalid_grant")
	}
	// a is expired and cannot refresh; b has a valid token.
	p := newP(store(t, oauth("a", "p", t0.Add(-time.Minute)), oauth("b", "p", t0.Add(time.Hour))), d, refresh, nil)
	out, err := p.Chat(context.Background(), []byte(chatBody), false, nil)
	if err != nil || out.Credential != "b" {
		t.Fatalf("out=%v err=%v", out, err)
	}
}

func TestChat_401RefreshFails(t *testing.T) {
	d := mocks.NewHTTPDoer(t)
	d.EXPECT().Do(mock.Anything).Return(resp(401, `{}`), nil).Once()
	refresh := func(context.Context, string) (credential.OAuthTokens, error) {
		return credential.OAuthTokens{}, errors.New("nope")
	}
	p := newP(store(t, oauth("a", "p", t0.Add(time.Hour))), d, refresh, nil)
	if _, err := p.Chat(context.Background(), []byte(chatBody), false, nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestProbeCredential(t *testing.T) {
	tests := []struct {
		name    string
		reply   *http.Response
		want    string
		wantErr error
		anyErr  bool
	}{
		{name: "gemini only", reply: resp(200, `{"models":{"gemini-3-pro":{},"claude-sonnet-4-5":{},"chat_1":{},"gemini-2.5-flash":{}}}`), want: "gemini-2.5-flash,gemini-3-pro"},
		{name: "403", reply: resp(403, `{}`), wantErr: provider.ErrInvalidCredential},
		{name: "500", reply: resp(500, `{}`), anyErr: true},
		{name: "bad json", reply: resp(200, `x`), anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := mocks.NewHTTPDoer(t)
			d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(r.Body)
				if r.URL.Path != "/v1internal:fetchAvailableModels" || string(b) != `{"project":"proj-1"}` {
					t.Errorf("req %s %s", r.URL, b)
				}
				return tt.reply, nil
			})
			s := store(t, oauth("a", "proj-1", time.Time{}))
			got, err := newP(s, d, nil, nil).ProbeCredential(context.Background(), s.All()[0])
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) || tt.anyErr && err == nil {
				t.Fatalf("err = %v", err)
			}
			if strings.Join(got, ",") != tt.want {
				t.Errorf("models = %v", got)
			}
		})
	}
}

func TestProbeCredential_Edge(t *testing.T) {
	s := store(t, config.Credential{Type: config.CredentialAPIKey, Name: "k", Key: "x"}, oauth("o", "", time.Time{}))
	d := mocks.NewHTTPDoer(t)
	p := newP(s, d, nil, nil)
	if _, err := p.ProbeCredential(context.Background(), s.All()[0]); !errors.Is(err, provider.ErrInvalidCredential) {
		t.Errorf("api key err = %v", err)
	}
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if string(b) != `{}` {
			t.Errorf("no-project body = %s", b)
		}
		return nil, errors.New("down")
	})
	if _, err := p.ProbeCredential(context.Background(), s.All()[1]); err == nil {
		t.Error("transport error swallowed")
	}
}

func TestRefreshAll(t *testing.T) {
	s := store(t,
		oauth("soon", "p", t0.Add(10*time.Minute)),
		oauth("later", "p", t0.Add(2*time.Hour)),
		oauth("broken", "p", t0.Add(time.Minute)),
	)
	var refreshed, persisted []string
	refresh := func(_ context.Context, rt string) (credential.OAuthTokens, error) {
		refreshed = append(refreshed, rt)
		if rt == "rt-broken" {
			return credential.OAuthTokens{}, errors.New("invalid_grant")
		}
		return credential.OAuthTokens{AccessToken: "n", ExpiresAt: t0.Add(time.Hour)}, nil
	}
	p := newP(s, mocks.NewHTTPDoer(t), refresh, func(n string, _ credential.OAuthTokens) { persisted = append(persisted, n) })
	p.RefreshAll(context.Background(), 30*time.Minute)
	if strings.Join(refreshed, ",") != "rt-soon,rt-broken" || strings.Join(persisted, ",") != "soon" {
		t.Errorf("refreshed=%v persisted=%v", refreshed, persisted)
	}
	for _, info := range s.List() {
		if info.Name == "broken" && (info.Healthy || !info.HealthChecked) {
			t.Errorf("broken not marked unhealthy: %+v", info)
		}
	}
	// No refresher configured → no-op.
	newP(s, mocks.NewHTTPDoer(t), nil, nil).RefreshAll(context.Background(), time.Hour)
}

func TestWrapAndSession(t *testing.T) {
	a, _ := wrap("m", "", []byte(`{"contents":[{"role":"user","parts":[{"text":"same"}]}],"safetySettings":[1]}`))
	b, _ := wrap("m", "", []byte(`{"contents":[{"role":"user","parts":[{"text":"same"}]}]}`))
	var ea, eb map[string]any
	_ = json.Unmarshal(a, &ea)
	_ = json.Unmarshal(b, &eb)
	ia, ib := ea["request"].(map[string]any), eb["request"].(map[string]any)
	if ia["sessionId"] != ib["sessionId"] {
		t.Error("session id not stable for the same first user text")
	}
	if _, ok := ia["safetySettings"]; ok {
		t.Error("safetySettings kept")
	}
	if _, ok := ea["project"]; ok {
		t.Error("empty project sent")
	}
	if ea["requestId"] == eb["requestId"] {
		t.Error("request id not unique")
	}
	if sessionID(nil) == sessionID(nil) {
		t.Error("random session id repeated")
	}
	if _, err := wrap("m", "", []byte(`[`)); err == nil {
		t.Error("bad body accepted")
	}
}

func TestUnwrapSSE(t *testing.T) {
	in := "data: {\"response\":{\"a\":1}}\n\n: keepalive\ndata: notjson\n"
	var out strings.Builder
	if err := unwrapSSE(&out, strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	want := "data: {\"a\":1}\n\n: keepalive\ndata: notjson\n"
	if out.String() != want {
		t.Errorf("got %q", out.String())
	}
}

func TestNew_DefaultBase(t *testing.T) {
	if New("", nil, nil, nil, nil).BaseURL() != authagy.DefaultBase {
		t.Error("default base")
	}
}

func TestServes_AllowList(t *testing.T) {
	p := New("https://cc.example/", nil, nil, nil, nil)
	if !p.Serves("gemini-2.5-flash") || p.Serves("claude-sonnet-5-5-medium") {
		t.Fatal("without an allow-list every gemini* (and only gemini*) model is served")
	}
	p.SetModels([]string{"gemini-4-*-medium"})
	for model, want := range map[string]bool{
		"gemini-4-neon-medium":   true,
		"gemini-4-carbon-medium": true,
		"gemini-4-neon-high":     false,
		"gemini-2.5-flash":       false,
		"gemini-3.1-flash-lite":  false,
	} {
		if got := p.Serves(model); got != want {
			t.Errorf("Serves(%q) = %v, want %v", model, got, want)
		}
	}
	_, err := p.Chat(context.Background(), []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`), false, nil)
	var bad *provider.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("model off the allow-list: err = %v, want BadRequestError", err)
	}
}
