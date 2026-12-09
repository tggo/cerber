package antigravity

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"

	"github.com/tggo/cerber/internal/provider/mocks"
)

var testClient = Client{ID: "cid", Secret: "csecret"}

func resp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestClientFromEnv(t *testing.T) {
	t.Setenv(EnvClientID, "")
	t.Setenv(EnvClientSecret, "")
	if _, err := ClientFromEnv(); !errors.Is(err, ErrNoClient) {
		t.Fatalf("empty env err = %v", err)
	}
	t.Setenv(EnvClientID, " id ")
	t.Setenv(EnvClientSecret, "sec")
	c, err := ClientFromEnv()
	if err != nil || c.ID != "id" || c.Secret != "sec" {
		t.Fatalf("got %+v %v", c, err)
	}
}

func TestBuildAuthURL(t *testing.T) {
	u, err := url.Parse(BuildAuthURL(testClient, "st", 51121))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	checks := map[string]string{
		"client_id": "cid", "state": "st", "access_type": "offline", "prompt": "consent",
		"response_type": "code", "redirect_uri": "http://localhost:51121/oauth-callback",
	}
	for k, want := range checks {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if !strings.Contains(q.Get("scope"), "cloud-platform") || strings.Contains(u.String(), "csecret") {
		t.Errorf("url = %s", u)
	}
	s1, _ := NewState()
	s2, _ := NewState()
	if s1 == "" || s1 == s2 {
		t.Errorf("state not random: %q %q", s1, s2)
	}
}

func TestExchangeAndRefresh(t *testing.T) {
	now := func() time.Time { return time.Unix(1000, 0) }
	tests := []struct {
		name     string
		call     func(d *mocks.HTTPDoer) (Tokens, error)
		status   int
		body     string
		wantForm map[string]string
		want     Tokens
		wantErr  bool
	}{
		{
			name: "exchange",
			call: func(d *mocks.HTTPDoer) (Tokens, error) {
				return Exchange(context.Background(), d, testClient, "code1", 51121, now)
			},
			status:   200,
			body:     `{"access_token":"a","refresh_token":"r","expires_in":3600}`,
			wantForm: map[string]string{"grant_type": "authorization_code", "code": "code1", "client_secret": "csecret", "redirect_uri": "http://localhost:51121/oauth-callback"},
			want:     Tokens{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Unix(4600, 0)},
		},
		{
			name: "refresh keeps old refresh token",
			call: func(d *mocks.HTTPDoer) (Tokens, error) {
				return Refresh(context.Background(), d, testClient, "old", now)
			},
			status:   200,
			body:     `{"access_token":"a2","expires_in":60}`,
			wantForm: map[string]string{"grant_type": "refresh_token", "refresh_token": "old", "client_id": "cid"},
			want:     Tokens{AccessToken: "a2", RefreshToken: "old", ExpiresAt: time.Unix(1060, 0)},
		},
		{
			name: "upstream error",
			call: func(d *mocks.HTTPDoer) (Tokens, error) {
				return Refresh(context.Background(), d, testClient, "old", now)
			},
			status:  400,
			body:    `{"error":"invalid_grant"}`,
			wantErr: true,
		},
		{
			name: "no access token",
			call: func(d *mocks.HTTPDoer) (Tokens, error) {
				return Exchange(context.Background(), d, testClient, "c", 1, now)
			},
			status:  200,
			body:    `{}`,
			wantErr: true,
		},
		{
			name: "bad json",
			call: func(d *mocks.HTTPDoer) (Tokens, error) {
				return Exchange(context.Background(), d, testClient, "c", 1, now)
			},
			status:  200,
			body:    `{`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := mocks.NewHTTPDoer(t)
			d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != TokenURL {
					t.Errorf("url = %s", r.URL)
				}
				_ = r.ParseForm()
				for k, v := range tt.wantForm {
					if r.PostForm.Get(k) != v {
						t.Errorf("form %s = %q, want %q", k, r.PostForm.Get(k), v)
					}
				}
				return resp(tt.status, tt.body), nil
			})
			got, err := tt.call(d)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if !tt.wantErr && (got.AccessToken != tt.want.AccessToken || got.RefreshToken != tt.want.RefreshToken || !got.ExpiresAt.Equal(tt.want.ExpiresAt)) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRefresh_NoTokenAndTransport(t *testing.T) {
	if _, err := Refresh(context.Background(), mocks.NewHTTPDoer(t), testClient, "", nil); err == nil {
		t.Error("empty refresh token accepted")
	}
	d := mocks.NewHTTPDoer(t)
	d.EXPECT().Do(mock.Anything).Return(nil, errors.New("down"))
	if _, err := Refresh(context.Background(), d, testClient, "r", nil); err == nil {
		t.Error("transport error swallowed")
	}
}

func TestFetchEmail(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
		want       string
		wantErr    bool
	}{
		{"ok", `{"email":"alice@example.com"}`, 200, "alice@example.com", false},
		{"no email", `{}`, 200, "", true},
		{"bad json", `x`, 200, "", true},
		{"401", `{}`, 401, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := mocks.NewHTTPDoer(t)
			d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer tok" {
					t.Errorf("auth header = %q", r.Header.Get("Authorization"))
				}
				return resp(tt.status, tt.body), nil
			})
			got, err := FetchEmail(context.Background(), d, "tok")
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("got %q %v", got, err)
			}
		})
	}
}

func TestDiscoverProject(t *testing.T) {
	tests := []struct {
		name    string
		replies []*http.Response // in order: loadCodeAssist, onboardUser...
		want    string
		wantErr bool
		tier    string
	}{
		{name: "string project", replies: []*http.Response{resp(200, `{"cloudaicompanionProject":"proj-1"}`)}, want: "proj-1"},
		{name: "object project", replies: []*http.Response{resp(200, `{"cloudaicompanionProject":{"id":"proj-2"}}`)}, want: "proj-2"},
		{name: "onboard default tier", replies: []*http.Response{
			resp(200, `{"allowedTiers":[{"id":"free-tier"},{"id":"standard-tier","isDefault":true}]}`),
			resp(200, `{"done":false}`),
			resp(200, `{"done":true,"response":{"cloudaicompanionProject":{"id":"proj-3"}}}`),
		}, want: "proj-3", tier: "standard-tier"},
		{name: "onboard current tier", replies: []*http.Response{
			resp(200, `{"currentTier":{"id":"cur"}}`),
			resp(200, `{"done":true,"response":{"projectId":"proj-4"}}`),
		}, want: "proj-4", tier: "cur"},
		{name: "onboard fallback tier", replies: []*http.Response{
			resp(200, `{}`),
			resp(200, `{"done":true,"response":{"project":"proj-5"}}`),
		}, want: "proj-5", tier: "free-tier"},
		{name: "onboard done without project", replies: []*http.Response{resp(200, `{}`), resp(200, `{"done":true,"response":{}}`)}, wantErr: true},
		{name: "onboard never done", replies: []*http.Response{resp(200, `{}`), resp(200, `{}`), resp(200, `{}`), resp(200, `{}`), resp(200, `{}`), resp(200, `{}`)}, wantErr: true},
		{name: "onboard error", replies: []*http.Response{resp(200, `{}`), resp(403, `denied`)}, wantErr: true},
		{name: "onboard bad json", replies: []*http.Response{resp(200, `{}`), resp(200, `x`)}, wantErr: true},
		{name: "load error", replies: []*http.Response{resp(500, `boom`)}, wantErr: true},
		{name: "load bad json", replies: []*http.Response{resp(200, `x`)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := mocks.NewHTTPDoer(t)
			i := 0
			d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("User-Agent") != UserAgent {
					t.Errorf("UA = %q", r.Header.Get("User-Agent"))
				}
				wantPath := "/v1internal:onboardUser"
				if i == 0 {
					wantPath = "/v1internal:loadCodeAssist"
				}
				if r.URL.Host != "cc.example" || r.URL.Path != wantPath {
					t.Errorf("call %d url = %s", i, r.URL)
				}
				if i == 1 && tt.tier != "" {
					b, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(b), `"tier_id":"`+tt.tier+`"`) {
						t.Errorf("onboard body = %s", b)
					}
				}
				rr := tt.replies[i]
				i++
				return rr, nil
			})
			got, err := DiscoverProject(context.Background(), d, "https://cc.example/", "tok", time.Millisecond)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("got %q %v", got, err)
			}
		})
	}
}

func TestDiscoverProject_DefaultBaseAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	d := mocks.NewHTTPDoer(t)
	n := 0
	d.EXPECT().Do(mock.Anything).RunAndReturn(func(r *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(r.URL.String(), DefaultBase) {
			t.Errorf("url = %s", r.URL)
		}
		n++
		if n == 2 {
			cancel()
			return resp(200, `{"done":false}`), nil
		}
		return resp(200, `{}`), nil
	})
	if _, err := DiscoverProject(ctx, d, "", "tok", time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}
