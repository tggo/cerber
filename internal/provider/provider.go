// Package provider defines the abstractions shared by upstream provider clients.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/tggo/cerber/internal/credential"
)

// HTTPDoer is the minimal HTTP client surface a provider needs. It is an
// interface so provider clients can be unit-tested against generated mocks
// (mockery) without touching the network. *http.Client satisfies it.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Response is an OpenAI-dialect response produced by a Chatter. Body is the
// OpenAI-format response stream/JSON; the caller must Close it.
type Response struct {
	Status       int
	Header       http.Header
	Body         io.ReadCloser
	Credential   string
	InputTokens  int64
	OutputTokens int64
}

// Chatter handles an OpenAI chat-completions request and returns an OpenAI-format
// response, performing any provider-specific translation internally.
type Chatter interface {
	Name() string
	Chat(ctx context.Context, openaiBody []byte, stream bool, clientHeader http.Header) (*Response, error)
}

// ErrInvalidCredential is returned by a Prober when the upstream rejects a
// credential's auth (e.g. 401/403) — i.e. the key/token is bad, as opposed to a
// transport or server error.
var ErrInvalidCredential = errors.New("provider: credential rejected by upstream")

// Prober is an optional capability: validate a single credential against the
// upstream and report the model IDs it can access. A nil error means the
// credential is valid; ErrInvalidCredential means it was rejected; any other
// error is a transport/unknown failure. models may be empty even when valid
// (e.g. an upstream that has no model-listing for that auth kind).
type Prober interface {
	ProbeCredential(ctx context.Context, c *credential.Credential) (models []string, err error)
}

// ModelFilter is an optional capability: a provider that serves only some of
// the models its prefix would match (Antigravity: an allow-list of globs).
// The server routes a model to it only when Serves returns true.
type ModelFilter interface {
	Serves(model string) bool
}

// FilteredChatter is a Chatter with a ModelFilter (declared for mocking).
type FilteredChatter interface {
	Chatter
	ModelFilter
}

// BaseURLer is an optional capability exposing a provider's upstream base URL
// for the management UI (safe to display).
type BaseURLer interface {
	BaseURL() string
}

// ImageGenerator is an optional capability: a provider that can serve the
// OpenAI-compatible /v1/images/generations endpoint (e.g. xAI/Grok, OpenAI).
type ImageGenerator interface {
	Images(ctx context.Context, openaiBody []byte, clientHeader http.Header) (*Response, error)
}

// Forwarder is an optional capability: a provider that can pass an
// OpenAI-compatible request through to a fixed sub-path (e.g. /v1/embeddings,
// /v1/completions, /v1/responses) with credential rotation, relaying the body
// unchanged. stream toggles SSE for endpoints that support it.
type Forwarder interface {
	Forward(ctx context.Context, subpath string, openaiBody []byte, stream bool, clientHeader http.Header) (*Response, error)
}

// RawForwarder is an optional capability: a provider that can relay a request body **and its
// Content-Type** unchanged, for endpoints that are not JSON — today only
// /v1/audio/transcriptions, which is multipart/form-data carrying an audio file. Forwarder cannot
// serve those: it hard-codes application/json.
type RawForwarder interface {
	ForwardRaw(ctx context.Context, subpath string, body []byte, contentType string, clientHeader http.Header) (*Response, error)
}

// BadRequestError marks a client-side error (e.g. an untranslatable request) so
// callers can map it to HTTP 400 instead of a 502 upstream error.
type BadRequestError struct{ Err error }

func (e *BadRequestError) Error() string { return e.Err.Error() }
func (e *BadRequestError) Unwrap() error { return e.Err }

// RotateOpts tunes credential rotation behaviour.
type RotateOpts struct {
	// PenalizeTransport controls whether a transport error (send returned err,
	// e.g. the host is unreachable or every failover host 5xx'd) sidelines the
	// credential with a cooldown. Auth/rate-limit statuses (401/403/429) always
	// sideline regardless — those reflect on the credential itself.
	//
	// Set false for a keyless local provider (ollama/vLLM) where a transport or
	// exhausted-host 5xx is a capacity/host signal, not a bad credential:
	// sidelining the only (dummy) credential would then 503 the whole provider
	// until the exponential backoff expires (up to 30 min), even after the box
	// recovers — turning a transient overload into a long outage.
	PenalizeTransport bool
}

// Rotate sends through each credential in turn, sidelining (cooldown) any that
// fail with a transport error or an auth/rate-limit status, until one succeeds.
// It returns the successful response, the credential name used, and an error.
// The returned response's Body must be closed by the caller.
func Rotate(ctx context.Context, store *credential.Store, cooldown time.Duration, send func(*credential.Credential) (*http.Response, error)) (*http.Response, string, error) {
	return RotateFilteredOpts(ctx, store, cooldown, nil, send, RotateOpts{PenalizeTransport: true})
}

// RotateFiltered is Rotate restricted to credentials matching match (nil = any),
// so a client can pin a specific account/subscription (see credential.MatchHeader).
func RotateFiltered(ctx context.Context, store *credential.Store, cooldown time.Duration, match func(*credential.Credential) bool, send func(*credential.Credential) (*http.Response, error)) (*http.Response, string, error) {
	return RotateFilteredOpts(ctx, store, cooldown, match, send, RotateOpts{PenalizeTransport: true})
}

// RotateFilteredOpts is RotateFiltered with explicit RotateOpts (see the
// PenalizeTransport note).
func RotateFilteredOpts(ctx context.Context, store *credential.Store, cooldown time.Duration, match func(*credential.Credential) bool, send func(*credential.Credential) (*http.Response, error), opts RotateOpts) (*http.Response, string, error) {
	var lastErr error
	var lastCred string
	for i, n := 0, store.Len(); i < n; i++ {
		cred, err := store.NextOf(match)
		if err != nil {
			return nil, lastCred, err // ErrNoneAvailable
		}
		lastCred = cred.Name()
		resp, err := send(cred)
		if err != nil {
			if ctx.Err() != nil { // client canceled — don't penalize the credential
				return nil, lastCred, ctx.Err()
			}
			lastErr = err
			if opts.PenalizeTransport {
				store.Penalize(cred, cooldown) // exponential backoff on repeated failures
			}
			continue
		}
		if isCredFailure(resp.StatusCode) {
			_ = resp.Body.Close()
			store.Penalize(cred, cooldown)
			lastErr = fmt.Errorf("upstream auth/rate-limit status %d", resp.StatusCode)
			continue
		}
		store.MarkSuccess(cred) // recovered → clear backoff
		return resp, cred.Name(), nil
	}
	if lastErr == nil {
		lastErr = errors.New("no credentials available")
	}
	return nil, lastCred, lastErr
}

func isCredFailure(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}
