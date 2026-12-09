// Package antigravity is cerber's client for Google's Cloud Code "v1internal"
// API as used by the Antigravity (agy) IDE/CLI — i.e. Gemini served from a
// Google subscription via OAuth instead of a paid API key.
//
// It reuses the OpenAI↔Gemini translator: the translated Gemini
// generateContent body is wrapped in the Cloud Code envelope
// {model, project, request, ...} and each response (or SSE event) is unwrapped
// from {"response": ...} before translating back. It only contacts the
// configured base URL plus Google's token endpoint for refresh (see AUDIT.md).
package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tggo/cerber/internal/auth/antigravity"
	"github.com/tggo/cerber/internal/credential"
	"github.com/tggo/cerber/internal/provider"
	"github.com/tggo/cerber/internal/translator"
)

// Name is the provider name used in routing, accounts and usage.
const Name = "antigravity"

const (
	defaultCooldown = 60 * time.Second
	refreshSkew     = 5 * time.Minute
)

// RefreshFunc exchanges a refresh token for new tokens.
type RefreshFunc func(ctx context.Context, refreshToken string) (credential.OAuthTokens, error)

// PersistFunc saves refreshed tokens for a credential (optional).
type PersistFunc func(name string, tok credential.OAuthTokens)

// Provider routes OpenAI-format requests to the Antigravity subscription.
type Provider struct {
	baseURL  string
	store    *credential.Store
	http     provider.HTTPDoer
	tr       *translator.Translator
	cooldown time.Duration
	refresh  RefreshFunc
	persist  PersistFunc
	now      func() time.Time
	models   []string // path.Match allow-list; empty = every gemini* model
}

// SetModels restricts the provider to models matching any of the globs
// (path.Match syntax, e.g. "gemini-4-*-medium"). Call before serving.
func (p *Provider) SetModels(globs []string) { p.models = globs }

// Serves reports whether model may go through the subscription: it must be a
// gemini* model and match the allow-list (when one is set). The server routes
// only such models here; everything else stays on the Gemini API keys.
func (p *Provider) Serves(model string) bool {
	if !strings.HasPrefix(model, "gemini") {
		return false
	}
	if len(p.models) == 0 {
		return true
	}
	for _, g := range p.models {
		if ok, _ := path.Match(g, model); ok {
			return true
		}
	}
	return false
}

// New builds a Provider. refresh is required for OAuth credentials to outlive
// their 1h access token; persist may be nil.
func New(baseURL string, store *credential.Store, doer provider.HTTPDoer, refresh RefreshFunc, persist PersistFunc) *Provider {
	if baseURL == "" {
		baseURL = antigravity.DefaultBase
	}
	return &Provider{
		baseURL:  strings.TrimRight(baseURL, "/"),
		store:    store,
		http:     doer,
		tr:       translator.New(),
		cooldown: defaultCooldown,
		refresh:  refresh,
		persist:  persist,
		now:      time.Now,
	}
}

// Name identifies this provider.
func (p *Provider) Name() string { return Name }

// BaseURL returns the configured upstream base URL (safe to display).
func (p *Provider) BaseURL() string { return p.baseURL }

// ensureFresh refreshes cred's access token when it is within refreshSkew of
// expiry (or unconditionally when force). Concurrent callers share one refresh.
func (p *Provider) ensureFresh(ctx context.Context, cred *credential.Credential, force bool) error {
	if p.refresh == nil || cred.Kind() != credential.KindOAuth {
		return nil
	}
	tok, did, err := p.store.EnsureFresh(cred, force, p.now(), refreshSkew, func() (credential.OAuthTokens, error) {
		return p.refresh(ctx, cred.RefreshToken())
	})
	if err != nil {
		return fmt.Errorf("antigravity: refresh %s: %w", cred.Name(), err)
	}
	if did && p.persist != nil {
		p.persist(cred.Name(), tok)
	}
	return nil
}

// RefreshAll refreshes every credential expiring within ahead. Called by the
// background keepalive so idle accounts never sit on a dead access token; a
// failure marks the credential unhealthy (the next request retries).
func (p *Provider) RefreshAll(ctx context.Context, ahead time.Duration) {
	if p.refresh == nil {
		return
	}
	for _, c := range p.store.All() {
		if c.NeedsRelogin() || !c.NeedsRefresh(p.now(), ahead) {
			continue
		}
		tok, did, err := p.store.EnsureFresh(c, false, p.now(), ahead, func() (credential.OAuthTokens, error) {
			return p.refresh(ctx, c.RefreshToken())
		})
		if err != nil {
			p.store.SetHealth(c, false, "oauth refresh failed (re-login may be needed): "+err.Error())
			continue
		}
		if did && p.persist != nil {
			p.persist(c.Name(), tok)
		}
	}
}

// ProbeCredential validates a credential via POST v1internal:fetchAvailableModels
// and returns the gemini* model IDs the subscription offers. Cloud Code also
// lists Claude and internal models; those are dropped so discovery never routes
// claude* (or anything else) away from its own provider.
func (p *Provider) ProbeCredential(ctx context.Context, c *credential.Credential) ([]string, error) {
	if c == nil || c.Kind() != credential.KindOAuth {
		return nil, provider.ErrInvalidCredential
	}
	if err := p.ensureFresh(ctx, c, false); err != nil {
		return nil, err
	}
	payload := []byte(`{}`)
	if c.ProjectID() != "" {
		payload, _ = json.Marshal(map[string]string{"project": c.ProjectID()})
	}
	req, err := p.newRequest(ctx, "/v1internal:fetchAvailableModels", c, payload)
	if err != nil {
		return nil, err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, provider.ErrInvalidCredential
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("antigravity: models probe status %d", resp.StatusCode)
	}
	var out struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("antigravity: decode models: %w", err)
	}
	models := make([]string, 0, len(out.Models))
	for id := range out.Models {
		if p.Serves(id) {
			models = append(models, id)
		}
	}
	sort.Strings(models)
	return models, nil
}

// Chat translates the OpenAI request to Gemini, wraps it for Cloud Code, sends
// it (rotating credentials, refreshing tokens), and translates the unwrapped
// response back to OpenAI format.
func (p *Provider) Chat(ctx context.Context, body []byte, stream bool, _ http.Header) (*provider.Response, error) {
	geminiBody, model, _, err := p.tr.OpenAIToGemini(body)
	if err != nil {
		return nil, &provider.BadRequestError{Err: err}
	}
	if !p.Serves(model) {
		return nil, &provider.BadRequestError{Err: fmt.Errorf("antigravity: model %q is not in providers.antigravity.models", model)}
	}
	path := "/v1internal:generateContent"
	if stream {
		path = "/v1internal:streamGenerateContent?alt=sse"
	}

	resp, credName, err := provider.Rotate(ctx, p.store, p.cooldown, func(cred *credential.Credential) (*http.Response, error) {
		if err := p.ensureFresh(ctx, cred, false); err != nil {
			return nil, err
		}
		env, err := wrap(model, cred.ProjectID(), geminiBody)
		if err != nil {
			return nil, err
		}
		req, err := p.newRequest(ctx, path, cred, env)
		if err != nil {
			return nil, err
		}
		r, err := p.http.Do(req)
		if err != nil || r.StatusCode != http.StatusUnauthorized {
			return r, err
		}
		// A 401 on a token we believed valid: force one refresh and retry once
		// before letting Rotate sideline the account.
		_ = r.Body.Close()
		if err := p.ensureFresh(ctx, cred, true); err != nil {
			return nil, err
		}
		if req, err = p.newRequest(ctx, path, cred, env); err != nil {
			return nil, err
		}
		return p.http.Do(req)
	})
	if err != nil {
		return nil, err
	}

	// Upstream errors are relayed as-is.
	if resp.StatusCode != http.StatusOK {
		return &provider.Response{Status: resp.StatusCode, Header: resp.Header, Body: resp.Body, Credential: credName}, nil
	}

	if stream {
		pr, pw := io.Pipe()
		go func() {
			ur, uw := io.Pipe()
			go func() { _ = uw.CloseWithError(unwrapSSE(uw, resp.Body)) }()
			terr := p.tr.StreamGeminiToOpenAI(pw, ur, model, nil)
			_ = ur.Close()
			_ = resp.Body.Close()
			_ = pw.CloseWithError(terr)
		}()
		h := http.Header{"Content-Type": {"text/event-stream"}}
		return &provider.Response{Status: http.StatusOK, Header: h, Body: pr, Credential: credName}, nil
	}

	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("antigravity: read response: %w", err)
	}
	inner, err := unwrap(raw)
	if err != nil {
		return nil, err
	}
	out, err := p.tr.GeminiToOpenAI(inner, model)
	if err != nil {
		return nil, fmt.Errorf("antigravity: translate response: %w", err)
	}
	h := http.Header{"Content-Type": {"application/json"}}
	return &provider.Response{Status: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(out)), Credential: credName}, nil
}

func (p *Provider) newRequest(ctx context.Context, path string, cred *credential.Credential, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("antigravity: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken())
	req.Header.Set("User-Agent", antigravity.UserAgent)
	return req, nil
}

// wrap builds the Cloud Code envelope around a Gemini generateContent body.
// safetySettings are dropped (Cloud Code rejects them); sessionId is derived
// from the first user text so a conversation keeps one id across turns.
func wrap(model, project string, geminiBody []byte) ([]byte, error) {
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(geminiBody, &inner); err != nil {
		return nil, fmt.Errorf("antigravity: wrap: %w", err)
	}
	delete(inner, "safetySettings")
	sid, _ := json.Marshal(sessionID(inner["contents"]))
	inner["sessionId"] = sid
	env := map[string]any{
		"model":       model,
		"userAgent":   "antigravity",
		"requestType": "agent",
		"requestId":   "agent-" + randomHex(16),
		"request":     inner,
	}
	if project != "" {
		env["project"] = project
	}
	return json.Marshal(env)
}

// sessionID is "-<n>" with n taken from a hash of the first user text part,
// falling back to random when there is none.
func sessionID(contents json.RawMessage) string {
	var cs []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text string `json:"text"`
		} `json:"parts"`
	}
	_ = json.Unmarshal(contents, &cs)
	seed := ""
	for _, c := range cs {
		if c.Role == "user" && len(c.Parts) > 0 && c.Parts[0].Text != "" {
			seed = c.Parts[0].Text
			break
		}
	}
	var n uint64
	if seed != "" {
		h := sha256.Sum256([]byte(seed))
		n = binary.BigEndian.Uint64(h[:8])
	} else {
		var b [8]byte
		_, _ = rand.Read(b[:])
		n = binary.BigEndian.Uint64(b[:])
	}
	return "-" + strconv.FormatUint(n&0x7FFFFFFFFFFFFFFF, 10)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// unwrap returns the inner Gemini response of a {"response": ...} envelope.
func unwrap(raw []byte) ([]byte, error) {
	var env struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("antigravity: decode response: %w", err)
	}
	if len(env.Response) == 0 {
		return nil, fmt.Errorf("antigravity: response envelope has no \"response\"")
	}
	return env.Response, nil
}

// unwrapSSE copies an SSE stream from r to w, replacing each `data:` event's
// {"response": X} envelope with X. Other lines pass through unchanged, and a
// data line that is not an envelope is forwarded as-is.
func unwrapSSE(w io.Writer, r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			if inner, err := unwrap([]byte(strings.TrimSpace(payload))); err == nil {
				line = "data: " + string(inner)
			}
		}
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return err
		}
	}
	return sc.Err()
}
