// Package config loads and validates cerber's configuration from a YAML file.
// It performs no network access: the config file is the single source of truth
// for which hosts cerber may talk to (see CLAUDE.md, AUDIT.md).
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/tggo/cerber/internal/compat"
	"github.com/tggo/cerber/internal/modelblock"
)

// Config is the top-level cerber configuration.
type Config struct {
	Server    Server    `yaml:"server"`
	Access    Access    `yaml:"access"`
	Logging   Logging   `yaml:"logging"`
	TLS       TLS       `yaml:"tls"`
	Usage     Usage     `yaml:"usage"`
	AuthDir   string    `yaml:"auth_dir"` // dir for OAuth tokens written by --claude-login
	Providers Providers `yaml:"providers"`
	// BlockedModels is the global model blocklist seed: exact ids or "*" globs no
	// caller may use. The operator can add more at runtime (persisted separately);
	// entries listed here are shown as non-removable.
	BlockedModels []string `yaml:"blocked_models"`
}

// Usage configures usage persistence and per-model pricing (for cost reporting).
type Usage struct {
	File      string           `yaml:"file"`       // where to persist aggregates (empty = in-memory only)
	Pricing   map[string]Price `yaml:"pricing"`    // model -> cost per 1M tokens + per-request fee
	RecentLog int              `yaml:"recent_log"` // # of recent per-request events kept in memory (0 = default 1000)
}

// Price is per-model cost: Input/Output per 1,000,000 tokens, Request a flat
// fee per successful request (e.g. a web-search charge). A cost the upstream
// reports itself (Perplexity's usage.cost) takes precedence over all three.
type Price struct {
	Input   float64 `yaml:"input"`
	Output  float64 `yaml:"output"`
	Request float64 `yaml:"request"`
	// CacheRead/CacheWrite price prompt-cache tokens per 1,000,000. Zero means
	// the default multiplier of Input (0.1x read, 1.25x write).
	CacheRead  float64 `yaml:"cache_read"`
	CacheWrite float64 `yaml:"cache_write"`
}

// Server holds HTTP listener settings.
type Server struct {
	Addr string `yaml:"addr"`
	// Compat is the default request-compatibility mode for /v1/chat/completions:
	// "auto" (fix what is deterministically known wrong), "raw" (forward the body
	// untouched) or "force" (also drop parameters the target does not accept).
	// Empty means "auto". Clients override it per request with X-Cerber-Compat.
	Compat string `yaml:"compat"`
}

// Logging configures the zap logger.
type Logging struct {
	Level string `yaml:"level"` // debug|info|warn|error
	Dir   string `yaml:"dir"`   // log directory; dated files ./logs/<date>.log
}

// TLS configures the HTTPS impersonation listener. DOCKER ONLY: trusting the CA
// and redirecting api.anthropic.com via /etc/hosts on a real machine would
// hijack all Anthropic traffic. With this, Claude Code (no ANTHROPIC_BASE_URL)
// believes it talks to api.anthropic.com and enables 1M context + tool-search.
type TLS struct {
	Enabled bool     `yaml:"enabled"`
	Addr    string   `yaml:"addr"`     // HTTPS listen address (e.g. ":443")
	CertDir string   `yaml:"cert_dir"` // dir holding cert.pem/key.pem/ca.pem
	Hosts   []string `yaml:"hosts"`    // hostnames to impersonate (cert SANs)
	UseDoH  bool     `yaml:"use_doh"`  // resolve upstream via DoH (bypass /etc/hosts)
}

// Access controls who may call cerber. Keys are the API keys clients present.
// AllowLocalhost, when true, accepts any (or no) key from loopback addresses
// (127.0.0.1/::1) — convenient for local single-user setups; remote clients still
// need a valid key.
type Access struct {
	Keys           []string `yaml:"keys"`
	AllowLocalhost bool     `yaml:"allow_localhost"`
	ManagementKey  string   `yaml:"management_key"` // if set, /admin/* requires this key (not client keys)
	KeysFile       string   `yaml:"keys_file"`      // persisted store of dashboard-managed client keys
	// DefaultKeyLimits is applied to newly-created dashboard keys when no explicit
	// limits are given. A zero value means new keys are unlimited. Existing keys
	// keep their own limits (edit via POST /admin/keys/{name}/limits).
	DefaultKeyLimits KeyLimits `yaml:"default_key_limits"`
}

// KeyLimits mirrors access.Limits in config form: a rolling cost budget plus
// rolling request/token rate limits applied per managed client key.
type KeyLimits struct {
	MaxCostUSD   float64 `yaml:"max_cost_usd"`
	BudgetPeriod string  `yaml:"budget_period"` // minute|hour|day|week|month (default month)
	MaxRequests  int64   `yaml:"max_requests"`
	MaxTokens    int64   `yaml:"max_tokens"`
	RatePeriod   string  `yaml:"rate_period"` // minute|hour|day|week|month (default minute)
}

// validKeyPeriod reports whether p is a recognised limit window (empty is valid
// and takes the documented default).
func validKeyPeriod(p string) bool {
	switch p {
	case "", "minute", "hour", "day", "week", "month":
		return true
	default:
		return false
	}
}

// Providers groups upstream provider configuration. Only configured providers
// are reachable; a nil entry means the provider is disabled. Routing maps model
// name prefixes to a provider on the OpenAI-compatible endpoint.
type Providers struct {
	Anthropic *Anthropic `yaml:"anthropic"`
	OpenAI    *OpenAI    `yaml:"openai"`
	Gemini    *Gemini    `yaml:"gemini"`
	// Antigravity serves gemini* from a Google (Antigravity/agy) subscription via
	// OAuth tokens written by --agy-login to auth_dir/antigravity. When it has
	// credentials, gemini* routes here first and falls back to Gemini (API keys).
	Antigravity *Antigravity `yaml:"antigravity"`
	Grok        *Grok        `yaml:"grok"`
	ArliAI      *ArliAI      `yaml:"arliai"`
	NVIDIA      *NVIDIA      `yaml:"nvidia"`
	Perplexity  *Perplexity  `yaml:"perplexity"`
	ComfyUI     *ComfyUI     `yaml:"comfyui"`
	Ollama      *Ollama      `yaml:"ollama"`
	Routing     []Route      `yaml:"routing"`
	Fallbacks   []Fallback   `yaml:"fallbacks"` // cross-provider/model fallback chains (OpenAI endpoint)
	Strategy    string       `yaml:"strategy"`  // credential selection: "round-robin" (default) | "fill-first"
	// ModelAliases maps a stable client-facing model name to the canonical model
	// a provider actually serves (e.g. "opus" -> "claude-opus-4-20250514"). The
	// alias is resolved before routing and before the request reaches upstream.
	ModelAliases map[string]string `yaml:"model_aliases"`
}

// Route maps a model-name prefix to a provider name
// (anthropic|openai|gemini|antigravity|grok|arliai|nvidia|perplexity|comfyui|ollama).
type Route struct {
	Prefix   string `yaml:"prefix"`
	Provider string `yaml:"provider"`
}

// Fallback declares a cross-provider/model fallback chain for the
// OpenAI-compatible endpoint: when a request whose model matches Model (exact or
// prefix) fails with a retryable error, cerber retries it against each model in
// To (in order). Each target is a model name, routed like any other model.
type Fallback struct {
	Model string   `yaml:"model"`
	To    []string `yaml:"to"`
}

// Anthropic configures the Anthropic upstream.
type Anthropic struct {
	BaseURL string `yaml:"base_url"`
	Version string `yaml:"version"`
	// Timeout bounds upstream SILENCE, not total request time: it is the wait for
	// the first response byte (ResponseHeaderTimeout) and the mid-stream idle-read
	// timeout. A live stream that keeps sending bytes runs unbounded, so long LLM
	// responses are never cut. 0 → default (1800s); this field carries the same
	// meaning for every provider below.
	Timeout     Duration        `yaml:"timeout"`
	Credentials []Credential    `yaml:"credentials"`
	Cache       *AnthropicCache `yaml:"cache"` // automatic prompt-cache breakpoint injection (opt-in)
}

// AnthropicCache configures automatic Anthropic prompt-cache breakpoint
// (`cache_control`) injection on the native /v1/messages path. It is a pure
// passthrough unless auto_inject is true. cerber never fetches or executes
// anything for this — it only rewrites the outbound request body.
type AnthropicCache struct {
	AutoInject bool   `yaml:"auto_inject"`
	Strategy   string `yaml:"strategy"`   // conservative|moderate|aggressive (default moderate)
	MinTokens  int    `yaml:"min_tokens"` // est-token floor a prefix must reach (default 1024)
}

// OpenAI configures the OpenAI (OpenAI-compatible) upstream.
type OpenAI struct {
	BaseURL     string       `yaml:"base_url"`
	Timeout     Duration     `yaml:"timeout"`
	Credentials []Credential `yaml:"credentials"`
}

// Gemini configures the Google Generative Language (Gemini) upstream.
type Gemini struct {
	BaseURL     string       `yaml:"base_url"`
	Timeout     Duration     `yaml:"timeout"`
	Credentials []Credential `yaml:"credentials"`
}

// Antigravity configures the Google Cloud Code (v1internal) upstream used by the
// Antigravity IDE/CLI. Credentials are OAuth-only and live in
// auth_dir/antigravity (see --agy-login); the OAuth client comes from the
// AGY_CLIENT_ID / AGY_CLIENT_SECRET env vars.
type Antigravity struct {
	BaseURL string   `yaml:"base_url"`
	Timeout Duration `yaml:"timeout"`
	// Models are path.Match globs of the models allowed through the
	// subscription (default DefaultAntigravityModels). Every other model,
	// gemini* included, stays on the Gemini API keys.
	Models []string `yaml:"models"`
}

// DefaultAntigravityModels is the allow-list used when providers.antigravity.models is empty.
var DefaultAntigravityModels = []string{"gemini-4-*-medium"}

// Grok configures the xAI (Grok) upstream, which is OpenAI-compatible.
type Grok struct {
	BaseURL     string       `yaml:"base_url"`
	Timeout     Duration     `yaml:"timeout"`
	Credentials []Credential `yaml:"credentials"`
}

// ArliAI configures the ArliAI upstream (https://www.arliai.com), which is
// OpenAI-compatible; models (e.g. Qwen3.5-27B-Derestricted) are discovered via
// /v1/models and routed by name.
type ArliAI struct {
	BaseURL     string       `yaml:"base_url"`
	Timeout     Duration     `yaml:"timeout"`
	Credentials []Credential `yaml:"credentials"`
	// Concurrency caps simultaneous in-flight requests to ArliAI to match the
	// plan's allowed concurrent streams (default 1; raise when more are bought).
	// Requests beyond the cap queue until an in-flight one releases its slot.
	Concurrency int `yaml:"concurrency"`
}

// NVIDIA configures the NVIDIA API Catalog upstream (build.nvidia.com, served at
// integrate.api.nvidia.com), which is OpenAI-compatible. Model ids carry a
// vendor prefix (e.g. nvidia/nemotron-3-ultra-550b-a55b); they are discovered via
// /v1/models and routed by exact name.
type NVIDIA struct {
	BaseURL     string       `yaml:"base_url"`
	Timeout     Duration     `yaml:"timeout"`
	Credentials []Credential `yaml:"credentials"`
	// Models are path.Match globs of the catalog models cerber advertises and
	// routes (empty = everything the catalog lists, including embedding, guard
	// and retired models). Use it to keep only the wanted (e.g. free chat) ones.
	Models []string `yaml:"models"`
}

// Perplexity configures the Perplexity upstream (https://api.perplexity.ai).
// Sonar models (sonar*) are served on /chat/completions (no /v1 prefix) and
// routed by the built-in sonar* prefix; Agent API models (openai/gpt-5, …) are
// discovered via /v1/models and served on /v1/responses. The raw web-search
// API backs cerber's /v1/search.
type Perplexity struct {
	BaseURL     string       `yaml:"base_url"`
	Timeout     Duration     `yaml:"timeout"`
	Credentials []Credential `yaml:"credentials"`
}

// ComfyUI configures chat through a GGUF model running inside ComfyUI, via the
// CerberLLMChat custom node (github.com/tggo/comfyui-cerber-llm). Models are
// listed from the node and routed as comfyui-<model>. Slow (the model loads
// per request) but shares the GPU with image workflows instead of competing
// for VRAM. ComfyUI's API has no auth, so there are no credentials.
type ComfyUI struct {
	BaseURL      string   `yaml:"base_url"`
	Timeout      Duration `yaml:"timeout"`       // upstream silence per HTTP call (0 = default)
	MaxWait      Duration `yaml:"max_wait"`      // give up on a queued/running prompt after this (0 = 30m)
	PollInterval Duration `yaml:"poll_interval"` // how often /history is polled (0 = 500ms)
	Node         string   `yaml:"node"`          // custom node class (default CerberLLMChat)
	NCtx         int      `yaml:"n_ctx"`         // context window (0 = 8192)
	MaxTokens    int      `yaml:"max_tokens"`    // output cap when a request sets none (0 = 1024)
	KeepLoaded   bool     `yaml:"keep_loaded"`   // keep the model in VRAM between requests
}

// Ollama configures a local ollama/vLLM upstream, which is OpenAI-compatible.
// These run on the LAN (e.g. a GPU box) and usually need no API key, so
// credentials are optional — main injects a dummy key when none are configured.
type Ollama struct {
	BaseURL       string       `yaml:"base_url"`
	Timeout       Duration     `yaml:"timeout"`
	ProbeInterval Duration     `yaml:"probe_interval"` // liveness + model-discovery poll (0 = default)
	Credentials   []Credential `yaml:"credentials"`
	// FallbackBaseURLs are extra ollama hosts tried (in order) when base_url is
	// unreachable or 5xx — host-level failover, e.g. a CPU box backing up the GPU
	// one for embeddings. Same model names must be pulled on each host.
	FallbackBaseURLs []string `yaml:"fallback_base_urls"`
	// Concurrency is the default per-host in-flight cap applied to base_url and
	// each fallback host (0 = unlimited). A single local box (esp. one GPU) can
	// only serve a few embedding/chat requests at once; capping here makes a burst
	// queue instead of overloading the box into 5xx/timeout. Overridden per host
	// by Hosts[].Concurrency.
	Concurrency int `yaml:"concurrency"`
	// Hosts lists ollama upstreams explicitly, each with its own concurrency cap —
	// for boxes of differing capacity (a GPU box cap 2, a CPU box cap 1). When set
	// it takes precedence over base_url + fallback_base_urls: the first entry is
	// primary, the rest are ordered failover targets.
	Hosts []OllamaHost `yaml:"hosts"`
}

// OllamaHost is one ollama/vLLM upstream with an optional per-host concurrency
// cap. Capacity is per box, so the cap is per host, not per provider.
type OllamaHost struct {
	BaseURL     string `yaml:"base_url"`
	Concurrency int    `yaml:"concurrency"` // max in-flight to THIS host; 0 = provider default (Ollama.Concurrency)
}

// ResolvedHosts returns the ordered upstreams (primary first) with per-host
// concurrency caps, unifying the explicit Hosts form with the legacy
// base_url + fallback_base_urls form. A host's own Concurrency wins; when 0 it
// inherits the provider-level Ollama.Concurrency (which may itself be 0 =
// unlimited). Always returns at least one host.
func (o *Ollama) ResolvedHosts() []OllamaHost {
	capOr := func(hostCap int) int {
		if hostCap > 0 {
			return hostCap
		}
		return o.Concurrency
	}
	if len(o.Hosts) > 0 {
		out := make([]OllamaHost, 0, len(o.Hosts))
		for _, h := range o.Hosts {
			out = append(out, OllamaHost{BaseURL: h.BaseURL, Concurrency: capOr(h.Concurrency)})
		}
		return out
	}
	out := []OllamaHost{{BaseURL: o.BaseURL, Concurrency: o.Concurrency}}
	for _, u := range o.FallbackBaseURLs {
		out = append(out, OllamaHost{BaseURL: u, Concurrency: o.Concurrency})
	}
	return out
}

// CredentialType enumerates the supported Anthropic auth mechanisms.
type CredentialType string

const (
	// CredentialAPIKey authenticates with an x-api-key header.
	CredentialAPIKey CredentialType = "api_key"
	// CredentialOAuth authenticates with a Claude Code OAuth bearer token.
	CredentialOAuth CredentialType = "oauth"
)

// Credential is a single upstream account credential. Secrets here are only
// ever applied as outbound auth headers to the owning provider; never logged.
type Credential struct {
	Type         CredentialType `yaml:"type"`
	Name         string         `yaml:"name"`
	Key          string         `yaml:"key"`           // api_key
	AccessToken  string         `yaml:"access_token"`  // oauth
	RefreshToken string         `yaml:"refresh_token"` // oauth
	ExpiresAt    time.Time      `yaml:"expires_at"`    // oauth (optional)
	ProjectID    string         `yaml:"project_id"`    // oauth, Antigravity only: Cloud Code project (not secret)
}

// Defaults applied when the file omits a value.
const (
	defaultAddr          = ":8080"
	defaultLogLevel      = "info"
	defaultLogDir        = "./logs"
	defaultAuthDir       = "./auths"
	defaultUsageFile     = "./data/usage.json"
	defaultKeysFile      = "./data/keys.json"
	defaultAnthropicBase = "https://api.anthropic.com"
	defaultAnthropicVer  = "2023-06-01"
	// defaultAnthropicWaitNS / defaultProviderWaitNS bound upstream SILENCE, not
	// total request time: they set the transport's ResponseHeaderTimeout (wait for
	// the first response byte) and the mid-stream idle-read timeout. A live stream
	// that keeps sending bytes runs unbounded, so long LLM responses are never cut.
	// Generous (30m) so even a slow non-stream generation, whose first byte only
	// arrives once the whole answer is ready, still passes; a truly dead upstream
	// is still dropped.
	defaultAnthropicWaitNS = 1800 * time.Second
	defaultOpenAIBase      = "https://api.openai.com"
	defaultGeminiBase      = "https://generativelanguage.googleapis.com"
	defaultAntigravityBase = "https://daily-cloudcode-pa.googleapis.com"
	defaultGrokBase        = "https://api.x.ai"
	defaultArliAIBase      = "https://api.arliai.com"
	defaultNVIDIABase      = "https://integrate.api.nvidia.com"
	defaultPerplexityBase  = "https://api.perplexity.ai"
	defaultComfyUIBase     = "http://localhost:8188"
	// defaultArliAIConcurrency matches the entry ArliAI plan: one concurrent
	// stream. Raise via providers.arliai.concurrency when more are purchased.
	defaultArliAIConcurrency = 1
	defaultOllamaBase        = "http://localhost:11434"
	defaultOllamaProbeNS     = 30 * time.Second
	defaultProviderWaitNS    = 1800 * time.Second
	// Prompt-cache injection defaults (providers.anthropic.cache).
	defaultCacheStrategy  = "moderate"
	defaultCacheMinTokens = 1024
)

// DefaultAnthropic returns an Anthropic provider config with defaults applied and
// no credentials. Used when the config omits the anthropic block but OAuth tokens
// are present on disk (auth_dir).
func DefaultAnthropic() *Anthropic {
	return &Anthropic{
		BaseURL: defaultAnthropicBase,
		Version: defaultAnthropicVer,
		Timeout: Duration(defaultAnthropicWaitNS),
	}
}

// DefaultGrok returns a Grok provider config with defaults and no credentials.
// Used when the config omits the grok block but xAI OAuth tokens are present on
// disk (auth_dir/xai).
// DefaultAntigravity returns the Antigravity block used when tokens exist in
// auth_dir/antigravity but the config has no providers.antigravity entry.
func DefaultAntigravity() *Antigravity {
	return &Antigravity{BaseURL: defaultAntigravityBase, Timeout: Duration(defaultProviderWaitNS), Models: DefaultAntigravityModels}
}

func DefaultGrok() *Grok {
	return &Grok{BaseURL: defaultGrokBase, Timeout: Duration(defaultProviderWaitNS)}
}

// Load reads, parses, defaults and validates the config at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(data)
}

// Parse decodes config from raw YAML bytes, applying defaults and validating.
// ${VAR} / $VAR references in the YAML are expanded from the process environment
// (load a .env first with LoadEnvFile) so secrets can live outside the file.
func Parse(data []byte) (*Config, error) {
	expanded := os.Expand(string(data), os.Getenv)
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Server.Addr == "" {
		c.Server.Addr = defaultAddr
	}
	if c.Server.Compat == "" {
		c.Server.Compat = string(compat.DefaultMode)
	}
	if c.Logging.Level == "" {
		c.Logging.Level = defaultLogLevel
	}
	if c.Logging.Dir == "" {
		c.Logging.Dir = defaultLogDir
	}
	if c.AuthDir == "" {
		c.AuthDir = defaultAuthDir
	}
	if c.Usage.File == "" {
		c.Usage.File = defaultUsageFile
	}
	if c.Access.KeysFile == "" {
		c.Access.KeysFile = defaultKeysFile
	}
	if c.TLS.Enabled {
		if c.TLS.Addr == "" {
			c.TLS.Addr = ":443"
		}
		if c.TLS.CertDir == "" {
			c.TLS.CertDir = "./certs"
		}
		if len(c.TLS.Hosts) == 0 {
			c.TLS.Hosts = []string{"api.anthropic.com"}
		}
	}
	if a := c.Providers.Anthropic; a != nil {
		if a.BaseURL == "" {
			a.BaseURL = defaultAnthropicBase
		}
		if a.Version == "" {
			a.Version = defaultAnthropicVer
		}
		if a.Timeout == 0 {
			a.Timeout = Duration(defaultAnthropicWaitNS)
		}
		if a.Cache != nil && a.Cache.AutoInject {
			if a.Cache.Strategy == "" {
				a.Cache.Strategy = defaultCacheStrategy
			}
			if a.Cache.MinTokens == 0 {
				a.Cache.MinTokens = defaultCacheMinTokens
			}
		}
	}
	if o := c.Providers.OpenAI; o != nil {
		if o.BaseURL == "" {
			o.BaseURL = defaultOpenAIBase
		}
		if o.Timeout == 0 {
			o.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if g := c.Providers.Gemini; g != nil {
		if g.BaseURL == "" {
			g.BaseURL = defaultGeminiBase
		}
		if g.Timeout == 0 {
			g.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if a := c.Providers.Antigravity; a != nil {
		if a.BaseURL == "" {
			a.BaseURL = defaultAntigravityBase
		}
		if len(a.Models) == 0 {
			a.Models = DefaultAntigravityModels
		}
		if a.Timeout == 0 {
			a.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if g := c.Providers.Grok; g != nil {
		if g.BaseURL == "" {
			g.BaseURL = defaultGrokBase
		}
		if g.Timeout == 0 {
			g.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if a := c.Providers.ArliAI; a != nil {
		if a.BaseURL == "" {
			a.BaseURL = defaultArliAIBase
		}
		if a.Timeout == 0 {
			a.Timeout = Duration(defaultProviderWaitNS)
		}
		if a.Concurrency == 0 {
			a.Concurrency = defaultArliAIConcurrency
		}
	}
	if n := c.Providers.NVIDIA; n != nil {
		if n.BaseURL == "" {
			n.BaseURL = defaultNVIDIABase
		}
		if n.Timeout == 0 {
			n.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if px := c.Providers.Perplexity; px != nil {
		if px.BaseURL == "" {
			px.BaseURL = defaultPerplexityBase
		}
		if px.Timeout == 0 {
			px.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if cu := c.Providers.ComfyUI; cu != nil {
		if cu.BaseURL == "" {
			cu.BaseURL = defaultComfyUIBase
		}
		if cu.Timeout == 0 {
			cu.Timeout = Duration(defaultProviderWaitNS)
		}
	}
	if o := c.Providers.Ollama; o != nil {
		if o.BaseURL == "" {
			o.BaseURL = defaultOllamaBase
		}
		if o.Timeout == 0 {
			o.Timeout = Duration(defaultProviderWaitNS)
		}
		if o.ProbeInterval == 0 {
			o.ProbeInterval = Duration(defaultOllamaProbeNS)
		}
	}
}

// Validate reports the first configuration error found.
func (c *Config) Validate() error {
	if _, err := compat.ParseMode(c.Server.Compat, compat.DefaultMode); err != nil {
		return fmt.Errorf("config: server.compat: %w", err)
	}
	if len(c.Access.Keys) == 0 && !c.Access.AllowLocalhost {
		return fmt.Errorf("config: access.keys must list at least one client key (or set access.allow_localhost: true)")
	}
	for i, k := range c.Access.Keys {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("config: access.keys[%d] is empty", i)
		}
	}
	if l := c.Access.DefaultKeyLimits; !validKeyPeriod(l.BudgetPeriod) || !validKeyPeriod(l.RatePeriod) {
		return fmt.Errorf("config: access.default_key_limits period must be minute|hour|day|week|month")
	}
	for i, m := range c.BlockedModels {
		if _, err := modelblock.Normalize(m); err != nil {
			return fmt.Errorf("config: blocked_models[%d] %q: %w", i, m, err)
		}
	}
	p := c.Providers
	if p.Anthropic == nil && p.OpenAI == nil && p.Gemini == nil && p.Antigravity == nil && p.Grok == nil && p.ArliAI == nil && p.NVIDIA == nil && p.Perplexity == nil && p.ComfyUI == nil && p.Ollama == nil {
		return fmt.Errorf("config: no providers configured")
	}
	if p.Anthropic != nil {
		// Anthropic credentials may be empty here: --claude-login writes OAuth
		// tokens to auth_dir which are merged in at startup. main enforces a
		// non-empty merged set.
		if err := validateCreds("anthropic", p.Anthropic.BaseURL, p.Anthropic.Credentials, false); err != nil {
			return err
		}
		if ch := p.Anthropic.Cache; ch != nil {
			switch ch.Strategy {
			case "", "conservative", "moderate", "aggressive":
			default:
				return fmt.Errorf("config: providers.anthropic.cache.strategy %q is not conservative|moderate|aggressive", ch.Strategy)
			}
			if ch.MinTokens < 0 {
				return fmt.Errorf("config: providers.anthropic.cache.min_tokens must be >= 0, got %d", ch.MinTokens)
			}
		}
	}
	if p.OpenAI != nil {
		if err := validateCreds("openai", p.OpenAI.BaseURL, p.OpenAI.Credentials, true); err != nil {
			return err
		}
	}
	if p.Gemini != nil {
		if err := validateCreds("gemini", p.Gemini.BaseURL, p.Gemini.Credentials, true); err != nil {
			return err
		}
	}
	if a := p.Antigravity; a != nil {
		if u, err := url.Parse(a.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("config: providers.antigravity.base_url %q is not an absolute URL", a.BaseURL)
		}
		for i, m := range a.Models {
			if _, err := path.Match(m, ""); err != nil || m == "" {
				return fmt.Errorf("config: providers.antigravity.models[%d] %q is not a valid glob", i, m)
			}
		}
	}
	if p.Grok != nil {
		if err := validateCreds("grok", p.Grok.BaseURL, p.Grok.Credentials, true); err != nil {
			return err
		}
	}
	if p.ArliAI != nil {
		if err := validateCreds("arliai", p.ArliAI.BaseURL, p.ArliAI.Credentials, true); err != nil {
			return err
		}
		if p.ArliAI.Concurrency < 0 {
			return fmt.Errorf("config: providers.arliai.concurrency must be >= 0 (0 = default 1), got %d", p.ArliAI.Concurrency)
		}
	}
	if p.NVIDIA != nil {
		if err := validateCreds("nvidia", p.NVIDIA.BaseURL, p.NVIDIA.Credentials, true); err != nil {
			return err
		}
		for i, m := range p.NVIDIA.Models {
			if _, err := path.Match(m, ""); err != nil {
				return fmt.Errorf("config: providers.nvidia.models[%d] %q is not a valid glob", i, m)
			}
		}
	}
	if p.Perplexity != nil {
		if err := validateCreds("perplexity", p.Perplexity.BaseURL, p.Perplexity.Credentials, true); err != nil {
			return err
		}
	}
	if cu := p.ComfyUI; cu != nil {
		if err := validateCreds("comfyui", cu.BaseURL, nil, false); err != nil {
			return err
		}
		if cu.NCtx < 0 || cu.MaxTokens < 0 {
			return fmt.Errorf("config: providers.comfyui.n_ctx and max_tokens must be >= 0")
		}
	}
	if p.Ollama != nil {
		// Local ollama/vLLM needs no key: credentials are optional.
		if err := validateCreds("ollama", p.Ollama.BaseURL, p.Ollama.Credentials, false); err != nil {
			return err
		}
		for i, u := range p.Ollama.FallbackBaseURLs {
			if parsed, err := url.Parse(u); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				return fmt.Errorf("config: providers.ollama.fallback_base_urls[%d] must be an http(s) URL, got %q", i, u)
			}
		}
		if p.Ollama.Concurrency < 0 {
			return fmt.Errorf("config: providers.ollama.concurrency must be >= 0 (0 = unlimited), got %d", p.Ollama.Concurrency)
		}
		for i, h := range p.Ollama.Hosts {
			if parsed, err := url.Parse(h.BaseURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return fmt.Errorf("config: providers.ollama.hosts[%d].base_url must be an http(s) URL, got %q", i, h.BaseURL)
			}
			if h.Concurrency < 0 {
				return fmt.Errorf("config: providers.ollama.hosts[%d].concurrency must be >= 0 (0 = provider default), got %d", i, h.Concurrency)
			}
		}
	}
	switch p.Strategy {
	case "", "round-robin", "fill-first":
	default:
		return fmt.Errorf("config: providers.strategy %q is not round-robin|fill-first", p.Strategy)
	}
	for i, r := range p.Routing {
		switch r.Provider {
		case "anthropic", "openai", "gemini", "antigravity", "grok", "arliai", "nvidia", "perplexity", "comfyui", "ollama":
		default:
			return fmt.Errorf("config: providers.routing[%d].provider %q is not anthropic|openai|gemini|antigravity|grok|arliai|nvidia|perplexity|comfyui|ollama", i, r.Provider)
		}
		if strings.TrimSpace(r.Prefix) == "" {
			return fmt.Errorf("config: providers.routing[%d].prefix is empty", i)
		}
	}
	for alias, canon := range p.ModelAliases {
		if strings.TrimSpace(alias) == "" || strings.TrimSpace(canon) == "" {
			return fmt.Errorf("config: providers.model_aliases has an empty alias or target")
		}
	}
	for i, f := range p.Fallbacks {
		if strings.TrimSpace(f.Model) == "" {
			return fmt.Errorf("config: providers.fallbacks[%d].model is empty", i)
		}
		if len(f.To) == 0 {
			return fmt.Errorf("config: providers.fallbacks[%d].to is empty", i)
		}
		for j, t := range f.To {
			if strings.TrimSpace(t) == "" {
				return fmt.Errorf("config: providers.fallbacks[%d].to[%d] is empty", i, j)
			}
		}
	}
	return nil
}

// validateCreds checks a provider's base URL and credentials. If requireCred is
// false, an empty credential list is allowed (credentials may come from disk).
func validateCreds(name, baseURL string, creds []Credential, requireCred bool) error {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("config: providers.%s.base_url must be an http(s) URL, got %q", name, baseURL)
	}
	if requireCred && len(creds) == 0 {
		return fmt.Errorf("config: providers.%s.credentials must list at least one credential", name)
	}
	for i := range creds {
		if err := creds[i].validate(); err != nil {
			return fmt.Errorf("config: providers.%s.credentials[%d]: %w", name, i, err)
		}
	}
	return nil
}

func (c *Credential) validate() error {
	switch c.Type {
	case CredentialAPIKey:
		if strings.TrimSpace(c.Key) == "" {
			return fmt.Errorf("api_key credential requires a non-empty key")
		}
	case CredentialOAuth:
		if strings.TrimSpace(c.AccessToken) == "" {
			return fmt.Errorf("oauth credential requires a non-empty access_token")
		}
	case "":
		return fmt.Errorf("missing type (want %q or %q)", CredentialAPIKey, CredentialOAuth)
	default:
		return fmt.Errorf("unknown type %q", c.Type)
	}
	return nil
}

// LoadEnvFile loads KEY=VALUE pairs from a .env file into the process
// environment. Existing environment variables are not overwritten (real env
// wins). A missing file is not an error. Blank lines and # comments are ignored;
// surrounding single or double quotes around a value are stripped.
func LoadEnvFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read env file: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, val); err != nil {
				return fmt.Errorf("set env %q: %w", key, err)
			}
		}
	}
	return nil
}

// Duration is a time.Duration that unmarshals from a YAML string like "120s".
type Duration time.Duration

// UnmarshalYAML parses a Go duration string.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return fmt.Errorf("duration must be a string like \"120s\": %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// Std returns the standard library duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }
