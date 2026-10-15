package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tggo/cerber/internal/access"
	"github.com/tggo/cerber/internal/config"
	"github.com/tggo/cerber/internal/credential"
	"github.com/tggo/cerber/internal/provider"
	anthropicpkg "github.com/tggo/cerber/internal/provider/anthropic"
	providermocks "github.com/tggo/cerber/internal/provider/mocks"
	"github.com/tggo/cerber/internal/server/mocks"
	"github.com/tggo/cerber/internal/translator"
	"github.com/tggo/cerber/internal/usage"

	"github.com/stretchr/testify/mock"
)

const clientKey = "client-key"

func newStore(t *testing.T, n int) *credential.Store {
	t.Helper()
	var cfgs []config.Credential
	for i := 0; i < n; i++ {
		cfgs = append(cfgs, config.Credential{Type: config.CredentialAPIKey, Key: "k"})
	}
	s, err := credential.NewStore(cfgs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newServer(t *testing.T, store *credential.Store) (*Server, *mocks.Upstream) {
	up := mocks.NewUpstream(t)
	s := New(access.New([]string{clientKey}), store, up, nil, nil)
	return s, up
}

func oauthStore(t *testing.T, accessToken string, expiresAt time.Time) *credential.Store {
	t.Helper()
	s, err := credential.NewStore([]config.Credential{{
		Type: config.CredentialOAuth, Name: "o", AccessToken: accessToken,
		RefreshToken: "refresh-0", ExpiresAt: expiresAt,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func resp(status int, ct, body string) *http.Response {
	h := http.Header{}
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func do(t *testing.T, h http.Handler, method, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestHealthz(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	rec := do(t, s.Handler(), "GET", "/healthz", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok") {
		t.Errorf("healthz = %d %q", rec.Code, rec.Body.String())
	}
}

func TestAuth_Rejected(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	h := s.Handler()
	for _, path := range []string{"/v1/messages", "/v1/chat/completions"} {
		rec := do(t, h, "POST", path, `{}`, "wrong")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with bad key = %d, want 401", path, rec.Code)
		}
	}
}

func TestAllowLocalhost(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	s.SetAllowLocalhost(true)
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"ok"}`), nil)
	h := s.Handler()

	// loopback with NO key -> allowed
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`))
	r.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Errorf("loopback no-key = %d, want 200", rec.Code)
	}

	// non-loopback with NO key -> still 401
	r2 := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`))
	r2.RemoteAddr = "8.8.8.8:5555"
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusUnauthorized {
		t.Errorf("remote no-key = %d, want 401", rec2.Code)
	}
}

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:80": true, "[::1]:80": true, "8.8.8.8:80": false,
		"192.0.2.1:1234": false, "garbage": false,
	}
	for in, want := range cases {
		if got := isLoopback(in); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNative_Passthrough(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"msg_1"}`), nil)
	rec := do(t, s.Handler(), "POST", "/v1/messages", `{"model":"claude","stream":false}`, clientKey)
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	if rec.Body.String() != `{"id":"msg_1"}` {
		t.Errorf("body %q", rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("ct %q", rec.Header().Get("Content-Type"))
	}
}

// loggedClientFor returns the recorded Client attribution of the most recent
// /v1/messages entry in the recent-requests log (read with an authorized key).
func loggedClientFor(t *testing.T, h http.Handler, adminKey string) string {
	t.Helper()
	body := do(t, h, "GET", "/admin/requests", "", adminKey).Body.String()
	var out struct {
		Requests []struct {
			Client   string `json:"client"`
			Endpoint string `json:"endpoint"`
		} `json:"requests"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode /admin/requests: %v\n%s", err, body)
	}
	for _, e := range out.Requests {
		if e.Endpoint == "/v1/messages" {
			return e.Client
		}
	}
	t.Fatalf("no /v1/messages entry in log: %s", body)
	return ""
}

// postLoopback issues a POST from a loopback RemoteAddr with an optional bearer
// key, mimicking a call arriving through a TLS-terminating reverse proxy.
func postLoopback(t *testing.T, h http.Handler, path, body, key string) int {
	t.Helper()
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:5555"
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code
}

// TestAllowLocalhost_KeyFirstAttribution proves per-program spend attribution
// survives the localhost bypass: a managed key presented from loopback (as
// happens behind Caddy) is attributed to that key, while no-key / unknown-key
// loopback calls still land in the shared "localhost" bucket with a 200.
func TestAllowLocalhost_KeyFirstAttribution(t *testing.T) {
	s, up, key := managedKeyServer(t, access.Limits{})
	s.SetAllowLocalhost(true) // reverse-proxy style: every call arrives from loopback
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"ok"}`), nil)
	h := s.Handler()

	// loopback + valid managed key -> attributed to the key, NOT "localhost".
	if code := postLoopback(t, h, "/v1/messages", `{"model":"claude"}`, key); code != 200 {
		t.Fatalf("loopback+key = %d, want 200", code)
	}
	if got := loggedClientFor(t, h, key); got != "mk" {
		t.Errorf("loopback+managed-key attributed to %q, want \"mk\"", got)
	}

	// loopback + no key -> allowed, attributed to "localhost".
	if code := postLoopback(t, h, "/v1/messages", `{"model":"claude"}`, ""); code != 200 {
		t.Fatalf("loopback+no-key = %d, want 200", code)
	}
	if got := loggedClientFor(t, h, key); got != "localhost" {
		t.Errorf("loopback+no-key attributed to %q, want \"localhost\"", got)
	}

	// loopback + unknown key -> still allowed (don't 401 local callers), "localhost".
	if code := postLoopback(t, h, "/v1/messages", `{"model":"claude"}`, "cer_unknown_bogus"); code != 200 {
		t.Fatalf("loopback+unknown-key = %d, want 200", code)
	}
	if got := loggedClientFor(t, h, key); got != "localhost" {
		t.Errorf("loopback+unknown-key attributed to %q, want \"localhost\"", got)
	}
}

// TestAllowLocalhost_KeyGovernanceEnforcedFromLoopback proves a managed key's
// budget/rate limits are enforced even when the call arrives from loopback —
// the localhost bypass must not become a governance escape hatch.
func TestAllowLocalhost_KeyGovernanceEnforcedFromLoopback(t *testing.T) {
	s, _, key := managedKeyServer(t, access.Limits{MaxCostUSD: 1.0, BudgetPeriod: "hour"})
	s.SetAllowLocalhost(true)
	s.keys.Charge("mk", 2.0, 0) // over budget
	if code := postLoopback(t, s.Handler(), "/v1/messages", `{"model":"claude"}`, key); code != http.StatusPaymentRequired {
		t.Fatalf("over-budget managed key from loopback = %d, want 402", code)
	}
}

func TestNative_CacheInjection_ReachesUpstream(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	s.SetCacheConfig(anthropicpkg.CacheOptions{Enabled: true, Strategy: anthropicpkg.CacheModerate, MinTokens: 1024})
	var sent []byte
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, body []byte, _ bool, _ *credential.Credential, _ http.Header) (*http.Response, error) {
			sent = append([]byte(nil), body...)
			return resp(200, "application/json", `{"id":"x"}`), nil
		})
	bigSys := strings.Repeat("stable system context ", 400) // > 4KB -> above MinTokens
	body := `{"model":"claude","system":"` + bigSys + `","messages":[{"role":"user","content":"hi"}]}`
	if rec := do(t, s.Handler(), "POST", "/v1/messages", body, clientKey); rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	if !strings.Contains(string(sent), `"cache_control"`) {
		t.Errorf("cache_control not injected into upstream body: %s", sent)
	}
}

func TestNative_CacheInjection_DisabledByDefault(t *testing.T) {
	s, up := newServer(t, newStore(t, 1)) // no SetCacheConfig
	var sent []byte
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, body []byte, _ bool, _ *credential.Credential, _ http.Header) (*http.Response, error) {
			sent = append([]byte(nil), body...)
			return resp(200, "application/json", `{"id":"x"}`), nil
		})
	bigSys := strings.Repeat("stable system context ", 400)
	body := `{"model":"claude","system":"` + bigSys + `","messages":[{"role":"user","content":"hi"}]}`
	do(t, s.Handler(), "POST", "/v1/messages", body, clientKey)
	if strings.Contains(string(sent), `"cache_control"`) {
		t.Error("cache_control must NOT be injected when caching is disabled (default passthrough)")
	}
}

func TestNative_StreamFlagDetected(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	var gotStream bool
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, stream bool, _ *credential.Credential, _ http.Header) (*http.Response, error) {
			gotStream = stream
			return resp(200, "text/event-stream", "event: x\n"), nil
		})
	do(t, s.Handler(), "POST", "/v1/messages", `{"stream":true}`, clientKey)
	if !gotStream {
		t.Error("stream flag not detected from body")
	}
}

func TestNative_ForwardsUpstreamHeaders(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.15")
	h.Set("Transfer-Encoding", "chunked") // hop-by-hop, must be dropped
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(&http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`))}, nil)
	rec := do(t, s.Handler(), "POST", "/v1/messages", `{"model":"c"}`, clientKey)
	if got := rec.Header().Get("Anthropic-Ratelimit-Unified-5h-Utilization"); got != "0.15" {
		t.Errorf("ratelimit header not forwarded: %q", got)
	}
	if rec.Header().Get("Transfer-Encoding") != "" {
		t.Error("hop-by-hop Transfer-Encoding should be dropped")
	}
}

func TestNative_StreamRecordsUsage(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	stream := "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1234,\"output_tokens\":1}}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":56}}\n\n"
	up.EXPECT().Send(mock.Anything, mock.Anything, true, mock.Anything, mock.Anything).
		Return(resp(200, "text/event-stream", stream), nil)
	h := s.Handler()
	rec := do(t, h, "POST", "/v1/messages", `{"model":"claude-x","stream":true}`, clientKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"text":"hi"`) {
		t.Fatalf("stream relay = %d %q", rec.Code, rec.Body.String())
	}
	stats := do(t, h, "GET", "/admin/stats", "", clientKey)
	if !strings.Contains(stats.Body.String(), `"input_tokens":1234`) || !strings.Contains(stats.Body.String(), `"output_tokens":56`) {
		t.Errorf("streaming usage not recorded: %s", stats.Body.String())
	}
}

func TestParseAnthropicStreamUsage(t *testing.T) {
	tests := []struct {
		name                         string
		events                       []string
		in, out, cacheRead, cacheWrt int64
	}{
		{"plain start", []string{`{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}`}, 10, 1, 0, 0},
		{"cache in start (Claude Code caches its big prompt)",
			[]string{`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":2000,"cache_read_input_tokens":48000}}}`},
			50010, 0, 48000, 2000},
		{"delta output only",
			[]string{`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90}}}`, `{"type":"message_delta","usage":{"output_tokens":42}}`},
			100, 42, 90, 0},
		{"delta repeats cache cumulatively",
			[]string{`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`, `{"type":"message_delta","usage":{"input_tokens":10,"cache_read_input_tokens":500,"cache_creation_input_tokens":40,"output_tokens":7}}`},
			550, 7, 500, 40},
		{"zeros in delta do not erase start", []string{`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90}}}`, `{"type":"message_delta","usage":{"input_tokens":0,"cache_read_input_tokens":0,"output_tokens":3}}`}, 100, 3, 90, 0},
		{"bad json", []string{`not json`}, 0, 0, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var u translator.Usage
			for _, e := range tc.events {
				parseAnthropicStreamUsage([]byte(e), &u)
			}
			if u.In != tc.in || u.Out != tc.out || u.CacheRead != tc.cacheRead || u.CacheWrite != tc.cacheWrt {
				t.Errorf("usage = %+v, want in %d out %d read %d write %d", u, tc.in, tc.out, tc.cacheRead, tc.cacheWrt)
			}
		})
	}
}

func TestAnthropicUsage_NonStreamSplit(t *testing.T) {
	u := anthropicUsage([]byte(`{"usage":{"input_tokens":5,"output_tokens":9,"cache_creation_input_tokens":100,"cache_read_input_tokens":400}}`))
	if u.In != 505 || u.Out != 9 || u.CacheRead != 400 || u.CacheWrite != 100 {
		t.Errorf("usage = %+v", u)
	}
	if u := anthropicUsage([]byte(`garbage`)); u != (translator.Usage{}) {
		t.Errorf("garbage usage = %+v", u)
	}
}

// Cache split reaches the stats API (totals, per model, per credential, per
// client) and the request log, for both streamed and buffered native calls.
func TestNative_CacheSplitInAPIs(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	s.usage.SetPricing(map[string]usage.Price{"claude-x": {Input: 10, Output: 0}})
	stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":800,\"cache_creation_input_tokens\":100}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n"
	up.EXPECT().Send(mock.Anything, mock.Anything, true, mock.Anything, mock.Anything).
		Return(resp(200, "text/event-stream", stream), nil).Once()
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"usage":{"input_tokens":50,"cache_read_input_tokens":150,"output_tokens":1}}`), nil).Once()
	h := s.Handler()
	do(t, h, "POST", "/v1/messages", `{"model":"claude-x","stream":true}`, clientKey)
	do(t, h, "POST", "/v1/messages", `{"model":"claude-x"}`, clientKey)

	var stats struct {
		Totals       usage.Stat `json:"totals"`
		TotalCost    float64    `json:"total_cost"`
		ByModel      []usage.Entry
		ByCredential []usage.Entry `json:"by_credential"`
	}
	body := do(t, h, "GET", "/admin/stats", "", clientKey).Body.Bytes()
	if err := json.Unmarshal(body, &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Totals.InputTokens != 1200 || stats.Totals.CacheReadTokens != 950 || stats.Totals.CacheWriteTokens != 100 {
		t.Errorf("totals = %+v", stats.Totals)
	}
	// 150 fresh*10 + 950 read*1 + 100 write*12.5 = 1500+950+1250 = 3700 per 1e6
	if want := 3700.0 / 1e6; stats.TotalCost < want-1e-12 || stats.TotalCost > want+1e-12 {
		t.Errorf("total cost = %v, want %v", stats.TotalCost, want)
	}
	if !strings.Contains(string(body), `"cache_read_tokens":950`) {
		t.Errorf("per-entry cache split missing: %s", body)
	}
	for _, e := range stats.ByCredential {
		if e.CacheReadTokens != 950 {
			t.Errorf("credential entry = %+v", e)
		}
	}

	var reqs struct {
		Requests []usage.RequestEvent `json:"requests"`
	}
	if err := json.Unmarshal(do(t, h, "GET", "/admin/requests", "", clientKey).Body.Bytes(), &reqs); err != nil {
		t.Fatal(err)
	}
	var reads, writes int64
	for _, r := range reqs.Requests {
		if r.Endpoint == "/v1/messages" {
			reads += r.CacheReadTokens
			writes += r.CacheWriteTokens
		}
	}
	if reads != 950 || writes != 100 {
		t.Errorf("request log cache read/write = %d/%d, want 950/100", reads, writes)
	}
}

func TestOpenAI_NonStreamTranslated(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	anthropicResp := `{"id":"msg_9","model":"claude","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", anthropicResp), nil)
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions",
		`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != 200 {
		t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
	}
	b := rec.Body.String()
	if !strings.Contains(b, `"object":"chat.completion"`) || !strings.Contains(b, `"content":"hi"`) {
		t.Errorf("not translated: %s", b)
	}
}

func TestOpenAI_BadRequest(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"messages":[]}`, clientKey)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("code %d, want 400", rec.Code)
	}
}

func TestOpenAI_StreamTranslated(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	stream := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"c\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"yo\"}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	up.EXPECT().Send(mock.Anything, mock.Anything, true, mock.Anything, mock.Anything).
		Return(resp(200, "text/event-stream", stream), nil)
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions",
		`{"model":"claude","stream":true,"messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	b := rec.Body.String()
	if !strings.Contains(b, `chat.completion.chunk`) || !strings.Contains(b, `"content":"yo"`) || !strings.Contains(b, "[DONE]") {
		t.Errorf("stream not translated: %s", b)
	}
	if rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Errorf("ct %q", rec.Header().Get("Content-Type"))
	}
}

func TestOpenAI_UpstreamErrorRelayed(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(400, "application/json", `{"error":"bad model"}`), nil)
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions",
		`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "bad model") {
		t.Errorf("relay = %d %q", rec.Code, rec.Body.String())
	}
}

func TestDispatch_RotatesOnRateLimit(t *testing.T) {
	s, up := newServer(t, newStore(t, 2))
	calls := 0
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, _ bool, _ *credential.Credential, _ http.Header) (*http.Response, error) {
			calls++
			if calls == 1 {
				return resp(429, "application/json", `{"error":"rate"}`), nil
			}
			return resp(200, "application/json", `{"id":"ok"}`), nil
		})
	rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok") {
		t.Errorf("expected rotation to succeed: %d %q", rec.Code, rec.Body.String())
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (rotated once)", calls)
	}
}

func TestDispatch_AllCredsFail_502(t *testing.T) {
	s, up := newServer(t, newStore(t, 2))
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(401, "application/json", `{"error":"unauth"}`), nil)
	rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("code %d, want 502", rec.Code)
	}
}

func TestDispatch_TransportError_502(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("dial fail"))
	rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("code %d, want 502", rec.Code)
	}
}

func TestOpenAI_UpstreamUntranslatable_502(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{not valid json`), nil)
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions",
		`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("code %d, want 502", rec.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestReadBody_Error_400(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	r.Body = io.NopCloser(errReader{})
	r.Header.Set("Authorization", "Bearer "+clientKey)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("code %d, want 400", rec.Code)
	}
}

type nonFlusher struct{ http.ResponseWriter }

func TestFlusher_NoopWhenUnsupported(t *testing.T) {
	// nonFlusher embeds ResponseWriter but does not implement http.Flusher.
	f := flusher(nonFlusher{httptest.NewRecorder()})
	f() // must not panic
}

func TestRefresh_BeforeSendWhenExpiring(t *testing.T) {
	now := time.Unix(1000, 0)
	store := oauthStore(t, "stale", now.Add(10*time.Second)) // within skew -> needs refresh
	up := mocks.NewUpstream(t)
	ref := mocks.NewRefresher(t)
	s := New(access.New([]string{clientKey}), store, up, ref, nil)
	s.now = func() time.Time { return now }

	ref.EXPECT().Refresh(mock.Anything, "refresh-0").
		Return(credential.OAuthTokens{AccessToken: "fresh", RefreshToken: "refresh-1", ExpiresAt: now.Add(time.Hour)}, nil)

	var sentToken string
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, _ bool, cred *credential.Credential, _ http.Header) (*http.Response, error) {
			sentToken = cred.AccessToken()
			return resp(200, "application/json", `{"id":"ok"}`), nil
		})

	rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey)
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	if sentToken != "fresh" {
		t.Errorf("expected refreshed token to be used, got %q", sentToken)
	}
}

func TestRefresh_PersistsTokens(t *testing.T) {
	now := time.Unix(1000, 0)
	store := oauthStore(t, "stale", now.Add(time.Second))
	up := mocks.NewUpstream(t)
	ref := mocks.NewRefresher(t)
	s := New(access.New([]string{clientKey}), store, up, ref, nil)
	s.now = func() time.Time { return now }

	var persistedName string
	var persistedTok credential.OAuthTokens
	s.SetTokenPersister(func(name string, tok credential.OAuthTokens) {
		persistedName, persistedTok = name, tok
	})
	ref.EXPECT().Refresh(mock.Anything, mock.Anything).
		Return(credential.OAuthTokens{AccessToken: "fresh", RefreshToken: "r1", ExpiresAt: now.Add(time.Hour)}, nil)
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"ok"}`), nil)

	do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey)
	if persistedName != "o" || persistedTok.AccessToken != "fresh" {
		t.Errorf("persist = %q %+v", persistedName, persistedTok)
	}
}

func TestRefresh_NotTriggeredWhenValid(t *testing.T) {
	now := time.Unix(1000, 0)
	store := oauthStore(t, "valid", now.Add(time.Hour)) // far from expiry
	up := mocks.NewUpstream(t)
	ref := mocks.NewRefresher(t) // expects no Refresh call
	s := New(access.New([]string{clientKey}), store, up, ref, nil)
	s.now = func() time.Time { return now }
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"ok"}`), nil)
	if rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey); rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestRefresh_FailureSidelinesCredential_502(t *testing.T) {
	now := time.Unix(1000, 0)
	store := oauthStore(t, "stale", now.Add(time.Second))
	up := mocks.NewUpstream(t) // Send must never be called
	ref := mocks.NewRefresher(t)
	s := New(access.New([]string{clientKey}), store, up, ref, nil)
	s.now = func() time.Time { return now }
	ref.EXPECT().Refresh(mock.Anything, mock.Anything).Return(credential.OAuthTokens{}, errors.New("refresh boom"))
	if rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey); rec.Code != http.StatusBadGateway {
		t.Errorf("code %d, want 502", rec.Code)
	}
}

func TestStats_RecordsAndServes(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"m","usage":{"input_tokens":7,"output_tokens":11}}`), nil)
	h := s.Handler()
	if rec := do(t, h, "POST", "/v1/messages", `{"model":"claude-x"}`, clientKey); rec.Code != 200 {
		t.Fatalf("native code %d", rec.Code)
	}
	rec := do(t, h, "GET", "/admin/stats", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("stats code %d", rec.Code)
	}
	var rep struct {
		Totals struct {
			Requests     int64 `json:"requests"`
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"totals"`
		ByModel []struct {
			Name string `json:"name"`
		} `json:"by_model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Requests != 1 || rep.Totals.InputTokens != 7 || rep.Totals.OutputTokens != 11 {
		t.Errorf("totals = %+v", rep.Totals)
	}
	if len(rep.ByModel) == 0 || rep.ByModel[0].Name != "claude-x" {
		t.Errorf("by_model = %+v", rep.ByModel)
	}
}

func TestStats_DaysWindow(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"m","usage":{"input_tokens":7,"output_tokens":11}}`), nil)
	h := s.Handler()
	if rec := do(t, h, "POST", "/v1/messages", `{"model":"claude-x"}`, clientKey); rec.Code != 200 {
		t.Fatalf("native code %d", rec.Code)
	}
	rec := do(t, h, "GET", "/admin/stats?days=7", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("stats?days=7 code %d", rec.Code)
	}
	var rep struct {
		Totals struct {
			Requests int64 `json:"requests"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Requests != 1 {
		t.Errorf("windowed totals = %+v, want 1 request", rep.Totals)
	}

	// A garbage days value falls back to the all-time snapshot rather than erroring.
	if rec := do(t, h, "GET", "/admin/stats?days=bogus", "", clientKey); rec.Code != 200 {
		t.Errorf("stats?days=bogus code %d, want 200", rec.Code)
	}
}

func TestCatchAll(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	// no upstream proxy -> unknown path 404
	if rec := do(t, s.Handler(), "GET", "/api/claude_code/settings", "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("without proxy = %d, want 404", rec.Code)
	}

	// with upstream proxy -> forwarded
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "proxied:"+r.URL.Path)
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	s.SetUpstreamProxy(target, nil, nil)
	rec := do(t, s.Handler(), "GET", "/api/claude_code/settings", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "proxied:/api/claude_code/settings") {
		t.Errorf("proxied = %d %q", rec.Code, rec.Body.String())
	}
}

func TestRoot(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	h := s.Handler()
	// GET / and HEAD / (clients like Claude Code probe the base URL) -> 200
	if rec := do(t, h, "GET", "/", "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "cerber") {
		t.Errorf("GET / = %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, "HEAD", "/", "", ""); rec.Code != 200 {
		t.Errorf("HEAD / = %d", rec.Code)
	}
	// Unknown paths still 404 (root handler is exact-match only).
	if rec := do(t, h, "GET", "/nope", "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET /nope = %d, want 404", rec.Code)
	}
}

func TestMetricsAndDashboardServed(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	h := s.Handler()
	if rec := do(t, h, "GET", "/metrics", "", ""); rec.Code != 200 {
		t.Errorf("metrics = %d", rec.Code)
	}
	rec := do(t, h, "GET", "/dashboard", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "cerber") ||
		rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("dashboard = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	// The client-keys table must surface each key's governance budget: without it a
	// key silently walks into its cap and every call starts failing with 402 with
	// nothing in the UI to explain why.
	// The accounts table shows both Anthropic unified windows: the weekly cap is the
	// one that silently locks a subscription for days once it's spent.
	for _, want := range []string{"<th>budget</th>", "function budgetCell", "AT CAP",
		"<th>5h quota</th><th>7d quota</th>", "/admin/blocked-models", `id="blocked"`, `quotaCell(a.quota, "seven_day", "7d")`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
}

func TestAccounts_ListEnableDisable(t *testing.T) {
	store, err := credential.NewStore([]config.Credential{
		{Type: config.CredentialAPIKey, Name: "acct-a", Key: "a"},
		{Type: config.CredentialOAuth, Name: "acct-b", AccessToken: "t"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := New(access.New([]string{clientKey}), store, mocks.NewUpstream(t), nil, nil)
	h := s.Handler()

	// list
	rec := do(t, h, "GET", "/admin/accounts", "", clientKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "acct-a") || !strings.Contains(rec.Body.String(), `"kind":"oauth"`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	// disable
	if rec := do(t, h, "POST", "/admin/accounts/acct-a/disable", "", clientKey); rec.Code != 200 {
		t.Fatalf("disable = %d", rec.Code)
	}
	// reflected in list
	rec = do(t, h, "GET", "/admin/accounts", "", clientKey)
	if !strings.Contains(rec.Body.String(), `"name":"acct-a","kind":"api_key","enabled":false`) {
		t.Errorf("disable not reflected: %s", rec.Body.String())
	}
	// enable back
	if rec := do(t, h, "POST", "/admin/accounts/acct-a/enable", "", clientKey); rec.Code != 200 {
		t.Fatalf("enable = %d", rec.Code)
	}
	// unknown -> 404
	if rec := do(t, h, "POST", "/admin/accounts/nope/disable", "", clientKey); rec.Code != http.StatusNotFound {
		t.Errorf("unknown = %d, want 404", rec.Code)
	}
	// auth required
	if rec := do(t, h, "GET", "/admin/accounts", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
}

func TestClientKeys_CRUD(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	ks, err := access.LoadStore(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.SetClientKeyStore(ks)
	h := s.Handler()

	// create
	rec := do(t, h, "POST", "/admin/keys", `{"name":"laptop"}`, clientKey)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created struct{ Name, Key string }
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Name != "laptop" || !strings.HasPrefix(created.Key, "cer_") {
		t.Fatalf("created = %+v", created)
	}

	// the new key now authenticates a real request
	if rec := do(t, h, "GET", "/admin/keys", "", created.Key); rec.Code != 200 {
		t.Errorf("new key should authenticate, got %d", rec.Code)
	}

	// list shows it, redacted (no secret)
	rec = do(t, h, "GET", "/admin/keys", "", clientKey)
	if !strings.Contains(rec.Body.String(), `"name":"laptop"`) || strings.Contains(rec.Body.String(), created.Key) {
		t.Errorf("list leaked or missing key: %s", rec.Body.String())
	}

	// duplicate name -> 409
	if rec := do(t, h, "POST", "/admin/keys", `{"name":"laptop"}`, clientKey); rec.Code != http.StatusConflict {
		t.Errorf("dup = %d, want 409", rec.Code)
	}
	// empty name -> 400
	if rec := do(t, h, "POST", "/admin/keys", `{"name":""}`, clientKey); rec.Code != http.StatusBadRequest {
		t.Errorf("empty name = %d, want 400", rec.Code)
	}

	// disable -> key stops authenticating
	if rec := do(t, h, "POST", "/admin/keys/laptop/disable", "", clientKey); rec.Code != 200 {
		t.Fatalf("disable = %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/admin/keys", "", created.Key); rec.Code != http.StatusUnauthorized {
		t.Errorf("disabled key should be 401, got %d", rec.Code)
	}
	// enable back
	if rec := do(t, h, "POST", "/admin/keys/laptop/enable", "", clientKey); rec.Code != 200 {
		t.Fatalf("enable = %d", rec.Code)
	}

	// delete (DELETE verb)
	if rec := do(t, h, "DELETE", "/admin/keys/laptop", "", clientKey); rec.Code != 200 {
		t.Fatalf("delete = %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/admin/keys", "", created.Key); rec.Code != http.StatusUnauthorized {
		t.Errorf("deleted key should be 401, got %d", rec.Code)
	}
	// unknown -> 404
	if rec := do(t, h, "POST", "/admin/keys/ghost/disable", "", clientKey); rec.Code != http.StatusNotFound {
		t.Errorf("unknown = %d, want 404", rec.Code)
	}
	// auth required
	if rec := do(t, h, "GET", "/admin/keys", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
}

func TestClientKeys_NotConfigured(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1)) // no SetClientKeyStore
	h := s.Handler()
	if rec := do(t, h, "GET", "/admin/keys", "", clientKey); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("list w/o store = %d, want 503", rec.Code)
	}
	if rec := do(t, h, "POST", "/admin/keys", `{"name":"x"}`, clientKey); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("create w/o store = %d, want 503", rec.Code)
	}
}

func TestManagementKey(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.SetManagementKey("mgmt-secret")
	h := s.Handler()
	// client key is NOT enough for /admin when a management key is set
	if rec := do(t, h, "GET", "/admin/accounts", "", clientKey); rec.Code != http.StatusUnauthorized {
		t.Errorf("client key on admin = %d, want 401", rec.Code)
	}
	// management key (Bearer) works
	if rec := do(t, h, "GET", "/admin/accounts", "", "mgmt-secret"); rec.Code != 200 {
		t.Errorf("mgmt key = %d, want 200", rec.Code)
	}
	// also via X-Cerber-Management header
	r := httptest.NewRequest("GET", "/admin/accounts", nil)
	r.Header.Set("X-Cerber-Management", "mgmt-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Errorf("X-Cerber-Management = %d, want 200", rec.Code)
	}
}

func TestStats_RequiresAuth(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	if rec := do(t, s.Handler(), "GET", "/admin/stats", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("stats without key = %d, want 401", rec.Code)
	}
}

func TestStats_RecordsErrors(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(400, "application/json", `{"error":"bad"}`), nil)
	h := s.Handler()
	do(t, h, "POST", "/v1/messages", `{"model":"m"}`, clientKey)
	rec := do(t, h, "GET", "/admin/stats", "", clientKey)
	var rep struct {
		Totals struct {
			Requests int64 `json:"requests"`
			Errors   int64 `json:"errors"`
		} `json:"totals"`
	}
	json.Unmarshal(rec.Body.Bytes(), &rep)
	if rep.Totals.Requests != 1 || rep.Totals.Errors != 1 {
		t.Errorf("error stat = %+v", rep.Totals)
	}
}

func TestRoute(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.SetRoutes([]config.Route{
		{Prefix: "custom-", Provider: "openai"},
		{Prefix: "llama", Provider: "ollama"},
	})
	cases := map[string]string{
		"claude-sonnet-4-6":  "anthropic",
		"gpt-4o":             "openai",
		"o3-mini":            "openai",
		"chatgpt-x":          "openai",
		"gemini-2.5-flash":   "gemini",
		"grok-2":             "grok",
		"sonar-pro":          "perplexity",
		"comfyui-ollama/x:1": "comfyui",
		"custom-model":       "openai", // config override
		"llama3.1":           "ollama", // config override (arbitrary model name)
		"claude-3-5-haiku":   "anthropic",
		"mystery":            "", // unknown -> no provider (rejected by caller)
	}
	for model, want := range cases {
		if got := s.route(model); got != want {
			t.Errorf("route(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestOpenAI_RoutedToChatter(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	ch := providermocks.NewChatter(t)
	ch.EXPECT().Name().Return("openai").Maybe()
	s.RegisterChatter(ch)

	ch.EXPECT().Chat(mock.Anything, mock.Anything, false, mock.Anything).Return(&provider.Response{
		Status:       200,
		Header:       http.Header{"Content-Type": {"application/json"}},
		Body:         io.NopCloser(strings.NewReader(`{"object":"chat.completion","usage":{"prompt_tokens":3,"completion_tokens":4}}`)),
		Credential:   "oai-1",
		InputTokens:  0,
		OutputTokens: 0,
	}, nil)

	h := s.Handler()
	rec := do(t, h, "POST", "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "chat.completion") {
		t.Fatalf("routed resp = %d %s", rec.Code, rec.Body.String())
	}
	// usage parsed from the OpenAI response
	stats := do(t, h, "GET", "/admin/stats", "", clientKey)
	if !strings.Contains(stats.Body.String(), `"input_tokens":3`) || !strings.Contains(stats.Body.String(), `"output_tokens":4`) {
		t.Errorf("openai usage not recorded: %s", stats.Body.String())
	}
}

func TestOpenAI_RouteUnconfigured_501(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1)) // no openai chatter registered
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("code %d, want 501", rec.Code)
	}
}

func TestChatter_ErrorRelayed(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	ch := providermocks.NewChatter(t)
	ch.EXPECT().Name().Return("openai").Maybe()
	s.RegisterChatter(ch)
	ch.EXPECT().Chat(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(&provider.Response{
		Status: 400, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":"bad"}`)), Credential: "oai-1",
	}, nil)
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"x"}]}`, clientKey)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "bad") {
		t.Errorf("relay = %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatter_BadRequest_400(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	ch := providermocks.NewChatter(t)
	ch.EXPECT().Name().Return("gemini").Maybe()
	s.RegisterChatter(ch)
	ch.EXPECT().Chat(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, &provider.BadRequestError{Err: errors.New("missing model")})
	rec := do(t, s.Handler(), "POST", "/v1/chat/completions", `{"model":"gemini-x","messages":[{"role":"user","content":"x"}]}`, clientKey)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("code %d, want 400", rec.Code)
	}
}

func TestCredFilter_HeaderRoutesByKind(t *testing.T) {
	store, err := credential.NewStore([]config.Credential{
		{Type: config.CredentialAPIKey, Name: "key1", Key: "k"},
		{Type: config.CredentialOAuth, Name: "oauth1", AccessToken: "t", ExpiresAt: time.Now().Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	up := mocks.NewUpstream(t)
	s := New(access.New([]string{clientKey}), store, up, nil, nil) // nil refresher: no refresh
	var gotKind credential.Kind
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, _ bool, cred *credential.Credential, _ http.Header) (*http.Response, error) {
			gotKind = cred.Kind()
			return resp(200, "application/json", `{"id":"ok"}`), nil
		})
	h := s.Handler()

	send := func(credHeader string) credential.Kind {
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+clientKey)
		if credHeader != "" {
			r.Header.Set("X-Cerber-Cred", credHeader)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatalf("code %d", rec.Code)
		}
		return gotKind
	}

	if k := send("oauth"); k != credential.KindOAuth {
		t.Errorf("X-Cerber-Cred: oauth -> %s, want oauth", k)
	}
	if k := send("key"); k != credential.KindAPIKey {
		t.Errorf("X-Cerber-Cred: key -> %s, want api_key", k)
	}
}

func TestCredFilter_ByName(t *testing.T) {
	store, err := credential.NewStore([]config.Credential{
		{Type: config.CredentialAPIKey, Name: "acct-a", Key: "a"},
		{Type: config.CredentialAPIKey, Name: "acct-b", Key: "b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	up := mocks.NewUpstream(t)
	s := New(access.New([]string{clientKey}), store, up, nil, nil)
	var gotName string
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, _ bool, cred *credential.Credential, _ http.Header) (*http.Response, error) {
			gotName = cred.Name()
			return resp(200, "application/json", `{"id":"ok"}`), nil
		})
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer "+clientKey)
	r.Header.Set("X-Cerber-Cred", "acct-b")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 || gotName != "acct-b" {
		t.Errorf("name select = %d %q", rec.Code, gotName)
	}
}

func TestCredFilter_OAuthRequestedButNone_503(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1)) // api_key only
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer "+clientKey)
	r.Header.Set("X-Cerber-Cred", "oauth")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("code %d, want 503 (no oauth cred)", rec.Code)
	}
}

func TestDispatch_ClientCancelNoCooldown(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	call := 0
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, _ bool, _ *credential.Credential, _ http.Header) (*http.Response, error) {
			call++
			if call == 1 {
				return nil, context.Canceled
			}
			return resp(200, "application/json", `{"id":"ok"}`), nil
		})
	h := s.Handler()

	// first request with an already-canceled context (client went away)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r1 := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{}`)).WithContext(ctx)
	r1.Header.Set("Authorization", "Bearer "+clientKey)
	h.ServeHTTP(httptest.NewRecorder(), r1)

	// the single credential must NOT have been cooled down -> next request works
	if rec := do(t, h, "POST", "/v1/messages", `{}`, clientKey); rec.Code != 200 {
		t.Errorf("credential cooled after client cancel: got %d", rec.Code)
	}
	if call != 2 {
		t.Errorf("calls = %d, want 2", call)
	}
}

func TestDispatch_NoneAvailable_503(t *testing.T) {
	store := newStore(t, 1)
	// Put the only credential into cooldown so Next() returns ErrNoneAvailable.
	c, _ := store.Next()
	store.Cooldown(c, time.Hour)
	s, _ := newServer(t, store)
	rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("code %d, want 503", rec.Code)
	}
}

// fakeOllama is a Chatter that also implements provider.Prober + BaseURLer, to
// drive ProbeAll (key validation + model discovery) without a live upstream.
type fakeOllama struct {
	models []string
}

func (f *fakeOllama) Name() string    { return "ollama" }
func (f *fakeOllama) BaseURL() string { return "http://gpu0:11434" }
func (f *fakeOllama) ProbeCredential(context.Context, *credential.Credential) ([]string, error) {
	return f.models, nil
}
func (f *fakeOllama) Chat(context.Context, []byte, bool, http.Header) (*provider.Response, error) {
	return nil, errors.New("not used")
}

// registerOllama wires a fake ollama provider (chatter + store) and runs a probe
// so its models are discovered.
func registerOllama(t *testing.T, s *Server, models ...string) {
	t.Helper()
	s.RegisterChatter(&fakeOllama{models: models})
	ostore, err := credential.NewStore([]config.Credential{{Type: config.CredentialAPIKey, Name: "ollama", Key: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	s.RegisterProviderStore("ollama", ostore)
	s.ProbeAll(context.Background())
}

func TestRoute_DiscoveredModel(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	registerOllama(t, s, "supergemma4-26b:latest", "hf.co/x/qwen:Q5")
	// no prefix matches these arbitrary names — discovery must catch them
	if got := s.route("supergemma4-26b:latest"); got != "ollama" {
		t.Errorf("route(supergemma4) = %q, want ollama", got)
	}
	if got := s.route("hf.co/x/qwen:Q5"); got != "ollama" {
		t.Errorf("route(hf.co/...) = %q, want ollama", got)
	}
	// an unknown model resolves to no provider (the caller rejects it)
	if got := s.route("mystery-model"); got != "" {
		t.Errorf("route(mystery) = %q, want empty", got)
	}
	// claude* is matched by prefix, not by a catch-all default
	if got := s.route("claude-opus-4-8"); got != "anthropic" {
		t.Errorf("route(claude) = %q, want anthropic", got)
	}
}

func TestOpenAI_UnknownModelRejected(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	h := s.Handler()
	rec := do(t, h, "POST", "/v1/chat/completions", `{"model":"totally-unknown","messages":[]}`, clientKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown model = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "no provider configured") {
		t.Errorf("unexpected error body: %s", rec.Body.String())
	}
}

func TestProvidersView(t *testing.T) {
	s, _ := newServer(t, newStore(t, 2)) // anthropic store: 2 creds
	registerOllama(t, s, "llama3.1:8b")
	h := s.Handler()

	rec := do(t, h, "GET", "/admin/providers", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("providers = %d", rec.Code)
	}
	var d struct {
		Providers []struct {
			Name         string
			BaseURL      string `json:"base_url"`
			Credentials  int
			HealthyCreds int `json:"healthy_credentials"`
			Models       []string
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	var ollama, anth bool
	for _, p := range d.Providers {
		if p.Name == "ollama" {
			ollama = true
			if p.BaseURL == "" || len(p.Models) != 1 || p.Credentials != 1 || p.HealthyCreds != 1 {
				t.Errorf("ollama view = %+v", p)
			}
		}
		if p.Name == "anthropic" {
			anth = true
			if p.Credentials != 2 {
				t.Errorf("anthropic creds = %d, want 2", p.Credentials)
			}
		}
	}
	if !ollama || !anth {
		t.Errorf("providers must include ollama and anthropic: %+v", d.Providers)
	}
	// auth required
	if rec := do(t, h, "GET", "/admin/providers", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
}

// fakeKeyProber marks credentials whose key is "bad" as invalid, others valid.
type fakeKeyProber struct{ name string }

func (f *fakeKeyProber) Name() string { return f.name }
func (f *fakeKeyProber) ProbeCredential(_ context.Context, c *credential.Credential) ([]string, error) {
	if c.APIKey() == "bad" {
		return nil, provider.ErrInvalidCredential
	}
	return []string{"m1"}, nil
}
func (f *fakeKeyProber) Chat(context.Context, []byte, bool, http.Header) (*provider.Response, error) {
	return nil, errors.New("not used")
}

func TestProbeAll_KeyHealth(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.RegisterChatter(&fakeKeyProber{name: "openai"})
	store, _ := credential.NewStore([]config.Credential{
		{Type: config.CredentialAPIKey, Name: "good-key", Key: "ok"},
		{Type: config.CredentialAPIKey, Name: "bad-key", Key: "bad"},
	})
	s.RegisterProviderStore("openai", store)
	s.ProbeAll(context.Background())

	rec := do(t, s.Handler(), "GET", "/admin/accounts", "", clientKey)
	body := rec.Body.String()
	if !strings.Contains(body, `"name":"good-key"`) || !strings.Contains(body, `"name":"bad-key"`) {
		t.Fatalf("accounts: %s", body)
	}
	var d struct {
		Accounts []struct {
			Name          string
			HealthChecked bool   `json:"health_checked"`
			Healthy       bool   `json:"healthy"`
			HealthError   string `json:"health_error"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	for _, a := range d.Accounts {
		switch a.Name {
		case "good-key":
			if !a.HealthChecked || !a.Healthy {
				t.Errorf("good-key should be healthy: %+v", a)
			}
		case "bad-key":
			if !a.HealthChecked || a.Healthy || a.HealthError == "" {
				t.Errorf("bad-key should be unhealthy with error: %+v", a)
			}
		}
	}
}

func TestAccounts_AcrossProviders(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	ostore, _ := credential.NewStore([]config.Credential{{Type: config.CredentialAPIKey, Name: "openai-1", Key: "x"}})
	s.RegisterProviderStore("openai", ostore)
	h := s.Handler()

	rec := do(t, h, "GET", "/admin/accounts", "", clientKey)
	if !strings.Contains(rec.Body.String(), `"provider":"openai"`) || !strings.Contains(rec.Body.String(), `"provider":"anthropic"`) {
		t.Fatalf("accounts must tag provider: %s", rec.Body.String())
	}
	// disable a credential that lives in the openai store (not anthropic)
	if rec := do(t, h, "POST", "/admin/accounts/openai-1/disable", "", clientKey); rec.Code != 200 {
		t.Fatalf("disable openai-1 = %d", rec.Code)
	}
	rec = do(t, h, "GET", "/admin/accounts", "", clientKey)
	if !strings.Contains(rec.Body.String(), `"name":"openai-1","kind":"api_key","enabled":false`) {
		t.Errorf("openai-1 disable not reflected: %s", rec.Body.String())
	}
}

func TestLLMDoc(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	registerOllama(t, s, "llama3.1:8b", "supergemma4-26b:latest")
	h := s.Handler()

	// public: readable with no key (so a browser/agent can discover usage)
	if rec := do(t, h, "GET", "/llm.md", "", ""); rec.Code != 200 {
		t.Errorf("no key = %d, want 200 (public)", rec.Code)
	}

	rec := do(t, h, "GET", "/llm.md", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("llm.md = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Errorf("content-type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"/v1/chat/completions", "/v1/messages", "Authorization: Bearer",
		"claude*", "llama3.1:8b", "supergemma4-26b:latest", // discovered models listed
		"/v1/embeddings", "/v1/responses", // new passthrough endpoints
		"X-Cerber-Fallback", "402", "429", "/docs", // fallback + governance + docs link
		"Tool/function calling is translated for every provider", // no longer a gap
		"X-Cerber-Compat", "`raw`", "`force`", "max_completion_tokens", // compatibility mode
		"/v1/search", "sonar*", "citations", // perplexity: web search endpoint + web-grounded chat
		"comfyui-*", "ComfyUI's queue", // local GGUF inside ComfyUI
		"## Prompt caching", "cache_control", "cache_read_input_tokens", "512 tokens", // caching guide
	} {
		if !strings.Contains(body, want) {
			t.Errorf("llm.md missing %q\n%s", want, body)
		}
	}
	// the request host appears as the base URL
	if !strings.Contains(body, "example.com") {
		t.Errorf("base URL (host) not reflected: %s", body)
	}
}

func TestLLMDoc_AliasesAndFallback(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.SetModelAliases(map[string]string{"opus": "claude-opus-4-x"})
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"gpt-4o"}}})
	body := do(t, s.Handler(), "GET", "/llm.md", "", clientKey).Body.String()
	for _, want := range []string{"Model aliases", "opus", "claude-opus-4-x", "claude*", "gpt-4o"} {
		if !strings.Contains(body, want) {
			t.Errorf("llm.md missing dynamic %q", want)
		}
	}
}

func TestDocs(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	registerOllama(t, s, "llama3.1:8b")
	s.SetModelAliases(map[string]string{"opus": "claude-opus-4-x"})
	s.SetFallbacks([]config.Fallback{{Model: "claude", To: []string{"gpt-4o"}}})
	h := s.Handler()

	// public (no key), HTML.
	rec := do(t, h, "GET", "/docs", "", "")
	if rec.Code != 200 {
		t.Fatalf("/docs = %d, want 200 (public)", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content-type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<html", "</html>", "cerber", "example.com",
		"/v1/embeddings", "/v1/responses", "X-Cerber-Cred", "X-Cerber-Fallback",
		"Automatic fallback", "Rate limits", "claude-opus-4-x", "gpt-4o",
		"llama3.1:8b", "/admin/keys/{name}/limits", "No phone-home",
		// no management key configured in this test → warning shown
		"No management key configured",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/docs missing %q", want)
		}
	}
}

func TestDocs_ManagementKeyHidesWarning(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.SetManagementKey("mgmt-secret")
	body := do(t, s.Handler(), "GET", "/docs", "", "").Body.String()
	if strings.Contains(body, "No management key configured") {
		t.Error("/docs shows the no-mgmt-key warning even though one is set")
	}
	if !strings.Contains(body, "dedicated management key") {
		t.Error("/docs should note admin is gated by a management key")
	}
}

func TestFavicon(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	h := s.Handler()
	for _, path := range []string{"/favicon.ico", "/favicon.svg"} {
		rec := do(t, h, "GET", path, "", "") // public, no key
		if rec.Code != 200 {
			t.Errorf("%s = %d, want 200", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/svg+xml" {
			t.Errorf("%s content-type = %q", path, ct)
		}
		if !strings.Contains(rec.Body.String(), "<svg") {
			t.Errorf("%s body not svg", path)
		}
	}
}

func TestModelsEndpoint(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	registerOllama(t, s, "llama3.1:8b", "qwen3:9b") // sets provModels via ProbeAll
	h := s.Handler()

	// authed like the API
	if rec := do(t, h, "GET", "/v1/models", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
	rec := do(t, h, "GET", "/v1/models", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("models = %d", rec.Code)
	}
	var d struct {
		Object string
		Data   []struct {
			ID      string
			Object  string
			OwnedBy string `json:"owned_by"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.Object != "list" {
		t.Errorf("object = %q", d.Object)
	}
	var found bool
	for _, m := range d.Data {
		if m.ID == "llama3.1:8b" {
			found = true
			if m.Object != "model" || m.OwnedBy != "ollama" {
				t.Errorf("model entry = %+v", m)
			}
		}
	}
	if !found {
		t.Errorf("discovered model missing from /v1/models: %s", rec.Body.String())
	}
}

func TestCountTokens(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	up.EXPECT().CountTokens(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"input_tokens":42}`), nil)
	rec := do(t, s.Handler(), "POST", "/v1/messages/count_tokens",
		`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`, clientKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"input_tokens":42`) {
		t.Fatalf("count_tokens = %d %s", rec.Code, rec.Body.String())
	}
	// auth required
	if rec := do(t, s.Handler(), "POST", "/v1/messages/count_tokens", `{}`, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
}

func TestUsageCSV(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.usage.Record(usage.Event{Credential: "c1", Model: "claude-x", InputTokens: 10, OutputTokens: 5})
	rec := do(t, s.Handler(), "GET", "/admin/usage.csv", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("usage.csv = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("content-type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "section,key,requests,errors,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,cost") {
		t.Errorf("missing header: %s", body)
	}
	if !strings.Contains(body, "credential,c1,") || !strings.Contains(body, "model,claude-x,") {
		t.Errorf("missing rows: %s", body)
	}
	if rec := do(t, s.Handler(), "GET", "/admin/usage.csv", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
}

// fakeImager is a Chatter that also generates images (provider.ImageGenerator).
type fakeImager struct {
	name string
	body string
	code int
}

func (f *fakeImager) Name() string { return f.name }
func (f *fakeImager) Chat(context.Context, []byte, bool, http.Header) (*provider.Response, error) {
	return nil, errors.New("not used")
}
func (f *fakeImager) Images(context.Context, []byte, http.Header) (*provider.Response, error) {
	return &provider.Response{
		Status: f.code, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(f.body)), Credential: f.name,
	}, nil
}

func TestImages_RoutedToProvider(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	s.RegisterChatter(&fakeImager{name: "grok", body: `{"data":[{"url":"https://img/x.jpg"}]}`, code: 200})
	h := s.Handler()

	// grok-imagine-* routes to grok by prefix
	rec := do(t, h, "POST", "/v1/images/generations", `{"model":"grok-imagine-image","prompt":"cat"}`, clientKey)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "https://img/x.jpg") {
		t.Fatalf("images = %d %s", rec.Code, rec.Body.String())
	}
	// anthropic / unknown model -> 400 (no image generation)
	if rec := do(t, h, "POST", "/v1/images/generations", `{"model":"claude-sonnet-4-6","prompt":"x"}`, clientKey); rec.Code != http.StatusBadRequest {
		t.Errorf("claude image = %d, want 400", rec.Code)
	}
	if rec := do(t, h, "POST", "/v1/images/generations", `{"model":"nope","prompt":"x"}`, clientKey); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown image = %d, want 400", rec.Code)
	}
	// auth required
	if rec := do(t, h, "POST", "/v1/images/generations", `{}`, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", rec.Code)
	}
}

func TestImages_ProviderWithoutImageSupport(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	// a chatter that is NOT an ImageGenerator, routed via config prefix
	s.SetRoutes([]config.Route{{Prefix: "img-", Provider: "plainchat"}})
	ch := providermocks.NewChatter(t)
	ch.EXPECT().Name().Return("plainchat").Maybe()
	s.RegisterChatter(ch)
	rec := do(t, s.Handler(), "POST", "/v1/images/generations", `{"model":"img-x","prompt":"y"}`, clientKey)
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("non-imager = %d, want 501", rec.Code)
	}
}

func TestChatPage(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	rec := do(t, s.Handler(), "GET", "/chat", "", "") // public HTML, like /dashboard
	if rec.Code != 200 {
		t.Fatalf("/chat = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("ct = %q", ct)
	}
	for _, want := range []string{"cerber", "/v1/chat/completions", "X-Cerber-Cred", "/v1/models"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("/chat missing %q", want)
		}
	}
}

func TestDispatch_OAuth401_ForceRefreshAndRetry(t *testing.T) {
	// OAuth cred with a still-valid expiry (so no proactive refresh), but the
	// upstream rejects the access token with 401 — cerber must force a refresh and
	// retry the SAME credential, succeeding without sidelining it.
	creds := oauthStore(t, "stale-access", time.Now().Add(time.Hour))
	up := mocks.NewUpstream(t)
	refr := mocks.NewRefresher(t)
	s := New(access.New([]string{clientKey}), creds, up, refr, nil)

	refr.EXPECT().Refresh(mock.Anything, "refresh-0").
		Return(credential.OAuthTokens{AccessToken: "fresh-access", RefreshToken: "refresh-1", ExpiresAt: time.Now().Add(time.Hour)}, nil).Once()

	var n int
	up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []byte, _ bool, cred *credential.Credential, _ http.Header) (*http.Response, error) {
			n++
			if n == 1 {
				return resp(401, "application/json", `{"error":"invalid token"}`), nil
			}
			// retry must carry the refreshed access token
			if cred.AccessToken() != "fresh-access" {
				t.Errorf("retry used %q, want fresh-access", cred.AccessToken())
			}
			return resp(200, "application/json", `{"id":"ok"}`), nil
		})

	rec := do(t, s.Handler(), "POST", "/v1/messages", `{"model":"claude"}`, clientKey)
	if rec.Code != 200 {
		t.Fatalf("expected 200 after force-refresh+retry, got %d %s", rec.Code, rec.Body.String())
	}
	if n != 2 {
		t.Errorf("upstream called %d times, want 2 (401 then retry)", n)
	}
}

func TestKeyUsage_PerKeyBreakdown(t *testing.T) {
	s, _ := newServer(t, newStore(t, 1))
	ks, err := access.LoadStore(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.SetClientKeyStore(ks)
	s.Usage().SetPricing(map[string]usage.Price{"claude": {Input: 3, Output: 15}})
	// attribute cumulative usage to a client key across two models
	s.Usage().Record(usage.Event{Client: "gandalf", Model: "claude", InputTokens: 1_000_000, OutputTokens: 1_000_000})
	s.Usage().Record(usage.Event{Client: "gandalf", Model: "gpt", InputTokens: 500_000})
	h := s.Handler()

	// unauthorized without a key
	if rec := do(t, h, "GET", "/admin/keys/gandalf/usage", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key = %d, want 401", rec.Code)
	}

	rec := do(t, h, "GET", "/admin/keys/gandalf/usage", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("usage = %d %s", rec.Code, rec.Body.String())
	}
	var rep usage.ClientReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Name != "gandalf" || rep.Requests != 2 || rep.Cost != 18 {
		t.Errorf("report totals = %+v", rep)
	}
	if len(rep.ByModel) != 2 {
		t.Errorf("expected 2 models, got %+v", rep.ByModel)
	}

	// unknown key -> 200 zero-valued report (so the UI can still render it)
	rec = do(t, h, "GET", "/admin/keys/ghost/usage", "", clientKey)
	if rec.Code != 200 {
		t.Fatalf("ghost = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Name != "ghost" || rep.Requests != 0 || len(rep.ByModel) != 0 {
		t.Errorf("ghost report = %+v", rep)
	}
}

// The OpenAI-compatible path translated from Anthropic carries the cache split
// into the usage tracker (stream and non-stream).
func TestOpenAI_TranslatedCacheSplit(t *testing.T) {
	s, up := newServer(t, newStore(t, 1))
	stream := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"c\",\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":70,\"cache_creation_input_tokens\":20}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	up.EXPECT().Send(mock.Anything, mock.Anything, true, mock.Anything, mock.Anything).
		Return(resp(200, "text/event-stream", stream), nil).Once()
	up.EXPECT().Send(mock.Anything, mock.Anything, false, mock.Anything, mock.Anything).
		Return(resp(200, "application/json", `{"id":"m","model":"claude","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_read_input_tokens":9,"output_tokens":2}}`), nil).Once()
	h := s.Handler()
	body := `{"model":"claude","messages":[{"role":"user","content":"hi"}]`
	do(t, h, "POST", "/v1/chat/completions", body+`,"stream":true}`, clientKey)
	do(t, h, "POST", "/v1/chat/completions", body+`}`, clientKey)
	tot := s.usage.Snapshot().Totals
	if tot.InputTokens != 110 || tot.CacheReadTokens != 79 || tot.CacheWriteTokens != 20 {
		t.Errorf("totals = %+v, want input 110, read 79, write 20", tot)
	}
}

func TestRefreshAll(t *testing.T) {
	now := time.Unix(1000, 0)
	tests := []struct {
		name       string
		expiresIn  time.Duration
		disable    bool
		refreshErr error
		wantCalls  int
		wantToken  string
		wantHealth bool // whether health was marked unhealthy
	}{
		{name: "expiring disabled credential is refreshed", expiresIn: 10 * time.Minute, disable: true, wantCalls: 1, wantToken: "fresh"},
		{name: "expiring enabled credential is refreshed", expiresIn: 10 * time.Minute, wantCalls: 1, wantToken: "fresh"},
		{name: "far from expiry is left alone", expiresIn: 2 * time.Hour, wantCalls: 0, wantToken: "stale"},
		{name: "failure marks health", expiresIn: -time.Hour, refreshErr: errors.New("invalid_grant"), wantCalls: 1, wantToken: "stale", wantHealth: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := oauthStore(t, "stale", now.Add(tt.expiresIn))
			if tt.disable {
				if _, err := store.SetEnabled("o", false); err != nil {
					t.Fatal(err)
				}
			}
			ref := mocks.NewRefresher(t)
			s := New(access.New([]string{clientKey}), store, mocks.NewUpstream(t), ref, nil)
			s.now = func() time.Time { return now }
			var persisted string
			s.SetTokenPersister(func(name string, _ credential.OAuthTokens) { persisted = name })
			if tt.wantCalls > 0 {
				ref.EXPECT().Refresh(mock.Anything, "refresh-0").
					Return(credential.OAuthTokens{AccessToken: "fresh", RefreshToken: "refresh-1", ExpiresAt: now.Add(8 * time.Hour)}, tt.refreshErr).
					Times(tt.wantCalls)
			}
			s.RefreshAll(context.Background(), 30*time.Minute)

			if got := store.All()[0].AccessToken(); got != tt.wantToken {
				t.Errorf("access token = %q, want %q", got, tt.wantToken)
			}
			if tt.wantToken == "fresh" && persisted != "o" {
				t.Errorf("refreshed token not persisted")
			}
			info := store.List()[0]
			if tt.wantHealth && (!info.HealthChecked || info.Healthy || !strings.Contains(info.HealthError, "re-login")) {
				t.Errorf("health = %+v, want unhealthy with re-login hint", info)
			}
			if info.CoolingDown {
				t.Errorf("background refresh must not sideline the credential")
			}
		})
	}
}

func TestRefreshAll_NoRefresher(t *testing.T) {
	s, _ := newServer(t, oauthStore(t, "stale", time.Now().Add(-time.Hour)))
	s.RefreshAll(context.Background(), time.Minute) // must be a no-op, not panic
}

// TestRefreshAll_DisabledAccountSurvivesTime replays the claude2 incident on a
// virtual clock: an account sits disabled for 3 days while a fake Anthropic
// issues 8h access tokens and expires a refresh token unused for 24h. With the
// keepalive ticking every 10 min the account is usable when re-enabled; without
// it (control) the refresh token lapses and the request fails — proving the test
// reproduces the bug rather than passing vacuously.
func TestRefreshAll_DisabledAccountSurvivesTime(t *testing.T) {
	const (
		accessTTL  = 8 * time.Hour
		refreshTTL = 24 * time.Hour
		tick       = 10 * time.Minute
		disabled   = 72 * time.Hour
	)
	for _, keepalive := range []bool{true, false} {
		t.Run(fmt.Sprintf("keepalive=%v", keepalive), func(t *testing.T) {
			start := time.Date(2026, 10, 12, 15, 0, 0, 0, time.UTC)
			clock := start
			store := oauthStore(t, "a-0", start.Add(accessTTL))
			if _, err := store.SetEnabled("o", false); err != nil {
				t.Fatal(err)
			}

			// Fake Anthropic token endpoint: rotating single-use refresh tokens
			// that die when unused for refreshTTL.
			validRefresh, issuedAt, gen := "refresh-0", start, 0
			ref := mocks.NewRefresher(t)
			ref.EXPECT().Refresh(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, rt string) (credential.OAuthTokens, error) {
					if rt != validRefresh || clock.Sub(issuedAt) > refreshTTL {
						return credential.OAuthTokens{}, errors.New(`status 400: {"error":"invalid_grant","error_description":"Refresh token expired"}`)
					}
					gen++
					validRefresh, issuedAt = fmt.Sprintf("refresh-%d", gen), clock
					return credential.OAuthTokens{AccessToken: fmt.Sprintf("a-%d", gen), RefreshToken: validRefresh, ExpiresAt: clock.Add(accessTTL)}, nil
				}).Maybe()

			up := mocks.NewUpstream(t)
			s := New(access.New([]string{clientKey}), store, up, ref, nil)
			s.now = func() time.Time { return clock }

			for clock.Before(start.Add(disabled)) {
				clock = clock.Add(tick)
				if keepalive {
					s.RefreshAll(context.Background(), 30*time.Minute)
				}
			}

			if _, err := store.SetEnabled("o", true); err != nil {
				t.Fatal(err)
			}
			if !keepalive {
				// Control: the stale token must hit the dead refresh token → 502.
				if rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey); rec.Code != http.StatusBadGateway {
					t.Fatalf("control: code %d, want 502 (refresh token should have lapsed)", rec.Code)
				}
				return
			}
			if gen < int(disabled/accessTTL) {
				t.Errorf("only %d refreshes over %v, want >= %d", gen, disabled, int(disabled/accessTTL))
			}
			var sent string
			up.EXPECT().Send(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, _ []byte, _ bool, c *credential.Credential, _ http.Header) (*http.Response, error) {
					sent = c.AccessToken()
					return resp(200, "application/json", `{"id":"ok"}`), nil
				})
			if rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey); rec.Code != 200 {
				t.Fatalf("after re-enable: code %d, want 200", rec.Code)
			}
			if want := fmt.Sprintf("a-%d", gen); sent != want {
				t.Errorf("sent token %q, want latest %q", sent, want)
			}
			if info := store.List()[0]; info.HealthChecked && !info.Healthy {
				t.Errorf("credential marked unhealthy: %s", info.HealthError)
			}
		})
	}
}

// TestRefreshAll_DeadRefreshTokenStopsRetrying: once the refresh token is dead
// the keepalive must not hammer the provider every tick for days — it gives up
// after MaxRefreshFailures, reports re-login, and requests skip the account.
func TestRefreshAll_DeadRefreshTokenStopsRetrying(t *testing.T) {
	clock := time.Date(2026, 10, 12, 15, 0, 0, 0, time.UTC)
	store := oauthStore(t, "a-0", clock.Add(-time.Hour)) // already expired, refresh token dead
	ref := mocks.NewRefresher(t)
	ref.EXPECT().Refresh(mock.Anything, mock.Anything).
		Return(credential.OAuthTokens{}, errors.New(`status 400: {"error":"invalid_grant"}`)).
		Times(credential.MaxRefreshFailures)
	up := mocks.NewUpstream(t) // Send must never be called
	s := New(access.New([]string{clientKey}), store, up, ref, nil)
	s.now = func() time.Time { return clock }

	for end := clock.Add(72 * time.Hour); clock.Before(end); clock = clock.Add(10 * time.Minute) {
		s.RefreshAll(context.Background(), 30*time.Minute)
		_ = do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey) // live traffic keeps arriving
	}

	info := store.List()[0]
	if !info.NeedsRelogin || info.Healthy || !strings.Contains(info.HealthError, "re-login required") {
		t.Errorf("info = %+v, want needs_relogin + re-login health error", info)
	}
	if rec := do(t, s.Handler(), "POST", "/v1/messages", `{}`, clientKey); rec.Code < 500 {
		t.Errorf("code %d, want 5xx with no usable account", rec.Code)
	}
}
