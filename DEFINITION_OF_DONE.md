# Definition of Done — living spec of cerber

This is a **point-in-time snapshot** of how cerber is supposed to behave *right now*.
It is the source of truth for "is it working correctly?".

**Rule:** every change that adds or alters observable behaviour MUST add or update its
entry here, **in the same commit** as the code. One entry per feature:
- **What** — one line: the feature / behaviour.
- **DoD** — observable acceptance criteria (what a human/QA can check), not impl detail.
- **Verified** — how it was confirmed (measurement) + date; "—" if not yet verified.

Keep entries terse. When behaviour changes, edit the entry (don't append a second one).
**Never invent a DoD.** If acceptance criteria aren't clear, ASK and record the answer.

---

## Build & quality gates
**What:** the project builds and meets its own quality bars.
**DoD:**
- `make build` produces `bin/cerber`.
- `make test` passes with total coverage **≥ 85%** (excluding `cmd/`).
- `make lint` (gofmt + go vet) is clean.
- `make mocks` regenerates all mocks via mockery; no hand-written mocks exist.
**Verified:** scaffold builds, coverage gate green at 100% — 2026-06-07.

## Config — YAML load & validation
**What:** cerber loads a YAML config (server addr, client access keys, Anthropic provider + credentials) with defaults and strict validation.
**DoD:**
- Missing file or malformed YAML → clear error, no panic.
- Unknown YAML fields are rejected.
- Defaults applied: addr `:8080`, base_url `https://api.anthropic.com`, version `2023-06-01`, timeout `1800s`.
- `timeout` bounds upstream **silence**, not total request time: it is applied as the transport's `ResponseHeaderTimeout` (wait for the first response byte) AND a mid-stream idle-read timeout (bytes stopped moving). There is **no** whole-request `http.Client.Timeout`, so a live stream (or slow non-stream generation) that keeps sending data runs unbounded and is never cut mid-response — only a genuinely silent/dead upstream (no first byte, or a stall longer than `timeout`) is dropped. Default `1800s` (30m) is generous so a slow non-stream generation, whose first byte only arrives once the whole answer is ready, still passes.
- Rejects: no access keys, empty key, no providers, non-http(s) base_url, no credentials, api_key without key, oauth without access_token, unknown/missing credential type, bad duration.
**Verified:** `internal/config` tests, 98.2% coverage — 2026-06-07.

## Credentials — store, rotation, cooldown
**What:** thread-safe store of Anthropic credentials handed out round-robin, with per-credential cooldown after upstream failures.
**DoD:**
- Round-robin order is stable; `Next()` cycles through all credentials.
- A failing credential is sidelined with **exponential backoff** (`Penalize`: 60s→120s→…→30m cap); a successful use (`MarkSuccess`) resets the streak and clears the cooldown. So a persistently-broken account (e.g. unpaid → 403) is parked instead of retried every minute, and `auto` stops picking it until it recovers.
- When all credentials are cooling down, `Next()` returns `ErrNoneAvailable`.
- **Parallel failures count once.** A failure that lands while the credential is already cooling down (N in-flight requests that all picked it before the first 429 arrived) is a duplicate: it neither advances the failure streak nor extends the cooldown (`PenalizeDetail` → `duplicate=true`). Without this, a burst of 6 parallel requests walked 60s→…→30m in one go and parked every account, 503-ing all clients.
- **Operator disable survives restarts.** `SetEnabled` (dashboard / `POST /admin/accounts/{name}/disable|enable`) is written through to `disabled.json` next to the usage file (names only, no secrets; atomic temp+rename) and re-read by every provider Store at start-up, so a deploy/restart never silently re-enables an account the operator turned off (a quota-exhausted account re-entering rotation just burns requests on 429). The choice is persisted first and applied only if that succeeds (failure → HTTP 500, state unchanged). A corrupt file aborts start-up rather than being treated as empty. With no `usage.file` configured it is in-memory only.
- Sidelining is observable: each penalty logs `credential sidelined` (credential, reason, status, cooldown, fail_streak) or `credential already cooling down, failure not counted`; when rotation finds nothing usable it logs `no credential available` with every credential's state (disabled / cooling Ns, streak / available). `List()`/`/admin/accounts` expose `cooldown_secs` and `fail_streak`.
- Secrets are never present in `String()`/logs; readable only via explicit accessors.
**Verified:** `internal/credential` tests, 100% coverage — 2026-06-07.

## Access control — client API keys
**What:** clients authenticate to cerber with an API key via `Authorization: Bearer` or `x-api-key`; only allow-listed keys pass.
**DoD:**
- Valid configured key (either header) → allowed; bearer takes precedence; non-bearer Authorization falls back to x-api-key.
- Unknown/empty/wrong-case/wrong-length key → denied.
- Key comparison is constant-time and scans all keys (no timing/which-key leak).
**Verified:** `internal/access` tests, 100% coverage — 2026-06-07.

## Anthropic upstream client
**What:** sends Anthropic Messages requests to the configured base URL with correct per-credential auth headers.
**DoD:**
- POSTs to `{base_url}/v1/messages` with `anthropic-version` and JSON body intact.
- api_key credential → `x-api-key` header, no Authorization.
- oauth credential → `Authorization: Bearer …` + `anthropic-beta`, no x-api-key.
- `Accept: text/event-stream` when streaming, else `application/json`.
- Only ever contacts the configured Anthropic base URL.
- OAuth requests carry the Claude Code system prefix (see OAuth entry below).
- A 400 "`temperature`/`top_p`/`top_k` is deprecated for this model" is never shown to the client: the named param is dropped from the body and the request resent (once per param); other 400s are relayed unchanged.
**Verified:** `internal/provider/anthropic` tests (mockery HTTPDoer) + live OAuth smoke test — 2026-06-07.

## OAuth refresh — singleflight + 401 self-heal
**What:** concurrent requests to an OAuth credential must not corrupt its rotating refresh token, and a stale-but-valid-looking access token (401) must self-heal.
**DoD:**
- `credential.Store.EnsureFresh(cred, force, now, skew, refreshFn)` serializes refresh per credential (per-cred mutex) and dedups via a generation counter: only one concurrent caller spends the single-use refresh token; the others reuse the winner's result. `force` refreshes regardless of expiry. Proven: 12 concurrent `EnsureFresh` → refresh runs exactly once.
- dispatch refreshes proactively near expiry via EnsureFresh; on an upstream `401/403` for an OAuth cred it forces one refresh and retries the SAME credential before sidelining it (the access token was likely invalidated by a rotation elsewhere). Proven: 401-then-retry → 200, upstream called twice.
- The OpenAI-compatible provider's OAuth path (grok) uses EnsureFresh too.
- Refresh lifecycle logs at Info (`oauth token near expiry, refreshing`; `oauth token refreshed`; `retrying after forced oauth refresh`; `upstream credential failure, sidelining`).
**Verified:** `internal/credential` (singleflight, force vs proactive) + `internal/server` (401 force-refresh+retry) tests; live: 10 concurrent requests pinned to one OAuth account → all 200 (previously flapped to 503) — 2026-06-09.

## OAuth — token refresh & Claude Code spoofing
**What:** Claude Code OAuth credentials stay usable over time: their access token is refreshed before expiry, and requests carry the system prefix Anthropic requires for OAuth.
**DoD:**
- An OAuth credential within 60s of (or past) expiry is refreshed via `POST {base_url}/v1/oauth/token` (`grant_type=refresh_token`, client_id `9d1c250a-…`) before the request is sent; the rotated refresh_token and new expiry are stored.
- A valid (not-near-expiry) token is not refreshed.
- Refresh failure sidelines the credential (cooldown) and rotation continues; all failing → 502.
- Background keepalive: every 10 min (and once at startup) every Anthropic OAuth credential expiring within 30 min is refreshed — **including disabled and idle ones** — so an account disabled longer than its refresh token's lifetime is still usable when re-enabled. Rotated tokens are persisted. A background refresh failure marks the credential unhealthy (`oauth refresh failed (re-login may be needed): …`, visible in `/admin/accounts`) but does not sideline it. Proven: `TestRefreshAll` (disabled cred refreshed, far-from-expiry untouched, failure → unhealthy, no cooldown) + `TestRefreshAll_DisabledAccountSurvivesTime` (virtual clock: 3 days disabled vs a fake Anthropic with 8h access / 24h refresh-token lifetime → 200 after re-enable; control without keepalive → 502 invalid_grant).
- Dead refresh token is parked, not hammered: after `credential.MaxRefreshFailures` (3) consecutive failed refreshes (request-time or background; a success resets the streak) the OAuth credential is marked `needs_relogin` — rotation skips it, neither path calls the provider for it again, one Error log `oauth refresh token is dead; credential parked until re-login` is written, its health reads `re-login required: …`, and the dashboard shows state **re-login** with a **retry** button. Re-enabling (`POST /admin/accounts/{name}/enable`, the retry button) resets the streak for another attempt; a new login + restart loads fresh tokens. Proven: `TestEnsureFresh_ParksAfterRepeatedFailures` + `TestRefreshAll_DeadRefreshTokenStopsRetrying` (virtual clock: 3 days of 10-min ticks plus live requests → exactly 3 provider calls, upstream never hit).
- Every OAuth request's `system` begins with "You are Claude Code, Anthropic's official CLI for Claude." (idempotent; caller system content preserved); api_key requests are unmodified.
- **Full cloak (model-gated):** when the request model contains one of `claude-sonnet-5`, `claude-opus-5-5`, `claude-opus-4-8`, `claude-haiku-4-5`, `claude-haiku-5-5` (`claude-sonnet-5-5` matches via the `claude-sonnet-5` prefix), OAuth requests get the aggressive cloak instead of the plain prefix: `system[]` is set to ONLY the Claude Code agent block, and the caller's original system content is relocated verbatim into the first user message inside a `<system-reminder>` block. Reason: Anthropic fingerprints `system[]` content of OAuth traffic — a third-party agent's system prompt (tool guidelines, custom identity) is billed to metered "extra usage" instead of the subscription plan (→ `400 "You're out of extra usage"` once credits are spent). Moving that content out of `system[]` makes the request classify as genuine Claude Code and ride the plan. Tools are NOT renamed — system relocation alone is empirically sufficient, so no response-side rewriting is needed. If there is no user message to host the reminder, it falls back to keeping the system content in place (agent block + system) so nothing is dropped. **Prompt cache survives the cloak:** if any relocated system block carried `cache_control`, the last such marker moves onto the `<system-reminder>` block (string user content is converted to blocks to carry it; in the no-user-message fallback it stays on the in-place system block), so the caller's breakpoint still ends exactly where its system text ends and the breakpoint count never grows. The agent block itself is never marked. Gated to the model families actually routed through the subscription (targeted spoof, not a blanket rewrite).
- Known gaps: refreshed tokens are in-memory only (not persisted across restart); no reactive refresh on a 401 (only proactive-by-expiry); the full cloak is gated to the `claude-sonnet-5`/`claude-opus-5-5`/`claude-opus-4-8`/`claude-haiku-4-5`/`claude-haiku-5-5` families (other models keep the minimal prefix and remain billable to extra usage); billing headers and the static Claude Code prompt are still not replicated.
**Verified:** `internal/provider/anthropic` (refresher + spoof + cloak table tests, gating) + `internal/server` refresh tests + live: real pi request body (opus system prompt, 4 tools, thinking) via cerber → `claude-sonnet-5` **200** (cloaked, on-plan), same body as `claude-opus-4-8` **400** (not gated) — 2026-07-10.

## Translator — OpenAI ↔ Anthropic
**What:** converts OpenAI chat-completions requests/responses to and from Anthropic Messages, including streaming.
**DoD:**
- Request: OpenAI → Anthropic merges system messages into `system`; defaults `max_tokens` to 4096; maps temperature/top_p/stop(string|array)/stream; text + image content parts (data: URIs → base64 source, others → url source).
- Request errors: bad JSON, missing model, no messages, unsupported role/part, only-system, bad stop/content → clear error.
- Response (non-stream): Anthropic → OpenAI concatenates text blocks; maps stop_reason→finish_reason (end_turn/stop_sequence→stop, max_tokens→length, tool_use→tool_calls); maps usage; derives `chatcmpl-<id>`.
- Streaming: Anthropic SSE → OpenAI `chat.completion.chunk` SSE — role chunk first, content deltas, final finish_reason chunk, then `data: [DONE]`; tolerates pings/non-JSON; finishes on EOF even without message_stop.
- **Tool calling (both dialects, both directions).** Request: `tools[].function` → Anthropic `tools[].input_schema` (a tool with no `parameters` gets `{"type":"object","properties":{}}`); `tool_choice` auto/none/required/`{type:function,name}` → auto/none/any/tool, and `parallel_tool_calls:false` → `disable_parallel_tool_use` (carried on an `auto` selector when no choice was given); an assistant turn's `tool_calls` → `tool_use` blocks with `arguments` parsed from its JSON string; `role:"tool"` messages → `tool_result` blocks on a user message, **consecutive ones merged into one message** (parallel calls). Response: `tool_use` blocks → `tool_calls` with `arguments` re-encoded as a JSON string, `content: null` on a tool-only turn. Streaming: `content_block_start`(tool_use) → a `tool_calls` opener carrying index/id/name, `input_json_delta` → argument fragments under the same index (OpenAI numbers tool calls among themselves, Anthropic numbers every block); a fragment for a block that never started is dropped.
- Tool errors are errors, never silent drops: a non-`function` tool type, a tool with no name, an unparseable `tool_choice`, a `tool` message with no `tool_call_id`, or `arguments` that are not valid JSON → 400 with a clear message. **Why:** a model told it has no tools answers "I cannot do that", which reads as a refusal — the failure this rule exists to prevent (an operator hit it 2026-08-18 and concluded claude-sonnet-5 "ignores tools").
- **JSON mode** (`response_format` `json_object` / `json_schema`) on Anthropic models: becomes a synthetic `cerber_json_response` tool (schema = the caller's `json_schema`, else any object) whose arguments come back as `message.content` with `finish_reason:"stop"`. Forced via `tool_choice:{type:tool}`; on models that reject a forced choice (`claude-opus-5-5`, `claude-sonnet-5-5`, `claude-fable-5-1` → upstream 400 "not supported for this model") it is offered under `tool_choice:auto` with a system instruction to call it. If the caller sent its own tools, only a "reply with a single JSON object" system instruction is added (best-effort).
**Verified:** `internal/translator` tests, 93.8% coverage — 2026-08-19; end-to-end through the server by `TestCompat_ToolsReachAnthropic`.

## Request compatibility mode (`X-Cerber-Compat`)
**What:** one OpenAI-compatible endpoint that either normalizes the corner cases every upstream disagrees on, or gets out of the way when the client would rather own them.
**DoD:**
- `POST /v1/chat/completions` resolves a mode per request: header `X-Cerber-Compat`, else `server.compat` from config, else `auto`. An unrecognized value → 400 (a typo surfaces instead of silently selecting the default); config validation rejects a bad `server.compat` at startup.
- `auto` — rewrites only what is deterministically known wrong for the **resolved target**: the `max_tokens`/`max_completion_tokens` spelling. Unknown parameters pass through, so a provider-specific extension keeps working without cerber learning about it first. Tool translation (above) applies in every mode that reaches a translating target.
- `raw` — the body reaches the upstream byte-for-byte. For a target needing dialect translation (`anthropic`, `gemini`) it is **400, not a silent downgrade**, and the message names `/v1/messages` and `compat=auto` as the ways forward. **Why:** raw promises byte-for-byte forwarding; translating anyway and still calling it raw would make the client's own corner-case handling unverifiable.
- `force` — `auto` plus coercion: parameters outside the OpenAI dialect are dropped rather than forwarded, an empty `tools` array is removed, and a `tool_choice`/`parallel_tool_calls` with no tools left is removed with it.
- **Learned token parameter.** The static guess is by model name (`gpt-5*`/`o1`/`o3`/`o4` → `max_completion_tokens`, everything else → `max_tokens`). In `auto`/`force`, a 400/422 whose body mentions either spelling triggers **exactly one** retry with the other one; on success the answer is remembered for that model, so an unclassified model self-corrects after one request. A retry that also fails relays the **original** error and learns nothing.
- An unrelated 400 is relayed to the client verbatim, body intact, with no retry.
- **Stream usage for accounting.** In `auto`/`force`, a streamed request to an OpenAI-dialect target (openai/grok/arliai/perplexity/ollama) whose client did not set `stream_options.include_usage: true` gets it injected (other `stream_options` keys kept), so cerber can charge tokens/cost. The usage-only chunk that adds (`"choices": []` + `usage`) is **stripped** from the relayed stream, so the client sees what it asked for; OpenAI's `"usage": null` on content chunks does pass through. A client that asked for usage itself gets the stream untouched. A 400/422 mentioning `stream_options` triggers **one** retry with the client's own body (no usage for that request). `raw` never injects; translating targets are unaffected.
- Documented in `/llm.md` and `/docs` (mode table + header table) — the same documents previously told agents to avoid the endpoint for tool calling.
**Verified:** `internal/compat` tests (98.0%) + `internal/server/compat_test.go` (auto rename both directions, raw forwarding, raw→400 on a translating target, unknown mode → 400, force dropping, retry+learn, unrelated 400, failed retry) — 2026-08-19; stream usage: `compat` `RequestStreamUsage`/`StreamOptionsRejection` + `internal/server/streamusage_test.go` (inject+strip+charge, client-asked untouched, declined, raw, rejection retry, unrelated 400) + live openai/grok/arliai/perplexity via cerber — 2026-09-14.

## HTTP API — endpoints, auth, rotation (Anthropic slice)
**What:** cerber serves a native Anthropic passthrough and an OpenAI-compatible endpoint, authenticating clients and rotating across upstream credentials.
**DoD:**
- `GET /healthz` → 200 `ok`.
- Missing/invalid client key on any provider endpoint → 401.
- `POST /v1/messages` → relays the Anthropic request/response verbatim (streaming preserved), injecting a credential; upstream response headers (incl. `Anthropic-Ratelimit-Unified-*`) are forwarded to the client, hop-by-hop headers dropped.
- `POST /v1/chat/completions` → translates OpenAI→Anthropic→OpenAI (stream and non-stream); malformed OpenAI request → 400; upstream non-200 relayed as-is; untranslatable upstream body → 502.
- On upstream 401/403/429 (or transport error), the credential is sidelined (cooldown) and the next is tried; all failing → 502; none available → 503.
**Verified:** `internal/server` tests (92.9%) + live smoke test (healthz, 401, native passthrough, OpenAI translation against a fake upstream) — 2026-06-07.

## Logging (zap)
**What:** structured logging via zap to a dated file and stdout, at a configurable level.
**DoD:**
- Logs written to `<logging.dir>/<YYYY-MM-DD>.log` (JSON) and stdout (console), both at `logging.level` (debug/info/warn/error; default info, dir `./logs`).
- One info line per HTTP request: method, path, status, latency (streaming still flushes).
- Credential rotation, OAuth refresh, upstream send failures, and upstream error responses (status + body snippet) are logged; **secrets are never logged** (only credential names).
- No stdlib `log` in the app; invalid log level fails startup with a clear error.
**Verified:** `internal/logging` tests + live logs observed during integration — 2026-06-07.

## Config — secrets via .env / ${ENV}
**What:** secrets live outside config.yaml: a `.env` file is loaded and `${VAR}`/`$VAR` in the YAML are expanded from the environment.
**DoD:**
- `.env` (default `./.env`, `-env` flag) loaded at startup; `KEY=VALUE`, `export`, quotes, comments handled; real env wins; missing file is not an error.
- `${PLAYGROUND_API_KEY}` in config.yaml resolves to the env value; a missing var → empty → validation error.
- `.env`, `logs/`, `config.yaml` are gitignored.
**Verified:** `internal/config` tests + live run with `.env` PLAYGROUND_API_KEY — 2026-06-07.

## Header passthrough (Claude Code compatibility)
**What:** cerber forwards the client's `anthropic-beta` header upstream so faithful clients (Claude Code) work.
**DoD:**
- Client `anthropic-beta` is forwarded to Anthropic (required for `context_management` etc.); for OAuth it is merged with `oauth-2025-04-20` (deduped).
- **1M context injection (OAuth, model-gated):** for OAuth requests whose model is 1M-capable (`claude-sonnet-5`, `claude-opus-5-5`, `claude-opus-4-8`), cerber injects `context-1m-2025-08-07` (deduped-merged). The 1M window is opt-in via this beta; Claude Code sends it itself, so non-Claude-Code clients (e.g. pi) would otherwise be capped at the default 200k and compact prematurely. Gated to 1M models — `claude-haiku-4-5` (200k) and all API-key requests are untouched (API-key clients control their own betas). NOTE: the client's own context manager still governs when it compacts — this only lifts the upstream ceiling to 1M; a client hard-coded to 200k must also raise its own context setting to benefit.
- Browser-context headers (`Origin`, `Referer`, `Cookie`, `Sec-Fetch-*`, `Sec-Ch-*`) are NOT forwarded, and for **OAuth** credentials a non-`claude-cli` User-Agent is replaced with the Claude Code UA — Anthropic ties OAuth tokens to the Claude Code client and 401/403s browser/SDK/curl UAs (this is why the web chat 503'd on Claude). A genuine 401 force-refreshes+retries once; a 403 is treated as a policy/permission/rate decision and not retried.
- `Accept-Encoding` is NOT forwarded — Go's transport negotiates + transparently decompresses, so cerber always reads a plain body (else a client `Accept-Encoding: gzip` left the body gzipped and the OpenAI→Anthropic response translator failed with 502 "translate upstream response").
- Real `claude -p` pointed at cerber (`ANTHROPIC_BASE_URL`) completes a prompt through cerber to Anthropic.
**Verified:** `internal/provider/anthropic` beta tests + `scripts/verify-claude.sh` (real `claude -p` → "pong") — 2026-06-07.

## Live integration testing
**What:** end-to-end tests against the real Anthropic API through a full cerber server.
**DoD:**
- `make integration` (build tag `integration`) runs native, OpenAI-compat, streaming, per-provider route (OpenAI/Gemini/Grok), and prompt-cache injection calls against the real APIs using `PLAYGROUND_API_KEY` (+ optional `OPENAI_KEY`/`GEMINI_KEY`/`GROK_API_KEY`); each skips (not fails) if its key is unset; excluded from the unit coverage gate.
- Cache-injection live tests prove the feature end-to-end: two identical big-system calls → `cache_creation_input_tokens > 0` on the first, `cache_read_input_tokens > 0` on the second; a client-supplied `cache_control` request is forwarded untouched and still 200s.
- `scripts/verify-claude.sh` verifies the real `claude -p` CLI through cerber.
**Verified:** `make integration` → cache + Gemini + Grok + native + OpenAI-compat + streaming PASS (OpenAI route skips/needs a valid `OPENAI_KEY`); verify-claude.sh → PASS — 2026-07-03.

## Usage & stats
**What:** cerber tracks request/error/token counts per credential and per model, exposed as JSON, with an optional recent-time window.
**DoD:**
- `GET /admin/stats` (requires a client key) returns totals + by_credential + by_model (requests, errors, input/output tokens, last_used), sorted by requests.
- `?days=N` (any positive integer; the dashboard offers 1/2/3/7/30) scopes totals/by_credential/by_model/by_client/series to the last N days, computed from hourly per-credential, per-model and per-client×model buckets (`usage.Tracker.SnapshotWindow`); omitted, zero, non-positive, or unparseable `days` falls back to the all-time snapshot.
- Tokens are recorded for non-streaming responses (parsed from Anthropic usage) AND for native streaming responses (parsed from `message_start`/`message_delta` SSE events as they pass through). OpenAI-compat streaming still records request counts only.
- Errors (4xx/5xx, transport, refresh, none-available) increment the error count.
- Hourly buckets (overall, per-credential, per-model, per-client×model) are retained ~30 days and persisted across restarts alongside the cumulative totals.
**Verified:** `internal/usage` (incl. `TestSnapshotWindow_*`, `TestSnapshotWindow_ByClientScopedToWindow`) + `internal/server` stats tests (incl. `TestStats_DaysWindow`) + live (`input 9/output 6` after one real call) — 2026-06-07, windowing (incl. by_client) added 2026-08-17.

## Prometheus metrics
**What:** usage AND live operational signals exposed in Prometheus format for scraping.
**DoD:**
- `GET /metrics` (unauthenticated; counts + credential/model names only, no secrets) is served from one private registry merging two sources (no global state).
- Usage (snapshot of `usage.Tracker`): `cerber_requests_total`, `cerber_errors_total`, `cerber_input_tokens_total`, `cerber_output_tokens_total` (by credential); `cerber_requests_by_model_total`, `cerber_input_tokens_by_model_total`, `cerber_output_tokens_by_model_total` and `cerber_cost_usd_total` (by model, cost only when pricing configured); `cerber_build_info{version}` = 1.
- Per client key × model ("who spent it", the same split as `/admin/stats` `by_client`, but scrapeable without a key): `cerber_requests_by_client_total`, `cerber_input_tokens_by_client_total`, `cerber_output_tokens_by_client_total`, `cerber_cost_usd_by_client_total`, labelled `client` (managed-key name / `config` / `localhost`) and `model`. Client names are identifiers, never secrets. Existing per-model series are unchanged (no label added to them, so dashboards keep working).
- Live HTTP: `cerber_http_request_duration_seconds` (histogram) and `cerber_http_requests_total` (counter), labelled `path`, `provider` (the resolved upstream, "none" if unrouted), `status` (HTTP code) — so latency percentiles and 429/5xx rates are visible per provider. Recorded in the request middleware; handlers tag the resolved provider via request context.
- Live concurrency (per provider, for OpenAI-compatible providers): `cerber_provider_inflight_requests` (gauge, held until the response body is closed), `cerber_provider_queue_depth` (gauge, requests waiting for a slot), `cerber_provider_queue_wait_seconds` (histogram). A nil metrics observer no-ops.
**Verified:** `internal/metrics` (collector+live, nil-safe, gauge up/down, per-client series) + `internal/provider/openai` queue-metrics lifecycle tests (`-race`) + live `/metrics` scrape — 2026-06-16; per-client series live on firebat — 2026-09-15.

## Web dashboard
**What:** a self-contained usage dashboard (no external/CDN assets).
**DoD:**
- `GET /dashboard` serves an HTML page that, given a client key, polls `/admin/stats` and renders totals + per-credential/per-model tables with auto-refresh.
- A period selector (1/2/3/7/30 days, or all-time — default) drives the `?days=` query param on every stats fetch; the choice persists in `localStorage` across reloads.
**Verified:** served 200 text/html; live stats render — 2026-06-07, period selector added 2026-08-17.

## Multi-provider routing + OpenAI provider
**What:** the OpenAI-compatible endpoint routes by model name to a provider; OpenAI is supported as a real upstream (passthrough).
**DoD:**
- `route(model)`: configured `providers.routing` prefixes win, then discovered models, then built-in prefixes `gpt*/o1*/o3*/o4*/chatgpt*→openai`, `gemini*→gemini`, `grok*→grok`, `claude*→anthropic`. An unknown model matches nothing and `/v1/chat/completions` rejects it with 400 (no silent Anthropic fallback).
- `/v1/chat/completions` with an OpenAI model → forwarded to OpenAI (Bearer key, rotation across credentials), response relayed unchanged (stream + non-stream); tokens recorded from OpenAI usage.
- Model routed to an unconfigured provider → 501; native `/v1/messages` remains Anthropic-only.
- Anthropic is currently required as the base provider; OpenAI/Gemini are optional.
**Verified:** `internal/provider/openai` (93%) + `internal/provider` Rotate (96%) + server routing tests + live `make integration` (OpenAI route → "pong" via real api.openai.com) — 2026-06-07.

## Gemini provider
**What:** Gemini supported as an upstream on the OpenAI-compatible endpoint via OpenAI↔Gemini translation.
**DoD:**
- `/v1/chat/completions` with a `gemini*` model → translated to Gemini generateContent (`x-goog-api-key`, credential rotation), response translated back to OpenAI (text, finish_reason, usage); stream → `:streamGenerateContent?alt=sse` translated to OpenAI chunks + `[DONE]`.
- System messages → `systemInstruction`; user/assistant → `user`/`model`; text + base64(data:) images supported; http image URLs rejected (400).
- **Tool calling.** `tools[].function` → a single `tools[0].functionDeclarations` entry per tool; `tool_choice` auto/none/required/named → `toolConfig.functionCallingConfig` AUTO/NONE/ANY/ANY+`allowedFunctionNames`. Assistant `tool_calls` → `functionCall` parts (arguments string parsed to an object); `role:"tool"` messages → `functionResponse` parts on a user content, consecutive ones merged. Response/stream `functionCall` parts → OpenAI `tool_calls`, and `finish_reason` is corrected to `tool_calls` even though Gemini reports `STOP`.
- Gemini has no call ids, so cerber synthesizes `call_<n>_<function>`; on the next request the function name is recovered from the id, else from the message's `name`, else 400. **Why:** OpenAI keys a tool result by call id and Gemini keys it by function name, so the mapping has to survive the round trip through the client.
- Untranslatable request → 400; Gemini upstream errors relayed.
**Verified:** `internal/translator` Gemini tests (93.8% package) + `internal/provider/gemini` (92%) + live `make integration` (Gemini route → "pong" via real generativelanguage API) — Gemini tool translation 2026-08-19.

## Antigravity provider
**What:** an allow-list of `gemini*` models (default `gemini-4-*-medium`) served from a Google Antigravity (agy) subscription over OAuth, with the Gemini API keys as fallback only.
**DoD:**
- `cerber --agy-login [--no-browser]` runs the Google auth-code flow on `localhost:51121/oauth-callback` (or a pasted redirect URL), requires the returned `state` to match and a refresh token to be present, reads the email from userinfo, discovers the Cloud Code project (`loadCodeAssist`, else `onboardUser` on the default tier, polled up to 5×), and saves `auth_dir/antigravity/<email>.json` (0600) with tokens + `project_id`.
- The OAuth client comes from `AGY_CLIENT_ID` / `AGY_CLIENT_SECRET` (env / `.env`), never from the repo. Without them the login fails with a message naming both vars, and at startup the provider is skipped with a warning.
- The provider is enabled when `providers.antigravity` is configured or tokens exist; `base_url` defaults to `https://daily-cloudcode-pa.googleapis.com` (the host the agy CLI uses; `cloudcode-pa` 429s consumer accounts and lists fewer models).
- Routing: a configured `providers.routing` prefix still wins; otherwise a `gemini*` model goes to `antigravity` (ahead of discovery) only when it matches `providers.antigravity.models` — `path.Match` globs, default `["gemini-4-*-medium"]`; every other `gemini*` model goes straight to `gemini` (API keys). The provider itself rejects an off-list model with 400, so nothing else can reach the subscription. **Why:** the subscription is reserved for the gemini-4 medium-effort models; the rest are cheap on API keys and should not burn subscription quota.
- Fallback: a retryable antigravity failure (no account available, 401/403/429 on every account, transport error, 5xx) retries the **same model** on the `gemini` provider before any configured model fallback. A 4xx relayed from antigravity is terminal.
- Chat: the OpenAI body is translated to Gemini (same translator as the Gemini provider), `safetySettings` dropped, and wrapped as `{model, project, userAgent:"antigravity", requestType:"agent", requestId, request:{…, sessionId}}`; `sessionId` is stable for the same first user message. Non-stream and SSE responses are unwrapped from `{"response": …}` and translated back to OpenAI. Sent with `Authorization: Bearer`, a pinned `User-Agent`.
- Tokens: refreshed when within 5 min of expiry, and once more on a 401 before the account is rotated out; the background keepalive (10 min) refreshes anything expiring within 30 min. Refreshed tokens are written back to the same file, keeping email and project. A failed keepalive refresh marks the account unhealthy.
- Probe: `v1internal:fetchAvailableModels` with the account's project; only model ids on the allow-list are reported, so discovery never routes `claude*` to antigravity. 401/403 → credential invalid.
- Only `/v1/chat/completions` (same surface as the Gemini provider); compat=raw on a gemini* model is 400.
**Verified:** unit tests — `internal/auth/antigravity` (93%), `internal/provider/antigravity` (94%), `internal/auth/login` Antigravity flow, server routing/fallback tests — 2026-12-09. Live: real `--agy-login` on a free-tier consumer account; `gemini-4-neon-medium`, `gemini-4-carbon-medium`, `gemini-3.1-flash-lite` answered through the subscription on the deployed instance, non-stream and stream, with no API-key fallback in the logs — 2026-12-09.

## Claude Code login (`--claude-login`) + token persistence
**What:** an interactive OAuth flow that logs into Claude Code and saves the tokens to disk, loaded at startup and refreshed in place.
**DoD:**
- `cerber --claude-login` runs the PKCE flow: starts a local callback server (default port `54545`, `--login-port` overrides), opens the browser (or prints the URL with `--no-browser`), and exchanges the code for tokens.
- The redirect can also be completed by hand: the prompt accepts a pasted callback URL (or bare `?code=…` query, `code#state` pair, or lone code) on stdin, for when the browser cannot reach the local callback (remote/headless shell). Unparsable lines are reported and re-prompted rather than aborting the wait.
- State is verified (CSRF); auth errors and timeout produce clear errors. A busy callback port is fatal only when stdin is unavailable — otherwise it degrades to paste-only with a warning.
- Tokens are written to `<auth_dir>/<name>.json` (mode `0600`, dir `0700`; default `./auths`, gitignored).
- On startup, tokens in `auth_dir` are loaded and merged with config Anthropic credentials; an empty merged set fails with a hint to run `--claude-login`.
- Refreshed OAuth tokens are persisted back to `auth_dir`, so logins survive restarts.
**Verified:** `internal/auth/claude` + `internal/auth/login` + `internal/tokenstore` tests + server persister test + live smoke (`--claude-login --no-browser` prints the real claude.ai authorize URL and serves the callback) — 2026-06-07. Paste path re-verified live: both Claude accounts re-authorized by handing the callback URL to the waiting listener, deployed to firebat, `/v1/messages` answered through the public vhost — 2026-08-01.

## Credential selection by header (X-Cerber-Cred)
**What:** clients can pick which Anthropic credential type handles a request.
**DoD:**
- `X-Cerber-Cred: oauth` → only OAuth (auth_dir) credentials are used; `key`/`api_key` → only API-key credentials; absent/other → any (round-robin), unchanged default.
- Applies to `/v1/messages` and the Anthropic-routed `/v1/chat/completions`; rotation/cooldown still honored within the chosen kind; none of the requested kind available → 503.
**Verified:** `internal/credential` NextOf tests (100%) + server header tests + live (oauth header → OAuth login cred, key header → api key) — 2026-06-07.

## Grok (xAI) provider
**What:** Grok supported as an upstream on the OpenAI-compatible endpoint.
**DoD:**
- `/v1/chat/completions` with a `grok*` model → forwarded to xAI (`https://api.x.ai`, Bearer key, credential rotation), response relayed unchanged (xAI is OpenAI-compatible — reuses the OpenAI provider named "grok").
- `providers.grok` config (base_url default `https://api.x.ai`); `grok` valid in `routing`.
**Verified:** reuses `internal/provider/openai` (93%) + config grok tests + live `make integration` (grok route → "pong" via real api.x.ai, model grok-4.3) — 2026-06-07.

## ArliAI provider
**What:** ArliAI (https://www.arliai.com) supported as an upstream on the OpenAI-compatible endpoint.
**DoD:**
- `/v1/chat/completions` with an ArliAI model (e.g. `Qwen3.5-27B-Derestricted`) → forwarded to ArliAI (`https://api.arliai.com`, Bearer key, credential rotation), response relayed unchanged (ArliAI is OpenAI-compatible — reuses the OpenAI provider named "arliai").
- `providers.arliai` config (base_url default `https://api.arliai.com`, api_key required); `arliai` valid in `routing`. Models are discovered via `GET /v1/models` and routed by name (no built-in prefix).
- `providers.arliai.concurrency` (default 1; must be >= 0, 0 → 1) caps simultaneous in-flight requests to ArliAI to match the plan's allowed concurrent streams. A slot is held for the whole request — including while the client streams the response body — and released when the body is closed; requests beyond the cap queue (FIFO-ish) and a queued request whose client disconnects drops out without hitting upstream. Raise the value when more streams are purchased (e.g. 6).
**Verified:** reuses `internal/provider/openai` + config arliai tests (defaults/no-creds/concurrency) + openai concurrency tests (serialise-until-body-closed, queued-ctx-cancel, unlimited) `-race` — 2026-06-14.


## NVIDIA provider (build.nvidia.com API Catalog)
**What:** NVIDIA's hosted model catalog (https://build.nvidia.com, API at `https://integrate.api.nvidia.com`) supported as an upstream on the OpenAI-compatible endpoint.
**DoD:**
- `/v1/chat/completions` with a catalog model id (e.g. `nvidia/nemotron-3-ultra-550b-a55b`, `minimaxai/minimax-m3.1-flash`) → forwarded to NVIDIA (Bearer `nvapi-` key, credential rotation), response relayed unchanged (OpenAI-compatible — reuses the OpenAI provider named "nvidia").
- `providers.nvidia` config (base_url default `https://integrate.api.nvidia.com`, api_key required); `nvidia` valid in `routing`. Models are discovered via `GET /v1/models` and routed by exact `vendor/name` id (no built-in prefix). The catalog also lists embedding/guard/retired models; those are not wanted, so `providers.nvidia.models` (path.Match globs, validated at load; empty = everything) restricts discovery: unlisted models are not advertised and not routed (→ 400). Our config allows only chat models verified live.
**Verified:** config nvidia tests (defaults/no-creds); live check below.

## ComfyUI provider (local GGUF on a GPU shared with image workflows)
**What:** `comfyui-<model>` chat served by a GGUF model running inside ComfyUI through the CerberLLMChat node ([tggo/comfyui-cerber-llm](https://github.com/tggo/comfyui-cerber-llm)), so an occasional LLM call shares one GPU with image jobs instead of competing with a separate inference server for VRAM.
**DoD:**
- `providers.comfyui` config: `base_url` (default `http://localhost:8188`, must be http(s)), `timeout`, `max_wait` (default 30m), `poll_interval` (default 500ms), `node` (default `CerberLLMChat`), `n_ctx` (default 8192), `max_tokens` (default 1024), `keep_loaded` (default false). No credentials (ComfyUI's API has none). `comfyui` valid in `routing`.
- Models: the probe reads `GET /object_info/<node>` and lists `input.required.model[0]` as `comfyui-<model>` (the node's "no models" placeholder is skipped); node not installed or ComfyUI down → the probe marks the provider unhealthy with that reason. Built-in route `comfyui-*` → comfyui.
- `/v1/chat/completions` → `POST /prompt` with a one-node prompt (model without the prefix, messages as JSON, `max_completion_tokens` > `max_tokens` > config default, `temperature` 0.8 / `top_p` 0.95 defaults, `seed` from the request else random uint32, `stop` string/array → JSON array, `reasoning_effort` ≠ `none` → `think`, `n_ctx`/`keep_loaded` from config), then polls `GET /history/<id>`; the finished entry is deleted from history. Response is an OpenAI `chat.completion` (`reasoning_content` when the node split out thinking, `finish_reason` + usage from the node).
- Rejected before queueing (400): no `comfyui-` model, `tools`, `n > 1`, empty messages, roles other than system/developer/user/assistant, non-text content parts, a non-string/array `stop`. ComfyUI's own validation 400 (e.g. model not in the node's list) → 400 with its details, the long model list cut.
- Run failure (`status_str: error`) → 502 carrying the node's `exception_message`. No answer within `max_wait` → error, and the prompt is removed from the queue; client cancellation also removes a still-pending prompt (`POST /queue {"delete"}`). `/interrupt` is never called, because it would stop whatever runs, possibly someone else's image job.
- Streaming: the response starts immediately; while ComfyUI works an SSE comment `: waiting for comfyui` is sent every 15s (keeps Cloudflare/Caddy from cutting an idle response); the finished answer is one content delta + finish chunk (+ usage chunk when `include_usage`, which cerber injects and strips as for any OpenAI-dialect stream) + `[DONE]`; a failure after the stream started is a `data: {"error":…}` event.
- Usage recorded with the node's token counts and zero cost. `/llm.md` + `/docs` describe the route, limits and slowness; `docs/providers/comfyui.md` covers setup.
- The node (separate public repo) lists GGUFs from `models/LLM`, `models/gguf`, Ollama stores (`CERBER_LLM_MODEL_DIRS`, `$OLLAMA_MODELS`, default store paths) excluding embedding/mmproj models; frees just enough VRAM via ComfyUI's memory manager before loading and unloads after answering unless `keep_loaded`; never serves a cached answer (`IS_CHANGED` = NaN); hides a model that failed to load until restart.
**Verified:** `internal/provider/comfyui` tests (inputs mapping, non-stream/stream/keep-alive, bad requests, validation 400, execution error, stream error event, timeout+cancel dequeue, probe) + `internal/server/comfyui_test.go` (route, include_usage strip, usage, tools 400, discovery) + config tests; node: 15 unittest cases + live on gpu0 RTX 5090 (multi-turn, no cache, broken model hidden, VRAM back to idle) + live via cerber — 2026-09-14.

## Perplexity provider + /v1/search
**What:** Perplexity (https://api.perplexity.ai) as an upstream — web-grounded Sonar chat, its Agent API models, and a raw web-search endpoint.
**DoD:**
- `providers.perplexity` config (base_url default `https://api.perplexity.ai`, api_key required); `perplexity` valid in `routing`.
- `/v1/chat/completions` with `sonar*` (built-in prefix: `sonar`, `sonar-pro`, `sonar-reasoning-pro`, `sonar-deep-research`) → Perplexity `POST /chat/completions` (no `/v1`; Bearer key, credential rotation, streaming). Response relayed unchanged, incl. Perplexity's extra `citations` / `search_results`; Perplexity-only request fields (`search_domain_filter`, `search_recency_filter`, `web_search_options`, …) pass through.
- Agent API models (`openai/gpt-5-mini`, `anthropic/claude-sonnet-5`, `perplexity/sonar`, …) are discovered via `GET /v1/models` and routed by exact name; they work on `/v1/responses` (upstream `/v1/responses`), not on chat completions (upstream 400 relayed).
- `POST /v1/search` (client-key auth like the API) → Perplexity `POST /search`, body passed through unchanged, ranked results relayed. Body must be JSON with a non-empty `query` (string or array) else 400; Perplexity not configured → 501; upstream 4xx relayed; 401/429 rotate keys (all exhausted → 502). Recorded in usage as model `perplexity-search` (request count, no tokens).
- `/llm.md` and `/docs` list `/v1/search`, the `sonar*` route and the chat-vs-responses split.
- Cost: Perplexity chat and `/v1/responses` report their real cost in `usage.cost.total_cost` (includes the per-request search fee, which varies by `search_context_size`); cerber records exactly that — streamed or not — and charges it to the key (see "Usage persistence, cost…"). `/v1/search` reports no cost, so it is charged `usage.pricing["perplexity-search"].request` per successful search (firebat: $0.005). Sonar token prices + `request` fees in pricing are the fallback when a response carries no cost.
**Verified:** openai `WithChatPath` test, server tests (sonar route + chat path, /v1/search forward/errors/auth, llm.md, `TestCost_*` reported cost non-stream/stream/responses + search fee charged to key), config tests, live smoke against api.perplexity.ai via cerber — 2026-09-14.
## Access — allow_localhost
**What:** optional open access for loopback clients, so a local Claude Code (which sends its own token) can use cerber without a matching key.
**DoD:**
- `access.allow_localhost: true` → requests from `127.0.0.1`/`::1` are accepted with any or no key; non-loopback clients still require a configured key.
- Config validation allows empty `access.keys` when `allow_localhost` is true.
- **Attribution is key-first (not RemoteAddr-first).** `authorized()` evaluates a presented key BEFORE the localhost bypass: a static config key → `config`; a managed key → identified, governed (budget/rate enforced even from loopback), and attributed to its name. Only when NO recognised key is presented does a loopback call fall back to the shared `localhost` bucket (an unknown key from loopback lands there too — local scripts are never 401'd for a stale key). This is required so per-program spend still splits by key behind a TLS-terminating reverse proxy (e.g. Caddy), where every request arrives from loopback and RemoteAddr can't distinguish callers — identity comes from the key.
**Verified:** `internal/server` allow-localhost + isLoopback tests + `TestAllowLocalhost_KeyFirstAttribution` (loopback+managed key → attributed to key; loopback no-key/unknown-key → `localhost` + 200) + `TestAllowLocalhost_KeyGovernanceEnforcedFromLoopback` (over-budget key from loopback → 402); live (no-key/any-key localhost → 200) — 2026-07-07.

## TLS impersonation (Docker only)
**What:** in a container, cerber impersonates `api.anthropic.com` so Claude Code treats it as first-party and enables 1M context + tool-search.
**DoD:**
- `cerber --gen-cert` writes a CA + leaf cert for the impersonated host(s) (default `api.anthropic.com`).
- With `tls.enabled`, cerber serves HTTPS on `tls.addr` using the generated cert; with `tls.use_doh`, it resolves the real upstream via DNS-over-HTTPS, bypassing the container's `/etc/hosts` redirect.
- `docker compose -f docker-compose.tls.yml up` runs cerber + Claude Code in a container with `extra_hosts` redirect and `NODE_EXTRA_CA_CERTS`; the host is untouched.
- 1M context + tool-search require Claude Code logged into Max in the container (mount `~/.claude`).
**Verified:** `internal/tlscert` + `internal/upstreamdial` tests + live in-container: `https://api.anthropic.com/healthz`→ok via cerber, real `/v1/messages`→Anthropic via DoH, `claude -p`→"pong" through the impersonation — 2026-06-08.

## Account orchestration (management API)
**What:** list and enable/disable upstream accounts at runtime, without editing files or restarting.
**DoD:**
- `GET /admin/accounts` (authed) lists each credential: name, kind, enabled, cooling_down, and its usage (requests/errors/tokens).
- `POST /admin/accounts/{name}/disable` removes it from rotation; `…/enable` restores it; unknown name → 404.
- Disabled credentials are skipped by selection (`Next`/`NextOf`); change takes effect immediately.
**Verified:** `internal/credential` (SetEnabled/List, 100%) + `internal/server` accounts tests — 2026-06-08.

## Usage persistence, cost, quota, strategy, management key
**What:** usage survives restarts, has cost, shows per-account quota; credential strategy and admin auth are configurable.
**DoD:**
- Usage aggregates persist to `usage.file` (load on start, save every 30s + on SIGINT/SIGTERM); `usage.pricing` (`input`/`output` per 1M tokens, optional flat `request` fee per successful request) yields per-model + total cost in `/admin/stats` and the dashboard. A model is priced by **exact name first, else the longest configured key that is a prefix of it** (so a family key like `claude-opus` prices every dated variant); unpriced models cost 0. An event's cost = the **upstream-reported cost** when the response carries one (`usage.cost.total_cost`, Perplexity), else tokens × price + `request` (errors pay no fee). The part not derived from tokens × pricing is fixed at record time in `Stat.extra_cost` (persisted; may be negative when a reported cost is below the token estimate), so all-time, windowed, per-key and request-log costs add up to the same numbers.
- **Prompt-cache split (Anthropic).** Every Anthropic usage path (native `/v1/messages` and OpenAI-compat translated, stream and non-stream) records `cache_read_tokens` (`cache_read_input_tokens`) and `cache_write_tokens` (`cache_creation_input_tokens`) next to `input_tokens`. `input_tokens` keeps its meaning — TOTAL input incl. cache (fresh + read + write) — so dashboards/budgets/rate limits do not shift; the cache fields are SUBSETS of it. In streams they come from `message_start.usage`; a `message_delta.usage` that repeats them (cumulative) replaces them, and a zero/absent value never erases an earlier one. The fields are on `usage.Event`, `Stat` (so `/admin/stats` totals, `by_credential`, `by_model`, `by_client[].by_model`, `series`, `/admin/accounts`), `RequestEvent` (`/admin/requests`) and the `/admin/usage.csv` columns; all JSON fields are `omitempty` and old `usage.json` loads with zeros (backward compatible). **Pricing:** `usage.pricing.<model>` accepts optional `cache_read` / `cache_write` (per 1M tokens); cost = fresh input (`input − read − write`) × `input` + read × `cache_read` (default 0.1 × `input`) + write × `cache_write` (default 1.25 × `input`) + output × `output`; a split larger than `input_tokens` is clamped. Firebat pricing sets `cache_read: 0.20` for `claude-opus-5-5` and `claude-sonnet-5-5`. Dashboard (`/`, embedded `dashboard.html`): a **cached** column (cache-read tokens + hit rate = cache_read/input_tokens, tooltip and `· w N` for cache-write tokens) in the by-credential and by-model tables, the recent-requests log and the per-key model breakdown, plus a "cached input" card. Providers that report no cache split show `—`.
- `/admin/accounts` includes each account's quota (5h/7d utilization/status/reset) captured passively from Anthropic rate-limit headers.
- `providers.strategy: fill-first` drains one credential before the next (default round-robin).
- `access.management_key`, when set, gates `/admin/*` (Bearer/x-api-key/X-Cerber-Management) instead of client keys.
- Dashboard shows a total-cost card, a per-model **cost** column in the "by model" table, and an accounts table with enable/disable buttons and **5h + 7d quota** columns: utilization % with a bar (amber from 80% or an Anthropic `*warning` status, red + a `limited` flag at 100% or a `rejected` status; the % is floored and capped at 99 below that so `100%` only means limited), tooltip with status, reset time + countdown and when it was captured; a reading older than 1h is dimmed (only requests through that account refresh it); a window whose reset time has passed shows `reset` rather than a stale %; `—` for accounts with no quota data. The table scrolls inside its own box on narrow viewports.
**Verified:** `internal/usage` (Save/Load/cost), `internal/quota` (100%), `internal/credential` (fill-first), `internal/server` (management key) tests — 2026-06-08.

## Analytics (time-series) + embedded UI
**What:** usage over time (hourly) with a chart in the binary-embedded dashboard.
**DoD:**
- The usage tracker keeps hourly buckets (~30-day retention, persisted with the rest); `/admin/stats` returns `series` (chronological hourly requests/errors/tokens).
- The embedded dashboard (`go:embed`, no external/CDN assets) renders a requests/hour SVG chart (last 48h, errors overlaid, hover details) plus cost card and accounts table.
**Verified:** `internal/usage` series test + live (`series` populated, cost computed, dashboard 200) — 2026-06-08.

## Ollama / vLLM provider (local, OpenAI-compatible)
**What:** route selected models to a local ollama/vLLM server (e.g. on a GPU box) over the same OpenAI-compatible passthrough as Grok.
**DoD:**
- `providers.ollama` (base_url, optional credentials; default `http://localhost:11434`) registers an OpenAI-compatible chatter named `ollama`; credentials are optional (keyless local server → a dummy key is injected so rotation works).
- `providers.routing` prefixes select it (local model names are arbitrary); `ollama` is a valid routing provider. Embedding models are routed by explicit prefix (`bge-m3`, `nomic-embed-text`) because discovery sees the tagged name (`bge-m3:latest`) while clients send the bare name; ollama resolves the implicit `:latest`. `POST /v1/embeddings` for those returns 1024-/768-dim vectors via the Forward passthrough.
- **Host-level failover.** Configure hosts either the legacy way — `providers.ollama.base_url` + `fallback_base_urls` (optional, each http(s)) — or explicitly as `providers.ollama.hosts: [{base_url, concurrency}, …]` (first is primary, rest are ordered failover targets; takes precedence over base_url+fallback_base_urls). On a transport error or 5xx from one host, the same request (Chat/Forward/Images) is retried against the next (body rebuilt per attempt). A 4xx is returned as-is (client error, identical on every host) and not retried; with a single host a 5xx is still relayed unchanged. Same models must be pulled on each host. On firebat: gpu0 (GPU) primary, xeon (CPU) backup.
- **Per-host concurrency cap.** `providers.ollama.concurrency` (default 0 = unlimited; must be ≥ 0) is the default per-host in-flight cap; `hosts[].concurrency` overrides it per host (0 = inherit the provider default). A single local box (esp. one GPU) can only serve a few requests at once, so a burst of parallel embedding/chat workflows would otherwise overload it into 5xx/timeout. Each host holds its own semaphore; a slot is held for the whole request (incl. while the client streams the body) and released on body close, so requests beyond a host's cap queue instead of flooding it. A failed host attempt releases that host's slot before failing over. On firebat: gpu0 cap 2, xeon cap 1.
- **Capacity failure ≠ bad credential.** ollama is keyless (a dummy credential is injected so rotation works). A transport error / exhausted-host 5xx does **not** sideline that credential (`WithTransportPenaltyDisabled` → `provider.RotateOpts.PenalizeTransport=false`): such a failure is a capacity/host signal, not an auth failure, and sidelining the only credential would 503 the whole provider (`all upstream credentials are unavailable`) until the exponential backoff expired (up to 30 min) even after the box recovered. Instead the upstream error is relayed (502) and the credential stays usable, so the next request retries immediately. Only a genuine 401/403/429 sidelines a credential.
**Verified:** `internal/config` (defaults/no-creds/bad-url/fallback-url/hosts+concurrency validation/`ResolvedHosts` table) + `internal/provider/openai` failover tests (transport→2nd host, 5xx→2nd host, 4xx-not-retried, all-down→error, single-host-5xx-relayed) + per-host-cap tests (WithHosts cap queues; failover releases the primary slot) + transport-penalty tests (disabled keeps the keyless credential usable / default sidelines) + `internal/server` route tests, all `-race` — 2026-07-07.

## Per-credential health probe + model discovery (all providers)
**What:** cerber periodically validates every credential of every provider and collects the models each provider serves, then uses that for key-health reporting and discovery routing.
**DoD:**
- A background probe runs at startup and every `providers.ollama.probe_interval` (default 60s) calling `ProbeAll`: for each provider, each credential is validated against the upstream — OpenAI-compatible (openai/grok/ollama) and Anthropic-API-key via `GET /v1/models`; Gemini via `GET /v1beta/models?key=` (only models advertising `generateContent` are kept — embeddings, Imagen, Veo, AQA and live/native-audio models are dropped so /v1/models never offers a model that 4xxes on the chat path); Anthropic-OAuth via a zero-cost state check (a present access token is healthy; OAuth can't list models via the API, so the probe returns the curated `anthropic.SubscriptionModels` list — `claude-fable-5-1`, `claude-opus-5-5`, `claude-opus-4-8`, `claude-sonnet-5-5`, `claude-sonnet-5`, `claude-haiku-5-5`, `claude-haiku-4-5-20251001` — so the subscription models still surface in `GET /v1/models` and `/llm.md`). A `401/403` marks the credential invalid (`ErrInvalidCredential`); other errors record the error string; success marks it healthy and contributes its models.
- Per-credential health (`healthy`, `health_error`, `health_checked_at`) is stored and returned by `GET /admin/accounts` (every provider's creds, tagged with `provider`; enable/disable works across all stores).
- `GET /admin/providers` lists each provider: base_url, credential count, healthy-credential count, and the discovered model union.
- Routing: after configured prefixes, a request whose model exactly matches a discovered model (any provider) goes there — arbitrary ollama names (`supergemma4-…`, `hf.co/…`) route to ollama with no prefix config.
- The embedded dashboard shows a providers section (keys-ok ratio + model count) and the accounts table shows a per-key valid/invalid column.
**Verified:** `internal/provider/{openai,anthropic,gemini}` ProbeCredential tests + `internal/server` (ProbeAll key health, discovery routing, providers view, cross-provider accounts) tests; live against gpu0 + cloud keys — 2026-06-08.

## Client keys — dashboard-managed (dynamic, persisted)
**What:** client API keys can be minted, enabled/disabled and deleted at runtime from the dashboard, in addition to the static config keys.
**DoD:**
- A persisted store (`access.keys_file`, default `./data/keys.json`) holds `cer_`-prefixed keys; its enabled keys are accepted alongside the static config keys (so an env-seeded key always works).
- `GET /admin/keys` lists keys redacted (name, enabled, last4, created, last-used — never the secret); `POST /admin/keys {name}` mints one and returns the full secret exactly once (409 on duplicate name, 400 on empty); `POST /admin/keys/{name}/{enable,disable}` toggles; `DELETE /admin/keys/{name}` (or `…/delete`) removes; unknown name → 404; all gated by the admin auth (management key if set, else client key); 503 if no store configured.
- Mutations persist atomically; last-used is stamped on auth and flushed by the periodic saver. The embedded dashboard has a client-keys section (create + reveal-once, enable/disable, delete).
**Verified:** `internal/access` store tests + `internal/server` CRUD/not-configured tests — 2026-06-08.

## Client-key usage & spend (per-key breakdown)
**What:** operators can see, per client key, which models it used, how many tokens, and how much money — cumulatively and persisted.
**DoD:**
- The usage tracker keeps a `byClient` dimension (client key → model → stat), attributed in the single `record()` path from the caller identity (managed key name, or `config`/`localhost` for the operator's own callers). Cumulative (not a rolling window — that is what governance counters are for), persisted with the rest of the aggregates, and survives restart.
- `GET /admin/keys/{name}/usage` (admin-authed) returns the key's `ClientReport`: totals (requests, errors, input/output tokens) + `cost` + a per-model `by_model` breakdown with per-model cost. An unrecognised/unused name returns a **200** zero-valued report (name set, empty `by_model`) so the UI can render a key with no traffic yet — not a 404.
- `/admin/stats` gains `by_client` (same shape, all keys, sorted by requests desc). Cost is computed from `usage.pricing` (unpriced models cost 0), consistent with `by_model`.
- The embedded dashboard's client-keys table shows per-key requests/tokens/spend columns; a key with traffic is expandable to its per-model breakdown (fed from `by_client`, no extra fetch).
**Verified:** `internal/usage` (byClient breakdown/cost, ClientUsage lookup+miss, persist round-trip) + `internal/server` (`TestKeyUsage_PerKeyBreakdown`: auth, totals+cost, unknown-key 200) — 2026-07-02.

## Client-key governance — per-key budgets & rate limits
**What:** each managed (dashboard) client key may carry a rolling cost budget plus rolling request/token rate limits, enforced per request. Static config keys and loopback callers are the operator's own and bypass governance (unlimited).
**DoD:**
- A key's limits are `max_cost_usd` over `budget_period` (default `month`) and `max_requests` / `max_tokens` over `rate_period` (default `minute`); periods are one of `minute|hour|day|week|month` (rolling spans, not calendar-aligned). A zero/absent value for a dimension means unlimited for that dimension.
- Per request, after the key is identified: if its cost window is at/over `max_cost_usd` → **402**; if its request or token window is at/over the limit → **429**; otherwise one request is reserved and the request proceeds. The request slot is reserved on admission, so a request that then fails upstream still counts against `max_requests`. Cost is computed from the configured model pricing (`usage.pricing`); cost+tokens are charged back to the key after the response.
- Streamed responses are charged: native `/v1/messages` and the OpenAI-endpoint→Anthropic translation both parse token usage from the SSE (input incl. cache, output from `message_delta`) and record cost. Streams relayed as-is from an OpenAI-compatible chatter are charged from the last SSE event that carries usage (chat `usage` chunk — Perplexity always sends one, OpenAI only with `stream_options.include_usage` — or a Responses `response.completed`), recorded when the stream ends; on `/v1/chat/completions` cerber injects `include_usage` itself (see "Request compatibility mode"), so OpenAI-dialect chat streams are charged unless the client sends `X-Cerber-Compat: raw`; with no usage event (raw, or passthrough endpoints) the request is recorded without tokens/cost.
- Counters reset when their rolling window elapses, and are **persisted with the key** (survive restart) and flushed by the periodic key-store saver (not on every request).
- `POST /admin/keys/{name}/limits` sets a key's limits from an `access.Limits` JSON body (empty body clears them → unlimited); unknown name → 404, unrecognised period → 400. `GET /admin/keys` and the key store expose each key's `limits` and current-window `usage` (redacted, no secret). **Security:** this is gated by `adminAuthorized` — tamper-proof only when `access.management_key` is set. Without a management key, `/admin/*` falls back to the client-key check, so a capped key could lift its own limits; cerber logs a startup warning when limits are configured without a management key.
- `access.default_key_limits` in config seeds the limits of **newly-created** dashboard keys; existing keys keep their own. Invalid default periods fail config validation.
- The dashboard's client-keys table carries a **budget** column: `spent / cap` plus a bar, coloured neutral <80%, amber ≥80%, red at/over the cap, with a tooltip giving the budget period, the window's reset time, the request/token rate counters against their caps, and — at the cap — that calls are being refused with 402. A key with only rate limits reads `rate only`; a key with no limits reads `unlimited`. Spend is truncated for display (99.98% of a cap reads `$4.99 / $5.00`, not a neutral-looking `$5.00 / $5.00`) and only a key actually at its cap gets a full bar, while any non-zero spend keeps a visible sliver. The over state is **not colour-only** — it carries an `at cap` badge — and the cell is focusable with an `aria-label` mirroring the tooltip. The section heading names the difference between the two money columns (`spend` = the selected time range, `budget` = the key's own rolling window), and the table scrolls inside its own box instead of pushing the page sideways. Because the store resets a window lazily (on the key's next admission), the dashboard treats an **elapsed** window as already reset and shows zero rather than a stale full bar.
- The dashboard **edits** limits too: a `limits` button per key row opens an inline editor (cost budget + `budget per`, max requests / max tokens + `rate per`, periods `minute|hour|day|week|month`). `save` → `POST /admin/keys/{name}/limits` with only the dimensions that are set (a period is sent only alongside its cap); `remove all` (confirmed) POSTs an empty body → unmetered; `cancel` closes. Empty field = no limit for that dimension. One editor at a time; while one is open the 5s auto-refresh does not re-render the keys table, and switching to another key's editor over unsaved typing asks before discarding. The editor row spans all columns and is pinned (`position:sticky`) to the visible left of the horizontally-scrolling keys table, capped to the viewport, so it stays fully reachable at phone width. Errors from the server are shown inline in the form.
**Verified:** `internal/access` limits tests (Admit/Charge/window-reset/Validate/SetLimits/defaults) + `internal/server` governance tests (402/429/charge-from-pricing/admin set) — 2026-06-10. Limits editor: live in-browser check on a local keyless instance (open → prefilled → save $10/day→$25/week+500k tok/min lands in `GET /admin/keys` → budget cell updates; 390px viewport fully reachable; dirty-switch confirm) + admin-UI review — 2026-09-16.

## Model catalog — aliases & multi-provider lookup
**What:** a stable client-facing model name can be aliased to the canonical model a provider actually serves, resolved before routing and before the request reaches upstream; the server can also report every provider that serves a given model (for fallback chains).
**DoD:**
- `providers.model_aliases` (config) maps `alias -> canonical`; resolution is single-hop and case-sensitive. A request whose `model` matches an alias is rewritten so the **canonical** name is used for routing, usage attribution, and the upstream body; all other body fields are preserved. A model with no alias leaves the body byte-for-byte untouched.
- Empty alias or empty target → config validation error.
- `providersForModel(model)` returns the sorted set of providers whose discovered models include the exact name (basis for fallback).
**Verified:** `internal/catalog` tests (resolve/single-hop/nil/copy) + `internal/server` alias tests (upstream body rewrite, untouched-when-no-alias, setModelField) — 2026-06-10.

## Cross-provider/model fallback (OpenAI endpoint)
**What:** on `/v1/chat/completions`, a request whose primary model fails with a retryable error is automatically retried against an ordered list of fallback models (which may live on other providers), before any response bytes are written.
**DoD:**
- Targets are: the requested model first, then either the per-request `X-Cerber-Fallback` header (comma-separated model names, overrides config) or, absent the header, the first `providers.fallbacks` entry whose `model` matches the request model (exact or prefix) — its `to` list in order. Each target is a model name, routed like any other (so a target can resolve to a different provider).
- A target is retried (fall through to the next) only on a **retryable** failure: no credential available / transport error, or an upstream **5xx**. A **4xx** client error and a **2xx** success are terminal (no fallback). Governance 402/429 happen before routing and never trigger fallback.
- Fallback only occurs **before** the response is committed; once streaming/relay has started it is never re-attempted. An unroutable or unconfigured fallback target is skipped; if every target fails, the **last** target's error is surfaced.
- Scope: the OpenAI-compatible endpoint only (output is always OpenAI-format, so cross-provider is coherent). Native `/v1/messages` is unchanged — its resilience remains per-credential rotation (an Anthropic response can't be re-expressed from another provider). Empty `fallbacks[].model`/`to` → config validation error.
**Verified:** `internal/server` fallback tests (anthropic-5xx→chatter, 4xx terminal, header override, all-exhausted→last error, skip-unroutable) + `internal/config` validation — 2026-06-10.

## OpenAI passthrough endpoints (embeddings, completions, responses)
**What:** `/v1/embeddings`, `/v1/completions`, and `/v1/responses` pass an OpenAI-compatible request through to the provider that serves the model, with credential rotation, relaying the response unchanged.
**DoD:**
- Each endpoint (authed like the API) resolves the model alias, routes by model via `route()`, and forwards the body unchanged to the same sub-path on the target provider using a rotated Bearer credential (the OpenAI/grok/ollama providers implement `provider.Forwarder`). The response (OpenAI-format JSON, or SSE when `stream:true`) is relayed via the shared chatter relay, recording request/error and token usage (`usage.prompt_tokens`/`completion_tokens`).
- Unknown model or a model routed to `anthropic` (which serves none of these) → 400; a routed provider lacking `Forwarder` → 501; upstream error status is relayed as-is.
**Verified:** `internal/provider/openai` Forward tests (passthrough URL/auth/body, stream Accept) + `internal/server` endpoint tests (route-to-provider for all three, anthropic/unknown → 400, non-forwarder → 501, upstream-error relay) — 2026-06-10.

## Recent-request log (who called what) + cumulative cost
**What:** a bounded, in-memory log of recent API requests — time, client identity, IP, User-Agent, endpoint, model, upstream account, tokens in/out, and cost — so the operator can see e.g. which agent is hitting ollama. The cumulative dollar value of all priced tokens through cerber is exposed alongside.
**DoD:**
- Every model request (chat/messages/embeddings/completions/responses/images/count_tokens) appends one event to a ring buffer of the last N (config `usage.recent_log`, default 1000); oldest dropped past the cap. The buffer is **in-memory only — never written to disk** (it holds client IPs/UAs).
- Each event captures: time, client (`config` for a static key, `localhost` for loopback, else the managed key name), IP (honouring `X-Forwarded-For` first hop behind a proxy), User-Agent, endpoint path, **provider** (resolved from the served model), model, upstream credential (account), input/output tokens, computed cost, and an error flag.
- **A failed request says why.** Every response with status >= 400 is annotated onto its event with the HTTP `status` cerber returned and a one-line `detail` — the `error.message` (prefixed by `error.type` when present) parsed out of the served body, else the raw body — whitespace-collapsed and capped at 512 chars. A `/v1/*` request that fails *before* any usage is recorded (bad/missing client key, budget/rate refusal) still gets its own event, so no failure is invisible. When credential rotation exhausts the pool, the upstream's own message rides along on the relayed 502.
- `GET /admin/requests` (admin-authed) returns events newest-first as JSON with `count`, filter `total`, `offset`, and `total_cost`. Filters: `?model=` `?provider=` `?credential=` `?client=` `?errors=1` (errored events only); paginate with `?limit=` (default 200) + `?offset=`. The dashboard shows a bottom **"recent requests"** section: last 10 by default, "load more" endless pagination, model/provider/account filter dropdowns and an **"errors only"** checkbox (User-Agent/IP HTML-escaped); a failed row shows its status code as a link that expands the endpoint + full error message; auto-refresh leaves the list alone while the operator is paginating or filtering.
- `total_cost` (also in `/admin/stats`) is the cumulative $ of all priced tokens (per `usage.pricing`); it is derived from the persisted aggregates, so it survives restarts even though the per-request log does not.
**Verified:** `internal/usage` reqlog tests (ring/order, model/provider/credential filter, pagination offset+limit+total, default-cap, annotate + errors-only filter, detail truncation) + `internal/server` tests (captures client/IP/UA/model/tokens/cost via /admin/requests, model filter, error status+detail from an upstream failure, pre-auth 401 recorded, errMessage parsing) — 2026-09-06.

## Self-describing docs (`GET /llm.md`, `GET /docs`)
**What:** two live, **public** (no key) self-describing guides reflecting this instance's config — `/llm.md` (concise markdown for agents) and `/docs` (full HTML reference of every mechanic for humans). Both expose only how to use the API, never secrets.
**DoD:**
- `GET /llm.md` (alias `GET /llms.txt`) returns `text/markdown`; `GET /docs` returns `text/html` (self-contained, inline CSS, **no external/CDN assets** per no-phone-home). Both derive the base URL from the request host/scheme (honours `X-Forwarded-Proto`).
- Both cover: all endpoints (incl. `/v1/embeddings`, `/v1/completions`, `/v1/responses`), the two dialects, model routing + the instance's **aliases**, automatic **fallback** + `X-Cerber-Fallback` (and configured chains), governance **402/429** budgets/rate-limits, the `X-Cerber-*` headers, discovered models per provider, and the admin API. `/docs` additionally shows a warning when no `management_key` gates `/admin`.
**Verified:** `internal/server` TestLLMDoc (+ aliases/fallback), TestDocs (public, html, endpoints, headers, dynamic aliases/fallback/models, no-mgmt warning), TestDocs_ManagementKeyHidesWarning — 2026-06-11.

## Model list, token counting, usage export
**What:** OpenAI-style model listing, Anthropic token counting, and a CSV usage export.
**DoD:**
- `GET /v1/models` (authed like the API) returns `{"object":"list","data":[{id,object:"model",owned_by:<provider>}]}` aggregated from the per-provider discovered models (ProbeAll); sorted by provider.
- `POST /v1/messages/count_tokens` proxies Anthropic's count-tokens endpoint through the pooled credentials (rotation/refresh via the shared dispatch), forwarding the client body unchanged (no Claude Code system injection); Anthropic-only.
- `GET /admin/usage.csv` (admin-authed) exports a section-tagged CSV: total, per-credential, per-model (requests/errors/tokens/cost) and the hourly series (RFC3339 UTC).
**Verified:** `internal/server` TestModelsEndpoint / TestCountTokens / TestUsageCSV; mocks regenerated (Upstream.CountTokens) — 2026-06-08.

## Image generation (`/v1/images/generations`)
**What:** OpenAI-compatible image-generation passthrough to the provider that serves the model (xAI/Grok `grok-imagine-*`, OpenAI `gpt-image-*`/`dall-e-*`).
**DoD:**
- `POST /v1/images/generations` (authed like the API) routes by model via `route()`; the target provider must implement `provider.ImageGenerator` (the OpenAI provider does — grok/openai/ollama). The request body is forwarded unchanged with the provider's Bearer credential (rotation/cooldown via `provider.Rotate`); the response (e.g. `{"data":[{"url"}],"usage"}`) is relayed unchanged.
- Unknown model or `anthropic` (no image gen) → 400; a routed provider that can't generate images → 501. Usage records request/error counts (no token cost for images).
**Verified:** `internal/provider/openai` TestImages_Passthrough + `internal/server` TestImages_RoutedToProvider / ProviderWithoutImageSupport; live grok image via cerber — 2026-06-09.

## xAI / Grok OAuth login (`--xai-login`, device flow)
**What:** log in with a Grok Build / SuperGrok / X Premium+ subscription and use it for Grok inference (chat + images) instead of a pay-per-token API key — the xAI analogue of `--claude-login`.
**DoD:**
- `cerber --xai-login` runs the xAI OAuth2 **device** flow (`auth.x.ai`, public Grok CLI client, scopes incl. `offline_access grok-cli:access`): prints a verification URL + user code (opens a browser unless `--no-browser`), polls the token endpoint, and saves the token under `auth_dir/xai/`. Works headless/remote (no localhost callback).
- At startup the Grok provider merges `auth_dir/xai` OAuth tokens with config API keys into one rotating store; if only OAuth tokens exist (no `providers.grok` block) the provider is still enabled (`config.DefaultGrok`, base `https://api.x.ai`).
- The OpenAI provider sends `Bearer <access_token>` for OAuth credentials (api keys unchanged) and proactively refreshes them before expiry (`offline_access` refresh token), persisting the result. Subscription tokens drive chat + `/v1/images/generations`.
- Trust: only xAI hosts (`auth.x.ai`, `api.x.ai`) are contacted; tokens live in `auth_dir/xai` (0600), never logged.
**Verified:** `internal/auth/xai` (device/poll/refresh) + `internal/auth/login` (Grok device flow) + `internal/provider/openai` (oauth bearer + refresh) tests; device-code start confirmed live against auth.x.ai — 2026-06-09.

## Chat playground (`/chat`)
**What:** an embedded web chat to try a provider/account from the browser — left = conversation, right = raw request/response JSON.
**DoD:**
- `GET /chat` serves an embedded page (no external assets). Model picker is populated from `/v1/models` (filtered to `?provider=` when present, free-text allowed); a credential picker (auto / oauth / key, or a pinned `?cred=<name>`) sets `X-Cerber-Cred`.
- It calls `/v1/chat/completions` with the running conversation; the assistant reply renders on the left and every request + response (or error) is shown as pretty JSON on the right.
- The dashboard links into it: each provider → `/chat?provider=<p>`, each account → `/chat?provider=<p>&cred=<name>` (so you can chat on a specific subscription/key).
- The OpenAI-compatible providers (openai/grok/ollama) honour `X-Cerber-Cred` to pin a credential (`provider.RotateFiltered` + `credential.MatchHeader`, shared with the server), so "chat with this subscription" actually uses it.
**Verified:** `internal/server` TestChatPage + `internal/provider/openai` TestChat_PinsCredentialByHeader; live — 2026-06-09.

## Anthropic prompt-cache breakpoint injection (opt-in)
**What:** cerber can automatically inject `cache_control: {"type":"ephemeral"}` breakpoints into native `/v1/messages` requests so clients that don't set their own (n8n, Flowise, SDKs, plain curl) still benefit from Anthropic prompt caching — big system prompts + tools are cached and re-read instead of re-billed on every call.
**DoD:**
- Off by default: the native path stays a pure byte passthrough unless `providers.anthropic.cache.auto_inject: true`. Config: `strategy` (conservative|moderate|aggressive, default moderate) + `min_tokens` (default 1024); invalid strategy / negative min_tokens fail validation.
- Injection follows Anthropic's prefix-cache order (tools → system → messages), spending a per-strategy breakpoint budget (conservative 2, moderate 3, aggressive 4, hard cap 4): the highest-value marker is the `system` block (caches the tools+system prefix), then a tools-only marker, then message-history markers.
- Non-destructive and safe: if the client already set ANY `cache_control`, cerber does not touch the request (client owns its own breakpoints + the 4-marker budget). A prefix earns a marker only when its estimated size (bytes/4) reaches `min_tokens`. Message breakpoints are placed only on content already in block form — string content is never reshaped. String `system` is converted to a single cached text block (same shape spoof.go already produces). On any parse error the ORIGINAL body is forwarded (injection never fails a request).
- Injection happens in `handleNative` after model canonicalization and before dispatch; OAuth's Claude Code system prefix (prepended later in `Send`) is unaffected. Scope is the native Anthropic path only (not the OpenAI→Anthropic translator).
**Verified:** `internal/provider/anthropic` cache_test.go (table-driven: strategy budgets, string/array system, client-cache_control skip, cumulative gate, malformed-body passthrough) + `internal/server` TestNative_CacheInjection_{ReachesUpstream,DisabledByDefault}; live: `make integration` two identical big-system calls → cache_creation=4802 on write, cache_read=4802 on read; client-supplied cache_control forwarded untouched (200) — 2026-07-03.

## Trust: no phone-home
**What:** cerber's only outbound network destinations are provider APIs being routed to (or hosts explicitly in config).
**DoD:**
- No telemetry/analytics/update-check/auto-asset-download code exists.
- `internal/version` never makes network calls.
**Verified:** `internal/version` is build-info only — 2026-06-07.

## Model blocklist
**What:** ONE global blocklist of model masks that no caller may use — managed keys, config keys and localhost alike. Package `internal/modelblock`; handlers in `internal/server/blocklist.go`.
**DoD:**
- **Masks:** an exact model id or a glob with `*` (`claude-haiku-4-5`, `claude-opus-*`, `claude-fable-*`). Matching is case-insensitive and is tried against BOTH the requested model and the alias-resolved canonical model (`providers.model_aliases`). A mask without `*` also blocks dated/suffixed variants that continue with `-` (`claude-haiku-4-5` blocks `claude-haiku-4-5-20251001`, not `claude-haiku-4-50`). `*` spans any characters, including `-` and `/`.
- **Validation:** a mask is trimmed and lower-cased; empty, containing whitespace/control characters, or longer than 128 bytes is rejected (admin API → 400; invalid `blocked_models` in config → config load error; a corrupt/invalid persisted file aborts start-up rather than silently unblocking everything).
- **Enforcement:** a blocked request gets HTTP **403** and NO upstream call is made, on `POST /v1/chat/completions`, `/v1/messages`, `/v1/messages/count_tokens`, `/v1/responses`, `/v1/completions`, `/v1/embeddings`, `/v1/images/generations`, `/v1/moderations` and `/v1/audio/transcriptions` (model read from the multipart `model` field, default `whisper-1`). Body is `model "X" is blocked on this cerber instance` (X = the name the client sent) in the endpoint's dialect: OpenAI-style `{"error":{"message","type":"invalid_request_error","code":"model_blocked"}}` for the OpenAI endpoints, Anthropic-style `{"type":"error","error":{"type":"permission_error","message"}}` for `/v1/messages` and `count_tokens`. The attempt is recorded in the request log as an error (status 403 + message, visible in the dashboard) with zero tokens and zero cost. `/v1/search` is not model-bearing and is not covered.
- **Fallback:** a blocked primary model on `/v1/chat/completions` is 403 immediately (never silently falls back); blocked entries in `X-Cerber-Fallback` / `providers.fallbacks` chains are skipped, so a fallback never routes TO a blocked model.
- **Discovery:** `GET /v1/models` and the model lists in `/llm.md` hide blocked models; `/llm.md` gains a "Blocked models" section listing the masks. `/admin/providers` still shows the full discovered list (operator view).
- **Sources:** `blocked_models: [...]` (top level of config, documented in `config.example.yaml`) seeds the list; those entries are `source: "config"` and cannot be removed at runtime (409). Operator entries are added/removed at runtime and persisted atomically to `blocked_models.json` next to `usage.file` (JSON array of masks, no secrets; in-memory only when `usage.file` is empty), so they survive restarts/deploys. Persist failure → 500 and unchanged state.
- **Admin API** (management key if configured, else client-key check): `GET /admin/blocked-models` → `{"blocked":[{"mask","source":"config|operator","matches"}]}` (`matches` = currently advertised models the mask covers); `POST /admin/blocked-models` `{"mask":"..."}` → 201 added / 200 already present / 400 invalid; `DELETE /admin/blocked-models?mask=...` or `POST /admin/blocked-models/delete` `{"mask":"..."}` → 200 / 404 unknown / 409 config entry / 400 invalid. All return the updated list.
- **Dashboard:** a "blocked models" section (below client keys) lists masks with source and match count, a remove button for operator entries ("from config" for seeded ones), and an input + "block" button to add; API errors are shown inline.
**Verified:** `internal/modelblock` table-driven matcher/persistence tests; `internal/server` blocklist tests (every endpoint's 403 shape with zero upstream expectations on the mocks, alias-resolved, localhost, fallback skip/primary-403, model-list hiding, admin add/list/remove + restart round-trip, persist-failure 500) and `internal/config` seeding/validation — 2026-10-13.
