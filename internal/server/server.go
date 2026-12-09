// Package server exposes cerber's HTTP API: a native Anthropic Messages
// passthrough (/v1/messages) and an OpenAI-compatible endpoint
// (/v1/chat/completions) that translates to Anthropic. It authenticates clients,
// rotates upstream credentials, and relays/translates responses (incl. streaming).
package server

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tggo/cerber/internal/access"
	"github.com/tggo/cerber/internal/catalog"
	"github.com/tggo/cerber/internal/compat"
	"github.com/tggo/cerber/internal/config"
	"github.com/tggo/cerber/internal/credential"
	"github.com/tggo/cerber/internal/metrics"
	"github.com/tggo/cerber/internal/modelblock"
	"github.com/tggo/cerber/internal/provider"
	"github.com/tggo/cerber/internal/provider/anthropic"
	"github.com/tggo/cerber/internal/provider/comfyui"
	"github.com/tggo/cerber/internal/quota"
	"github.com/tggo/cerber/internal/translator"
	"github.com/tggo/cerber/internal/usage"
	"github.com/tggo/cerber/internal/version"

	"go.uber.org/zap"
)

//go:embed web/dashboard.html
var dashboardHTML []byte

//go:embed web/favicon.svg
var faviconSVG []byte

//go:embed web/chat.html
var chatHTML []byte

// Upstream issues Anthropic Messages requests. *anthropic.Client satisfies it;
// it is an interface so the server can be unit-tested against a mock.
type Upstream interface {
	Send(ctx context.Context, body []byte, stream bool, cred *credential.Credential, clientHeader http.Header) (*http.Response, error)
	CountTokens(ctx context.Context, body []byte, cred *credential.Credential, clientHeader http.Header) (*http.Response, error)
}

// Refresher renews an OAuth credential's access token. *anthropic.Refresher
// satisfies it; it is an interface so the server can be tested against a mock.
type Refresher interface {
	Refresh(ctx context.Context, refreshToken string) (credential.OAuthTokens, error)
}

// Server holds the wired dependencies for the HTTP API.
type Server struct {
	access    *access.Checker
	creds     *credential.Store
	upstream  Upstream
	refresher Refresher
	tr        *translator.Translator
	log       *zap.Logger
	usage     *usage.Tracker
	quota     *quota.Tracker
	metrics   *metrics.Metrics
	chatters  map[string]provider.Chatter
	// provFallback maps a provider to the provider that serves the SAME model
	// when it fails retryably (e.g. antigravity subscription → gemini API keys).
	provFallback   map[string]string
	provStores     map[string]*credential.Store // provider name -> its credential store (for the accounts view)
	provMu         sync.Mutex
	provModels     map[string][]string // provider name -> discovered model IDs (from ProbeAll)
	routes         []config.Route
	fallbacks      []config.Fallback // cross-provider/model fallback chains (OpenAI endpoint)
	catalog        *catalog.Catalog  // model alias -> canonical resolution
	blocklist      *modelblock.List  // global model blocklist (never nil)
	persist        func(name string, tok credential.OAuthTokens)
	allowLocalhost bool
	mgmt           *access.Checker // if set, /admin/* requires this key
	keys           *access.Store   // dynamic, dashboard-managed client keys (consulted with static config keys)
	upstreamProxy  http.Handler
	cooldown       time.Duration
	refreshSkew    time.Duration
	now            func() time.Time
	cacheOpts      anthropic.CacheOptions // automatic prompt-cache breakpoint injection (native path); disabled by default
	compatMode     compat.Mode            // default request-compatibility mode; per-request override via X-Cerber-Compat
	norm           *compat.Normalizer     // learns each model's accepted output-length parameter
}

// defaultCooldown sidelines a credential after an auth/rate-limit failure.
const defaultCooldown = 60 * time.Second

// defaultRefreshSkew refreshes an OAuth token this long before it expires.
const defaultRefreshSkew = 60 * time.Second

// New wires a Server. refresher may be nil to disable OAuth refresh (e.g.
// api-key-only deployments). A nil logger is replaced with a no-op logger. The
// translator is created with the default clock.
func New(checker *access.Checker, creds *credential.Store, up Upstream, refresher Refresher, logger *zap.Logger) *Server {
	if logger == nil {
		logger = zap.NewNop()
	}
	bl, _ := modelblock.New(nil)
	return &Server{
		blocklist:   bl,
		access:      checker,
		creds:       creds,
		upstream:    up,
		refresher:   refresher,
		tr:          translator.New(),
		log:         logger,
		usage:       usage.New(),
		quota:       quota.New(),
		metrics:     metrics.NewMetrics(),
		chatters:    map[string]provider.Chatter{},
		provStores:  map[string]*credential.Store{},
		provModels:  map[string][]string{},
		catalog:     catalog.New(nil),
		cooldown:    defaultCooldown,
		refreshSkew: defaultRefreshSkew,
		now:         time.Now,
		compatMode:  compat.DefaultMode,
		norm:        compat.NewNormalizer(),
	}
}

// Usage returns the usage tracker (for metrics and the dashboard).
func (s *Server) Usage() *usage.Tracker { return s.usage }

// Metrics returns the live metrics instruments, to wire into providers that
// report concurrency-gate behaviour (see openai.WithQueueMetrics).
func (s *Server) Metrics() *metrics.Metrics { return s.metrics }

// SetUsageTracker replaces the usage tracker (e.g. one loaded from disk with
// pricing). Call before Handler().
func (s *Server) SetUsageTracker(t *usage.Tracker) { s.usage = t }

// RegisterChatter adds an extra provider reachable from the OpenAI-compatible
// endpoint, keyed by its Name (e.g. "openai", "gemini").
func (s *Server) RegisterChatter(c provider.Chatter) { s.chatters[c.Name()] = c }

// SetProviderFallback makes a retryable failure on provider from (no
// credential available, 401/403/429 on every account, transport error, 5xx)
// retry the same model on provider to before any configured model fallback.
// Used for antigravity → gemini. Call before Handler().
func (s *Server) SetProviderFallback(from, to string) {
	if s.provFallback == nil {
		s.provFallback = map[string]string{}
	}
	s.provFallback[from] = to
}

// RegisterProviderStore records a provider's credential store under a name so the
// accounts view and enable/disable cover every provider, not just Anthropic.
func (s *Server) RegisterProviderStore(name string, store *credential.Store) {
	if store != nil {
		s.provStores[name] = store
	}
}

// SetRoutes installs model-prefix routing overrides.
func (s *Server) SetRoutes(routes []config.Route) { s.routes = routes }

// SetModelAliases installs the model alias -> canonical map. Aliases are resolved
// before routing and before the request body reaches upstream. Call before
// Handler().
func (s *Server) SetModelAliases(aliases map[string]string) {
	s.catalog = catalog.New(aliases)
}

// SetFallbacks installs cross-provider/model fallback chains for the
// OpenAI-compatible endpoint. Call before Handler().
func (s *Server) SetFallbacks(fb []config.Fallback) { s.fallbacks = fb }

// SetCacheConfig enables automatic Anthropic prompt-cache breakpoint injection
// on the native /v1/messages path. The zero value (default) leaves the path a
// pure passthrough.
func (s *Server) SetCacheConfig(opt anthropic.CacheOptions) { s.cacheOpts = opt }

// SetTokenPersister installs a callback invoked with refreshed OAuth tokens so
// they can be persisted to disk (keyed by credential name).
func (s *Server) SetTokenPersister(f func(name string, tok credential.OAuthTokens)) { s.persist = f }

// SetCompatMode installs the default request-compatibility mode for the
// OpenAI-compatible endpoint. An unknown value is ignored (config.Validate has
// already rejected it). Call before Handler().
func (s *Server) SetCompatMode(mode string) {
	if m, err := compat.ParseMode(mode, compat.DefaultMode); err == nil {
		s.compatMode = m
	}
}

// SetAllowLocalhost lets loopback clients call cerber without a valid key.
func (s *Server) SetAllowLocalhost(v bool) { s.allowLocalhost = v }

// SetClientKeyStore installs the dynamic, dashboard-managed client-key store. Its
// keys are accepted in addition to the static config keys, and it backs the
// /admin/keys management endpoints. Call before Handler().
func (s *Server) SetClientKeyStore(st *access.Store) { s.keys = st }

// SetManagementKey requires a dedicated key for /admin/* (sent as Bearer,
// x-api-key, or X-Cerber-Management). Empty keeps /admin on the client-key check.
func (s *Server) SetManagementKey(key string) {
	if key != "" {
		s.mgmt = access.New([]string{key})
	}
}

// adminAuthorized gates /admin/* — by the management key if configured, else the
// normal client-key check.
func (s *Server) adminAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if s.mgmt == nil {
		return s.authorized(w, r)
	}
	if s.mgmt.Allow(access.FromRequest(r)) || s.mgmt.Allow(r.Header.Get("X-Cerber-Management")) {
		return true
	}
	writeError(w, http.StatusUnauthorized, "invalid or missing management key")
	return false
}

// SetUpstreamProxy makes cerber a transparent reverse proxy for any path it does
// not specifically handle (e.g. /api/claude_code/*). Used by TLS impersonation so
// Claude Code's console/bootstrap calls reach the real upstream. transport should
// resolve the upstream (e.g. via DoH). If authToken is non-nil and returns a
// token, it replaces the client's Authorization (so console calls run on cerber's
// pooled credential, not whatever the client sent) — keeping cerber the sole
// token owner.
func (s *Server) SetUpstreamProxy(target *url.URL, transport http.RoundTripper, authToken func() string) {
	s.upstreamProxy = &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			r.URL.Scheme = target.Scheme
			r.URL.Host = target.Host
			r.Host = target.Host
			if authToken != nil {
				if tok := authToken(); tok != "" {
					r.Header.Del("x-api-key")
					r.Header.Set("Authorization", "Bearer "+tok)
				}
			}
		},
		Transport: transport,
	}
}

// route returns the provider name a model should go to on the OpenAI endpoint.
// Order: configured prefixes, then discovered models, then built-in prefixes
// (gpt*/o*→openai, gemini*→gemini, grok*→grok, sonar*→perplexity,
// comfyui-*→comfyui, claude*→anthropic). An unknown
// model returns "" so the caller can reject it instead of silently using
// Anthropic.
func (s *Server) route(model string) string {
	for _, r := range s.routes {
		if strings.HasPrefix(model, r.Prefix) {
			return r.Provider
		}
	}
	// A gemini* model on the Antigravity allow-list goes to the subscription,
	// ahead of discovery: both it and the Gemini API advertise the same model
	// names, and discovery would pick between them at random. Every other
	// gemini* model skips Antigravity. Gemini (API keys) stays reachable as the
	// provider fallback (see SetProviderFallback).
	if agy, ok := s.chatters["antigravity"].(provider.ModelFilter); ok && agy.Serves(model) {
		return "antigravity"
	}
	// Discovery: route to whichever provider actually advertises this exact model
	// (from the latest probe), e.g. a local ollama serving "supergemma4-…" or
	// "hf.co/…" names that no prefix would match.
	if name := s.providerForModel(model); name != "" {
		return name
	}
	switch {
	case strings.HasPrefix(model, "gpt"), strings.HasPrefix(model, "o1"),
		strings.HasPrefix(model, "o3"), strings.HasPrefix(model, "o4"),
		strings.HasPrefix(model, "chatgpt"):
		return "openai"
	case strings.HasPrefix(model, "gemini"):
		return "gemini"
	case strings.HasPrefix(model, "grok"):
		return "grok"
	case strings.HasPrefix(model, "sonar"):
		return "perplexity"
	case strings.HasPrefix(model, "comfyui-"):
		return "comfyui"
	case strings.HasPrefix(model, "claude"):
		return "anthropic"
	default:
		return "" // unknown model: no provider matched (see handleOpenAI)
	}
}

// Handler returns the HTTP handler for the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Root responds 200 to clients (e.g. Claude Code) that probe the base URL
	// with GET/HEAD "/" for connectivity. {$} matches only the exact path, so
	// unknown paths still 404. A GET handler also serves HEAD.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "cerber\n")
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /favicon.ico", s.handleFavicon)
	mux.HandleFunc("GET /favicon.svg", s.handleFavicon)
	mux.HandleFunc("GET /llm.md", s.handleLLMDoc)
	mux.HandleFunc("GET /llms.txt", s.handleLLMDoc) // common convention alias
	mux.HandleFunc("GET /docs", s.handleDocs)
	mux.HandleFunc("POST /v1/messages", s.handleNative)
	mux.HandleFunc("POST /v1/messages/count_tokens", s.handleCountTokens)
	mux.HandleFunc("POST /v1/chat/completions", s.handleOpenAI)
	mux.HandleFunc("POST /v1/images/generations", s.handleImages)
	mux.HandleFunc("POST /v1/embeddings", s.handleForward("/v1/embeddings"))
	mux.HandleFunc("POST /v1/completions", s.handleForward("/v1/completions"))
	mux.HandleFunc("POST /v1/responses", s.handleForward("/v1/responses"))
	mux.HandleFunc("POST /v1/moderations", s.handleModerations)
	mux.HandleFunc("POST /v1/audio/transcriptions", s.handleTranscriptions)
	mux.HandleFunc("POST /v1/search", s.handleSearch)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /admin/stats", s.handleStats)
	mux.HandleFunc("GET /admin/requests", s.handleRequestsLog)
	mux.HandleFunc("GET /admin/usage.csv", s.handleUsageCSV)
	mux.HandleFunc("GET /admin/accounts", s.handleAccounts)
	mux.HandleFunc("GET /admin/providers", s.handleProviders)
	mux.HandleFunc("POST /admin/accounts/{name}/enable", s.handleSetAccount(true))
	mux.HandleFunc("POST /admin/accounts/{name}/disable", s.handleSetAccount(false))
	mux.HandleFunc("GET /admin/blocked-models", s.handleBlockedList)
	mux.HandleFunc("POST /admin/blocked-models", s.handleBlockedAdd)
	mux.HandleFunc("DELETE /admin/blocked-models", s.handleBlockedRemove)
	mux.HandleFunc("POST /admin/blocked-models/delete", s.handleBlockedRemove)
	mux.HandleFunc("GET /admin/keys", s.handleKeysList)
	mux.HandleFunc("GET /admin/keys/{name}/usage", s.handleKeyUsage)
	mux.HandleFunc("POST /admin/keys", s.handleKeyCreate)
	mux.HandleFunc("POST /admin/keys/{name}/enable", s.handleSetKey(true))
	mux.HandleFunc("POST /admin/keys/{name}/disable", s.handleSetKey(false))
	mux.HandleFunc("DELETE /admin/keys/{name}", s.handleKeyDelete)
	mux.HandleFunc("POST /admin/keys/{name}/delete", s.handleKeyDelete)
	mux.HandleFunc("POST /admin/keys/{name}/limits", s.handleKeyLimits)
	// /metrics is unauthenticated (standard for Prometheus scraping); it exposes
	// counts and credential names, never secrets.
	mux.Handle("GET /metrics", metrics.Handler(s.usage, version.String(), s.metrics))
	mux.HandleFunc("GET /dashboard", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardHTML)
	})
	mux.HandleFunc("GET /chat", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(chatHTML)
	})
	// Catch-all: transparently proxy anything else to the real upstream (TLS
	// impersonation), or 404 when no upstream proxy is configured.
	mux.HandleFunc("/", s.handleCatchAll)
	return s.logRequests(mux)
}

// reqTag carries the provider a request resolved to, filled by handlers via
// tagProvider and read back by logRequests for per-provider metrics.
// seq is the recent-request-log event this request recorded (0 = none yet), so
// logRequests can attach the error status/message once the response is written.
type reqTag struct {
	provider string
	seq      uint64
}

type ctxKey int

const tagKey ctxKey = 0

// tagProvider records the provider a request was routed to (read by the metrics
// middleware). Safe to call with any context; a no-op if none is attached.
func tagProvider(ctx context.Context, provider string) {
	if t, ok := ctx.Value(tagKey).(*reqTag); ok && t != nil {
		t.provider = provider
	}
}

// logRequests logs one line per request and records HTTP latency/status metrics
// (labelled by path, resolved provider, and status).
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		tag := &reqTag{}
		r = r.WithContext(context.WithValue(r.Context(), tagKey, tag))
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		dur := s.now().Sub(start)
		detail := ""
		if rec.status >= 400 {
			detail = errMessage(rec.errBody, rec.status)
			// The recent-request log is written before the error response exists,
			// so attach the failure now — that is what makes the dashboard able to
			// answer "the call errored, but with what?". A request that failed
			// before any usage was recorded (bad key, no such route) has no event
			// yet; give it one so it is visible at all.
			if tag.seq != 0 {
				s.usage.AnnotateRequest(tag.seq, rec.status, detail)
			} else if isAPIPath(r.URL.Path) {
				m := reqMetaFrom(r.Context())
				s.usage.RecordRequest(usage.RequestEvent{
					Time: s.now(), IP: clientIP(r), UserAgent: r.UserAgent(), Client: m.client,
					Endpoint: r.URL.Path, Provider: tag.provider,
					Error: true, Status: rec.status, Detail: detail,
				})
			}
		}
		s.log.Info("request",
			zap.String("method", r.Method),
			zap.String("path", r.URL.Path),
			zap.Int("status", rec.status),
			zap.String("error", detail),
			zap.Duration("latency", dur),
		)
		s.metrics.ObserveHTTP(r.URL.Path, tag.provider, rec.status, dur.Seconds())
	})
}

// maxErrBody bounds how much of a failed response body is buffered for the
// recent-request log. Error bodies are small JSON objects.
const maxErrBody = 4 << 10

// recorder captures the response status — and, for a failure, the first bytes of
// the error body so the dashboard can show WHY a request failed — while
// preserving streaming (Flush).
type recorder struct {
	http.ResponseWriter
	status  int
	written bool
	errBody []byte
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.written = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if !r.written {
		r.written = true
	}
	if r.status >= 400 && len(r.errBody) < maxErrBody {
		r.errBody = append(r.errBody, b[:min(len(b), maxErrBody-len(r.errBody))]...)
	}
	return r.ResponseWriter.Write(b)
}

// isAPIPath reports whether a path is a proxied API call — the only traffic
// worth an entry in the recent-request log (dashboard/admin polling is not).
func isAPIPath(path string) bool {
	return strings.HasPrefix(path, "/v1/")
}

// errMessage reduces an error body to one line for the request log: the
// {"error":{"message":…}} / {"error":"…"} field that both the OpenAI and
// Anthropic dialects use, else the raw body, whitespace-collapsed and bounded.
// The error type prefixes the message when it adds anything — cerber's own
// errors type themselves after the HTTP status, which the log already shows.
func errMessage(body []byte, status int) string {
	if len(body) == 0 {
		return ""
	}
	var probe struct {
		Error json.RawMessage `json:"error"`
	}
	msg := ""
	if json.Unmarshal(body, &probe) == nil && len(probe.Error) > 0 {
		var nested struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		}
		var plain string
		switch {
		case json.Unmarshal(probe.Error, &nested) == nil && nested.Message != "":
			msg = nested.Message
			if nested.Type != "" && nested.Type != http.StatusText(status) {
				msg = nested.Type + ": " + msg
			}
		case json.Unmarshal(probe.Error, &plain) == nil && plain != "":
			msg = plain
		}
	}
	if msg == "" {
		msg = string(body)
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 500 {
		msg = msg[:500] + "…"
	}
	return msg
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// handleCatchAll transparently proxies unhandled paths to the upstream (used by
// TLS impersonation for Claude Code's /api/* console calls), or 404s.
func (s *Server) handleCatchAll(w http.ResponseWriter, r *http.Request) {
	if s.upstreamProxy != nil {
		s.upstreamProxy.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// handleStats returns the usage snapshot as JSON (requires a client key).
// Optional ?days=N scopes totals/by_credential/by_model/by_client/series to
// the last N days (N ∈ {1,2,3,7,30}, or any positive value); omitted or
// invalid falls back to the all-time snapshot (see usage.Tracker.SnapshotWindow).
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	report := s.usage.Snapshot()
	if days, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && days > 0 {
		report = s.usage.SnapshotWindow(time.Duration(days) * 24 * time.Hour)
	}
	_ = json.NewEncoder(w).Encode(report)
}

// handleRequestsLog returns the recent per-request log (newest first) — who
// (client + IP + User-Agent) called which model, when, and the tokens/cost — so
// the operator can see e.g. which agent is hitting ollama. Optional query:
// ?model=<id> filters to one model, ?limit=<n> caps the count (default 200).
// total_cost is the cumulative $ value of all priced tokens through cerber.
func (s *Server) handleRequestsLog(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	q := r.URL.Query()
	limit := 200
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = n
	}
	offset := 0
	if n, err := strconv.Atoi(q.Get("offset")); err == nil && n > 0 {
		offset = n
	}
	filter := usage.RequestFilter{
		Model:      q.Get("model"),
		Provider:   q.Get("provider"),
		Credential: q.Get("credential"),
		Client:     q.Get("client"),
		ErrorsOnly: q.Get("errors") == "1" || q.Get("errors") == "true",
	}
	events, total := s.usage.RecentRequests(filter, offset, limit)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"requests":   events,
		"count":      len(events),
		"total":      total, // total matching the filter (for pagination)
		"offset":     offset,
		"total_cost": s.usage.Snapshot().TotalCost,
	})
}

// handleUsageCSV exports usage for spreadsheets/analysis: the hourly time-series
// plus per-credential and per-model breakdowns, as one CSV (section-tagged rows).
func (s *Server) handleUsageCSV(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	rep := s.usage.Snapshot()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="cerber-usage.csv"`)
	w.WriteHeader(http.StatusOK)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"section", "key", "requests", "errors", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "cost"})
	row := func(section, key string, st usage.Stat, cost float64) {
		_ = cw.Write([]string{
			section, key,
			strconv.FormatInt(st.Requests, 10), strconv.FormatInt(st.Errors, 10),
			strconv.FormatInt(st.InputTokens, 10), strconv.FormatInt(st.OutputTokens, 10),
			strconv.FormatInt(st.CacheReadTokens, 10), strconv.FormatInt(st.CacheWriteTokens, 10),
			strconv.FormatFloat(cost, 'f', -1, 64),
		})
	}
	row("total", "all", rep.Totals, rep.TotalCost)
	for _, e := range rep.ByCredential {
		row("credential", e.Name, e.Stat, e.Cost)
	}
	for _, e := range rep.ByModel {
		row("model", e.Name, e.Stat, e.Cost)
	}
	for _, b := range rep.Series {
		row("hour", time.Unix(b.Unix, 0).UTC().Format(time.RFC3339), b.Stat, 0)
	}
	cw.Flush()
}

// accountView is one credential's state plus its usage and quota, for orchestration.
type accountView struct {
	credential.Info
	Provider         string          `json:"provider"`
	Requests         int64           `json:"requests"`
	Errors           int64           `json:"errors"`
	InputTokens      int64           `json:"input_tokens"`
	OutputTokens     int64           `json:"output_tokens"`
	CacheReadTokens  int64           `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64           `json:"cache_write_tokens,omitempty"`
	Quota            *quota.Snapshot `json:"quota,omitempty"`
}

// accountStores returns every provider credential store keyed by provider name.
// The Anthropic store (s.creds) is always included under "anthropic"; additional
// providers are whatever was registered via RegisterProviderStore.
func (s *Server) accountStores() map[string]*credential.Store {
	stores := map[string]*credential.Store{"anthropic": s.creds}
	for name, st := range s.provStores {
		stores[name] = st
	}
	return stores
}

// setProviderModels stores the discovered model IDs for a provider.
func (s *Server) setProviderModels(name string, models []string) {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	s.provModels[name] = models
}

// providerModels returns a copy of a provider's discovered model IDs.
func (s *Server) providerModels(name string) []string {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	m := s.provModels[name]
	out := make([]string, len(m))
	copy(out, m)
	return out
}

// providerForModel returns the provider whose discovered models include the exact
// model, or "" if none.
func (s *Server) providerForModel(model string) string {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	for name, models := range s.provModels {
		for _, m := range models {
			if m == model {
				return name
			}
		}
	}
	return ""
}

// providersForModel returns every provider whose discovered models include the
// exact model, sorted for determinism. Used to build fallback chains (a model
// served by more than one provider can fail over between them).
func (s *Server) providersForModel(model string) []string {
	s.provMu.Lock()
	defer s.provMu.Unlock()
	var out []string
	for name, models := range s.provModels {
		for _, m := range models {
			if m == model {
				out = append(out, name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// proberFor returns the Prober for a provider name: the Anthropic upstream for
// "anthropic", otherwise the registered chatter. Returns nil if it can't probe.
func (s *Server) proberFor(name string) provider.Prober {
	if name == "anthropic" {
		if pr, ok := s.upstream.(provider.Prober); ok {
			return pr
		}
		return nil
	}
	if pr, ok := s.chatters[name].(provider.Prober); ok {
		return pr
	}
	return nil
}

// ProbeAll validates every credential of every provider against its upstream and
// refreshes the discovered model set per provider. Per-credential validity is
// recorded on the store (visible in /admin/accounts); the model union per
// provider drives discovery routing and /admin/providers. Credentials whose
// probe is unsupported or errors keep their last health; invalid ones are flagged.
func (s *Server) ProbeAll(ctx context.Context) {
	for name, store := range s.accountStores() {
		prober := s.proberFor(name)
		if prober == nil {
			continue
		}
		modelSet := map[string]struct{}{}
		for _, c := range store.All() {
			models, err := prober.ProbeCredential(ctx, c)
			switch {
			case errors.Is(err, provider.ErrInvalidCredential):
				store.SetHealth(c, false, "credential rejected by upstream")
			case err != nil:
				store.SetHealth(c, false, err.Error())
			default:
				store.SetHealth(c, true, "")
				for _, m := range models {
					modelSet[m] = struct{}{}
				}
			}
		}
		models := make([]string, 0, len(modelSet))
		for m := range modelSet {
			models = append(models, m)
		}
		sort.Strings(models)
		s.setProviderModels(name, models)
		s.log.Debug("provider probed", zap.String("provider", name),
			zap.Int("credentials", store.Len()), zap.Int("models", len(models)))
	}
}

// handleAccounts lists every provider's credentials with state and usage.
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	use := map[string]usage.Stat{}
	for _, e := range s.usage.Snapshot().ByCredential {
		use[e.Name] = e.Stat
	}
	// Stable order: by provider name, then credential name within a provider.
	stores := s.accountStores()
	names := make([]string, 0, len(stores))
	for name := range stores {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []accountView
	for _, prov := range names {
		for _, info := range stores[prov].List() {
			st := use[info.Name]
			av := accountView{
				Info: info, Provider: prov, Requests: st.Requests, Errors: st.Errors,
				InputTokens: st.InputTokens, OutputTokens: st.OutputTokens,
				CacheReadTokens: st.CacheReadTokens, CacheWriteTokens: st.CacheWriteTokens,
			}
			if q, ok := s.quota.Get(info.Name); ok {
				av.Quota = &q
			}
			out = append(out, av)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"accounts": out})
}

// providerView is a provider's credential health + discovered models for the UI.
type providerView struct {
	Name         string   `json:"name"`
	BaseURL      string   `json:"base_url,omitempty"`
	Credentials  int      `json:"credentials"`
	HealthyCreds int      `json:"healthy_credentials"`
	Models       []string `json:"models,omitempty"`
}

// baseURLOf returns a provider's upstream base URL if it exposes one.
func (s *Server) baseURLOf(name string) string {
	var p any = s.chatters[name]
	if name == "anthropic" {
		p = s.upstream
	}
	if b, ok := p.(provider.BaseURLer); ok {
		return b.BaseURL()
	}
	return ""
}

// handleProviders lists each configured provider: credential count, how many
// credentials are currently healthy, and the models discovered for it.
func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	stores := s.accountStores()
	names := make([]string, 0, len(stores))
	for name := range stores {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]providerView, 0, len(names))
	for _, name := range names {
		healthy := 0
		for _, info := range stores[name].List() {
			if info.HealthChecked && info.Healthy {
				healthy++
			}
		}
		out = append(out, providerView{
			Name:         name,
			BaseURL:      s.baseURLOf(name),
			Credentials:  stores[name].Len(),
			HealthyCreds: healthy,
			Models:       s.providerModels(name),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"providers": out})
}

// handleFavicon serves the embedded SVG favicon (public, cached) so the dashboard
// tab is identifiable. Browsers request /favicon.ico by default; we serve the SVG
// for both paths (modern browsers accept it).
func (s *Server) handleFavicon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(faviconSVG)
}

// handleLLMDoc serves a live, self-describing usage guide (markdown) so an agent
// or browser given only the base URL can learn how to connect: endpoints, auth,
// model routing, and the actual models each provider serves. Public (no key) by
// design — it exposes no secrets, just how to use the API (which still needs a
// key from the public side). Being unauthenticated also lets a plain browser GET
// it (browsers can't attach an Authorization header to a navigation).
// baseURLOf derives the externally-visible base URL from the request, honouring
// an X-Forwarded-Proto set by a fronting proxy (e.g. Caddy).
func baseURLOf(r *http.Request) string {
	scheme := "https"
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		scheme = xf
	} else if r.TLS == nil {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

func (s *Server) handleLLMDoc(w http.ResponseWriter, r *http.Request) {
	base := baseURLOf(r)

	var b strings.Builder
	fmt.Fprintf(&b, "# cerber — LLM proxy usage\n\n")
	fmt.Fprintf(&b, "cerber is a multi-provider proxy that speaks both the OpenAI and the\n")
	fmt.Fprintf(&b, "Anthropic API dialects and routes each request to the right upstream.\n\n")

	fmt.Fprintf(&b, "## Base URL\n\n    %s\n\n", base)

	fmt.Fprintf(&b, "## Authentication\n\n")
	fmt.Fprintf(&b, "- From the local network: no key required.\n")
	fmt.Fprintf(&b, "- From outside: send `Authorization: Bearer <YOUR_KEY>` (or `x-api-key: <YOUR_KEY>`).\n")
	fmt.Fprintf(&b, "  Ask the operator for a key; keys are managed in the dashboard.\n\n")

	fmt.Fprintf(&b, "## Endpoints\n\n")
	fmt.Fprintf(&b, "- `POST /v1/chat/completions` — OpenAI-compatible chat (all providers, incl. Claude). Point any OpenAI SDK at base_url `%s/v1`. Tool/function calling is translated for every provider: `tools`, `tool_choice`, `parallel_tool_calls`, assistant `tool_calls` and `role: \"tool\"` results all survive the round trip to Anthropic and Gemini. See Compatibility mode below for the parameter corner cases.\n", base)
	fmt.Fprintf(&b, "- `POST /v1/messages` — Anthropic-native messages. Point the Anthropic SDK at base_url `%s`. Use it when you want to send Anthropic's own dialect (system blocks, cache_control, betas) with no translation at all.\n", base)
	fmt.Fprintf(&b, "- `POST /v1/messages/count_tokens` — Anthropic token counting.\n")
	fmt.Fprintf(&b, "- `POST /v1/images/generations` — image generation (OpenAI Images shape; e.g. `grok-imagine-image`).\n")
	fmt.Fprintf(&b, "- `POST /v1/embeddings` — OpenAI embeddings (passthrough to the provider serving the model).\n")
	fmt.Fprintf(&b, "- `POST /v1/moderations` — OpenAI moderation (openai only; Anthropic has no moderation API).\n")
	fmt.Fprintf(&b, "- `POST /v1/audio/transcriptions` — speech to text, multipart/form-data (openai only).\n")
	fmt.Fprintf(&b, "- `POST /v1/completions` — legacy OpenAI text completions (passthrough).\n")
	fmt.Fprintf(&b, "- `POST /v1/responses` — OpenAI Responses API (passthrough; supports streaming).\n")
	fmt.Fprintf(&b, "- `POST /v1/search` — raw web search via Perplexity: body `{\"query\":\"...\",\"max_results\":5}` (`query` may be an array for multi-query; optional `search_domain_filter`, `search_recency_filter`, `country`, `max_tokens_per_page`). Returns `{\"results\":[{\"title\",\"url\",\"snippet\",\"date\",\"last_updated\"}]}` — ranked pages, no LLM answer. No `model` field. 501 if Perplexity isn't configured.\n")
	fmt.Fprintf(&b, "- `GET /v1/models` — list available model ids (use these exact strings as `model`).\n")
	fmt.Fprintf(&b, "- `GET /llm.md` — this document. `GET /docs` — full HTML reference of every mechanic.\n\n")
	fmt.Fprintf(&b, "Embeddings/completions/responses are served only by OpenAI-compatible providers (OpenAI/Grok/Perplexity/ollama), not Anthropic; an unsupported model → 400/501.\n\n")

	fmt.Fprintf(&b, "## Web-grounded answers (Perplexity)\n\n")
	fmt.Fprintf(&b, "- `sonar`, `sonar-pro`, `sonar-reasoning-pro`, `sonar-deep-research` on `POST /v1/chat/completions` answer from a live web search. The response is standard OpenAI chat plus extra top-level `citations` (URL list) and `search_results` (`title`/`url`/`date`/`snippet`); `[1]`-style markers in the text index into `citations`. Perplexity-only request fields pass through: `search_domain_filter`, `search_recency_filter` (`hour|day|week|month|year`), `return_images`, `return_related_questions`, `web_search_options.search_context_size` (`low|medium|high`). Sonar has no tool calling; `max_tokens` must be ≥ 16.\n")
	fmt.Fprintf(&b, "- Perplexity Agent API models (names with a vendor prefix, e.g. `openai/gpt-5-mini`, `anthropic/claude-sonnet-5`, `perplexity/sonar`; see the perplexity list below) work **only on `POST /v1/responses`**, not on chat completions. Add `\"tools\":[{\"type\":\"web_search\"}]` to let them search.\n")
	fmt.Fprintf(&b, "- Just need links, not an answer? Use `POST /v1/search` (cheaper, no generation).\n\n")

	fmt.Fprintf(&b, "## Local models inside ComfyUI (`comfyui-*`)\n\n")
	fmt.Fprintf(&b, "`comfyui-<model>` (exact ids in the comfyui list below) runs a local GGUF model inside ComfyUI, on the same GPU as image generation. Use it for an occasional short prompt, not for bulk or latency-sensitive work:\n\n")
	fmt.Fprintf(&b, "- **Slow:** each request waits its turn in ComfyUI's queue behind image jobs, then loads the model (seconds to a minute) and unloads it after answering. A stream stays silent (SSE `:` keep-alive comments only) until the whole answer is ready, then arrives in one piece.\n")
	fmt.Fprintf(&b, "- **Text only:** `system`/`user`/`assistant` messages with string or text-part content. No tools, no images, `n` = 1 → 400 otherwise.\n")
	fmt.Fprintf(&b, "- Honoured: `max_tokens`/`max_completion_tokens` (default %d), `temperature`, `top_p`, `seed` (random when omitted), `stop`. `reasoning_effort` (anything but `none`) turns on the model's thinking mode; the thinking comes back as `reasoning_content`.\n", comfyui.DefaultMaxTokens)
	fmt.Fprintf(&b, "- Free: no cost is charged; tokens are still counted.\n\n")

	fmt.Fprintf(&b, "## Recommended models\n\n")
	fmt.Fprintf(&b, "- Default: `claude-sonnet-5` (strong; works on both endpoints, tool calling included).\n")
	fmt.Fprintf(&b, "- Most capable: `claude-opus-4-8`.\n")
	fmt.Fprintf(&b, "- Cheap/fast: `claude-haiku-4-5-20251001`.\n")
	fmt.Fprintf(&b, "- Local/free: an ollama model from the list below.\n")
	fmt.Fprintf(&b, "Always set `model` to an exact id (see `GET /v1/models` or the list below). Streaming: add `\"stream\": true`.\n\n")

	fmt.Fprintf(&b, "## Prompt caching (Claude)\n\n")
	fmt.Fprintf(&b, "Repeated stable context (instructions, rubrics, examples) is billed at ~0.1x input when it is a cache hit. To get hits:\n\n")
	fmt.Fprintf(&b, "- Use `POST /v1/messages` (Anthropic dialect). `/v1/chat/completions` does not carry `cache_control`.\n")
	fmt.Fprintf(&b, "- Put the stable part FIRST and keep it byte-identical across requests: render order is `tools` → `system` → `messages`. No timestamps, ids or unsorted JSON in it.\n")
	fmt.Fprintf(&b, "- Mark the LAST stable block with `\"cache_control\": {\"type\": \"ephemeral\"}` (on a `system` block or a user content block). Put the varying part (the item to process) in a separate block AFTER it. Max 4 markers per request.\n")
	fmt.Fprintf(&b, "- The marked prefix must reach the model minimum or it silently is not cached: 512 tokens on Claude 5 models (`claude-*-5*`, incl. `claude-haiku-5-5`), 1024 on `claude-opus-4-8`/`claude-sonnet-5`, 4096 on `claude-haiku-4-5`.\n")
	fmt.Fprintf(&b, "- An entry lives 5 minutes, refreshed on every hit (`\"ttl\": \"1h\"` for bursty traffic, 2x write cost). Writes cost 1.25x input, so caching pays off from the 2nd request within the TTL. Caches are per model.\n")
	fmt.Fprintf(&b, "- Verify: the response `usage.cache_read_input_tokens` must be > 0 on the 2nd identical-prefix request. cerber shows the cached share per key/model in the dashboard (\"cached\" column).\n")
	fmt.Fprintf(&b, "- cerber keeps your markers when it rewrites OAuth requests (system text moved into the first user message keeps its `cache_control`).\n\n")
	fmt.Fprintf(&b, "Example (classification of many posts against fixed criteria):\n\n")
	fmt.Fprintf(&b, "    {\"model\": \"claude-haiku-5-5\", \"max_tokens\": 1024,\n")
	fmt.Fprintf(&b, "     \"system\": [{\"type\": \"text\", \"text\": \"<role, about, criteria, reference examples>\", \"cache_control\": {\"type\": \"ephemeral\"}}],\n")
	fmt.Fprintf(&b, "     \"messages\": [{\"role\": \"user\", \"content\": \"<the post>\"}]}\n\n")

	fmt.Fprintf(&b, "## Picking a specific account / subscription\n\n")
	fmt.Fprintf(&b, "Send header `X-Cerber-Cred: <value>` to pin which credential serves the request: `oauth` (a subscription token), `key` (an API key), or an exact account name from `GET /admin/accounts`. Omit it to let cerber rotate.\n\n")

	if aliases := s.catalog.Aliases(); len(aliases) > 0 {
		fmt.Fprintf(&b, "## Model aliases\n\n")
		fmt.Fprintf(&b, "These short names resolve to a canonical model (use either; the alias is rewritten before routing):\n\n")
		anames := make([]string, 0, len(aliases))
		for a := range aliases {
			anames = append(anames, a)
		}
		sort.Strings(anames)
		for _, a := range anames {
			fmt.Fprintf(&b, "- `%s` → `%s`\n", a, aliases[a])
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "## Compatibility mode (OpenAI endpoint)\n\n")
	fmt.Fprintf(&b, "Upstreams disagree on parameter names even when they all claim the OpenAI dialect: `gpt-5*` rejects `max_tokens` and wants `max_completion_tokens`, xAI wants the opposite. cerber settles that for you, and header `X-Cerber-Compat` says how much it may rewrite:\n\n")
	fmt.Fprintf(&b, "- `auto` (default on this instance: `%s`) — fixes only what is deterministically known wrong for the resolved target: the `max_tokens`/`max_completion_tokens` spelling, plus full tool translation. Unknown parameters pass through untouched. On a stream to an OpenAI-dialect upstream it also adds `stream_options.include_usage` (for token accounting) and strips the resulting usage-only chunk unless you asked for it yourself.\n", s.compatMode)
	fmt.Fprintf(&b, "- `raw` — forwards your body byte-for-byte (no `include_usage` injection either). You own every corner case. Only valid for models that route to an OpenAI-dialect upstream (OpenAI/Grok/ollama/vLLM); a `claude*` or `gemini*` model returns 400, because that body must be translated — use `/v1/messages` for a raw Anthropic request.\n")
	fmt.Fprintf(&b, "- `force` — `auto` plus coercion for clients that cannot adapt: parameters outside the OpenAI dialect are dropped instead of forwarded, and degenerate fields (an empty `tools` array, a `tool_choice` with no tools) are removed.\n\n")
	fmt.Fprintf(&b, "In `auto`/`force`, if an upstream still rejects the output-length parameter, cerber retries once with the other spelling and remembers the answer for that model — so a model nobody has classified yet self-corrects after one request.\n\n")

	fmt.Fprintf(&b, "## Automatic fallback (OpenAI endpoint)\n\n")
	fmt.Fprintf(&b, "On `POST /v1/chat/completions`, if the chosen model fails with a retryable error (provider 5xx, or all accounts rate-limited/unavailable) cerber transparently retries the next model in a fallback chain before any bytes are sent. 4xx client errors are returned as-is. ")
	fmt.Fprintf(&b, "Override per request with header `X-Cerber-Fallback: model2,model3` (comma-separated; each routed like any model, so it may cross providers).")
	if len(s.fallbacks) > 0 {
		b.WriteString(" Configured chains:\n\n")
		for _, f := range s.fallbacks {
			fmt.Fprintf(&b, "- `%s*` → %s\n", f.Model, strings.Join(f.To, ", "))
		}
		b.WriteString("\n")
	} else {
		b.WriteString(" No server-side chains are configured; use the header.\n\n")
	}

	fmt.Fprintf(&b, "## Rate limits & budgets\n\n")
	fmt.Fprintf(&b, "Your key may carry a cost budget and request/token rate limits. If you hit them you'll get **402** (budget exhausted) or **429** (rate limit) with a JSON error — back off or ask the operator to raise the limit. Limits reset on a rolling window (minute/hour/day/week/month).\n\n")

	fmt.Fprintf(&b, "## Model routing\n\n")
	fmt.Fprintf(&b, "Just set `model`; cerber routes by name:\n\n")
	fmt.Fprintf(&b, "- `gpt*`, `o1*`, `o3*`, `o4*`, `chatgpt*` → OpenAI\n")
	fmt.Fprintf(&b, "- `gemini*` → Gemini (the Antigravity subscription when logged in, falling back to Gemini API keys)\n")
	fmt.Fprintf(&b, "- `grok*` → xAI (Grok)\n")
	fmt.Fprintf(&b, "- `sonar*` → Perplexity (web-grounded)\n")
	fmt.Fprintf(&b, "- `comfyui-*` → a local GGUF model inside ComfyUI (see below)\n")
	fmt.Fprintf(&b, "- `claude*` → Anthropic (Claude)\n")
	fmt.Fprintf(&b, "- the local models listed below → ollama\n")
	fmt.Fprintf(&b, "- anything else → 400 (unknown model)\n\n")

	fmt.Fprintf(&b, "## Available models\n\n")
	nameSet := map[string]struct{}{}
	for name := range s.accountStores() {
		nameSet[name] = struct{}{}
	}
	for name := range s.chatters {
		nameSet[name] = struct{}{}
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if len(s.providerModels(name)) > 0 {
			models := s.visibleModels(name)
			fmt.Fprintf(&b, "### %s (%d)\n\n", name, len(models))
			for _, m := range models {
				fmt.Fprintf(&b, "- `%s`\n", m)
			}
			b.WriteString("\n")
			continue
		}
		// No discovered list (e.g. Claude via OAuth): give the routing hint.
		fmt.Fprintf(&b, "### %s\n\nUse this provider's standard model names (routed by the prefixes above).\n\n", name)
	}

	if entries := s.blocklist.Entries(); len(entries) > 0 {
		fmt.Fprintf(&b, "## Blocked models\n\n")
		fmt.Fprintf(&b, "These models are blocked on this instance (HTTP 403, no upstream call); they are hidden from the lists above. A mask ending in `*` is a prefix glob; a plain id also covers its dated variants:\n\n")
		for _, e := range entries {
			fmt.Fprintf(&b, "- `%s`\n", e.Mask)
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "## Examples\n\n")
	fmt.Fprintf(&b, "OpenAI dialect (curl):\n\n")
	fmt.Fprintf(&b, "```sh\ncurl %s/v1/chat/completions \\\n  -H 'Authorization: Bearer $KEY' -H 'Content-Type: application/json' \\\n  -d '{\"model\":\"claude-sonnet-5\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}'\n```\n\n", base)
	fmt.Fprintf(&b, "Anthropic dialect (curl):\n\n")
	fmt.Fprintf(&b, "```sh\ncurl %s/v1/messages \\\n  -H 'Authorization: Bearer $KEY' -H 'anthropic-version: 2023-06-01' -H 'Content-Type: application/json' \\\n  -d '{\"model\":\"claude-sonnet-5\",\"max_tokens\":256,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}'\n```\n\n", base)
	fmt.Fprintf(&b, "OpenAI Python SDK:\n\n")
	fmt.Fprintf(&b, "```python\nfrom openai import OpenAI\nclient = OpenAI(base_url=\"%s/v1\", api_key=\"$KEY\")\nclient.chat.completions.create(model=\"claude-sonnet-5\", messages=[{\"role\":\"user\",\"content\":\"hi\"}])\n```\n\n", base)
	fmt.Fprintf(&b, "Web search (curl):\n\n")
	fmt.Fprintf(&b, "```sh\ncurl %s/v1/search \\\n  -H 'Authorization: Bearer $KEY' -H 'Content-Type: application/json' \\\n  -d '{\"query\":\"go 1.26 release notes\",\"max_results\":5}'\n```\n\n", base)
	fmt.Fprintf(&b, "Streaming is supported on both endpoints (`\"stream\": true`).\n")

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

// docsCSS is the inline stylesheet for /docs. Kept inline (no external/CDN
// assets) per the no-phone-home principle.
const docsCSS = `:root{--bg:#0f1115;--card:#171a21;--fg:#e6e9ef;--mut:#9aa4b2;--acc:#7aa2f7;--ok:#9ece6a;--warn:#e0af68;--bd:#272b35;--code:#1b1f27}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.6 -apple-system,BlinkMacSystemFont,Segoe UI,Roboto,Helvetica,Arial,sans-serif}
.wrap{max-width:980px;margin:0 auto;padding:32px 20px 80px}
h1{font-size:30px;margin:0 0 4px}h2{font-size:21px;margin:38px 0 12px;padding-top:10px;border-top:1px solid var(--bd)}h3{font-size:16px;margin:20px 0 8px;color:var(--acc)}
a{color:var(--acc);text-decoration:none}a:hover{text-decoration:underline}
.sub{color:var(--mut);margin:0 0 18px}
code,kbd{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.9em}
code{background:var(--code);padding:1px 5px;border-radius:4px}
pre{background:var(--code);border:1px solid var(--bd);border-radius:8px;padding:14px;overflow:auto}
pre code{background:none;padding:0}
table{border-collapse:collapse;width:100%;margin:10px 0;font-size:14px}
th,td{text-align:left;padding:8px 10px;border-bottom:1px solid var(--bd);vertical-align:top}
th{color:var(--mut);font-weight:600}
.card{background:var(--card);border:1px solid var(--bd);border-radius:10px;padding:16px 18px;margin:14px 0}
.pill{display:inline-block;font-size:12px;padding:2px 8px;border-radius:999px;background:#1f2430;color:var(--acc);margin-right:6px}
.method{font-weight:700;color:var(--ok)}
.warn{color:var(--warn)}.mut{color:var(--mut)}
.toc{columns:2;font-size:14px}.toc a{display:block;padding:2px 0}
.grid{display:flex;flex-wrap:wrap;gap:8px}`

// handleDocs serves a comprehensive, self-describing HTML reference of every
// cerber mechanic, reflecting this instance's live config (providers, models,
// aliases, fallback chains). Public (no key) like /llm.md and the dashboard — it
// exposes no secrets, only how the proxy behaves.
func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	base := baseURLOf(r)
	esc := html.EscapeString
	mgmtSet := s.mgmt != nil

	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	p(`<!doctype html><html lang="en"><head><meta charset="utf-8">`)
	p(`<meta name="viewport" content="width=device-width,initial-scale=1">`)
	p(`<title>cerber — docs</title><style>%s</style></head><body><div class="wrap">`, docsCSS)

	p(`<h1>cerber</h1>`)
	p(`<p class="sub">A trust-first, multi-provider AI gateway. Speaks the OpenAI <em>and</em> Anthropic API dialects, pools multiple accounts per provider, and routes each request to the right upstream.</p>`)
	p(`<div class="card"><strong>Base URL</strong><br><code>%s</code>`, esc(base))
	p(` &nbsp;·&nbsp; <a href="%s/v1">/v1</a> for OpenAI SDKs &nbsp;·&nbsp; <a href="/llm.md">/llm.md</a> (agent guide) &nbsp;·&nbsp; <a href="/dashboard">/dashboard</a> &nbsp;·&nbsp; <a href="/chat">/chat</a></div>`, esc(base))

	// Table of contents
	p(`<h2>Contents</h2><div class="toc">`)
	for _, t := range [][2]string{
		{"#auth", "Authentication"}, {"#endpoints", "API endpoints"}, {"#dialects", "Two dialects"},
		{"#routing", "Model routing & aliases"}, {"#fallback", "Automatic fallback"},
		{"#limits", "Rate limits & budgets"}, {"#headers", "Request headers"},
		{"#providers", "Providers & models"}, {"#admin", "Admin API"},
		{"#observability", "Observability"}, {"#examples", "Examples"}, {"#trust", "Trust principles"},
	} {
		p(`<a href="%s">%s</a>`, t[0], t[1])
	}
	p(`</div>`)

	// Auth
	p(`<h2 id="auth">Authentication</h2>`)
	p(`<ul><li>From the local network (loopback/LAN): typically no key required.</li>`)
	p(`<li>From outside: send <code>Authorization: Bearer &lt;KEY&gt;</code> or <code>x-api-key: &lt;KEY&gt;</code>.</li>`)
	p(`<li>Keys are minted &amp; managed by the operator in the dashboard. Invalid/missing key → <code>401</code>.</li></ul>`)

	// Endpoints
	p(`<h2 id="endpoints">API endpoints</h2><table><tr><th>Method &amp; path</th><th>Dialect</th><th>What it does</th></tr>`)
	type ep struct{ m, path, dia, desc string }
	for _, e := range []ep{
		{"POST", "/v1/chat/completions", "OpenAI", "Chat for every provider incl. Claude. Streaming, fallback, and full tool/function-call translation to Anthropic and Gemini. Rewriting is governed by X-Cerber-Compat (see Compatibility mode)."},
		{"POST", "/v1/messages", "Anthropic", "Native Anthropic Messages, transparent passthrough (streaming). Use it to send Anthropic's own dialect with no translation."},
		{"POST", "/v1/messages/count_tokens", "Anthropic", "Token counting via pooled credentials."},
		{"POST", "/v1/embeddings", "OpenAI", "Embeddings, passthrough to the provider serving the model."},
		{"POST", "/v1/moderations", "OpenAI", "Moderation. Not model-routed: openai only."},
		{"POST", "/v1/audio/transcriptions", "OpenAI", "Speech to text, multipart/form-data. openai only."},
		{"POST", "/v1/completions", "OpenAI", "Legacy text completions, passthrough."},
		{"POST", "/v1/responses", "OpenAI", "Responses API, passthrough (streaming)."},
		{"POST", "/v1/images/generations", "OpenAI", "Image generation (e.g. grok-imagine-*, gpt-image-*)."},
		{"POST", "/v1/search", "Perplexity", "Raw web search (ranked title/url/snippet results, no LLM answer). Body {query, max_results, search_domain_filter, search_recency_filter, country}. 501 when Perplexity isn't configured."},
		{"GET", "/v1/models", "OpenAI", "List discovered model ids per provider."},
		{"GET", "/llm.md", "—", "Concise agent-facing usage guide (markdown)."},
		{"GET", "/docs", "—", "This reference."},
		{"GET", "/healthz", "—", "Liveness probe."},
	} {
		p(`<tr><td><span class="method">%s</span> <code>%s</code></td><td>%s</td><td>%s</td></tr>`, e.m, e.path, e.dia, e.desc)
	}
	p(`</table><p class="mut">Embeddings/completions/responses are served only by OpenAI-compatible providers (OpenAI/Grok/Perplexity/ollama). Perplexity Agent API models (<code>openai/gpt-5-mini</code>, <code>anthropic/…</code>) work only on <code>/v1/responses</code>; <code>sonar*</code> works on chat completions and returns <code>citations</code> + <code>search_results</code>. A model that routes to Anthropic, or an unknown model, → <code>400</code>; a provider lacking the capability → <code>501</code>.</p>`)

	// Dialects
	p(`<h2 id="dialects">Two dialects, one gateway</h2>`)
	p(`<p>Point an <strong>OpenAI</strong> SDK at <code>%s/v1</code> or an <strong>Anthropic</strong> SDK at <code>%s</code>. cerber translates OpenAI⇄Anthropic and OpenAI⇄Gemini under the hood, so you can call a Claude model through the OpenAI endpoint and get OpenAI-shaped responses, or use the native Anthropic endpoint for byte-faithful passthrough.</p>`, esc(base), esc(base))

	// Routing + aliases
	p(`<h2 id="routing">Model routing &amp; aliases</h2>`)
	p(`<p>Just set <code>model</code>; cerber routes by name:</p><table><tr><th>Model prefix</th><th>Provider</th></tr>`)
	for _, rr := range [][2]string{{"gpt*, o1*, o3*, o4*, chatgpt*", "OpenAI"}, {"gemini*", "Gemini (Antigravity subscription, then API key)"}, {"grok*", "xAI (Grok)"}, {"sonar*", "Perplexity"}, {"comfyui-*", "local GGUF inside ComfyUI"}, {"claude*", "Anthropic"}, {"(discovered local names)", "ollama / vLLM"}} {
		p(`<tr><td><code>%s</code></td><td>%s</td></tr>`, rr[0], rr[1])
	}
	p(`</table><p class="mut">Configured <code>routing</code> prefixes and discovered model names take precedence; an unmatched model → <code>400</code>.</p>`)
	if aliases := s.catalog.Aliases(); len(aliases) > 0 {
		anames := make([]string, 0, len(aliases))
		for a := range aliases {
			anames = append(anames, a)
		}
		sort.Strings(anames)
		p(`<h3>Aliases on this instance</h3><p class="mut">A stable short name resolved to the canonical model before routing &amp; upstream.</p><table><tr><th>Alias</th><th>→ Canonical</th></tr>`)
		for _, a := range anames {
			p(`<tr><td><code>%s</code></td><td><code>%s</code></td></tr>`, esc(a), esc(aliases[a]))
		}
		p(`</table>`)
	}

	// Fallback
	p(`<h2 id="fallback">Automatic fallback <span class="mut">(OpenAI endpoint)</span></h2>`)
	p(`<p>On <code>/v1/chat/completions</code>, if the model fails with a <strong>retryable</strong> error — provider <code>5xx</code>, or every account rate-limited/unavailable — cerber retries the next model in a fallback chain <em>before any bytes are sent</em>. A <code>4xx</code> client error is returned as-is, and a stream already in progress is never re-attempted.</p>`)
	p(`<p>Per-request override: header <code>X-Cerber-Fallback: model2,model3</code> (each routed like any model, so it can cross providers).</p>`)
	if len(s.fallbacks) > 0 {
		p(`<h3>Configured chains</h3><table><tr><th>Model</th><th>→ Fallbacks (in order)</th></tr>`)
		for _, f := range s.fallbacks {
			p(`<tr><td><code>%s*</code></td><td><code>%s</code></td></tr>`, esc(f.Model), esc(strings.Join(f.To, ", ")))
		}
		p(`</table>`)
	} else {
		p(`<p class="mut">No server-side chains configured on this instance; use the header.</p>`)
	}

	// Compatibility mode
	p(`<h2 id="compat">Compatibility mode</h2>`)
	p(`<p>Upstreams that all claim the OpenAI dialect disagree on details: <code>gpt-5*</code> rejects <code>max_tokens</code> and wants <code>max_completion_tokens</code>, xAI wants the opposite, and the model name alone does not say which. Header <code>X-Cerber-Compat</code> sets how much cerber may rewrite the request; this instance defaults to <code>%s</code>.</p>`, esc(string(s.compatMode)))
	p(`<table><tr><th>Mode</th><th>Behaviour</th></tr>`)
	p(`<tr><td><code>auto</code></td><td>Fixes only what is deterministically known wrong for the resolved target — the output-length parameter spelling, plus full tool translation. Unknown parameters pass through, so provider-specific extensions keep working. Streams to an OpenAI-dialect upstream get <code>stream_options.include_usage</code> for token accounting; the extra usage-only chunk is stripped unless the client asked for it.</td></tr>`)
	p(`<tr><td><code>raw</code></td><td>Forwards the body byte-for-byte; the client owns every corner case. Valid only for OpenAI-dialect upstreams — a model routing to Anthropic or Gemini returns <code>400</code>, because that body must be translated. Use <code>/v1/messages</code> for a raw Anthropic request.</td></tr>`)
	p(`<tr><td><code>force</code></td><td><code>auto</code> plus coercion for clients that cannot adapt: parameters outside the OpenAI dialect are dropped rather than forwarded, and degenerate fields (empty <code>tools</code>, an orphaned <code>tool_choice</code>) are removed.</td></tr>`)
	p(`</table>`)
	p(`<p class="mut">In <code>auto</code> and <code>force</code>, an upstream that still rejects the output-length parameter triggers exactly one retry with the other spelling; the answer is remembered per model, so an unclassified model self-corrects after one request.</p>`)

	// Limits / governance
	p(`<h2 id="limits">Rate limits &amp; budgets</h2>`)
	p(`<p>A managed key may carry a rolling <strong>cost budget</strong> (USD, from configured model pricing) and <strong>rate limits</strong> (requests &amp; tokens per window). On exhaustion you get:</p>`)
	p(`<table><tr><th>Status</th><th>Meaning</th></tr><tr><td><code>402</code></td><td>Cost budget exhausted for the window.</td></tr><tr><td><code>429</code></td><td>Request or token rate limit exceeded.</td></tr></table>`)
	p(`<p class="mut">Windows are rolling: minute / hour / day / week / month. Counters persist across restarts. Streamed responses currently count requests but not cost/tokens.</p>`)

	// Headers
	p(`<h2 id="headers">Request headers</h2><table><tr><th>Header</th><th>Effect</th></tr>`)
	for _, hh := range [][2]string{
		{"Authorization: Bearer &lt;KEY&gt;", "Client API key (or x-api-key)."},
		{"X-Cerber-Cred: oauth|key|&lt;name&gt;", "Pin which pooled credential serves the request; omit to rotate."},
		{"X-Cerber-Fallback: m2,m3", "Per-request fallback chain (OpenAI endpoint)."},
		{"X-Cerber-Compat: auto|raw|force", "How much cerber may rewrite the request (OpenAI endpoint). auto = fix known-wrong parameters; raw = forward verbatim (OpenAI-dialect upstreams only); force = also drop parameters the target rejects."},
		{"X-Cerber-Management: &lt;KEY&gt;", "Management key for /admin/* (if configured)."},
		{"anthropic-version, anthropic-beta", "Passed through to Anthropic on the native endpoint."},
	} {
		p(`<tr><td><code>%s</code></td><td>%s</td></tr>`, hh[0], hh[1])
	}
	p(`</table>`)

	// Providers & models (dynamic)
	p(`<h2 id="providers">Providers &amp; models on this instance</h2>`)
	nameSet := map[string]struct{}{}
	for name := range s.accountStores() {
		nameSet[name] = struct{}{}
	}
	for name := range s.chatters {
		nameSet[name] = struct{}{}
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		p(`<p class="mut">No providers configured.</p>`)
	}
	for _, name := range names {
		models := s.providerModels(name)
		p(`<h3>%s`, esc(name))
		if len(models) > 0 {
			p(` <span class="mut">(%d models)</span>`, len(models))
		}
		p(`</h3>`)
		if len(models) > 0 {
			p(`<div class="grid">`)
			for _, m := range models {
				p(`<code>%s</code>`, esc(m))
			}
			p(`</div>`)
		} else {
			p(`<p class="mut">Use this provider's standard model names (routed by the prefixes above).</p>`)
		}
	}

	// Admin API
	p(`<h2 id="admin">Admin API</h2>`)
	if mgmtSet {
		p(`<p>Gated by a dedicated management key (send it as <code>X-Cerber-Management</code>, Bearer, or x-api-key).</p>`)
	} else {
		p(`<p class="warn">⚠ No management key configured — <code>/admin/*</code> currently accepts any valid client key. Set <code>access.management_key</code> for multi-tenant deployments, otherwise a capped key could lift its own limits.</p>`)
	}
	p(`<table><tr><th>Method &amp; path</th><th>What it does</th></tr>`)
	for _, e := range []ep{
		{"GET", "/admin/stats", "", "Usage snapshot (JSON): totals, per-credential, per-model, hourly series, total cost. ?days=1|2|3|7|30 windows it; omit for all-time."},
		{"GET", "/admin/requests", "", "Recent per-request log (newest first): time, client, IP, User-Agent, provider, model, account, tokens, cost. Filters: ?model= ?provider= ?credential= ?client=; paginate with ?limit= &amp; ?offset= (returns total)."},
		{"GET", "/admin/usage.csv", "", "Usage export (CSV)."},
		{"GET", "/admin/accounts", "", "Pooled credentials: state, health, usage."},
		{"GET", "/admin/providers", "", "Provider health + discovered models."},
		{"POST", "/admin/accounts/{name}/enable|disable", "", "Toggle a credential at runtime."},
		{"GET", "/admin/keys", "", "List managed client keys (redacted, with limits + window usage)."},
		{"GET", "/admin/keys/{name}/usage", "", "Per-key cumulative usage: totals + cost + per-model breakdown (which models, tokens, money)."},
		{"POST", "/admin/keys", "", "Mint a key; the secret is shown once."},
		{"POST", "/admin/keys/{name}/enable|disable", "", "Toggle a client key."},
		{"DELETE", "/admin/keys/{name}", "", "Delete a client key."},
		{"POST", "/admin/keys/{name}/limits", "", "Set budget/rate limits (access.Limits JSON; empty = unlimited)."},
	} {
		p(`<tr><td><span class="method">%s</span> <code>%s</code></td><td>%s</td></tr>`, e.m, e.path, e.desc)
	}
	p(`</table>`)

	// Observability
	p(`<h2 id="observability">Observability</h2>`)
	p(`<ul><li><code>GET /metrics</code> — Prometheus metrics (counts + credential names, no secrets).</li>`)
	p(`<li><code>GET /dashboard</code> — usage, accounts, total cost, per-hour chart, recent-requests table, key management.</li>`)
	p(`<li><code>GET /admin/requests</code> — recent per-request log (who/IP/UA/model/tokens/cost), in-memory ring (not persisted, holds IPs).</li>`)
	p(`<li><code>GET /admin/stats</code> &amp; <code>/admin/usage.csv</code> — JSON/CSV snapshots; <code>total_cost</code> is the cumulative $ of all priced tokens through cerber.</li></ul>`)

	// Examples
	p(`<h2 id="examples">Examples</h2>`)
	p(`<h3>OpenAI dialect (curl)</h3><pre><code>curl %s/v1/chat/completions \
  -H 'Authorization: Bearer $KEY' -H 'Content-Type: application/json' \
  -d '{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}]}'</code></pre>`, esc(base))
	p(`<h3>With per-request fallback</h3><pre><code>curl %s/v1/chat/completions \
  -H 'Authorization: Bearer $KEY' -H 'X-Cerber-Fallback: gpt-4o,gemini-2.0-flash' \
  -d '{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}]}'</code></pre>`, esc(base))
	p(`<h3>Anthropic dialect (curl)</h3><pre><code>curl %s/v1/messages \
  -H 'Authorization: Bearer $KEY' -H 'anthropic-version: 2023-06-01' -H 'Content-Type: application/json' \
  -d '{"model":"claude-sonnet-5","max_tokens":256,"messages":[{"role":"user","content":"hi"}]}'</code></pre>`, esc(base))
	p(`<h3>OpenAI Python SDK</h3><pre><code>from openai import OpenAI
client = OpenAI(base_url="%s/v1", api_key="$KEY")
client.chat.completions.create(model="claude-sonnet-5",
    messages=[{"role":"user","content":"hi"}])</code></pre>`, esc(base))

	// Trust
	p(`<h2 id="trust">Trust principles</h2>`)
	p(`<ul><li><strong>No phone-home.</strong> cerber makes outbound calls only to the provider APIs a request is routed to — no telemetry, no analytics, no remote asset fetch.</li>`)
	p(`<li><strong>Credentials never leave the box</strong> except as the documented auth header to the provider that owns them.</li>`)
	p(`<li><strong>Pinned, opt-in, never silent.</strong> No feature fetches and runs remote content automatically.</li></ul>`)

	p(`<p class="mut" style="margin-top:40px">cerber · <a href="https://github.com/tggo/cerber">github.com/tggo/cerber</a></p>`)
	p(`</div></body></html>`)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

// handleSetAccount enables/disables a credential at runtime.
func (s *Server) handleSetAccount(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.adminAuthorized(w, r) {
			return
		}
		name := r.PathValue("name")
		found := false
		for _, st := range s.accountStores() {
			ok, err := st.SetEnabled(name, enabled)
			if err != nil {
				s.log.Error("persist account state", zap.String("credential", name), zap.Error(err))
				writeError(w, http.StatusInternalServerError, "could not persist account state: "+err.Error())
				return
			}
			if ok {
				found = true
				break
			}
		}
		if !found {
			writeError(w, http.StatusNotFound, "no credential named "+name)
			return
		}
		s.log.Info("account state changed", zap.String("credential", name), zap.Bool("enabled", enabled))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "enabled": enabled})
	}
}

// handleKeysList returns the managed client keys (redacted — no secrets).
func (s *Server) handleKeysList(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	if s.keys == nil {
		writeError(w, http.StatusServiceUnavailable, "client-key store not configured")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": s.keys.List()})
}

// handleKeyUsage returns the cumulative usage of one client key: its per-model
// breakdown (requests, tokens) with cost, plus totals. Answers "which models did
// this key use, for how many tokens and how much money". A key with no recorded
// usage yet returns a zero-valued report (200, not 404) so the UI can render it.
func (s *Server) handleKeyUsage(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	name := r.PathValue("name")
	rep, ok := s.usage.ClientUsage(name)
	if !ok {
		rep = usage.ClientReport{Name: name, ByModel: []usage.Entry{}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rep)
}

// handleKeyCreate mints a new client key. The full secret is returned exactly
// once in the response; thereafter only its last 4 chars are ever shown.
func (s *Server) handleKeyCreate(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	if s.keys == nil {
		writeError(w, http.StatusServiceUnavailable, "client-key store not configured")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	key, info, err := s.keys.Add(req.Name)
	if err != nil {
		switch {
		case errors.Is(err, access.ErrNameTaken):
			writeError(w, http.StatusConflict, err.Error())
		case strings.Contains(err.Error(), "required"):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			s.log.Warn("create client key", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "could not create key")
		}
		return
	}
	s.log.Info("client key created", zap.String("name", info.Name))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"name": info.Name, "key": key, "created_at": info.CreatedAt})
}

// handleSetKey enables/disables a managed client key.
func (s *Server) handleSetKey(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.adminAuthorized(w, r) {
			return
		}
		if s.keys == nil {
			writeError(w, http.StatusServiceUnavailable, "client-key store not configured")
			return
		}
		name := r.PathValue("name")
		if err := s.keys.SetEnabled(name, enabled); err != nil {
			writeError(w, http.StatusNotFound, "no client key named "+name)
			return
		}
		s.log.Info("client key state changed", zap.String("name", name), zap.Bool("enabled", enabled))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "enabled": enabled})
	}
}

// handleKeyDelete removes a managed client key.
func (s *Server) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	if s.keys == nil {
		writeError(w, http.StatusServiceUnavailable, "client-key store not configured")
		return
	}
	name := r.PathValue("name")
	if err := s.keys.Delete(name); err != nil {
		writeError(w, http.StatusNotFound, "no client key named "+name)
		return
	}
	s.log.Info("client key deleted", zap.String("name", name))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "deleted": true})
}

// handleKeyLimits sets the budget/rate-limit governance config for a managed
// client key. The body is an access.Limits JSON object; an empty object clears
// all limits (makes the key unlimited).
func (s *Server) handleKeyLimits(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	if s.keys == nil {
		writeError(w, http.StatusServiceUnavailable, "client-key store not configured")
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var lim access.Limits
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &lim); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	name := r.PathValue("name")
	if err := s.keys.SetLimits(name, lim); err != nil {
		switch {
		case errors.Is(err, access.ErrNotFound):
			writeError(w, http.StatusNotFound, "no client key named "+name)
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	s.log.Info("client key limits changed", zap.String("name", name))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "limits": lim})
}

// handleNative passes an Anthropic Messages request straight through, injecting a
// credential and relaying the (possibly streaming) response unchanged.
func (s *Server) handleNative(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	tagProvider(r.Context(), "anthropic")
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	requested := extractModel(body)
	body, model := s.canonicalModel(body)
	if s.rejectBlocked(w, r, dialectAnthropic, requested, model) {
		return
	}
	if s.cacheOpts.Enabled {
		if injected, changed, err := anthropic.InjectCacheBreakpoints(body, s.cacheOpts); err != nil {
			// Never fail a request over cache injection: forward the original body.
			s.log.Warn("cache breakpoint injection failed; forwarding unmodified", zap.Error(err))
		} else if changed {
			body = injected
			s.log.Debug("cache breakpoints injected", zap.String("strategy", string(s.cacheOpts.Strategy)))
		}
	}
	stream := wantsStream(body)
	s.log.Debug("native request", append(debugRequestFields(body, stream),
		zap.String("anthropic_beta", r.Header.Get("anthropic-beta")))...)
	dumpRequest(body) // diagnostic: writes raw body if CERBER_DUMP_DIR is set
	resp, cred, err := s.dispatch(r.Context(), credFilter(r), func(c *credential.Credential) (*http.Response, error) {
		return s.upstream.Send(r.Context(), body, stream, c, r.Header)
	})
	if err != nil {
		s.record(r.Context(), usage.Event{Credential: cred, Model: model, IsError: true})
		writeUpstreamError(w, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		s.record(r.Context(), usage.Event{Credential: cred, Model: model, IsError: true})
		s.relayError(w, resp)
		return
	}
	// Non-streaming bodies are small: buffer to extract token usage, then write.
	if !stream {
		body, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			s.record(r.Context(), usage.Event{Credential: cred, Model: model, IsError: true})
			writeError(w, http.StatusBadGateway, "read upstream response")
			return
		}
		s.record(r.Context(), anthropicEvent(cred, model, anthropicUsage(body)))
		copyUpstreamHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}
	// Streaming: relay the SSE through while parsing Anthropic usage events so
	// token counts are recorded (Claude Code streams).
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	u := streamRelayAnthropicUsage(w, resp.Body)
	s.log.Debug("native usage", zap.String("credential", cred), zap.Int64("input", u.In), zap.Int64("output", u.Out),
		zap.Int64("cache_read", u.CacheRead), zap.Int64("cache_write", u.CacheWrite), zap.Bool("stream", true))
	s.record(r.Context(), anthropicEvent(cred, model, u))
}

// anthropicEvent builds the usage event for an Anthropic response: InputTokens
// is the total input and the cache read/write counts are its subsets.
func anthropicEvent(cred, model string, u translator.Usage) usage.Event {
	return usage.Event{
		Credential: cred, Model: model, InputTokens: u.In, OutputTokens: u.Out,
		CacheReadTokens: u.CacheRead, CacheWriteTokens: u.CacheWrite,
	}
}

// streamRelayAnthropicUsage copies an Anthropic SSE stream to the client
// (flushing per line) while extracting token usage: input and cache counts from
// message_start (and message_delta when it repeats them), output from
// message_delta.
func streamRelayAnthropicUsage(w http.ResponseWriter, body io.Reader) (u translator.Usage) {
	flush := flusher(w)
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if _, err := w.Write(append(line, '\n')); err != nil {
			return u
		}
		flush()
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			parseAnthropicStreamUsage(bytes.TrimSpace(data), &u)
		}
	}
	return u
}

// parseAnthropicStreamUsage folds one SSE data payload's usage into u: the
// message_start usage (input incl. cache) first, then the top-level
// message_delta usage (output, and cache/input counts when repeated).
func parseAnthropicStreamUsage(data []byte, u *translator.Usage) {
	var ev struct {
		Message struct {
			Usage anthropicUsageFields `json:"usage"`
		} `json:"message"`
		Usage anthropicUsageFields `json:"usage"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	ev.Message.Usage.addTo(u)
	ev.Usage.addTo(u)
}

// handleModels serves an OpenAI-shaped model list aggregated from every
// provider's discovered models (from ProbeAll). Authenticated like the API.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	s.provMu.Lock()
	names := make([]string, 0, len(s.provModels))
	for name := range s.provModels {
		names = append(names, name)
	}
	sort.Strings(names)
	var data []model
	for _, prov := range names {
		for _, id := range s.provModels[prov] {
			if _, blocked := s.blocklist.Blocked(id); blocked {
				continue
			}
			data = append(data, model{ID: id, Object: "model", OwnedBy: prov})
		}
	}
	s.provMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// handleImages proxies an OpenAI-format image-generation request to the provider
// that serves the model (e.g. grok-imagine-image → grok). Anthropic has no image
// generation. Token cost isn't applicable; only request/error counts are recorded.
func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	requested := extractModel(body)
	body, model := s.canonicalModel(body)
	if s.rejectBlocked(w, r, dialectOpenAI, requested, model) {
		return
	}
	target := s.route(model)
	tagProvider(r.Context(), target)
	if target == "" || target == "anthropic" {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeError(w, http.StatusBadRequest, fmt.Sprintf("no image-generation provider for model %q", model))
		return
	}
	gen, ok := s.chatters[target].(provider.ImageGenerator)
	if !ok {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeError(w, http.StatusNotImplemented, "provider "+target+" does not support image generation")
		return
	}
	resp, err := gen.Images(r.Context(), body, r.Header)
	if err != nil {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeUpstreamError(w, err)
		return
	}
	defer resp.Body.Close()
	if resp.Status >= 400 {
		s.record(r.Context(), usage.Event{Credential: resp.Credential, Model: model, IsError: true})
		copyUpstreamHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.Status)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	s.record(r.Context(), usage.Event{Credential: resp.Credential, Model: model})
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.Status)
	_, _ = io.Copy(w, resp.Body)
}

// handleForward returns a handler that passes an OpenAI-compatible request
// through to a fixed sub-path (e.g. /v1/embeddings, /v1/completions,
// /v1/responses) on the provider that serves the model, with credential
// rotation. The response (OpenAI-format, possibly streaming) is relayed
// unchanged via relayChatter, recording token usage. Anthropic does not serve
// these endpoints; an unrouted/unsupported model → 400/501.
func (s *Server) handleForward(subpath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(w, r) {
			return
		}
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		requested := extractModel(body)
		body, model := s.canonicalModel(body)
		if s.rejectBlocked(w, r, dialectOpenAI, requested, model) {
			return
		}
		stream := wantsStream(body)
		target := s.route(model)
		tagProvider(r.Context(), target)
		if target == "" || target == "anthropic" {
			s.record(r.Context(), usage.Event{Model: model, IsError: true})
			writeError(w, http.StatusBadRequest, fmt.Sprintf("no provider for model %q on %s", model, subpath))
			return
		}
		fwd, ok := s.chatters[target].(provider.Forwarder)
		if !ok {
			s.record(r.Context(), usage.Event{Model: model, IsError: true})
			writeError(w, http.StatusNotImplemented, "provider "+target+" does not support "+subpath)
			return
		}
		resp, err := fwd.Forward(r.Context(), subpath, body, stream, r.Header)
		if err != nil {
			s.record(r.Context(), usage.Event{Model: model, IsError: true})
			writeUpstreamError(w, err)
			return
		}
		s.relayChatter(w, r, resp, target, model, stream, false)
	}
}

// moderationProvider and transcriptionProvider are the provider behind the two OpenAI-only
// endpoints below. Neither is model-routed: Anthropic has no moderation API and no speech-to-text,
// so "route by model prefix" would send `omni-moderation-latest` and `whisper-1` to Anthropic and
// fail. Same shape as handleSearch, which is Perplexity-only for the same reason.
const (
	moderationProvider    = "openai"
	transcriptionProvider = "openai"

	moderationsPath    = "/v1/moderations"
	transcriptionsPath = "/v1/audio/transcriptions"
)

// handleModerations passes OpenAI's moderation endpoint through with credential rotation.
//
// It exists so a caller can route *everything* through cerber. Without it a service that moderates
// user text has to keep a second, direct OpenAI key next to its cerber key — which is exactly the
// split that let fridge.menu talk to api.openai.com unnoticed while every other project went
// through here.
func (s *Server) handleModerations(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	tagProvider(r.Context(), moderationProvider)
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	requested := extractModel(body)
	body, model := s.canonicalModel(body)
	if model == "" {
		model = "omni-moderation-latest"
	}
	if s.rejectBlocked(w, r, dialectOpenAI, requested, model) {
		return
	}
	fwd, ok := s.chatters[moderationProvider].(provider.Forwarder)
	if !ok {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeError(w, http.StatusNotImplemented, "moderations: provider openai is not configured")
		return
	}
	resp, err := fwd.Forward(r.Context(), moderationsPath, body, false, r.Header)
	if err != nil {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeUpstreamError(w, err)
		return
	}
	s.relayChatter(w, r, resp, moderationProvider, model, false, false)
}

// handleTranscriptions passes OpenAI's speech-to-text endpoint through.
//
// Unlike every other forward this one is **not** JSON: the client sends multipart/form-data with
// the audio file, so the body and its Content-Type are relayed byte for byte and the model cannot
// be read from a JSON field. That is why it needs RawForwarder rather than Forwarder.
func (s *Server) handleTranscriptions(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	tagProvider(r.Context(), transcriptionProvider)
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	model := "whisper-1" // the form field is optional for cerber's accounting
	requested := multipartModel(body, r.Header.Get("Content-Type"))
	if requested != "" {
		model = s.catalog.Canonical(requested)
	}
	if s.rejectBlocked(w, r, dialectOpenAI, requested, model) {
		return
	}
	fwd, ok := s.chatters[transcriptionProvider].(provider.RawForwarder)
	if !ok {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeError(w, http.StatusNotImplemented, "transcriptions: provider openai is not configured")
		return
	}
	resp, err := fwd.ForwardRaw(r.Context(), transcriptionsPath, body, r.Header.Get("Content-Type"), r.Header)
	if err != nil {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeUpstreamError(w, err)
		return
	}
	s.relayChatter(w, r, resp, transcriptionProvider, model, false, false)
}

// searchProvider is the provider behind POST /v1/search. Only Perplexity
// exposes a raw web-search API today.
const searchProvider = "perplexity"

// searchUpstreamPath is Perplexity's Search API path (no /v1 prefix).
const searchUpstreamPath = "/search"

// handleSearch passes a web-search request ({"query": ..., "max_results": ...})
// through to Perplexity's Search API with credential rotation and relays the
// ranked results unchanged. Not model-routed: 501 when Perplexity isn't
// configured. Recorded as a request (no tokens) under the model name
// "perplexity-search".
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	tagProvider(r.Context(), searchProvider)
	const model = "perplexity-search"
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var probe struct {
		Query json.RawMessage `json:"query"`
	}
	if err := json.Unmarshal(body, &probe); err != nil || len(probe.Query) == 0 || string(probe.Query) == `""` || string(probe.Query) == "null" {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeError(w, http.StatusBadRequest, `search: body must be JSON with a non-empty "query" (string or array of strings)`)
		return
	}
	fwd, ok := s.chatters[searchProvider].(provider.Forwarder)
	if !ok {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeError(w, http.StatusNotImplemented, "search: provider perplexity is not configured")
		return
	}
	resp, err := fwd.Forward(r.Context(), searchUpstreamPath, body, false, r.Header)
	if err != nil {
		s.record(r.Context(), usage.Event{Model: model, IsError: true})
		writeUpstreamError(w, err)
		return
	}
	s.relayChatter(w, r, resp, searchProvider, model, false, false)
}

// handleCountTokens proxies Anthropic's /v1/messages/count_tokens through the
// pooled credentials (Anthropic-only, like /v1/messages).
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	tagProvider(r.Context(), "anthropic")
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	requested := extractModel(body)
	body, model := s.canonicalModel(body)
	if s.rejectBlocked(w, r, dialectAnthropic, requested, model) {
		return
	}
	resp, cred, err := s.dispatch(r.Context(), credFilter(r), func(c *credential.Credential) (*http.Response, error) {
		return s.upstream.CountTokens(r.Context(), body, c, r.Header)
	})
	if err != nil {
		s.record(r.Context(), usage.Event{Credential: cred, Model: model, IsError: true})
		writeUpstreamError(w, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		s.relayError(w, resp)
		return
	}
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// handleOpenAI accepts an OpenAI chat-completions request, translates it to
// Anthropic, and translates the response back.
func (s *Server) handleOpenAI(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	requested := extractModel(body)
	body, model := s.canonicalModel(body)
	if s.rejectBlocked(w, r, dialectOpenAI, requested, model) {
		return
	}
	stream := wantsStream(body)

	mode, err := compat.ParseMode(strings.TrimSpace(r.Header.Get("X-Cerber-Compat")), s.compatMode)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Try the requested model, then any fallback targets, until one succeeds or is
	// a non-retryable (client) error. Fallback only kicks in before any bytes are
	// written, so a started stream is never re-attempted.
	attempts := s.openAIAttempts(s.dropBlocked(s.openAITargets(r, model)))
	for i, at := range attempts {
		if s.tryOpenAITarget(w, r, body, at.model, at.provider, stream, i == len(attempts)-1, mode) {
			return
		}
		s.log.Info("openai fallback: target failed, trying next",
			zap.String("failed_model", at.model), zap.String("failed_provider", at.provider))
	}
}

// openAIAttempt is one (model, provider) pair to try.
type openAIAttempt struct{ model, provider string }

// openAIAttempts expands fallback models into (model, provider) attempts: each
// model on its routed provider, then — if that provider has a provider
// fallback with a registered chatter — the same model on the fallback.
func (s *Server) openAIAttempts(models []string) []openAIAttempt {
	out := make([]openAIAttempt, 0, len(models))
	for _, m := range models {
		p := s.route(m)
		out = append(out, openAIAttempt{model: m, provider: p})
		if fb := s.provFallback[p]; fb != "" {
			if _, ok := s.chatters[fb]; ok {
				out = append(out, openAIAttempt{model: m, provider: fb})
			}
		}
	}
	return out
}

// openAITargets returns the ordered models to try for an OpenAI request: the
// requested model first, then fallbacks. A request header X-Cerber-Fallback
// (comma-separated model names) overrides the configured fallback chains.
func (s *Server) openAITargets(r *http.Request, model string) []string {
	targets := []string{model}
	if h := strings.TrimSpace(r.Header.Get("X-Cerber-Fallback")); h != "" {
		for _, t := range strings.Split(h, ",") {
			if t = strings.TrimSpace(t); t != "" {
				targets = append(targets, t)
			}
		}
		return targets
	}
	for _, f := range s.fallbacks {
		if model == f.Model || strings.HasPrefix(model, f.Model) {
			for _, t := range f.To {
				if t = strings.TrimSpace(t); t != "" {
					targets = append(targets, t)
				}
			}
			break
		}
	}
	return targets
}

// tryOpenAITarget attempts to satisfy an OpenAI-format request for one target
// model. It returns true when the exchange is finished — success relayed, or a
// non-retryable/final error written — and false when a retryable failure
// occurred with no bytes written, so the caller should try the next target.
// A retryable failure is: no credential available / transport error, or an
// upstream 5xx. Client (4xx) errors and successes are terminal. last marks the
// final target, after which even retryable failures are surfaced to the client.
// target is the provider to use (from openAIAttempts).
func (s *Server) tryOpenAITarget(w http.ResponseWriter, r *http.Request, body []byte, tgtModel, target string, stream, last bool, mode compat.Mode) bool {
	if target == "" {
		if last {
			s.record(r.Context(), usage.Event{Model: tgtModel, IsError: true})
			writeError(w, http.StatusBadRequest, fmt.Sprintf("no provider configured for model %q", tgtModel))
			return true
		}
		return false
	}
	tagProvider(r.Context(), target)
	if mode == compat.ModeRaw && compat.Translating(target) {
		// Terminal by design: raw promises byte-for-byte forwarding, and this
		// upstream speaks a different dialect, so honouring it is impossible. Say
		// so rather than translating anyway and calling it raw.
		s.record(r.Context(), usage.Event{Model: tgtModel, IsError: true})
		writeError(w, http.StatusBadRequest, fmt.Sprintf(
			"compat=raw is unavailable for model %q: it routes to the %s upstream, whose API dialect differs from OpenAI's, so the body must be translated. Use POST /v1/messages for a raw Anthropic request, or X-Cerber-Compat: auto.",
			tgtModel, target))
		return true
	}
	// Point the request body at this target's model.
	tbody := body
	if extractModel(body) != tgtModel {
		if rb, ok := setModelField(body, tgtModel); ok {
			tbody = rb
		}
	}

	if target != "anthropic" {
		chatter, ok := s.chatters[target]
		if !ok {
			if last {
				s.record(r.Context(), usage.Event{Model: tgtModel, IsError: true})
				writeError(w, http.StatusNotImplemented, "provider "+target+" is not configured")
				return true
			}
			return false
		}
		// Normalize parameters the target is known to spell differently. Only for
		// same-dialect upstreams: a translating target's body is rebuilt field by
		// field, which is normalizing by construction.
		// stripUsage: cerber added include_usage for its own accounting, so the
		// usage-only chunk the client didn't ask for is removed from the relay.
		stripUsage := false
		if !compat.Translating(target) {
			if nb, changed, nerr := s.norm.Apply(mode, tgtModel, tbody); nerr == nil && changed {
				tbody = nb
			}
		}
		clientBody := tbody // the request without cerber's include_usage, for the rejection retry
		if !compat.Translating(target) && mode != compat.ModeRaw && stream {
			if nb, injected, ierr := compat.RequestStreamUsage(tbody); ierr == nil && injected {
				tbody, stripUsage = nb, true
			}
		}
		resp, err := chatter.Chat(r.Context(), tbody, stream, r.Header)
		if err != nil {
			var bad *provider.BadRequestError
			if errors.As(err, &bad) {
				// Deterministic client error: surface it, don't burn fallbacks.
				s.record(r.Context(), usage.Event{Model: tgtModel, IsError: true})
				writeError(w, http.StatusBadRequest, bad.Error())
				return true
			}
			if !last {
				return false
			}
			s.record(r.Context(), usage.Event{Model: tgtModel, IsError: true})
			writeUpstreamError(w, err)
			return true
		}
		if resp.Status >= 500 && !last {
			_ = resp.Body.Close()
			return false
		}
		if stripUsage {
			var kept bool
			resp, kept = s.retryWithoutStreamUsage(r, chatter, clientBody, tgtModel, resp)
			if !kept {
				tbody, stripUsage = clientBody, false
			}
		}
		if mode != compat.ModeRaw && !compat.Translating(target) {
			resp = s.retryTokenParam(r, chatter, tbody, tgtModel, stream, resp)
		}
		s.relayChatter(w, r, resp, chatter.Name(), tgtModel, stream, stripUsage)
		return true
	}

	// Anthropic target: translate the request and dispatch through pooled creds.
	anthropicBody, streamA, err := s.tr.OpenAIToAnthropic(tbody)
	if err != nil {
		if !last {
			return false
		}
		s.record(r.Context(), usage.Event{Model: tgtModel, IsError: true})
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	}
	resp, cred, derr := s.dispatch(r.Context(), credFilter(r), func(c *credential.Credential) (*http.Response, error) {
		return s.upstream.Send(r.Context(), anthropicBody, streamA, c, r.Header)
	})
	if derr != nil {
		if !last {
			return false
		}
		s.record(r.Context(), usage.Event{Credential: cred, Model: tgtModel, IsError: true})
		writeUpstreamError(w, derr)
		return true
	}
	if resp.StatusCode >= 500 && !last {
		_ = resp.Body.Close()
		return false
	}
	if resp.StatusCode != http.StatusOK {
		s.record(r.Context(), usage.Event{Credential: cred, Model: tgtModel, IsError: true})
		s.relayError(w, resp)
		_ = resp.Body.Close()
		return true
	}
	s.relayAnthropicAsOpenAI(w, r, resp, cred, tgtModel, streamA)
	return true
}

// relayAnthropicAsOpenAI relays a successful (2xx) Anthropic Messages response to
// an OpenAI-format client: streaming via the Anthropic->OpenAI SSE translator, or
// non-streaming by buffering, translating, and recording token usage. It closes
// resp.Body.
func (s *Server) relayAnthropicAsOpenAI(w http.ResponseWriter, r *http.Request, resp *http.Response, cred, model string, stream bool) {
	defer resp.Body.Close()
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flush := flusher(w)
		u, err := s.tr.StreamAnthropicToOpenAIUsage(w, resp.Body, flush)
		// Record the streamed usage (cost/budget) even if the client went away.
		s.record(r.Context(), anthropicEvent(cred, model, u))
		_ = err
		return
	}
	upstreamBody, err := io.ReadAll(resp.Body)
	if err != nil {
		s.record(r.Context(), usage.Event{Credential: cred, Model: model, IsError: true})
		writeError(w, http.StatusBadGateway, "read upstream response")
		return
	}
	s.record(r.Context(), anthropicEvent(cred, model, anthropicUsage(upstreamBody)))
	translated, err := s.tr.AnthropicToOpenAI(upstreamBody)
	if err != nil {
		s.log.Warn("translate upstream response failed", zap.Error(err),
			zap.String("content_type", resp.Header.Get("Content-Type")),
			zap.String("content_encoding", resp.Header.Get("Content-Encoding")),
			zap.Int("body_len", len(upstreamBody)))
		writeError(w, http.StatusBadGateway, "translate upstream response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(translated)
}

// dispatch sends a request upstream, rotating credentials and sidelining any
// that fail with auth/rate-limit errors. send performs the actual call with the
// chosen credential (so the same rotation/refresh serves /v1/messages and
// /v1/messages/count_tokens). It returns the response, the name of the credential
// used (or last tried), and an error. The response Body must be closed.
// refreshCred refreshes an OAuth credential via the store's singleflight
// EnsureFresh (so concurrent requests spend the rotating refresh token once).
// force=true refreshes regardless of expiry (to recover from a 401). It persists
// + logs on success. Returns whether a refresh actually ran.
func (s *Server) refreshCred(ctx context.Context, cred *credential.Credential, force bool) (bool, error) {
	return s.refreshCredWithin(ctx, cred, force, s.refreshSkew)
}

// refreshCredWithin is refreshCred with an explicit expiry window: a non-forced
// refresh runs only when the token expires within skew.
func (s *Server) refreshCredWithin(ctx context.Context, cred *credential.Credential, force bool, skew time.Duration) (bool, error) {
	if s.refresher == nil || cred.Kind() != credential.KindOAuth {
		return false, nil
	}
	tok, did, err := s.creds.EnsureFresh(cred, force, s.now(), skew, func() (credential.OAuthTokens, error) {
		return s.refresher.Refresh(ctx, cred.RefreshToken())
	})
	if err != nil {
		if errors.Is(err, credential.ErrNeedsRelogin) {
			return false, err // already reported when the threshold was crossed
		}
		s.log.Warn("oauth refresh failed", zap.String("credential", cred.Name()),
			zap.Bool("forced", force), zap.Error(err))
		if cred.NeedsRelogin() {
			s.log.Error("oauth refresh token is dead; credential parked until re-login",
				zap.String("credential", cred.Name()), zap.Int("failures", credential.MaxRefreshFailures))
			s.creds.SetHealth(cred, false, "re-login required: refresh failed "+
				strconv.Itoa(credential.MaxRefreshFailures)+" times in a row: "+err.Error())
		}
		return false, err
	}
	if did {
		s.log.Info("oauth token refreshed", zap.String("credential", cred.Name()),
			zap.Bool("forced", force), zap.Time("expires_at", tok.ExpiresAt))
		if s.persist != nil {
			s.persist(cred.Name(), tok)
		}
	}
	return did, nil
}

// RefreshAll proactively refreshes every Anthropic OAuth credential whose access
// token expires within ahead — including disabled and idle ones. Request-time
// refresh only touches the credential that serves a request, so an account that
// was disabled (or simply unused) for longer than its refresh token's lifetime
// would otherwise come back dead (invalid_grant "Refresh token expired").
// A failure is recorded as the credential's health so the dashboard shows that
// a re-login is needed; it does not sideline the credential.
func (s *Server) RefreshAll(ctx context.Context, ahead time.Duration) {
	if s.refresher == nil || s.creds == nil {
		return
	}
	for _, c := range s.creds.All() {
		if c.NeedsRelogin() || !c.NeedsRefresh(s.now(), ahead) {
			continue
		}
		s.log.Info("background oauth refresh", zap.String("credential", c.Name()),
			zap.Time("expires_at", c.ExpiresAt()))
		if _, err := s.refreshCredWithin(ctx, c, false, ahead); err != nil && !c.NeedsRelogin() {
			s.creds.SetHealth(c, false, "oauth refresh failed (re-login may be needed): "+err.Error())
		}
	}
}

func (s *Server) dispatch(ctx context.Context, match func(*credential.Credential) bool, send func(*credential.Credential) (*http.Response, error)) (*http.Response, string, error) {
	var lastErr error
	var lastCred string
	for i, n := 0, s.creds.Len(); i < n; i++ {
		cred, err := s.creds.NextOf(match)
		if err != nil {
			s.logPoolExhausted(i+1, lastErr)
			return nil, lastCred, err // ErrNoneAvailable
		}
		lastCred = cred.Name()
		// Proactive refresh if the OAuth token is near expiry (singleflight).
		if cred.NeedsRefresh(s.now(), s.refreshSkew) {
			s.log.Info("oauth token near expiry, refreshing",
				zap.String("credential", cred.Name()), zap.Time("expires_at", cred.ExpiresAt()))
			if _, rerr := s.refreshCred(ctx, cred, false); rerr != nil {
				s.penalize(cred, "refresh failed", 0, rerr)
				lastErr = fmt.Errorf("refresh %s: %w", cred, rerr)
				continue
			}
		}
		s.log.Debug("dispatch", zap.String("credential", cred.Name()), zap.Int("attempt", i+1))
		resp, err := send(cred)
		if err != nil {
			// Client cancellation/timeout is not the credential's fault — don't
			// sideline it (one canceled request would otherwise cooldown the only
			// account and cascade 503s).
			if ctx.Err() != nil {
				s.log.Debug("request canceled by client", zap.String("credential", cred.Name()))
				return nil, cred.Name(), ctx.Err()
			}
			lastErr = err
			s.penalize(cred, "transport error", 0, err)
			continue
		}
		if isCredFailure(resp.StatusCode) {
			status := resp.StatusCode
			// Keep the upstream's own words: after rotation exhausts the pool the
			// client (and the request log) would otherwise only see a bare status.
			peek, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyPeek))
			_ = resp.Body.Close()
			// An OAuth 401 usually means the access token was invalidated (e.g. a
			// rotation elsewhere), not that the account is dead — force one refresh
			// and retry the SAME credential before sidelining it. (Only 401: a 403 is
			// a permission/policy/rate decision that refreshing can't fix, and
			// rotating the token on every 403 just churns it.)
			if status == http.StatusUnauthorized && cred.Kind() == credential.KindOAuth && s.refresher != nil {
				if did, rerr := s.refreshCred(ctx, cred, true); rerr == nil && did {
					s.log.Info("retrying after forced oauth refresh", zap.String("credential", cred.Name()))
					resp2, err2 := send(cred)
					if err2 == nil && !isCredFailure(resp2.StatusCode) {
						s.quota.Record(cred.Name(), resp2.Header)
						s.creds.MarkSuccess(cred)
						return resp2, cred.Name(), nil
					}
					if resp2 != nil {
						_ = resp2.Body.Close()
					}
				}
			}
			msg := errMessage(peek, status)
			s.penalize(cred, "upstream status", status, errors.New(msg))
			lastErr = fmt.Errorf("upstream auth/rate-limit status %d", status)
			if msg != "" {
				lastErr = fmt.Errorf("%w: %s", lastErr, msg)
			}
			continue
		}
		s.quota.Record(cred.Name(), resp.Header) // passive Anthropic quota capture
		s.creds.MarkSuccess(cred)
		return resp, cred.Name(), nil
	}
	if lastErr == nil {
		lastErr = errors.New("no credentials available")
	}
	return nil, lastCred, lastErr
}

// penalize sidelines cred and logs the outcome. The log is what makes a 503
// storm diagnosable: it carries the cause, the resulting cooldown and failure
// streak, and whether the failure was a duplicate from a parallel in-flight
// request (which does not extend the cooldown — see Store.PenalizeDetail).
func (s *Server) penalize(cred *credential.Credential, reason string, status int, cause error) {
	d, streak, dup := s.creds.PenalizeDetail(cred, s.cooldown)
	fields := []zap.Field{
		zap.String("credential", cred.Name()), zap.String("reason", reason),
		zap.Int("status", status), zap.Duration("cooldown", d.Round(time.Second)),
		zap.Int("fail_streak", streak), zap.Bool("duplicate", dup), zap.Error(cause),
	}
	if dup {
		s.log.Info("credential already cooling down, failure not counted", fields...)
		return
	}
	s.log.Warn("credential sidelined", fields...)
}

// logPoolExhausted records the state of every credential when rotation finds
// none usable, so a "all upstream credentials are unavailable" 503 can be traced
// to which accounts were disabled or cooling down, and for how long.
func (s *Server) logPoolExhausted(attempt int, lastErr error) {
	states := make([]string, 0, s.creds.Len())
	for _, in := range s.creds.List() {
		switch {
		case !in.Enabled:
			states = append(states, in.Name+": disabled")
		case in.CoolingDown:
			states = append(states, fmt.Sprintf("%s: cooling %ds (streak %d)", in.Name, in.CooldownSecs, in.FailStreak))
		default:
			states = append(states, in.Name+": available")
		}
	}
	s.log.Warn("no credential available", zap.Int("attempt", attempt),
		zap.Strings("pool", states), zap.NamedError("last_error", lastErr))
}

// credFilter returns a credential matcher from the X-Cerber-Cred header:
// "oauth" -> OAuth credentials only, "key"/"api_key" -> API-key credentials only,
// "" -> any; anything else selects a credential by exact name (for picking a
// specific account when several are pooled).
func credFilter(r *http.Request) func(*credential.Credential) bool {
	return credential.MatchHeader(r.Header.Get("X-Cerber-Cred"))
}

// debugRequestFields inspects an Anthropic request body for debug logging,
// without dumping message content (which may be large/sensitive).
func debugRequestFields(body []byte, stream bool) []zap.Field {
	var probe struct {
		Model       string            `json:"model"`
		MaxTokens   int               `json:"max_tokens"`
		System      json.RawMessage   `json:"system"`
		Messages    []json.RawMessage `json:"messages"`
		Tools       []json.RawMessage `json:"tools"`
		ContextMgmt json.RawMessage   `json:"context_management"`
		Thinking    json.RawMessage   `json:"thinking"`
	}
	_ = json.Unmarshal(body, &probe)
	return []zap.Field{
		zap.String("model", probe.Model),
		zap.Bool("stream", stream),
		zap.Int("body_bytes", len(body)),
		zap.Int("max_tokens", probe.MaxTokens),
		zap.Int("messages", len(probe.Messages)),
		zap.Int("tools", len(probe.Tools)),
		zap.Int("system_bytes", len(probe.System)),
		zap.Bool("context_management", len(probe.ContextMgmt) > 0),
		zap.Bool("thinking", len(probe.Thinking) > 0),
	}
}

// dumpRequest writes the raw request body to CERBER_DUMP_DIR/native-request.json
// when that env var is set (diagnostics only; no-op otherwise).
func dumpRequest(body []byte) {
	dir := os.Getenv("CERBER_DUMP_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "native-request.json"), body, 0o600)
	}
}

// extractModel reads the top-level "model" field from a request body (present in
// both OpenAI and Anthropic request shapes).
func extractModel(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &probe)
	return probe.Model
}

// canonicalModel resolves the request's model through the alias catalog and, when
// an alias actually applies, rewrites the body's "model" field so the canonical
// name reaches both routing and the upstream provider. When no alias applies the
// body is returned untouched (zero risk for the common case). It returns the
// (possibly rewritten) body and the canonical model name.
func (s *Server) canonicalModel(body []byte) ([]byte, string) {
	model := extractModel(body)
	canon := s.catalog.Canonical(model)
	if canon == model {
		return body, model
	}
	if rewritten, ok := setModelField(body, canon); ok {
		return rewritten, canon
	}
	return body, canon
}

// setModelField returns body with its top-level "model" field set to model,
// preserving all other fields (nested values are kept verbatim). ok is false if
// the body is not a JSON object. Field order is not guaranteed.
func setModelField(body []byte, model string) ([]byte, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return body, false
	}
	quoted, err := json.Marshal(model)
	if err != nil {
		return body, false
	}
	obj["model"] = quoted
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

// anthropicUsage extracts token counts from an Anthropic Messages response
// body. In is the total input including cache creation/read tokens (Claude Code
// caches its large tool/system prompt, so plain input_tokens alone is
// misleadingly low); CacheRead/CacheWrite are its cached subsets.
func anthropicUsage(body []byte) (u translator.Usage) {
	var probe struct {
		Usage anthropicUsageFields `json:"usage"`
	}
	_ = json.Unmarshal(body, &probe)
	probe.Usage.addTo(&u)
	return u
}

// anthropicUsageFields are the token fields in an Anthropic usage object.
type anthropicUsageFields struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// addTo folds the fields into u.
func (f anthropicUsageFields) addTo(u *translator.Usage) {
	u.Add(f.InputTokens, f.OutputTokens, f.CacheReadInputTokens, f.CacheCreationInputTokens)
}

// isCredFailure reports statuses that indicate the credential, not the request,
// is the problem — so we should rotate to another account.
func isCredFailure(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func (s *Server) authorized(w http.ResponseWriter, r *http.Request) bool {
	meta := reqMeta{ip: clientIP(r), ua: r.UserAgent(), endpoint: r.URL.Path}
	presented := access.FromRequest(r)
	// Attribution is key-first: a recognised key wins over the localhost
	// convenience path. Behind a TLS-terminating reverse proxy (e.g. Caddy) EVERY
	// request reaches cerber from loopback, so keying off RemoteAddr first would
	// lump all traffic into "localhost" and never evaluate — or charge — a
	// presented key. Identify the caller by key first (even from loopback); fall
	// back to the shared "localhost" bucket only when no recognised key is given.

	// Static config keys are the operator's own and bypass per-key governance.
	if s.access.Allow(presented) {
		meta.client = "config"
		*r = *r.WithContext(withReqMeta(r.Context(), meta))
		return true
	}
	// Managed (dashboard) keys carry optional budgets/rate-limits: identify the
	// key, enforce its limits (even from loopback), and stash its name on the
	// context so the response path can charge cost/tokens back to it (see record).
	if s.keys != nil {
		if name, ok := s.keys.Identify(presented); ok {
			switch s.keys.Admit(name) {
			case access.DeniedBudget:
				s.log.Warn("client key budget exceeded", zap.String("key", name))
				writeError(w, http.StatusPaymentRequired, "client key budget exceeded")
				return false
			case access.DeniedRate:
				s.log.Warn("client key rate limit exceeded", zap.String("key", name))
				writeError(w, http.StatusTooManyRequests, "client key rate limit exceeded")
				return false
			}
			meta.client = name
			*r = *r.WithContext(withClientKey(withReqMeta(r.Context(), meta), name))
			return true
		}
	}
	// Localhost convenience: no recognised key was presented, but the call is
	// loopback and allow_localhost is on. Allow it, lumped into the shared
	// "localhost" bucket. An unknown key from loopback lands here too — local
	// scripts must not be 401'd for presenting a stale/wrong key.
	if s.allowLocalhost && isLoopback(r.RemoteAddr) {
		meta.client = "localhost"
		*r = *r.WithContext(withReqMeta(r.Context(), meta))
		return true
	}
	// Diagnostic without leaking secrets: which auth the client sent and how long
	// the presented key is (helps tell an OAuth bearer from a short gateway key).
	auth := r.Header.Get("Authorization")
	scheme := ""
	if i := strings.IndexByte(auth, ' '); i > 0 {
		scheme = auth[:i]
	}
	s.log.Warn("unauthorized client",
		zap.Bool("authorization", auth != ""),
		zap.String("auth_scheme", scheme),
		zap.Bool("x_api_key", r.Header.Get("x-api-key") != ""),
		zap.Int("presented_len", len(access.FromRequest(r))),
	)
	writeError(w, http.StatusUnauthorized, "invalid or missing client API key")
	return false
}

// clientKeyCtxKey is the context key under which the matched managed client-key
// name is stored, so the response path can charge usage back to it.
type clientKeyCtxKey struct{}

// withClientKey returns a context carrying the managed client-key name.
func withClientKey(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, clientKeyCtxKey{}, name)
}

// clientKeyFrom extracts the managed client-key name from the context, if any.
func clientKeyFrom(ctx context.Context) (string, bool) {
	name, ok := ctx.Value(clientKeyCtxKey{}).(string)
	return name, ok && name != ""
}

// reqMeta is per-request context captured at authorization time for the
// recent-request log: who/where the call came from.
type reqMeta struct {
	ip, ua, client, endpoint string
}

type reqMetaCtxKey struct{}

func withReqMeta(ctx context.Context, m reqMeta) context.Context {
	return context.WithValue(ctx, reqMetaCtxKey{}, m)
}

func reqMetaFrom(ctx context.Context) reqMeta {
	m, _ := ctx.Value(reqMetaCtxKey{}).(reqMeta)
	return m
}

// clientIP returns the caller's IP, honouring X-Forwarded-For (first hop) set by
// a fronting proxy (e.g. Caddy), else the connection's remote address.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// record forwards an event to the usage tracker, charges per-key budget/rate
// (when a managed key made the call), and appends a per-request entry to the
// recent-request log (with client IP/UA/identity from the request context). It
// is the single point through which all handlers record usage.
func (s *Server) record(ctx context.Context, e usage.Event) {
	m := reqMetaFrom(ctx)
	e.Client = m.client // attribute cumulative usage to the caller (key name / config / localhost)
	s.usage.Record(e)
	cost := s.usage.EventCost(e)
	if name, ok := clientKeyFrom(ctx); ok {
		s.keys.Charge(name, cost, e.InputTokens+e.OutputTokens)
	}
	seq := s.usage.RecordRequest(usage.RequestEvent{
		Time: s.now(), IP: m.ip, UserAgent: m.ua, Client: m.client, Endpoint: m.endpoint,
		Provider: s.route(e.Model), Model: e.Model, Credential: e.Credential,
		InputTokens: e.InputTokens, OutputTokens: e.OutputTokens,
		CacheReadTokens: e.CacheReadTokens, CacheWriteTokens: e.CacheWriteTokens,
		Cost: cost, Error: e.IsError,
	})
	if tag, ok := ctx.Value(tagKey).(*reqTag); ok {
		tag.seq = seq // logRequests attaches the served status/error message here
	}
}

// isLoopback reports whether a "host:port" remote address is a loopback IP.
func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "read request body")
		return nil, false
	}
	return body, true
}

// wantsStream reports whether a raw Anthropic/JSON body requests streaming.
func wantsStream(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	return probe.Stream
}

// hopByHop headers are connection-specific and must not be forwarded.
var hopByHop = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true, "content-length": true,
}

// copyUpstreamHeaders forwards an upstream response's headers to the client,
// dropping hop-by-hop ones, so faithful clients (e.g. Claude Code) see the
// provider's rate-limit and metadata headers.
func copyUpstreamHeaders(dst http.Header, src http.Header) {
	for k, vs := range src {
		if hopByHop[strings.ToLower(k)] {
			continue
		}
		dst[k] = append([]string(nil), vs...)
	}
}

// relay copies an upstream response (status, headers, body) to the client,
// flushing as data arrives so streaming works.
func relay(w http.ResponseWriter, resp *http.Response) {
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	streamCopy(w, resp.Body)
}

// streamCopy copies body to w, flushing after each chunk so streaming works.
func streamCopy(w http.ResponseWriter, body io.Reader) {
	flush := flusher(w)
	buf := make([]byte, 32*1024)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flush()
		}
		if err != nil {
			return
		}
	}
}

// streamCopyWithoutUsageChunks relays an SSE stream event by event, dropping
// any event whose data is a usage-only chat chunk ("choices": [] with a
// non-null "usage") — the chunk include_usage adds at the end. Each kept event
// is written and flushed as soon as its terminating blank line arrives.
func streamCopyWithoutUsageChunks(w http.ResponseWriter, body io.Reader) {
	flush := flusher(w)
	br := bufio.NewReaderSize(body, 32*1024)
	var event []byte
	drop := false
	emit := func() bool {
		if len(event) > 0 && !drop {
			if _, err := w.Write(event); err != nil {
				return false
			}
			flush()
		}
		event, drop = event[:0], false
		return true
	}
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			event = append(event, line...)
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) && isUsageOnlyChunk(bytes.TrimSpace(trimmed[len("data:"):])) {
				drop = true
			}
			if len(trimmed) == 0 && !emit() {
				return
			}
		}
		if err != nil {
			emit()
			return
		}
	}
}

// isUsageOnlyChunk reports whether an SSE data payload is a chat chunk with an
// empty choices array and a usage object.
func isUsageOnlyChunk(data []byte) bool {
	if !bytes.Contains(data, []byte(`"usage"`)) {
		return false
	}
	var c struct {
		Choices *[]json.RawMessage `json:"choices"`
		Usage   json.RawMessage    `json:"usage"`
	}
	if json.Unmarshal(data, &c) != nil || c.Choices == nil || len(*c.Choices) != 0 {
		return false
	}
	u := bytes.TrimSpace(c.Usage)
	return len(u) > 0 && !bytes.Equal(u, []byte("null"))
}

// relayChatter writes an already-obtained provider.Response (OpenAI-format) to
// the client: error status relayed as-is, success streamed or buffered (with
// token usage recorded). stripUsage drops usage-only chunks from a stream (set
// when cerber injected include_usage the client didn't ask for). It closes
// resp.Body.
func (s *Server) relayChatter(w http.ResponseWriter, r *http.Request, resp *provider.Response, providerName, model string, stream, stripUsage bool) {
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if resp.Status != http.StatusOK {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		s.record(r.Context(), usage.Event{Credential: resp.Credential, Model: model, IsError: true})
		s.log.Warn("provider error response", zap.String("provider", providerName),
			zap.Int("status", resp.Status), zap.String("body", string(buf)))
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(buf)
		return
	}

	if stream {
		if ct == "" {
			ct = "text/event-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		// Tee the SSE stream past a scanner that keeps the last usage-bearing event
		// (OpenAI's include_usage chunk, Perplexity's final chunk, a Responses
		// response.completed), and record once the stream ends.
		sc := &sseUsage{}
		if stripUsage {
			streamCopyWithoutUsageChunks(w, io.TeeReader(resp.Body, sc))
		} else {
			streamCopy(w, io.TeeReader(resp.Body, sc))
		}
		u := sc.usage()
		s.record(r.Context(), usage.Event{Credential: resp.Credential, Model: model,
			InputTokens: u.in, OutputTokens: u.out, ReportedCost: u.cost})
		return
	}

	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		s.record(r.Context(), usage.Event{Credential: resp.Credential, Model: model, IsError: true})
		writeError(w, http.StatusBadGateway, "read provider response")
		return
	}
	u := parseOpenAIUsage(buf)
	s.record(r.Context(), usage.Event{Credential: resp.Credential, Model: model,
		InputTokens: u.in, OutputTokens: u.out, ReportedCost: u.cost})
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf)
}

// upstreamUsage is the token counts and (optionally) upstream-reported cost of
// one OpenAI-compatible response.
type upstreamUsage struct {
	in, out int64
	cost    float64 // usage.cost.total_cost when the upstream reports it (Perplexity), else 0
}

// usageBlock covers both OpenAI usage spellings: chat completions
// (prompt_tokens/completion_tokens) and the Responses API
// (input_tokens/output_tokens), plus Perplexity's usage.cost.total_cost.
type usageBlock struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	Cost             *struct {
		TotalCost float64 `json:"total_cost"`
	} `json:"cost"`
}

func (u *usageBlock) toUsage() upstreamUsage {
	out := upstreamUsage{in: u.PromptTokens + u.InputTokens, out: u.CompletionTokens + u.OutputTokens}
	if u.Cost != nil {
		out.cost = u.Cost.TotalCost
	}
	return out
}

// parseOpenAIUsage extracts usage from an OpenAI-compatible response body or a
// single SSE event payload: top-level "usage" (chat completions, Responses
// API) or "response.usage" (a streamed Responses response.completed event).
func parseOpenAIUsage(body []byte) upstreamUsage {
	var probe struct {
		Usage    *usageBlock `json:"usage"`
		Response *struct {
			Usage *usageBlock `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return upstreamUsage{}
	}
	switch {
	case probe.Usage != nil:
		return probe.Usage.toUsage()
	case probe.Response != nil && probe.Response.Usage != nil:
		return probe.Response.Usage.toUsage()
	}
	return upstreamUsage{}
}

// maxSSELine bounds how much of one SSE line sseUsage buffers. Perplexity's
// chunks carry the search results, so lines run to tens of KB; anything past
// the cap is not a usage event we can parse and is skipped.
const maxSSELine = 1 << 20

// sseUsage is an io.Writer fed a copy of an SSE stream. It keeps the last
// "data:" payload that mentions "usage", to be parsed when the stream ends.
type sseUsage struct {
	line     []byte
	overflow bool
	last     []byte
}

func (s *sseUsage) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.appendLine(p)
			break
		}
		s.appendLine(p[:i])
		s.endLine()
		p = p[i+1:]
	}
	return n, nil
}

func (s *sseUsage) appendLine(p []byte) {
	if s.overflow || len(s.line)+len(p) > maxSSELine {
		s.overflow = true
		return
	}
	s.line = append(s.line, p...)
}

func (s *sseUsage) endLine() {
	line := bytes.TrimSpace(s.line)
	if !s.overflow && bytes.HasPrefix(line, []byte("data:")) && bytes.Contains(line, []byte(`"usage"`)) &&
		!bytes.Contains(line, []byte(`"usage":null`)) && !bytes.Contains(line, []byte(`"usage": null`)) {
		s.last = append(s.last[:0], bytes.TrimSpace(line[len("data:"):])...)
	}
	s.line = s.line[:0]
	s.overflow = false
}

// usage parses the last usage-bearing event seen (zero if none), including a
// final line not terminated by a newline.
func (s *sseUsage) usage() upstreamUsage {
	if len(s.line) > 0 {
		s.endLine()
	}
	if s.last == nil {
		return upstreamUsage{}
	}
	return parseOpenAIUsage(s.last)
}

// relayError buffers a small upstream error response, logs it (status + body
// snippet, for diagnosing client/provider issues), and relays it to the client.
func (s *Server) relayError(w http.ResponseWriter, resp *http.Response) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	s.log.Warn("upstream error response",
		zap.Int("status", resp.StatusCode),
		zap.String("body", string(body)),
	)
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// flusher returns a flush function, or a no-op if w cannot flush.
func flusher(w http.ResponseWriter) func() {
	if f, ok := w.(http.Flusher); ok {
		return f.Flush
	}
	return func() {}
}

func writeUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, credential.ErrNoneAvailable) {
		writeError(w, http.StatusServiceUnavailable, "all upstream credentials are unavailable")
		return
	}
	writeError(w, http.StatusBadGateway, "upstream error: "+err.Error())
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": http.StatusText(status)},
	})
}

// errBodyPeek caps how much of a failed upstream response is buffered while
// deciding whether it is the max_tokens/max_completion_tokens quarrel. Error
// bodies are small; a large one is not one of these and is replayed unchanged.
const errBodyPeek = 64 << 10

// retryWithoutStreamUsage handles an upstream that rejects the
// stream_options.include_usage cerber injected: it retries once with the body
// the client actually sent (clientBody). kept reports whether the injected
// request stands (false = the retry replaced it, so there is no usage chunk to
// strip). Any other failure is returned with its body intact for replay.
func (s *Server) retryWithoutStreamUsage(r *http.Request, chatter provider.Chatter, clientBody []byte, model string, resp *provider.Response) (*provider.Response, bool) {
	if resp.Status != http.StatusBadRequest && resp.Status != http.StatusUnprocessableEntity {
		return resp, true
	}
	peek, rerr := io.ReadAll(io.LimitReader(resp.Body, errBodyPeek))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(peek))
	if rerr != nil || !compat.StreamOptionsRejection(resp.Status, peek) {
		return resp, true
	}
	s.log.Info("compat: upstream rejected stream_options.include_usage, retrying without it",
		zap.String("model", model))
	retried, err := chatter.Chat(r.Context(), clientBody, true, r.Header)
	if err != nil {
		return resp, true
	}
	_ = resp.Body.Close()
	return retried, false
}

// retryTokenParam turns an upstream's "wrong output-length parameter" rejection
// into a corrected retry, and remembers the answer so the next request for this
// model gets it right first time. This is the corner case clients otherwise each
// have to discover by trial: gpt-5 rejects max_tokens and wants
// max_completion_tokens, xAI wants the opposite, and the model name alone does
// not say which.
//
// It returns the response to relay: the retried one when the retry produced a
// usable answer, otherwise the original with its body intact for replay.
func (s *Server) retryTokenParam(r *http.Request, chatter provider.Chatter, body []byte, model string, stream bool, resp *provider.Response) *provider.Response {
	if resp.Status != http.StatusBadRequest && resp.Status != http.StatusUnprocessableEntity {
		return resp
	}
	peek, rerr := io.ReadAll(io.LimitReader(resp.Body, errBodyPeek))
	_ = resp.Body.Close()
	replay := func() *provider.Response {
		resp.Body = io.NopCloser(bytes.NewReader(peek))
		return resp
	}
	if rerr != nil {
		return replay()
	}
	sent := compat.SentTokenParam(body)
	want, ok := compat.TokenParamRejection(resp.Status, peek, sent)
	if !ok {
		return replay()
	}
	fixed, changed, ferr := compat.SetTokenParam(body, want)
	if ferr != nil || !changed {
		return replay()
	}
	s.log.Info("compat: upstream rejected the output-length parameter, retrying with the other spelling",
		zap.String("model", model), zap.String("sent", sent), zap.String("retry_with", want))

	retried, err := chatter.Chat(r.Context(), fixed, stream, r.Header)
	if err != nil || retried.Status >= 400 {
		if err == nil {
			_ = retried.Body.Close()
		}
		// The swap was not the problem after all — surface the original error, which
		// describes what the client actually got wrong, and do not remember a
		// spelling that did not work either.
		return replay()
	}
	s.norm.Learn(model, want)
	return retried
}
