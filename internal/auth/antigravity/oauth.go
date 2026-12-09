// Package antigravity implements the Google OAuth2 authorization-code flow used
// by the Antigravity ("agy") IDE/CLI, plus refresh-token exchange, the user's
// email lookup and Cloud Code project discovery (loadCodeAssist, falling back to
// onboardUser). No secrets are stored here: the OAuth client id/secret come from
// the environment (see ClientFromEnv) and the caller persists the returned
// tokens (see internal/tokenstore).
//
// Outbound hosts: accounts.google.com (browser only), oauth2.googleapis.com,
// www.googleapis.com (userinfo) and the configured Cloud Code base URL.
package antigravity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/tggo/cerber/internal/provider"
)

// Google endpoints and the Antigravity login parameters.
const (
	AuthURL      = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL     = "https://oauth2.googleapis.com/token"
	UserInfoURL  = "https://www.googleapis.com/oauth2/v2/userinfo?alt=json"
	DefaultBase  = "https://daily-cloudcode-pa.googleapis.com"
	CallbackPort = 51121
	CallbackPath = "/oauth-callback"

	// UserAgent is what the Antigravity client sends to Cloud Code. The
	// upstream gates the subscription on it, so it is a fixed, pinned string —
	// cerber never fetches a "latest version" from anywhere.
	UserAgent = "antigravity/cli/1.5.27 (aidev_client; os_type=darwin; arch=arm64; cl=1039158183; auth_method=consumer)"
)

// Scopes requested by the Antigravity client.
var Scopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

// Env vars holding the Antigravity OAuth client. They are the installed-app
// client of the Antigravity desktop app; cerber does not ship them (public
// repo), the operator puts them in the gitignored .env.
const (
	EnvClientID     = "AGY_CLIENT_ID"
	EnvClientSecret = "AGY_CLIENT_SECRET"
)

// Client is the OAuth client (installed-app id + secret).
type Client struct {
	ID     string
	Secret string
}

// ErrNoClient means AGY_CLIENT_ID / AGY_CLIENT_SECRET are not set.
var ErrNoClient = errors.New("antigravity: " + EnvClientID + " and " + EnvClientSecret + " must be set (e.g. in .env)")

// ClientFromEnv reads the OAuth client from the environment.
func ClientFromEnv() (Client, error) {
	c := Client{ID: strings.TrimSpace(os.Getenv(EnvClientID)), Secret: strings.TrimSpace(os.Getenv(EnvClientSecret))}
	if c.ID == "" || c.Secret == "" {
		return Client{}, ErrNoClient
	}
	return c, nil
}

// Tokens is the result of a code exchange or refresh.
type Tokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// RedirectURI is the loopback callback registered for the installed-app client.
func RedirectURI(port int) string {
	return fmt.Sprintf("http://localhost:%d%s", port, CallbackPath)
}

// NewState returns a random CSRF state value.
func NewState() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("antigravity: state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// BuildAuthURL returns the Google consent URL. access_type=offline +
// prompt=consent make Google always return a refresh token.
func BuildAuthURL(c Client, state string, port int) string {
	q := url.Values{
		"access_type":   {"offline"},
		"client_id":     {c.ID},
		"prompt":        {"consent"},
		"redirect_uri":  {RedirectURI(port)},
		"response_type": {"code"},
		"scope":         {strings.Join(Scopes, " ")},
		"state":         {state},
	}
	return AuthURL + "?" + q.Encode()
}

// Exchange trades an authorization code for tokens.
func Exchange(ctx context.Context, doer provider.HTTPDoer, c Client, code string, port int, now func() time.Time) (Tokens, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {c.ID},
		"client_secret": {c.Secret},
		"redirect_uri":  {RedirectURI(port)},
	}
	return tokenRequest(ctx, doer, form, "", now)
}

// Refresh exchanges a refresh token for a new access token. Google normally
// does not rotate the refresh token, so the old one is kept when none is
// returned.
func Refresh(ctx context.Context, doer provider.HTTPDoer, c Client, refreshToken string, now func() time.Time) (Tokens, error) {
	if refreshToken == "" {
		return Tokens{}, errors.New("antigravity: no refresh token")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {c.ID},
		"client_secret": {c.Secret},
	}
	return tokenRequest(ctx, doer, form, refreshToken, now)
}

func tokenRequest(ctx context.Context, doer provider.HTTPDoer, form url.Values, keepRefresh string, now func() time.Time) (Tokens, error) {
	if now == nil {
		now = time.Now
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, fmt.Errorf("antigravity: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, err := do(doer, req)
	if err != nil {
		return Tokens{}, fmt.Errorf("antigravity: token: %w", err)
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return Tokens{}, fmt.Errorf("antigravity: parse token: %w", err)
	}
	if tr.AccessToken == "" {
		return Tokens{}, errors.New("antigravity: token response has no access_token")
	}
	t := Tokens{AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken}
	if t.RefreshToken == "" {
		t.RefreshToken = keepRefresh
	}
	if tr.ExpiresIn > 0 {
		t.ExpiresAt = now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	}
	return t, nil
}

// FetchEmail returns the Google account email for an access token.
func FetchEmail(ctx context.Context, doer provider.HTTPDoer, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, UserInfoURL, nil)
	if err != nil {
		return "", fmt.Errorf("antigravity: build userinfo request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	body, err := do(doer, req)
	if err != nil {
		return "", fmt.Errorf("antigravity: userinfo: %w", err)
	}
	var u struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return "", fmt.Errorf("antigravity: parse userinfo: %w", err)
	}
	if u.Email == "" {
		return "", errors.New("antigravity: userinfo has no email")
	}
	return u.Email, nil
}

// DiscoverProject returns the Cloud Code project for the account:
// loadCodeAssist first, and if the account has none yet, onboardUser on the
// default tier (polled until the long-running operation reports done).
// pollWait is the pause between onboardUser polls (0 = 2s).
func DiscoverProject(ctx context.Context, doer provider.HTTPDoer, baseURL, accessToken string, pollWait time.Duration) (string, error) {
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = DefaultBase
	}
	body, err := postJSON(ctx, doer, base+"/v1internal:loadCodeAssist", accessToken,
		map[string]any{"metadata": map[string]string{"ideType": "ANTIGRAVITY"}})
	if err != nil {
		return "", fmt.Errorf("antigravity: loadCodeAssist: %w", err)
	}
	var load map[string]any
	if err := json.Unmarshal(body, &load); err != nil {
		return "", fmt.Errorf("antigravity: parse loadCodeAssist: %w", err)
	}
	if id := projectFrom(load); id != "" {
		return id, nil
	}

	if pollWait <= 0 {
		pollWait = 2 * time.Second
	}
	onboard := map[string]any{
		"tier_id":  defaultTier(load),
		"metadata": map[string]string{"ide_type": "ANTIGRAVITY", "ide_name": "antigravity"},
	}
	const attempts = 5
	for i := 0; i < attempts; i++ {
		body, err := postJSON(ctx, doer, base+"/v1internal:onboardUser", accessToken, onboard)
		if err != nil {
			return "", fmt.Errorf("antigravity: onboardUser: %w", err)
		}
		var op struct {
			Done     bool           `json:"done"`
			Response map[string]any `json:"response"`
		}
		if err := json.Unmarshal(body, &op); err != nil {
			return "", fmt.Errorf("antigravity: parse onboardUser: %w", err)
		}
		if op.Done {
			if id := projectFrom(op.Response); id != "" {
				return id, nil
			}
			return "", errors.New("antigravity: onboardUser finished without a project id")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollWait):
		}
	}
	return "", fmt.Errorf("antigravity: onboardUser not done after %d attempts", attempts)
}

// projectFrom reads the project id, which Cloud Code returns either as a string
// or as an object with an "id", under one of several keys.
func projectFrom(m map[string]any) string {
	for _, k := range []string{"cloudaicompanionProject", "projectId", "project"} {
		switch v := m[k].(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		case map[string]any:
			if s, _ := v["id"].(string); strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// defaultTier picks the tier marked isDefault in allowedTiers, else the current
// tier, else "free-tier".
func defaultTier(load map[string]any) string {
	if tiers, ok := load["allowedTiers"].([]any); ok {
		for _, t := range tiers {
			tm, _ := t.(map[string]any)
			if d, _ := tm["isDefault"].(bool); d {
				if id, _ := tm["id"].(string); id != "" {
					return id
				}
			}
		}
	}
	if cur, ok := load["currentTier"].(map[string]any); ok {
		if id, _ := cur["id"].(string); id != "" {
			return id
		}
	}
	return "free-tier"
}

func postJSON(ctx context.Context, doer provider.HTTPDoer, u, accessToken string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	return do(doer, req)
}

// do sends req and returns the body of a 2xx response; anything else is an
// error carrying the status and a bounded body excerpt (never the request).
func do(doer provider.HTTPDoer, req *http.Request) ([]byte, error) {
	resp, err := doer.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ex := strings.TrimSpace(string(body))
		if len(ex) > 300 {
			ex = ex[:300]
		}
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, ex)
	}
	return body, nil
}
