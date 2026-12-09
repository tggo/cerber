package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tggo/cerber/internal/config"
	"github.com/tggo/cerber/internal/provider"
	providermocks "github.com/tggo/cerber/internal/provider/mocks"

	"github.com/stretchr/testify/mock"
)

// chatterResp builds an OpenAI-format provider.Response.
func chatterResp(status int, body string) *provider.Response {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	return &provider.Response{
		Status: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Credential: "oai",
	}
}

func registerChatter(t *testing.T, s *Server, name string) *providermocks.Chatter {
	t.Helper()
	c := providermocks.NewChatter(t)
	c.EXPECT().Name().Return(name)
	s.RegisterChatter(c)
	return c
}

func TestOpenAITargets(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"gpt-4o", "gemini-2"}}})

	// Header override wins over config.
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Cerber-Fallback", "a, b ,, c")
	if got := s.openAITargets(r, "claude-x"); strings.Join(got, ",") != "claude-x,a,b,c" {
		t.Errorf("header targets = %v", got)
	}
	// Config chain by prefix match.
	r2 := httptest.NewRequest("POST", "/", nil)
	if got := s.openAITargets(r2, "claude-opus"); strings.Join(got, ",") != "claude-opus,gpt-4o,gemini-2" {
		t.Errorf("config targets = %v", got)
	}
	// No matching chain → just the model.
	if got := s.openAITargets(r2, "gpt-4o"); strings.Join(got, ",") != "gpt-4o" {
		t.Errorf("no-chain targets = %v", got)
	}
}

func TestFallback_AnthropicDownToChatter(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	chatter := registerChatter(t, s, "openai")
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"gpt-4o"}}})

	// Primary (anthropic) returns 503 → retryable; fallback chatter succeeds.
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(503, "application/json", `{"error":"overloaded"}`), nil).Once()
	chatter.EXPECT().Chat(mock.Anything,
		mock.MatchedBy(func(b []byte) bool { return strings.Contains(string(b), "gpt-4o") }),
		false, mock.Anything).
		Return(chatterResp(200, `{"id":"cmpl","object":"chat.completion"}`), nil).Once()

	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"claude-x","stream":false,"messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback result = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "cmpl") {
		t.Errorf("body = %q, want chatter response", rec.Body.String())
	}
}

func TestFallback_4xxIsTerminal(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	// Chatter registered but must NOT be called: a 4xx is a client error.
	registerChatter(t, s, "openai")
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"gpt-4o"}}})

	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(400, "application/json", `{"error":"bad request"}`), nil).Once()

	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"claude-x","stream":false,"messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("4xx result = %d, want 400 (no fallback)", rec.Code)
	}
}

func TestFallback_HeaderOverride(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	chatter := registerChatter(t, s, "openai")

	// No config fallbacks; the client supplies the chain via header.
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(503, "application/json", `{"error":"down"}`), nil).Once()
	chatter.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).
		Return(chatterResp(200, `{"id":"viahdr"}`), nil).Once()

	r := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"claude-x","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer "+clientKey)
	r.Header.Set("X-Cerber-Fallback", "gpt-4o")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "viahdr") {
		t.Fatalf("header fallback = %d %q", rec.Code, rec.Body.String())
	}
}

func TestFallback_SkipsUnroutableTarget(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	chatter := registerChatter(t, s, "openai")
	// Chain: anthropic (down) → unroutable junk (skipped) → gpt-4o (succeeds).
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"zzz-unknown-model", "gpt-4o"}}})

	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(503, "application/json", `{"error":"down"}`), nil).Once()
	chatter.EXPECT().Chat(mock.Anything,
		mock.MatchedBy(func(b []byte) bool { return strings.Contains(string(b), "gpt-4o") }),
		false, mock.Anything).
		Return(chatterResp(200, `{"id":"ok"}`), nil).Once()

	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"claude-x","stream":false,"messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("skip-unroutable = %d %q", rec.Code, rec.Body.String())
	}
}

func TestFallback_AllExhausted(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	chatter := registerChatter(t, s, "openai")
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"gpt-4o"}}})

	// Both targets fail; the last target's error is surfaced.
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(503, "application/json", `{"error":"down"}`), nil).Once()
	chatter.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).
		Return(chatterResp(503, `{"error":"also down"}`), nil).Once()

	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"claude-x","stream":false,"messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("all-exhausted result = %d, want 503", rec.Code)
	}
}

func TestRoute_GeminiPrefersAntigravity(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	registerChatter(t, s, "gemini")
	if got := s.route("gemini-2.5-flash"); got != "gemini" {
		t.Fatalf("without antigravity = %q", got)
	}
	agy := providermocks.NewFilteredChatter(t)
	agy.EXPECT().Name().Return("antigravity").Maybe()
	agy.EXPECT().Serves("gemini-2.5-flash").Return(true).Maybe()
	s.RegisterChatter(agy)
	// Even when discovery lists the model under gemini, an allowed model goes to antigravity.
	s.setProviderModels("gemini", []string{"gemini-2.5-flash"})
	if got := s.route("gemini-2.5-flash"); got != "antigravity" {
		t.Fatalf("with antigravity = %q", got)
	}
	// A configured route still overrides.
	s.SetRoutes([]config.Route{{Prefix: "gemini", Provider: "gemini"}})
	if got := s.route("gemini-2.5-flash"); got != "gemini" {
		t.Fatalf("configured route = %q", got)
	}
}

func TestFallback_AntigravityToGemini(t *testing.T) {
	const body = `{"model":"gemini-3-pro","stream":false,"messages":[{"role":"user","content":"hi"}]}`
	tests := []struct {
		name     string
		agy      func(c *providermocks.FilteredChatter)
		gemini   func(c *providermocks.Chatter)
		wantCode int
		wantBody string
	}{
		{
			name: "subscription serves",
			agy: func(c *providermocks.FilteredChatter) {
				c.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(chatterResp(200, `{"id":"agy"}`), nil).Once()
			},
			wantCode: 200, wantBody: "agy",
		},
		{
			name: "quota exhausted falls back to api key",
			agy: func(c *providermocks.FilteredChatter) {
				c.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(nil, io.ErrUnexpectedEOF).Once()
			},
			gemini: func(c *providermocks.Chatter) {
				c.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(chatterResp(200, `{"id":"key"}`), nil).Once()
			},
			wantCode: 200, wantBody: "key",
		},
		{
			name: "5xx falls back",
			agy: func(c *providermocks.FilteredChatter) {
				c.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(chatterResp(503, `{}`), nil).Once()
			},
			gemini: func(c *providermocks.Chatter) {
				c.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(chatterResp(200, `{"id":"key"}`), nil).Once()
			},
			wantCode: 200, wantBody: "key",
		},
		{
			name: "4xx is terminal",
			agy: func(c *providermocks.FilteredChatter) {
				c.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(chatterResp(400, `{"error":"bad"}`), nil).Once()
			},
			wantCode: 400, wantBody: "bad",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newServer(t, newStore(t, 1))
			agy := providermocks.NewFilteredChatter(t)
			agy.EXPECT().Name().Return("antigravity").Maybe()
			agy.EXPECT().Serves(mock.Anything).Return(true).Maybe()
			s.RegisterChatter(agy)
			gem := providermocks.NewChatter(t)
			gem.EXPECT().Name().Return("gemini").Maybe()
			s.RegisterChatter(gem)
			s.SetProviderFallback("antigravity", "gemini")
			tt.agy(agy)
			if tt.gemini != nil {
				tt.gemini(gem)
			}
			rec := do(t, s.Handler(), "POST", "/v1/chat/completions", body, clientKey)
			if rec.Code != tt.wantCode || !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("got %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestOpenAIAttempts_FallbackNeedsChatter(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	agy := providermocks.NewFilteredChatter(t)
	agy.EXPECT().Name().Return("antigravity").Maybe()
	agy.EXPECT().Serves("gemini-x").Return(true).Maybe()
	agy.EXPECT().Serves(mock.Anything).Return(false).Maybe()
	s.RegisterChatter(agy)
	s.SetProviderFallback("antigravity", "gemini") // gemini not registered
	got := s.openAIAttempts([]string{"gemini-x", "claude-y"})
	if len(got) != 2 || got[0] != (openAIAttempt{"gemini-x", "antigravity"}) || got[1] != (openAIAttempt{"claude-y", "anthropic"}) {
		t.Fatalf("attempts = %+v", got)
	}
}

func TestRoute_AntigravityOnlyForAllowedModels(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	agy := providermocks.NewFilteredChatter(t)
	agy.EXPECT().Name().Return("antigravity").Maybe()
	agy.EXPECT().Serves("gemini-4-neon-medium").Return(true)
	agy.EXPECT().Serves("gemini-2.5-flash").Return(false)
	s.RegisterChatter(agy)
	if got := s.route("gemini-4-neon-medium"); got != "antigravity" {
		t.Fatalf("allowed model routed to %q", got)
	}
	if got := s.route("gemini-2.5-flash"); got != "gemini" {
		t.Fatalf("non-allowed model routed to %q", got)
	}
}
