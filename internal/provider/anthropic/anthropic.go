// Package anthropic is cerber's client for the Anthropic Messages API. It builds
// the upstream request, applies a credential's auth headers, and returns the raw
// upstream response for the caller to relay or translate. It only ever talks to
// the configured Anthropic base URL (see AUDIT.md).
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/tggo/cerber/internal/credential"
	"github.com/tggo/cerber/internal/provider"
)

// MessagesPath is the Anthropic Messages endpoint.
const MessagesPath = "/v1/messages"

// CountTokensPath is the Anthropic token-counting endpoint.
const CountTokensPath = "/v1/messages/count_tokens"

// oauthBetas are the anthropic-beta features Claude Code OAuth tokens are
// authorized for. Sent only with OAuth credentials.
const oauthBetas = "oauth-2025-04-20"

// context1MBeta is the anthropic-beta that unlocks the 1M-token context window.
// Claude Code sends it itself; cerber injects it for OAuth requests on
// 1M-capable models so non-Claude-Code clients (e.g. pi) also get 1M instead of
// the default 200k. See supports1M.
const context1MBeta = "context-1m-2025-08-07"

// oneMModelMarkers are model-id substrings whose Claude models serve a 1M context
// window (gated by context1MBeta). haiku-4-5 is 200k and is deliberately absent.
// Keep in sync with the subscription lineup (SubscriptionModels).
var oneMModelMarkers = []string{"claude-sonnet-5", "claude-opus-5-5", "claude-opus-4-8"}

// supports1M reports whether model serves a 1M context window (see oneMModelMarkers).
func supports1M(model string) bool {
	for _, m := range oneMModelMarkers {
		if strings.Contains(model, m) {
			return true
		}
	}
	return false
}

// oauthUserAgent is sent on OAuth requests whose client isn't already Claude
// Code: Anthropic ties OAuth (Claude Code) tokens to the Claude Code client and
// rejects other User-Agents (browser, SDK, curl…) with 401/403. This mirrors the
// real claude-cli UA; bump the version to match the Claude Code we impersonate.
const oauthUserAgent = "claude-cli/2.1.283 (external, cli)"

// Client issues Anthropic Messages requests.
type Client struct {
	baseURL string
	version string
	http    provider.HTTPDoer
}

// New builds a Client. baseURL is the Anthropic origin (e.g.
// https://api.anthropic.com); version is the anthropic-version header value.
func New(baseURL, version string, doer provider.HTTPDoer) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		version: version,
		http:    doer,
	}
}

// ModelsPath is the Anthropic model-listing endpoint (API-key auth only; OAuth
// tokens are inference-scoped and get 401 here).
const ModelsPath = "/v1/models"

// SubscriptionModels are the Claude models cerber advertises for the OAuth
// (Claude Code subscription) path. OAuth tokens cannot list models via
// GET /v1/models, so the probe returns this curated set instead — it is what
// surfaces in GET /v1/models and the /llm.md agent guide for the Anthropic
// provider. Keep in sync with the cloak gate (fullCloakModelMarkers) and
// Anthropic's current subscription lineup.
var SubscriptionModels = []string{
	"claude-fable-5-1",
	"claude-opus-5-5",
	"claude-opus-4-8",
	"claude-sonnet-5-5",
	"claude-sonnet-5",
	"claude-haiku-5-5",
	"claude-haiku-4-5-20251001",
}

// BaseURL returns the configured upstream base URL (safe to display).
func (c *Client) BaseURL() string { return c.baseURL }

// ProbeCredential validates one Anthropic credential.
//   - API key: GET /v1/models (x-api-key) → the model IDs it can access.
//   - OAuth: /v1/models is not available to inference-scoped tokens, so validity
//     is a zero-cost state check (present access token = working) and the curated
//     SubscriptionModels list is returned for discovery/docs.
//
// A 401/403 yields provider.ErrInvalidCredential.
func (c *Client) ProbeCredential(ctx context.Context, cred *credential.Credential) ([]string, error) {
	if cred == nil {
		return nil, provider.ErrInvalidCredential
	}
	if cred.Kind() == credential.KindOAuth {
		// OAuth (Claude Code) tokens can't list models, and a live /v1/messages
		// probe would only pass with the full injected Claude Code system prompt —
		// which is large and would cost real tokens every probe. So validity is a
		// zero-cost state check: a present access token is "working" (cerber
		// refreshes it before expiry); only a missing token is invalid.
		_ = ctx
		if cred.AccessToken() == "" {
			return nil, provider.ErrInvalidCredential
		}
		return append([]string(nil), SubscriptionModels...), nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+ModelsPath, nil)
	if err != nil {
		return nil, fmt.Errorf("anthropic: build models request: %w", err)
	}
	req.Header.Set("anthropic-version", c.version)
	req.Header.Set("Accept", "application/json")
	applyAuth(req, cred)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, provider.ErrInvalidCredential
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("anthropic: models probe status %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("anthropic: decode models: %w", err)
	}
	models := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, nil
}

// managedRequestHeaders are headers cerber sets itself; client copies of these
// are not forwarded (auth is injected, the rest are connection-specific).
var managedRequestHeaders = map[string]bool{
	"authorization": true, "x-api-key": true, "host": true,
	"content-length": true, "connection": true, "keep-alive": true,
	"proxy-authenticate": true, "proxy-authorization": true, "te": true,
	"trailer": true, "transfer-encoding": true, "upgrade": true,
	// Not forwarded: let Go's transport negotiate + transparently decompress, so
	// cerber always reads a plain body (the OpenAI→Anthropic translator parses it;
	// forwarding a client gzip request leaves the body compressed → parse fails).
	"accept-encoding": true,
	// Browser-context headers: Anthropic REJECTS OAuth (Claude Code) tokens used
	// from a browser origin (anti-token-theft), so a request from the web chat
	// would 401/403. Strip them (plus Sec-Fetch-*/Sec-Ch-* by prefix below).
	"origin": true, "referer": true, "cookie": true,
}

// browserHeaderPrefix reports whether a header name is a browser-context header
// (Sec-Fetch-*, Sec-Ch-*) that must not be forwarded to Anthropic.
func browserHeaderPrefix(lower string) bool {
	return strings.HasPrefix(lower, "sec-fetch-") || strings.HasPrefix(lower, "sec-ch-")
}

// Send POSTs an Anthropic Messages request with the given raw JSON body. cerber
// is a transparent proxy: it forwards ALL client request headers (so Claude
// Code's version/betas/user-agent reach Anthropic unchanged), then injects only
// the credential auth. stream is informational; the client's own Accept is kept.
// clientHeader may be nil. The returned response's Body must be closed.
func (c *Client) Send(ctx context.Context, body []byte, stream bool, cred *credential.Credential, clientHeader http.Header) (*http.Response, error) {
	// Newer models reject some sampling params outright ("`temperature` is
	// deprecated for this model"). Clients can't know which models do, so drop
	// the named param and resend instead of surfacing the 400.
	for attempt := 0; ; attempt++ {
		resp, err := c.send(ctx, body, stream, cred, clientHeader)
		if err != nil || resp.StatusCode != http.StatusBadRequest || attempt >= len(droppableParams) {
			return resp, err
		}
		errBody, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("anthropic: read error body: %w", rerr)
		}
		stripped, ok := dropDeprecatedParam(body, errBody)
		if !ok {
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
			return resp, nil
		}
		body = stripped
	}
}

// droppableParams are the optional sampling params cerber silently removes when
// Anthropic reports them as deprecated for the requested model.
var droppableParams = []string{"temperature", "top_p", "top_k"}

// dropDeprecatedParam returns body without the param a 400 errBody names as
// "`<param>` is deprecated for this model". ok is false when errBody is not that
// error, the param isn't droppable, or the body doesn't carry it.
func dropDeprecatedParam(body, errBody []byte) ([]byte, bool) {
	msg := string(errBody)
	if !strings.Contains(msg, "is deprecated for this model") {
		return nil, false
	}
	for _, p := range droppableParams {
		if !strings.Contains(msg, "`"+p+"` is deprecated") {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, false
		}
		if _, has := m[p]; !has {
			return nil, false
		}
		delete(m, p)
		out, err := json.Marshal(m)
		if err != nil {
			return nil, false
		}
		return out, true
	}
	return nil, false
}

func (c *Client) send(ctx context.Context, body []byte, stream bool, cred *credential.Credential, clientHeader http.Header) (*http.Response, error) {
	if cred == nil {
		return nil, fmt.Errorf("anthropic: nil credential")
	}
	if cred.Kind() == credential.KindOAuth {
		injected, err := oauthSystemForModel(body)(body)
		if err != nil {
			return nil, fmt.Errorf("anthropic: inject claude code system: %w", err)
		}
		body = injected
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+MessagesPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("anthropic: build request: %w", err)
	}

	// Forward all client headers (except the ones cerber manages).
	for k, vs := range clientHeader {
		lk := strings.ToLower(k)
		if managedRequestHeaders[lk] || browserHeaderPrefix(lk) {
			continue
		}
		req.Header[k] = append([]string(nil), vs...)
	}
	// Fill defaults only if the client didn't provide them.
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", c.version)
	}
	if req.Header.Get("Accept") == "" {
		if stream {
			req.Header.Set("Accept", "text/event-stream")
		} else {
			req.Header.Set("Accept", "application/json")
		}
	}
	// OAuth tokens are tied to the Claude Code client: any non-claude-cli
	// User-Agent (browser, SDK, curl…) is rejected. Force the claude-cli UA unless
	// the client already is Claude Code (native passthrough keeps its real UA).
	if cred.Kind() == credential.KindOAuth {
		if ua := req.Header.Get("User-Agent"); !strings.HasPrefix(ua, "claude-cli/") {
			req.Header.Set("User-Agent", oauthUserAgent)
		}
	}
	applyAuth(req, cred)

	// OAuth (Claude Code subscription) is entitled to the 1M context window on
	// 1M-capable models, but only when the request carries the context-1m beta.
	// Claude Code sends it itself; inject it for other clients (e.g. pi) so they
	// get 1M too instead of the default 200k. Scoped to 1M models — haiku-4-5 is
	// 200k. mergeBetas dedups if the client already sent it.
	if cred.Kind() == credential.KindOAuth && supports1M(requestModel(body)) {
		req.Header.Set("anthropic-beta", mergeBetas(req.Header.Get("anthropic-beta"), context1MBeta))
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic: upstream request: %w", err)
	}
	return resp, nil
}

// CountTokens POSTs to /v1/messages/count_tokens with the client's raw body,
// applying only credential auth (forwarding client headers like Send). It does
// not inject the Claude Code system prompt — the count reflects the client's own
// request. Non-streaming; the returned response Body must be closed.
func (c *Client) CountTokens(ctx context.Context, body []byte, cred *credential.Credential, clientHeader http.Header) (*http.Response, error) {
	if cred == nil {
		return nil, fmt.Errorf("anthropic: nil credential")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+CountTokensPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("anthropic: build count_tokens request: %w", err)
	}
	for k, vs := range clientHeader {
		lk := strings.ToLower(k)
		if managedRequestHeaders[lk] || browserHeaderPrefix(lk) {
			continue
		}
		req.Header[k] = append([]string(nil), vs...)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", c.version)
	}
	req.Header.Set("Accept", "application/json")
	applyAuth(req, cred)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic: count_tokens request: %w", err)
	}
	return resp, nil
}

// mergeBetas unions two comma-separated beta lists, preserving order and
// dropping duplicates and blanks.
func mergeBetas(a, b string) string {
	seen := map[string]bool{}
	var out []string
	for _, list := range []string{a, b} {
		for _, item := range strings.Split(list, ",") {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	return strings.Join(out, ",")
}

// applyAuth sets the credential-specific auth headers, preserving any client
// betas (merging the required oauth beta for OAuth credentials).
func applyAuth(req *http.Request, cred *credential.Credential) {
	switch cred.Kind() {
	case credential.KindOAuth:
		req.Header.Del("x-api-key")
		req.Header.Set("Authorization", "Bearer "+cred.AccessToken())
		req.Header.Set("anthropic-beta", mergeBetas(oauthBetas, req.Header.Get("anthropic-beta")))
	default: // KindAPIKey
		req.Header.Set("x-api-key", cred.APIKey())
	}
}
