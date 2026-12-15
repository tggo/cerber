package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const validYAML = `
server:
  addr: ":9000"
access:
  keys:
    - "client-key-1"
providers:
  anthropic:
    credentials:
      - type: api_key
        name: acct-a
        key: "sk-ant-xxx"
`

func TestParse_ValidWithDefaults(t *testing.T) {
	// base_url, version, timeout omitted -> defaults applied.
	c, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Server.Addr != ":9000" {
		t.Errorf("addr = %q", c.Server.Addr)
	}
	a := c.Providers.Anthropic
	if a.BaseURL != defaultAnthropicBase {
		t.Errorf("base_url = %q, want default", a.BaseURL)
	}
	if a.Version != defaultAnthropicVer {
		t.Errorf("version = %q, want default", a.Version)
	}
	if a.Timeout.Std() != defaultAnthropicWaitNS {
		t.Errorf("timeout = %v, want default", a.Timeout.Std())
	}
}

func TestParse_CacheDefaults(t *testing.T) {
	y := `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials:
      - {type: api_key, key: "k"}
    cache:
      auto_inject: true
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ch := c.Providers.Anthropic.Cache
	if ch == nil || !ch.AutoInject {
		t.Fatal("cache block not parsed")
	}
	if ch.Strategy != defaultCacheStrategy {
		t.Errorf("strategy = %q, want default %q", ch.Strategy, defaultCacheStrategy)
	}
	if ch.MinTokens != defaultCacheMinTokens {
		t.Errorf("min_tokens = %d, want default %d", ch.MinTokens, defaultCacheMinTokens)
	}
}

func TestParse_CacheExplicit(t *testing.T) {
	y := `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials:
      - {type: api_key, key: "k"}
    cache:
      auto_inject: true
      strategy: aggressive
      min_tokens: 2048
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ch := c.Providers.Anthropic.Cache
	if ch.Strategy != "aggressive" || ch.MinTokens != 2048 {
		t.Errorf("explicit cache not preserved: %+v", ch)
	}
}

func TestParse_CacheDisabled_NoDefaults(t *testing.T) {
	// auto_inject false: leave the block untouched (no strategy/min_tokens filled).
	y := `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials:
      - {type: api_key, key: "k"}
    cache:
      auto_inject: false
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if ch := c.Providers.Anthropic.Cache; ch.Strategy != "" || ch.MinTokens != 0 {
		t.Errorf("defaults must not apply when auto_inject is false: %+v", ch)
	}
}

func TestParse_CacheErrors(t *testing.T) {
	cases := map[string]string{
		"bad strategy": `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials: [{type: api_key, key: "k"}]
    cache: {auto_inject: true, strategy: wild}
`,
		"negative min_tokens": `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials: [{type: api_key, key: "k"}]
    cache: {auto_inject: true, min_tokens: -5}
`,
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: want validation error", name)
		}
	}
}

func TestParse_DefaultAddr(t *testing.T) {
	y := `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials:
      - {type: oauth, access_token: "tok"}
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Server.Addr != defaultAddr {
		t.Errorf("addr = %q, want %q", c.Server.Addr, defaultAddr)
	}
}

func TestParse_CustomTimeoutAndURL(t *testing.T) {
	y := `
access: {keys: ["k"]}
providers:
  anthropic:
    base_url: "http://localhost:1234"
    version: "2024-01-01"
    timeout: "30s"
    credentials:
      - {type: api_key, key: "k"}
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	a := c.Providers.Anthropic
	if a.Timeout.Std() != 30*time.Second {
		t.Errorf("timeout = %v", a.Timeout.Std())
	}
	if a.BaseURL != "http://localhost:1234" || a.Version != "2024-01-01" {
		t.Errorf("base/version not preserved: %q %q", a.BaseURL, a.Version)
	}
}

func TestParse_Errors(t *testing.T) {
	cases := map[string]string{
		"bad yaml":          `:::not yaml`,
		"unknown field":     "access: {keys: [k]}\nproviders: {anthropic: {credentials: [{type: api_key, key: k}]}}\nbogus: 1",
		"no access keys":    "access: {keys: []}\nproviders: {anthropic: {credentials: [{type: api_key, key: k}]}}",
		"empty access key":  "access: {keys: [\"  \"]}\nproviders: {anthropic: {credentials: [{type: api_key, key: k}]}}",
		"no providers":      "access: {keys: [k]}",
		"bad base_url":      "access: {keys: [k]}\nproviders: {anthropic: {base_url: \"ftp://x\", credentials: [{type: api_key, key: k}]}}",
		"apikey no key":     "access: {keys: [k]}\nproviders: {anthropic: {credentials: [{type: api_key}]}}",
		"oauth no token":    "access: {keys: [k]}\nproviders: {anthropic: {credentials: [{type: oauth}]}}",
		"missing cred type": "access: {keys: [k]}\nproviders: {anthropic: {credentials: [{key: k}]}}",
		"unknown cred type": "access: {keys: [k]}\nproviders: {anthropic: {credentials: [{type: magic, key: k}]}}",
		"bad duration":      "access: {keys: [k]}\nproviders: {anthropic: {timeout: \"notaduration\", credentials: [{type: api_key, key: k}]}}",
		"duration not str":  "access: {keys: [k]}\nproviders: {anthropic: {timeout: 5, credentials: [{type: api_key, key: k}]}}",
	}
	for name, y := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(y)); err == nil {
				t.Fatalf("expected error, got nil")
			}
		})
	}
}

func TestParse_LoggingDefaults(t *testing.T) {
	c, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if c.Logging.Level != defaultLogLevel || c.Logging.Dir != defaultLogDir {
		t.Errorf("logging defaults = %+v", c.Logging)
	}
}

func TestParse_EnvSubstitution(t *testing.T) {
	t.Setenv("CERBER_TEST_KEY", "sk-from-env")
	y := `
access: {keys: ["k"]}
providers:
  anthropic:
    credentials:
      - {type: api_key, key: "${CERBER_TEST_KEY}"}
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Anthropic.Credentials[0].Key != "sk-from-env" {
		t.Errorf("env not substituted: %q", c.Providers.Anthropic.Credentials[0].Key)
	}
}

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	content := "# comment\n\nexport FOO=bar\nQUOTED=\"q v\"\nSINGLE='s'\nPRESET=fromfile\nnoequals\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PRESET", "fromenv") // must not be overwritten
	if err := LoadEnvFile(p); err != nil {
		t.Fatalf("LoadEnvFile: %v", err)
	}
	checks := map[string]string{"FOO": "bar", "QUOTED": "q v", "SINGLE": "s", "PRESET": "fromenv"}
	for k, want := range checks {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	// Missing file is not an error.
	if err := LoadEnvFile(filepath.Join(dir, "nope.env")); err != nil {
		t.Errorf("missing .env should be nil, got %v", err)
	}
}

func TestParse_OpenAIAndGeminiDefaults(t *testing.T) {
	y := `
access: {keys: ["k"]}
providers:
  openai:
    credentials: [{type: api_key, key: "sk-o"}]
  gemini:
    credentials: [{type: api_key, key: "g"}]
  routing:
    - {prefix: "gpt", provider: openai}
    - {prefix: "gemini", provider: gemini}
`
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Anthropic != nil {
		t.Error("anthropic should be nil")
	}
	if c.Providers.OpenAI.BaseURL != defaultOpenAIBase || c.Providers.OpenAI.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("openai defaults = %+v", c.Providers.OpenAI)
	}
	if c.Providers.Gemini.BaseURL != defaultGeminiBase {
		t.Errorf("gemini base = %q", c.Providers.Gemini.BaseURL)
	}
	if c.Providers.Grok != nil {
		t.Error("grok should be nil when omitted")
	}
	if len(c.Providers.Routing) != 2 {
		t.Errorf("routing = %+v", c.Providers.Routing)
	}
}

func TestParse_GrokDefaults(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {grok: {credentials: [{type: api_key, key: x}]}, routing: [{prefix: grok, provider: grok}]}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Grok.BaseURL != defaultGrokBase || c.Providers.Grok.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("grok defaults = %+v", c.Providers.Grok)
	}
}

func TestParse_AntigravityDefaults(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {antigravity: {}, routing: [{prefix: gemini, provider: antigravity}]}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	a := c.Providers.Antigravity
	if a.BaseURL != defaultAntigravityBase || a.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("antigravity defaults = %+v", a)
	}
	if d := DefaultAntigravity(); d.BaseURL != defaultAntigravityBase || d.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("DefaultAntigravity = %+v", d)
	}
}

func TestParse_ArliAIDefaults(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {arliai: {credentials: [{type: api_key, key: x}]}, routing: [{prefix: Qwen, provider: arliai}]}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.ArliAI == nil {
		t.Fatal("arliai should be set")
	}
	if c.Providers.ArliAI.BaseURL != defaultArliAIBase || c.Providers.ArliAI.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("arliai defaults = %+v", c.Providers.ArliAI)
	}
	if c.Providers.ArliAI.Concurrency != defaultArliAIConcurrency {
		t.Errorf("arliai concurrency default = %d, want %d", c.Providers.ArliAI.Concurrency, defaultArliAIConcurrency)
	}
}

func TestParse_ArliAIConcurrency(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {arliai: {concurrency: 6, credentials: [{type: api_key, key: x}]}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.ArliAI.Concurrency != 6 {
		t.Errorf("arliai concurrency = %d, want 6", c.Providers.ArliAI.Concurrency)
	}

	bad := "access: {keys: [k]}\nproviders: {arliai: {concurrency: -1, credentials: [{type: api_key, key: x}]}}"
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("expected error for negative arliai concurrency")
	}
}

func TestParse_ArliAINoCreds(t *testing.T) {
	// ArliAI requires a key: an empty credential list is rejected.
	y := "access: {keys: [k]}\nproviders: {arliai: {credentials: []}}"
	if _, err := Parse([]byte(y)); err == nil {
		t.Fatal("expected error for arliai with no credentials")
	}
}

func TestParse_NVIDIADefaults(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {nvidia: {credentials: [{type: api_key, key: x}]}, routing: [{prefix: nvidia/, provider: nvidia}]}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.NVIDIA == nil {
		t.Fatal("nvidia should be set")
	}
	if c.Providers.NVIDIA.BaseURL != defaultNVIDIABase || c.Providers.NVIDIA.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("nvidia defaults = %+v", c.Providers.NVIDIA)
	}
}

func TestParse_NVIDIAModels(t *testing.T) {
	ok := "access: {keys: [k]}\nproviders: {nvidia: {models: [\"thinkingmachines/inkling-2-*\"], credentials: [{type: api_key, key: x}]}}"
	c, err := Parse([]byte(ok))
	if err != nil || len(c.Providers.NVIDIA.Models) != 1 {
		t.Fatalf("Parse = %v, %+v", err, c.Providers.NVIDIA)
	}
	bad := "access: {keys: [k]}\nproviders: {nvidia: {models: [\"[\"], credentials: [{type: api_key, key: x}]}}"
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("expected error for invalid glob")
	}
}

func TestParse_NVIDIANoCreds(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {nvidia: {credentials: []}}"
	if _, err := Parse([]byte(y)); err == nil {
		t.Fatal("expected error for nvidia with no credentials")
	}
}

func TestParse_PerplexityDefaults(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {perplexity: {credentials: [{type: api_key, key: x}]}, routing: [{prefix: sonar, provider: perplexity}]}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Perplexity == nil {
		t.Fatal("perplexity should be set")
	}
	if c.Providers.Perplexity.BaseURL != defaultPerplexityBase || c.Providers.Perplexity.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("perplexity defaults = %+v", c.Providers.Perplexity)
	}
}

func TestParse_PricingRequestFee(t *testing.T) {
	y := "access: {keys: [k]}\nusage: {pricing: {perplexity-search: {request: 0.005}, sonar: {input: 1, output: 1, request: 0.006}}}\nproviders: {perplexity: {credentials: [{type: api_key, key: x}]}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := c.Usage.Pricing["perplexity-search"]; got != (Price{Request: 0.005}) {
		t.Errorf("perplexity-search price = %+v", got)
	}
	if got := c.Usage.Pricing["sonar"]; got != (Price{Input: 1, Output: 1, Request: 0.006}) {
		t.Errorf("sonar price = %+v", got)
	}
}

func TestParse_ComfyUI(t *testing.T) {
	c, err := Parse([]byte("access: {keys: [k]}\nproviders: {comfyui: {}}"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cu := c.Providers.ComfyUI; cu == nil || cu.BaseURL != defaultComfyUIBase || cu.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("comfyui defaults = %+v", c.Providers.ComfyUI)
	}
	y := "access: {keys: [k]}\nproviders: {comfyui: {base_url: 'http://gpu0:8188', max_wait: 10m, poll_interval: 1s, node: MyNode, n_ctx: 4096, max_tokens: 256, keep_loaded: true}, routing: [{prefix: local-, provider: comfyui}]}"
	if c, err = Parse([]byte(y)); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := ComfyUI{BaseURL: "http://gpu0:8188", Timeout: Duration(defaultProviderWaitNS), MaxWait: Duration(10 * time.Minute),
		PollInterval: Duration(time.Second), Node: "MyNode", NCtx: 4096, MaxTokens: 256, KeepLoaded: true}
	if *c.Providers.ComfyUI != want {
		t.Errorf("comfyui = %+v, want %+v", *c.Providers.ComfyUI, want)
	}
	for _, bad := range []string{
		"access: {keys: [k]}\nproviders: {comfyui: {base_url: 'gpu0:8188'}}",
		"access: {keys: [k]}\nproviders: {comfyui: {n_ctx: -1}}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestParse_PerplexityNoCreds(t *testing.T) {
	// Perplexity requires a key: an empty credential list is rejected.
	y := "access: {keys: [k]}\nproviders: {perplexity: {credentials: []}}"
	if _, err := Parse([]byte(y)); err == nil {
		t.Fatal("expected error for perplexity with no credentials")
	}
}

func TestParse_OllamaDefaultsNoCreds(t *testing.T) {
	// Local ollama needs no key: an empty credential list is valid, and it can
	// be the only configured provider.
	y := "access: {keys: [k]}\nproviders: {ollama: {}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Ollama == nil {
		t.Fatal("ollama should be set")
	}
	if c.Providers.Ollama.BaseURL != defaultOllamaBase || c.Providers.Ollama.Timeout.Std() != defaultProviderWaitNS {
		t.Errorf("ollama defaults = %+v", c.Providers.Ollama)
	}
}

func TestParse_OllamaFallbackBaseURLs(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {ollama: {base_url: \"http://gpu0:11434\", fallback_base_urls: [\"http://xeon:11434\"]}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := c.Providers.Ollama.FallbackBaseURLs; len(got) != 1 || got[0] != "http://xeon:11434" {
		t.Errorf("fallback_base_urls = %v", got)
	}

	bad := "access: {keys: [k]}\nproviders: {ollama: {base_url: \"http://gpu0:11434\", fallback_base_urls: [\"ftp://x\"]}}"
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("expected error for non-http fallback_base_urls")
	}
}

func TestParse_OllamaHostsAndConcurrency(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {ollama: {concurrency: 3, hosts: [{base_url: \"http://gpu0:11434\", concurrency: 2}, {base_url: \"http://xeon:11434\"}]}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Ollama.Concurrency != 3 || len(c.Providers.Ollama.Hosts) != 2 {
		t.Fatalf("parsed ollama = %+v", c.Providers.Ollama)
	}
	for _, bad := range []string{
		"access: {keys: [k]}\nproviders: {ollama: {concurrency: -1}}",
		"access: {keys: [k]}\nproviders: {ollama: {hosts: [{base_url: \"ftp://x\"}]}}",
		"access: {keys: [k]}\nproviders: {ollama: {hosts: [{base_url: \"http://gpu0:11434\", concurrency: -2}]}}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestOllamaResolvedHosts(t *testing.T) {
	tests := []struct {
		name string
		in   Ollama
		want []OllamaHost
	}{
		{
			name: "legacy base+fallback inherit provider cap",
			in:   Ollama{BaseURL: "http://gpu0:11434", FallbackBaseURLs: []string{"http://xeon:11434"}, Concurrency: 2},
			want: []OllamaHost{{"http://gpu0:11434", 2}, {"http://xeon:11434", 2}},
		},
		{
			name: "legacy base only, no cap",
			in:   Ollama{BaseURL: "http://gpu0:11434"},
			want: []OllamaHost{{"http://gpu0:11434", 0}},
		},
		{
			name: "explicit hosts win; per-host cap wins, else provider default",
			in:   Ollama{BaseURL: "http://ignored:11434", Concurrency: 5, Hosts: []OllamaHost{{"http://gpu0:11434", 2}, {"http://xeon:11434", 0}}},
			want: []OllamaHost{{"http://gpu0:11434", 2}, {"http://xeon:11434", 5}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.in.ResolvedHosts()
			if len(got) != len(tt.want) {
				t.Fatalf("hosts = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("host[%d] = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestParse_OllamaRouting(t *testing.T) {
	y := "access: {keys: [k]}\nproviders: {ollama: {base_url: \"http://gpu0:11434\"}, routing: [{prefix: llama, provider: ollama}]}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Providers.Ollama.BaseURL != "http://gpu0:11434" {
		t.Errorf("ollama base = %q", c.Providers.Ollama.BaseURL)
	}
}

func TestParse_ProviderErrors(t *testing.T) {
	cases := map[string]string{
		"openai bad url":      "access: {keys: [k]}\nproviders: {openai: {base_url: \"ftp://x\", credentials: [{type: api_key, key: k}]}}",
		"openai no creds":     "access: {keys: [k]}\nproviders: {openai: {credentials: []}}",
		"openai bad cred":     "access: {keys: [k]}\nproviders: {openai: {credentials: [{type: api_key}]}}",
		"gemini bad url":      "access: {keys: [k]}\nproviders: {gemini: {base_url: \"::\", credentials: [{type: api_key, key: k}]}}",
		"gemini no creds":     "access: {keys: [k]}\nproviders: {gemini: {credentials: []}}",
		"route bad prov":      "access: {keys: [k]}\nproviders: {openai: {credentials: [{type: api_key, key: k}]}, routing: [{prefix: gpt, provider: bogus}]}",
		"route no prefix":     "access: {keys: [k]}\nproviders: {openai: {credentials: [{type: api_key, key: k}]}, routing: [{prefix: \"\", provider: openai}]}",
		"truly no provider":   "access: {keys: [k]}\nproviders: {}",
		"grok no creds":       "access: {keys: [k]}\nproviders: {grok: {credentials: []}}",
		"ollama bad url":      "access: {keys: [k]}\nproviders: {ollama: {base_url: \"ftp://x\"}}",
		"antigravity bad url": "access: {keys: [k]}\nproviders: {antigravity: {base_url: \"nope\"}}",
	}
	for name, y := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(y)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestDefaultAnthropic(t *testing.T) {
	a := DefaultAnthropic()
	if a.BaseURL != defaultAnthropicBase || a.Version != defaultAnthropicVer || a.Timeout.Std() != defaultAnthropicWaitNS {
		t.Errorf("DefaultAnthropic = %+v", a)
	}
	if len(a.Credentials) != 0 {
		t.Errorf("expected no credentials, got %d", len(a.Credentials))
	}
}

func TestParse_NilAnthropicWithOtherProvider(t *testing.T) {
	// anthropic omitted, openai present -> valid (anthropic may be filled from auth_dir at runtime)
	y := "access: {keys: [k]}\nproviders: {openai: {credentials: [{type: api_key, key: k}]}}"
	if _, err := Parse([]byte(y)); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
}

func TestParse_TLSDefaults(t *testing.T) {
	y := "access: {keys: [k]}\ntls: {enabled: true, use_doh: true}\nproviders: {anthropic: {credentials: [{type: api_key, key: k}]}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !c.TLS.Enabled || c.TLS.Addr != ":443" || c.TLS.CertDir != "./certs" ||
		len(c.TLS.Hosts) != 1 || c.TLS.Hosts[0] != "api.anthropic.com" || !c.TLS.UseDoH {
		t.Errorf("tls defaults = %+v", c.TLS)
	}
	// disabled -> no defaults applied
	c2, _ := Parse([]byte("access: {keys: [k]}\nproviders: {anthropic: {credentials: [{type: api_key, key: k}]}}"))
	if c2.TLS.Enabled || c2.TLS.Addr != "" {
		t.Errorf("tls should stay zero when disabled: %+v", c2.TLS)
	}
}

func TestLoad_FileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestParse_PricingCacheRates(t *testing.T) {
	y := "access: {keys: [k]}\nusage: {pricing: {claude-opus-5-5: {input: 5, output: 25, cache_read: 0.2, cache_write: 6.25}, claude-x: {input: 1, output: 2}}}\nproviders: {perplexity: {credentials: [{type: api_key, key: x}]}}"
	c, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := c.Usage.Pricing["claude-opus-5-5"]; got != (Price{Input: 5, Output: 25, CacheRead: 0.2, CacheWrite: 6.25}) {
		t.Errorf("opus price = %+v", got)
	}
	if got := c.Usage.Pricing["claude-x"]; got.CacheRead != 0 || got.CacheWrite != 0 {
		t.Errorf("unset cache rates must stay zero (default multipliers): %+v", got)
	}
}

func TestParse_BlockedModels(t *testing.T) {
	c, err := Parse([]byte(validYAML + "blocked_models:\n  - claude-haiku-4-5\n  - \"claude-opus-*\"\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(c.BlockedModels) != 2 || c.BlockedModels[1] != "claude-opus-*" {
		t.Errorf("BlockedModels = %v", c.BlockedModels)
	}
	for _, bad := range []string{"\"\"", "\"a b\""} {
		if _, err := Parse([]byte(validYAML + "blocked_models:\n  - " + bad + "\n")); err == nil {
			t.Errorf("blocked_models entry %s must be rejected", bad)
		}
	}
}
