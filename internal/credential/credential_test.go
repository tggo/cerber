package credential

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tggo/cerber/internal/config"
)

func apiKeyCfg(name, key string) config.Credential {
	return config.Credential{Type: config.CredentialAPIKey, Name: name, Key: key}
}

func TestNewStore_Empty(t *testing.T) {
	if _, err := NewStore(nil); err == nil {
		t.Fatal("expected error for empty store")
	}
}

func TestNewStore_UnsupportedType(t *testing.T) {
	_, err := NewStore([]config.Credential{{Type: "weird"}})
	if err == nil {
		t.Fatal("expected error for unsupported type")
	}
}

func TestCredential_AccessorsAndRedaction(t *testing.T) {
	s, err := NewStore([]config.Credential{
		apiKeyCfg("a", "sk-secret"),
		{Type: config.CredentialOAuth, AccessToken: "tok-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Len() != 2 {
		t.Fatalf("Len = %d", s.Len())
	}
	c1, _ := s.Next()
	if c1.Kind() != KindAPIKey || c1.APIKey() != "sk-secret" || c1.Name() != "a" {
		t.Errorf("apikey cred wrong: %+v", c1)
	}
	c2, _ := s.Next()
	if c2.Kind() != KindOAuth || c2.AccessToken() != "tok-secret" || c2.Name() != "cred-1" {
		t.Errorf("oauth cred wrong: name=%s", c2.Name())
	}
	// String never leaks secrets.
	for _, c := range []*Credential{c1, c2} {
		if strings.Contains(c.String(), "secret") {
			t.Errorf("String leaked secret: %s", c.String())
		}
	}
}

func TestNext_RoundRobin(t *testing.T) {
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1"), apiKeyCfg("b", "2"), apiKeyCfg("c", "3")})
	got := []string{}
	for i := 0; i < 5; i++ {
		c, err := s.Next()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, c.Name())
	}
	want := "a b c a b"
	if strings.Join(got, " ") != want {
		t.Errorf("rotation = %q, want %q", strings.Join(got, " "), want)
	}
}

func TestCooldown_SkipsAndRecovers(t *testing.T) {
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1"), apiKeyCfg("b", "2")}, WithClock(clock))

	a, _ := s.Next() // a
	s.Cooldown(a, time.Minute)

	// With a cooling down, the next several calls return only b.
	for i := 0; i < 3; i++ {
		c, err := s.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if c.Name() != "b" {
			t.Fatalf("got %s, want b while a cools down", c.Name())
		}
	}
	// After cooldown expires, a is back in rotation.
	now = now.Add(2 * time.Minute)
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		c, _ := s.Next()
		seen[c.Name()] = true
	}
	if !seen["a"] || !seen["b"] {
		t.Errorf("expected both back in rotation, saw %v", seen)
	}
}

func TestCooldown_AllUnavailable(t *testing.T) {
	now := time.Unix(0, 0)
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1")}, WithClock(func() time.Time { return now }))
	c, _ := s.Next()
	s.Cooldown(c, time.Hour)
	if _, err := s.Next(); err != ErrNoneAvailable {
		t.Fatalf("err = %v, want ErrNoneAvailable", err)
	}
}

func TestNeedsRefresh(t *testing.T) {
	now := time.Unix(1000, 0)
	skew := time.Minute

	apiKey, _ := NewStore([]config.Credential{apiKeyCfg("a", "k")})
	c, _ := apiKey.Next()
	if c.NeedsRefresh(now, skew) {
		t.Error("api_key credential never needs refresh")
	}

	oauthZero, _ := NewStore([]config.Credential{{Type: config.CredentialOAuth, AccessToken: "t"}})
	oz, _ := oauthZero.Next()
	if oz.NeedsRefresh(now, skew) {
		t.Error("oauth with unknown expiry should not proactively refresh")
	}

	cases := []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"far future", now.Add(time.Hour), false},
		{"within skew", now.Add(30 * time.Second), true},
		{"already expired", now.Add(-time.Second), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := NewStore([]config.Credential{{Type: config.CredentialOAuth, AccessToken: "t", ExpiresAt: tc.expires}})
			cred, _ := s.Next()
			if got := cred.NeedsRefresh(now, skew); got != tc.want {
				t.Errorf("NeedsRefresh = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdateOAuth(t *testing.T) {
	exp := time.Unix(5000, 0)
	s, _ := NewStore([]config.Credential{{Type: config.CredentialOAuth, AccessToken: "old", RefreshToken: "r0", ExpiresAt: time.Unix(1, 0)}})
	c, _ := s.Next()

	s.UpdateOAuth(c, OAuthTokens{AccessToken: "new", RefreshToken: "r1", ExpiresAt: exp})
	if c.AccessToken() != "new" || c.RefreshToken() != "r1" || !c.ExpiresAt().Equal(exp) {
		t.Errorf("update failed: %s %s %v", c.AccessToken(), c.RefreshToken(), c.ExpiresAt())
	}

	// Empty refresh token preserves the existing one.
	s.UpdateOAuth(c, OAuthTokens{AccessToken: "newer", RefreshToken: "", ExpiresAt: exp})
	if c.RefreshToken() != "r1" {
		t.Errorf("empty refresh should preserve, got %q", c.RefreshToken())
	}

	// Nil / unknown credentials are ignored (no panic).
	s.UpdateOAuth(nil, OAuthTokens{})
	s.UpdateOAuth(&Credential{}, OAuthTokens{AccessToken: "x"})
}

func TestNextOf_FiltersByKind(t *testing.T) {
	s, _ := NewStore([]config.Credential{
		apiKeyCfg("k1", "x"),
		{Type: config.CredentialOAuth, Name: "o1", AccessToken: "t"},
		apiKeyCfg("k2", "y"),
	})
	isOAuth := func(c *Credential) bool { return c.Kind() == KindOAuth }
	for i := 0; i < 3; i++ {
		c, err := s.NextOf(isOAuth)
		if err != nil || c.Name() != "o1" {
			t.Fatalf("NextOf(oauth) = %v %v", c, err)
		}
	}
	isKey := func(c *Credential) bool { return c.Kind() == KindAPIKey }
	got := map[string]bool{}
	for i := 0; i < 4; i++ {
		c, _ := s.NextOf(isKey)
		got[c.Name()] = true
		if c.Kind() != KindAPIKey {
			t.Errorf("got non-key %s", c.Name())
		}
	}
	if !got["k1"] || !got["k2"] {
		t.Errorf("key rotation missed one: %v", got)
	}
}

func TestSetEnabledAndList(t *testing.T) {
	now := time.Unix(1000, 0)
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1"), apiKeyCfg("b", "2")}, WithClock(func() time.Time { return now }))

	if ok, err := s.SetEnabled("a", false); !ok || err != nil {
		t.Fatalf("SetEnabled should find 'a': ok=%v err=%v", ok, err)
	}
	if ok, _ := s.SetEnabled("nope", false); ok {
		t.Fatal("SetEnabled should not match unknown")
	}
	// disabled 'a' is skipped; only 'b' returned
	for i := 0; i < 3; i++ {
		c, err := s.Next()
		if err != nil || c.Name() != "b" {
			t.Fatalf("got %v %v, want b", c, err)
		}
	}
	// list reflects state
	list := s.List()
	byName := map[string]Info{}
	for _, in := range list {
		byName[in.Name] = in
	}
	if byName["a"].Enabled || !byName["b"].Enabled {
		t.Errorf("list enabled wrong: %+v", list)
	}
	// re-enable
	_, _ = s.SetEnabled("a", true)
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		c, _ := s.Next()
		seen[c.Name()] = true
	}
	if !seen["a"] {
		t.Error("a should be back after enable")
	}
}

func TestNextOf_FillFirst(t *testing.T) {
	now := time.Unix(1000, 0)
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1"), apiKeyCfg("b", "2")},
		WithFillFirst(true), WithClock(func() time.Time { return now }))
	// always prefers 'a' (fixed order, not round-robin)
	for i := 0; i < 3; i++ {
		c, _ := s.Next()
		if c.Name() != "a" {
			t.Fatalf("fill-first should keep returning a, got %s", c.Name())
		}
	}
	// when 'a' is disabled, fall to 'b'
	_, _ = s.SetEnabled("a", false)
	c, _ := s.Next()
	if c.Name() != "b" {
		t.Errorf("got %s, want b", c.Name())
	}
}

func TestList_CoolingDown(t *testing.T) {
	now := time.Unix(1000, 0)
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1")}, WithClock(func() time.Time { return now }))
	c, _ := s.Next()
	s.Cooldown(c, time.Minute)
	if !s.List()[0].CoolingDown {
		t.Error("expected cooling_down true")
	}
}

func TestNextOf_NoMatch(t *testing.T) {
	s, _ := NewStore([]config.Credential{apiKeyCfg("k", "x")})
	_, err := s.NextOf(func(c *Credential) bool { return c.Kind() == KindOAuth })
	if err != ErrNoneAvailable {
		t.Fatalf("err = %v, want ErrNoneAvailable", err)
	}
}

func TestCooldown_NoopCases(t *testing.T) {
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1")})
	s.Cooldown(nil, time.Minute)           // nil credential
	s.Cooldown(&Credential{}, time.Minute) // unknown credential
	c, _ := s.Next()
	s.Cooldown(c, 0) // non-positive duration
	if _, err := s.Next(); err != nil {
		t.Fatalf("Next after noop cooldowns: %v", err)
	}
}

func TestEnsureFresh_Singleflight(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s, err := NewStore([]config.Credential{{
		Type: config.CredentialOAuth, Name: "o", AccessToken: "old", RefreshToken: "rt",
		ExpiresAt: now.Add(-time.Minute), // already expired -> needs refresh
	}}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	cred, _ := s.Next()
	var calls int32
	refresh := func() (OAuthTokens, error) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(15 * time.Millisecond) // widen the race window
		return OAuthTokens{AccessToken: "new", RefreshToken: "rt2", ExpiresAt: now.Add(time.Hour)}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, _ = s.EnsureFresh(cred, false, now, time.Minute, refresh) }()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("refresh called %d times, want 1 (singleflight)", got)
	}
	if cred.AccessToken() != "new" {
		t.Errorf("token not updated: %q", cred.AccessToken())
	}
}

func TestEnsureFresh_ForceVsProactive(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s, _ := NewStore([]config.Credential{{
		Type: config.CredentialOAuth, Name: "o", AccessToken: "a", RefreshToken: "rt",
		ExpiresAt: now.Add(time.Hour), // fresh -> no proactive refresh
	}}, WithClock(func() time.Time { return now }))
	cred, _ := s.Next()
	refresh := func() (OAuthTokens, error) { return OAuthTokens{AccessToken: "b", ExpiresAt: now.Add(time.Hour)}, nil }

	if _, did, _ := s.EnsureFresh(cred, false, now, time.Minute, refresh); did {
		t.Error("proactive refresh should NOT run for a fresh token")
	}
	if _, did, err := s.EnsureFresh(cred, true, now, time.Minute, refresh); err != nil || !did {
		t.Errorf("force refresh should run: did=%v err=%v", did, err)
	}
	if cred.AccessToken() != "b" {
		t.Errorf("forced refresh didn't update token: %q", cred.AccessToken())
	}
}

func TestPenalizeBackoffAndReset(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s, _ := NewStore([]config.Credential{{Type: config.CredentialAPIKey, Name: "a", Key: "k"}},
		WithClock(func() time.Time { return now }))
	cred, _ := s.Next()
	// Consecutive failures (each after the previous cooldown expired) back off
	// exponentially: 60s, 120s, 240s ...
	for i, want := range []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second} {
		if got := s.Penalize(cred, 60*time.Second); got != want {
			t.Errorf("penalize #%d = %v, want %v", i+1, got, want)
		}
		now = now.Add(want + time.Second)
	}
	// cap at maxCooldown
	for i := 0; i < 20; i++ {
		s.Penalize(cred, 60*time.Second)
		now = now.Add(maxCooldown + time.Second)
	}
	if got := s.Penalize(cred, 60*time.Second); got != maxCooldown {
		t.Errorf("capped penalize = %v, want %v", got, maxCooldown)
	}
	// while cooling, Next skips it
	if _, err := s.Next(); err != ErrNoneAvailable {
		t.Errorf("cooling cred should be skipped, got %v", err)
	}
	// success resets streak + clears cooldown
	s.MarkSuccess(cred)
	if _, err := s.Next(); err != nil {
		t.Errorf("after MarkSuccess cred should be available: %v", err)
	}
	if got := s.Penalize(cred, 60*time.Second); got != 60*time.Second {
		t.Errorf("after reset, first penalize = %v, want 60s", got)
	}
}

// A burst of parallel requests that all fail on the same credential must count as
// ONE failure: duplicates landing while it is already cooling down neither advance
// the streak nor extend the cooldown.
func TestPenalizeDetailDedupesParallelFailures(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s, _ := NewStore([]config.Credential{{Type: config.CredentialAPIKey, Name: "a", Key: "k"}},
		WithClock(func() time.Time { return now }))
	cred, _ := s.Next()

	d, streak, dup := s.PenalizeDetail(cred, 60*time.Second)
	if d != 60*time.Second || streak != 1 || dup {
		t.Fatalf("first failure = (%v, %d, dup=%v), want (60s, 1, false)", d, streak, dup)
	}
	now = now.Add(10 * time.Second)
	for i := 0; i < 5; i++ { // five more in-flight requests fail after the first
		d, streak, dup = s.PenalizeDetail(cred, 60*time.Second)
		if d != 50*time.Second || streak != 1 || !dup {
			t.Fatalf("duplicate #%d = (%v, %d, dup=%v), want (50s remaining, 1, true)", i+1, d, streak, dup)
		}
	}
	// Once the cooldown has expired, the next failure is a genuine second one.
	now = now.Add(time.Minute)
	if d, streak, dup = s.PenalizeDetail(cred, 60*time.Second); d != 120*time.Second || streak != 2 || dup {
		t.Errorf("post-expiry failure = (%v, %d, dup=%v), want (120s, 2, false)", d, streak, dup)
	}
	if d, streak, dup = s.PenalizeDetail(nil, time.Minute); d != 0 || streak != 0 || dup {
		t.Errorf("nil credential = (%v, %d, %v), want zeros", d, streak, dup)
	}
	other := &Credential{}
	if d, streak, dup = s.PenalizeDetail(other, time.Minute); d != 0 || streak != 0 || dup {
		t.Errorf("unknown credential = (%v, %d, %v), want zeros", d, streak, dup)
	}
}

func TestListReportsCooldownState(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s, _ := NewStore([]config.Credential{{Type: config.CredentialAPIKey, Name: "a", Key: "k"}},
		WithClock(func() time.Time { return now }))
	cred, _ := s.Next()
	if in := s.List()[0]; in.CooldownSecs != 0 || in.FailStreak != 0 {
		t.Errorf("healthy cred = %+v, want no cooldown/streak", in)
	}
	s.Penalize(cred, 60*time.Second)
	now = now.Add(500 * time.Millisecond)
	in := s.List()[0]
	if !in.CoolingDown || in.CooldownSecs != 60 || in.FailStreak != 1 { // 59.5s rounds up
		t.Errorf("cooling cred = %+v, want cooling 60s streak 1", in)
	}
}

// A credential the operator disabled must stay disabled across a restart: a fresh
// Store built from the same DisabledSet file starts with it off.
func TestDisabledSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "disabled.json")
	cfgs := []config.Credential{apiKeyCfg("a", "1"), apiKeyCfg("b", "2")}

	ds, err := LoadDisabledSet(path)
	if err != nil {
		t.Fatal(err)
	}
	s1, _ := NewStore(cfgs, WithDisabledSet(ds))
	if ok, err := s1.SetEnabled("a", false); !ok || err != nil {
		t.Fatalf("disable: ok=%v err=%v", ok, err)
	}

	// "restart": reload the file into a brand-new set and store.
	ds2, err := LoadDisabledSet(path)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := NewStore(cfgs, WithDisabledSet(ds2))
	for i := 0; i < 4; i++ {
		if c, _ := s2.Next(); c.Name() != "b" {
			t.Fatalf("restarted store picked %q, want only b", c.Name())
		}
	}
	if in := s2.List()[0]; in.Enabled {
		t.Errorf("a should list as disabled after restart: %+v", in)
	}

	// re-enabling is persisted too.
	if _, err := s2.SetEnabled("a", true); err != nil {
		t.Fatal(err)
	}
	ds3, _ := LoadDisabledSet(path)
	if ds3.Has("a") {
		t.Error("a should no longer be persisted as disabled")
	}
}

func TestDisabledSetEdgeCases(t *testing.T) {
	var nilSet *DisabledSet
	if nilSet.Has("x") || nilSet.Set("x", true) != nil {
		t.Error("nil set must be an inert no-op")
	}

	dir := t.TempDir()
	if ds, err := LoadDisabledSet(filepath.Join(dir, "missing.json")); err != nil || ds.Has("x") {
		t.Errorf("missing file = (%v, %v), want empty set, nil error", ds, err)
	}

	// A corrupt file must fail loudly, not silently re-enable everything.
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte("{not json"), 0o600)
	if _, err := LoadDisabledSet(bad); err == nil {
		t.Error("corrupt file should be an error")
	}
	// An unreadable path (a directory) is an error too.
	if _, err := LoadDisabledSet(dir); err == nil {
		t.Error("directory path should be an error")
	}

	// Write failure leaves memory unchanged and is surfaced by SetEnabled.
	blocker := filepath.Join(dir, "file")
	_ = os.WriteFile(blocker, []byte("x"), 0o600)
	ds, _ := LoadDisabledSet(filepath.Join(dir, "w.json"))
	ds.path = filepath.Join(blocker, "disabled.json") // parent is a file → MkdirAll fails
	if err := ds.Set("a", true); err == nil || ds.Has("a") {
		t.Errorf("failed write must error and not change state (err=%v has=%v)", err, ds.Has("a"))
	}
	s, _ := NewStore([]config.Credential{apiKeyCfg("a", "1")}, WithDisabledSet(ds))
	if ok, err := s.SetEnabled("a", false); !ok || err == nil {
		t.Errorf("SetEnabled with failing persistence = (%v, %v), want found + error", ok, err)
	}
	if _, err := s.Next(); err != nil {
		t.Errorf("credential must stay enabled when persistence failed: %v", err)
	}
	// Setting the same state again is a no-op (no write needed).
	ds2, _ := LoadDisabledSet(filepath.Join(dir, "ok.json"))
	if err := ds2.Set("a", false); err != nil {
		t.Errorf("enabling an already-enabled name: %v", err)
	}
}

func TestEnsureFresh_ParksAfterRepeatedFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	newOAuth := func(t *testing.T) (*Store, *Credential) {
		t.Helper()
		s, err := NewStore([]config.Credential{{Type: config.CredentialOAuth, Name: "o", AccessToken: "a", RefreshToken: "r", ExpiresAt: now.Add(-time.Minute)}},
			WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatal(err)
		}
		return s, s.All()[0]
	}
	boom := errors.New("invalid_grant")
	fail := func() (OAuthTokens, error) { return OAuthTokens{}, boom }
	ok := func() (OAuthTokens, error) {
		return OAuthTokens{AccessToken: "a2", RefreshToken: "r2", ExpiresAt: now.Add(time.Hour)}, nil
	}

	t.Run("parks after MaxRefreshFailures and stops calling upstream", func(t *testing.T) {
		s, c := newOAuth(t)
		calls := 0
		counting := func() (OAuthTokens, error) { calls++; return fail() }
		for i := 0; i < MaxRefreshFailures+5; i++ {
			_, _, _ = s.EnsureFresh(c, false, now, time.Minute, counting)
		}
		if calls != MaxRefreshFailures {
			t.Errorf("refresh called %d times, want %d", calls, MaxRefreshFailures)
		}
		if _, _, err := s.EnsureFresh(c, true, now, time.Minute, counting); !errors.Is(err, ErrNeedsRelogin) {
			t.Errorf("forced refresh err = %v, want ErrNeedsRelogin", err)
		}
		if !c.NeedsRelogin() || !s.List()[0].NeedsRelogin {
			t.Error("credential not reported as needing re-login")
		}
		if _, err := s.Next(); !errors.Is(err, ErrNoneAvailable) {
			t.Errorf("Next err = %v, want parked credential skipped", err)
		}
	})

	t.Run("re-enable gives one more chance", func(t *testing.T) {
		s, c := newOAuth(t)
		for i := 0; i < MaxRefreshFailures; i++ {
			_, _, _ = s.EnsureFresh(c, false, now, time.Minute, fail)
		}
		if _, err := s.SetEnabled("o", true); err != nil {
			t.Fatal(err)
		}
		if c.NeedsRelogin() {
			t.Fatal("still parked after re-enable")
		}
		if _, did, err := s.EnsureFresh(c, false, now, time.Minute, ok); err != nil || !did {
			t.Errorf("refresh after re-enable: did=%v err=%v", did, err)
		}
	})

	t.Run("success resets the streak", func(t *testing.T) {
		s, c := newOAuth(t)
		for i := 0; i < MaxRefreshFailures-1; i++ {
			_, _, _ = s.EnsureFresh(c, false, now, time.Minute, fail)
		}
		_, _, _ = s.EnsureFresh(c, true, now, time.Minute, ok)
		for i := 0; i < MaxRefreshFailures-1; i++ {
			_, _, _ = s.EnsureFresh(c, true, now, time.Minute, fail)
		}
		if c.NeedsRelogin() {
			t.Error("non-consecutive failures parked the credential")
		}
	})

	t.Run("api key never needs relogin", func(t *testing.T) {
		s, err := NewStore([]config.Credential{{Type: config.CredentialAPIKey, Name: "k", Key: "sk"}})
		if err != nil {
			t.Fatal(err)
		}
		if s.All()[0].NeedsRelogin() {
			t.Error("api key reported as needing relogin")
		}
	})
}

func TestCredential_ProjectID(t *testing.T) {
	s, err := NewStore([]config.Credential{
		{Type: config.CredentialOAuth, Name: "o", AccessToken: "a", ProjectID: "proj-1"},
		{Type: config.CredentialAPIKey, Name: "k", Key: "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	all := s.All()
	if all[0].ProjectID() != "proj-1" || all[1].ProjectID() != "" {
		t.Errorf("project ids = %q %q", all[0].ProjectID(), all[1].ProjectID())
	}
}
