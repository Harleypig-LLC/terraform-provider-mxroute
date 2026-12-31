package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultBaseURL is the MXroute REST API root; ClientConfig.BaseURL
	// overrides it (e.g. for tests against an httptest server).
	defaultBaseURL = "https://api.mxroute.com"

	// defaultTimeout bounds a single API request.
	defaultTimeout = 30 * time.Second

	// idleConnTimeout is how long the default client keeps an unused
	// connection. It must stay well below the API's own keep-alive timeout of
	// 5 seconds; newDefaultTransport says why.
	idleConnTimeout = 2 * time.Second
)

// MXroute API error codes — the "code" field of a failed envelope.
const (
	errCodeNotFound    = "NOT_FOUND"
	errCodeConflict    = "CONFLICT"
	errCodeRateLimited = "RATE_LIMITED"
	errCodeServer      = "SERVER_ERROR"
)

// Rate-limit retry policy applied to RATE_LIMITED responses.
const (
	// maxRateLimitRetries bounds how many times a rate-limited request is
	// retried before the RATE_LIMITED error is returned.
	maxRateLimitRetries = 3

	// defaultRetryDelay is used when a 429 carries no usable rate-limit hint.
	defaultRetryDelay = 1 * time.Second

	// maxRetryWait caps how long a single retry will wait.
	maxRetryWait = 60 * time.Second

	// domainChangeCooldown is MXroute's minimum interval between domain adds
	// and removes, shared by both operations per account on each server.
	domainChangeCooldown = 10 * time.Second
)

// Client is a thin REST client for the MXroute API. It sets the three
// authentication headers on every request, unwraps the
// {success, data, error} response envelope, and maps a success:false
// envelope to an *APIError. Resources marshal their own request and
// response types and call Do, so adding a resource never edits this file.
type Client struct {
	baseURL    string
	server     string
	username   string
	apiKey     string
	httpClient *http.Client

	// domainChangeSlot is held for the whole of a domain add or remove,
	// retries included. Changes that waited out the cooldown side by side
	// would wake together, and all but one would spend a retry.
	domainChangeSlot chan struct{}
}

// ClientConfig holds the values needed to reach and authenticate with the
// MXroute API.
type ClientConfig struct {
	// BaseURL overrides the default API root; leave empty for production.
	BaseURL string
	// Server is the mail server hostname sent as X-Server.
	Server string
	// Username is the DirectAdmin username sent as X-Username.
	Username string
	// APIKey is the API key sent as X-API-Key.
	APIKey string
	// HTTPClient overrides the default HTTP client (mainly for tests). It is
	// copied, and the copy never follows redirects whatever its CheckRedirect.
	HTTPClient *http.Client
}

// NewClient builds a Client from cfg, applying defaults for the base URL,
// timeout, and HTTP client.
func NewClient(cfg ClientConfig) *Client {
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	httpClient := http.Client{Timeout: defaultTimeout, Transport: newDefaultTransport()}
	if cfg.HTTPClient != nil {
		httpClient = *cfg.HTTPClient
	}

	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	httpClient.Transport = noRedirectTransport{transport}

	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		server:     cfg.Server,
		username:   cfg.Username,
		apiKey:     cfg.APIKey,
		httpClient: &httpClient,

		domainChangeSlot: make(chan struct{}, 1),
	}
}

// newDefaultTransport returns http.DefaultTransport's settings with a
// connection pool that drops an idle connection before the API does. A
// request sent just as the server closes its connection fails with EOF, and
// nothing shows whether the API acted on it. net/http therefore re-sends only
// methods such as GET, and a POST, PATCH or DELETE would fail the run.
func newDefaultTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}

	transport := base.Clone()
	transport.IdleConnTimeout = idleConnTimeout

	return transport
}

// noRedirectTransport removes the Location header from every redirect, which
// leaves http.Client nothing to follow. Following one would forward the X-*
// authentication headers to the new host: net/http withholds only the
// standard ones, such as Authorization.
//
// CheckRedirect is not enough, because http.Client parses Location before
// calling it and quotes a malformed one, query string included, in its error.
type noRedirectTransport struct {
	next http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t noRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	if isRedirect(resp.StatusCode) {
		resp.Header.Del("Location")
	}

	return resp, nil
}

// isRedirect reports whether status is in the 3xx class.
func isRedirect(status int) bool {
	return status >= http.StatusMultipleChoices && status < http.StatusBadRequest
}

// APIError is a structured MXroute API error — the "error" object of a
// success:false envelope, carrying the HTTP status for context.
type APIError struct {
	// StatusCode is the HTTP status the error arrived with.
	StatusCode int
	// Code is the API error code, e.g. VALIDATION_ERROR or NOT_FOUND.
	Code string
	// Message is the human-readable error message.
	Message string
	// Field names the offending input on a validation error; empty otherwise.
	Field string
	// RetryAfter is the delay before retrying a RATE_LIMITED request, taken
	// from the Retry-After / X-RateLimit-Reset headers, or not positive when
	// the response gives no usable hint (rateLimitWait then backs off
	// exponentially); a domain change without a Retry-After gets at least
	// domainChangeCooldown. Zero for non-rate-limit errors.
	RetryAfter time.Duration
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("mxroute API %s (HTTP %d): %s [field: %s]", e.Code, e.StatusCode, e.Message, e.Field)
	}

	return fmt.Sprintf("mxroute API %s (HTTP %d): %s", e.Code, e.StatusCode, e.Message)
}

// IsNotFound reports whether err is an *APIError with a NOT_FOUND code —
// the signal a resource's Read uses to drop the resource from state.
func IsNotFound(err error) bool {
	return apiErrorHasCode(err, errCodeNotFound)
}

// IsConflict reports whether err is an *APIError with a CONFLICT code — the
// resource already exists (e.g. a create against an existing name).
func IsConflict(err error) bool {
	return apiErrorHasCode(err, errCodeConflict)
}

// IsRateLimited reports whether err is an *APIError with a RATE_LIMITED code.
// The client already retries these; a surfaced RATE_LIMITED means the retries
// were exhausted.
func IsRateLimited(err error) bool {
	return apiErrorHasCode(err, errCodeRateLimited)
}

// apiErrorHasCode reports whether err is an *APIError carrying code.
func apiErrorHasCode(err error, code string) bool {
	var apiErr *APIError

	return errors.As(err, &apiErr) && apiErr.Code == code
}

// envelope is the {success, data, error} wrapper every response carries.
type envelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *envelopeError  `json:"error"`
}

// envelopeError is the "error" object of a failed envelope.
type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field"`
}

// pathSeg percent-encodes a user-supplied value for safe inclusion as a single
// URL path segment (RFC 3986). Identifiers such as a spam-list entry
// (`*@spammer.test`), a forwarder alias, or a mailbox local-part can contain
// characters — notably `/`, `#`, `?`, and spaces — that break a raw
// concatenated path (a `/` in an entry silently becomes an extra path segment,
// so the DELETE misses and the entry is never removed). Callers wrap each
// user-controlled leaf segment with this; the fixed, validated `domain`
// segment is left as-is (it is a DNS hostname with no such characters).
//
// Note: url.PathEscape encodes the wildcard `*` (to `%2A`) but leaves some
// RFC-valid pchar such as `@` and `+` unescaped, as a compliant server accepts
// them. If the MXroute API is found to require those percent-encoded too,
// switch to a stricter encoder — see the TODO.
func pathSeg(s string) string {
	return url.PathEscape(s)
}

// Do executes an authenticated request against path (for example
// "/domains" or "/domains/example.com/email-accounts"). When body is
// non-nil it is JSON-encoded as the request body; when out is non-nil the
// envelope's data field is unmarshaled into it. A success:false envelope, or
// any 4xx or 5xx status whatever its body, is returned as an *APIError;
// transport and decoding problems are returned as wrapped errors. A redirect
// (3xx) is never followed and is always an error.
//
// A RATE_LIMITED (429) response is retried up to maxRateLimitRetries times,
// waiting the interval the response advertises (Retry-After /
// X-RateLimit-Reset) before each retry. A 429 rejects the request before it
// takes effect, so retrying is safe for every method.
//
// Domain adds and removes run one at a time per Client, because MXroute
// accepts only one every domainChangeCooldown.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	var bodyBytes []byte

	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request body: %w", err)
		}

		bodyBytes = encoded
	}

	domainChange := isDomainChange(method, path)

	if domainChange {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case c.domainChangeSlot <- struct{}{}:
			defer func() { <-c.domainChangeSlot }()
		}
	}

	for attempt := 0; ; attempt++ {
		err := c.doOnce(ctx, method, path, bodyBytes, out)

		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != errCodeRateLimited {
			return err
		}

		if attempt >= maxRateLimitRetries {
			if domainChange {
				return fmt.Errorf("%w (gave up after %d retries). MXroute allows one domain add or remove every %s per account on each server, "+
					"and changes made in the panel or by another Terraform run count too. "+
					"Wait for those to finish, then run Terraform again",
					err, maxRateLimitRetries, domainChangeCooldown)
			}

			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-time.After(rateLimitWait(attempt, apiErr.RetryAfter)):
		}
	}
}

// isDomainChange reports whether a request adds or removes a domain, the two
// operations that share MXroute's domain-change cooldown. Requests below a
// domain, such as its pointers, are not subject to it.
func isDomainChange(method, path string) bool {
	switch method {
	case http.MethodPost:
		return path == "/domains"

	case http.MethodDelete:
		domain, ok := strings.CutPrefix(path, "/domains/")

		return ok && !strings.Contains(domain, "/")

	default:
		return false
	}
}

// rateLimitWait returns how long to wait before retrying a rate-limited
// request on the given zero-based attempt. hintedWait is the server-advertised
// delay from retryAfterFromHeaders, or not positive when the response gave
// no usable hint — in which case an exponential backoff (defaultRetryDelay
// doubling each attempt: 1s, 2s, 4s, …) is used instead of a flat delay. The
// result is capped at maxRetryWait.
func rateLimitWait(attempt int, hintedWait time.Duration) time.Duration {
	wait := hintedWait
	if wait <= 0 {
		wait = defaultRetryDelay << attempt
	}

	if wait > maxRetryWait {
		wait = maxRetryWait
	}

	return wait
}

// doOnce performs a single request/response cycle for Do.
func (c *Client) doOnce(ctx context.Context, method, path string, bodyBytes []byte, out any) error {
	var reqBody io.Reader

	if bodyBytes != nil {
		reqBody = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}

	req.Header.Set("X-Server", c.server)
	req.Header.Set("X-Username", c.username)
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")

	if bodyBytes != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if isRedirect(resp.StatusCode) {
		return fmt.Errorf("%s %s: unexpected redirect response (HTTP %d); the redirect was not followed, "+
			"so that the MXroute credentials are not sent to another address", method, path, resp.StatusCode)
	}

	// With an error status, a body that breaks off is handled below like any
	// other that cannot be decoded: the status is what matters.
	raw, err := io.ReadAll(resp.Body)
	if err != nil && resp.StatusCode < http.StatusBadRequest {
		return fmt.Errorf("reading response body: %w", err)
	}

	// A successful DELETE or PATCH may return 204 with an empty body and no
	// envelope to decode.
	if len(bytes.TrimSpace(raw)) == 0 {
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return nil
		}

		return newAPIError(resp, isDomainChange(method, path), nil)
	}

	var env envelope

	if err := json.Unmarshal(raw, &env); err != nil {
		// A proxy in front of the API can answer with a page of its own.
		if resp.StatusCode >= http.StatusBadRequest {
			return newAPIError(resp, isDomainChange(method, path), nil)
		}

		return fmt.Errorf("decoding response envelope (%s %s, HTTP %d): %w", method, path, resp.StatusCode, err)
	}

	if !env.Success || resp.StatusCode >= http.StatusBadRequest {
		return newAPIError(resp, isDomainChange(method, path), env.Error)
	}

	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decoding response data (%s %s): %w", method, path, err)
		}
	}

	return nil
}

// newAPIError builds the *APIError for a failed response. envErr is the
// envelope's error object, or nil when the response had none; the HTTP status
// supplies whatever it leaves out.
func newAPIError(resp *http.Response, domainChange bool, envErr *envelopeError) *APIError {
	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		Code:       errCodeServer,
		Message:    http.StatusText(resp.StatusCode),
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		apiErr.Code = errCodeRateLimited
	}

	if envErr != nil {
		apiErr.Field = envErr.Field

		if envErr.Code != "" {
			apiErr.Code = envErr.Code
		}

		if envErr.Message != "" {
			apiErr.Message = envErr.Message
		}
	}

	// Statuses such as 520, which some proxies send, have no standard text.
	if apiErr.Message == "" {
		apiErr.Message = "no further details in the response"
	}

	if apiErr.Code == errCodeRateLimited {
		apiErr.RetryAfter = retryAfterFromHeaders(resp.Header, domainChange)
	}

	return apiErr
}

// retryAfterFromHeaders derives the wait before retrying a rate-limited
// request from the response headers, preferring Retry-After (seconds) then
// X-RateLimit-Reset (a Unix timestamp). It returns a duration that is not
// positive when the response carries no usable hint, signaling the caller
// (rateLimitWait) to apply its own exponential backoff. A Retry-After of 0 or
// a reset already past is no hint: taken literally on every retry, it would
// spend them all at once.
//
// X-RateLimit-Reset describes the general API allowance, not the domain-change
// cooldown, so without a Retry-After a domain change waits at least
// domainChangeCooldown.
func retryAfterFromHeaders(h http.Header, domainChange bool) time.Duration {
	if ra := h.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}

	var wait time.Duration

	if reset := h.Get("X-RateLimit-Reset"); reset != "" {
		if ts, err := strconv.ParseInt(reset, 10, 64); err == nil {
			wait = time.Until(time.Unix(ts, 0))
		}
	}

	if domainChange {
		wait = max(wait, domainChangeCooldown)
	}

	return wait
}
