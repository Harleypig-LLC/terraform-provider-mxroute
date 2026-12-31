package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// newTestClient returns a Client pointed at srv with canned credentials.
func newTestClient(srv *httptest.Server) *Client {
	return NewClient(ClientConfig{
		BaseURL:    srv.URL,
		Server:     "heracles.mxrouting.net",
		Username:   "harleypi",
		APIKey:     "test-key",
		HTTPClient: srv.Client(),
	})
}

func TestDoSetsAuthHeadersAndDecodesData(t *testing.T) {
	var gotHeaders http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":["example.com","harleypig.com"]}`))
	}))
	defer srv.Close()

	client := newTestClient(srv)

	var domains []string
	if err := client.Do(t.Context(), http.MethodGet, "/domains", nil, &domains); err != nil {
		t.Fatalf("Do returned error: %v", err)
	}

	want := []string{"example.com", "harleypig.com"}
	if !slices.Equal(domains, want) {
		t.Errorf("domains = %v, want %v", domains, want)
	}

	for header, wantValue := range map[string]string{
		"X-Server":   "heracles.mxrouting.net",
		"X-Username": "harleypi",
		"X-API-Key":  "test-key",
	} {
		if got := gotHeaders.Get(header); got != wantValue {
			t.Errorf("header %s = %q, want %q", header, got, wantValue)
		}
	}
}

func TestDoSendsJSONBody(t *testing.T) {
	var (
		gotBody        map[string]any
		gotContentType string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"success":true,"data":{"domain":"example.com","ssl_enabled":true}}`))
	}))
	defer srv.Close()

	client := newTestClient(srv)

	var out struct {
		Domain     string `json:"domain"`
		SSLEnabled bool   `json:"ssl_enabled"`
	}

	body := map[string]string{"domain": "example.com"}
	if err := client.Do(t.Context(), http.MethodPost, "/domains", body, &out); err != nil {
		t.Fatalf("Do returned error: %v", err)
	}

	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}

	if gotBody["domain"] != "example.com" {
		t.Errorf("request body domain = %v, want example.com", gotBody["domain"])
	}

	if out.Domain != "example.com" || !out.SSLEnabled {
		t.Errorf("decoded out = %+v, want {example.com true}", out)
	}
}

func TestDoMapsErrorEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"success":false,"error":{"code":"VALIDATION_ERROR","message":"Invalid domain format","field":"domain"}}`))
	}))
	defer srv.Close()

	client := newTestClient(srv)

	err := client.Do(t.Context(), http.MethodPost, "/domains", map[string]string{"domain": "bad"}, nil)

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v (%T), want *APIError", err, err)
	}

	if apiErr.Code != "VALIDATION_ERROR" || apiErr.Field != "domain" || apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("apiErr = %+v", apiErr)
	}
}

func TestIsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"success":false,"error":{"code":"NOT_FOUND","message":"Domain not found"}}`))
	}))
	defer srv.Close()

	client := newTestClient(srv)

	err := client.Do(t.Context(), http.MethodGet, "/domains/missing.com", nil, nil)
	if !IsNotFound(err) {
		t.Fatalf("IsNotFound(%v) = false, want true", err)
	}

	if IsNotFound(nil) {
		t.Error("IsNotFound(nil) = true, want false")
	}

	if IsNotFound(errors.New("boom")) {
		t.Error("IsNotFound(non-API error) = true, want false")
	}
}

func TestDoEmptyBodySuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(srv)

	if err := client.Do(t.Context(), http.MethodDelete, "/domains/example.com", nil, nil); err != nil {
		t.Fatalf("Do returned error on 204: %v", err)
	}
}

func TestDoMalformedEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{not json`))
	}))
	defer srv.Close()

	client := newTestClient(srv)

	err := client.Do(t.Context(), http.MethodGet, "/domains", nil, nil)
	if err == nil {
		t.Fatal("Do returned nil, want decode error")
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) {
		t.Errorf("error mapped to *APIError, want raw decode error: %v", err)
	}
}

// Go forwards the X-* authentication headers to a redirect's target, so the
// target must never be contacted, whichever HTTP client is in use.
func TestDoRefusesRedirect(t *testing.T) {
	clients := []struct {
		name       string
		httpClient *http.Client
	}{
		{"default client", nil},
		{"injected client", &http.Client{}},
		{"injected client that allows redirects", &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
		}},
	}

	statuses := []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	}

	for _, tc := range clients {
		for _, status := range statuses {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(fmt.Sprintf("%s %d %s", tc.name, status, method), func(t *testing.T) {
					var targetCalls atomic.Int32

					target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						targetCalls.Add(1)
						_, _ = w.Write([]byte(`{"success":true}`))
					}))
					defer target.Close()

					api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Location", target.URL+"/login?token=query-value")
						w.WriteHeader(status)
						_, _ = w.Write([]byte("<html><body>Moved</body></html>"))
					}))
					defer api.Close()

					client := NewClient(ClientConfig{
						BaseURL:    api.URL,
						APIKey:     "test-key",
						HTTPClient: tc.httpClient,
					})

					err := client.Do(t.Context(), method, "/x", map[string]string{"k": "v"}, nil)

					if got := targetCalls.Load(); got != 0 {
						t.Errorf("redirect target received %d requests, want 0", got)
					}

					checkRedirectError(t, err, status)
				})
			}
		}
	}
}

// checkRedirectError checks that err reports a refused redirect without
// repeating the "query-value" the tests put in the Location query string.
func checkRedirectError(t *testing.T, err error, status int) {
	t.Helper()

	if err == nil {
		t.Fatal("Do returned nil, want a redirect error")
	}

	for _, want := range []string{fmt.Sprintf("HTTP %d", status), "redirect was not followed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	if strings.Contains(err.Error(), "query-value") {
		t.Errorf("error %q repeats the Location query string", err)
	}
}

func TestDoRefusesUnusualRedirect(t *testing.T) {
	tests := []struct {
		name     string
		location string
		body     string
	}{
		{"malformed path in Location", "https://example.test/%zz?token=query-value", ""},
		{"malformed host in Location", "https://bad host/?token=query-value", ""},
		{"malformed IPv6 address in Location", "https://[::1/?token=query-value", ""},
		{"no Location", "", ""},
		{"success envelope", "https://example.test/?token=query-value", `{"success":true}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int

			client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
				calls++

				if tt.location != "" {
					w.Header().Set("Location", tt.location)
				}

				w.WriteHeader(http.StatusFound)
				_, _ = w.Write([]byte(tt.body))
			})

			err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)

			checkRedirectError(t, err, http.StatusFound)

			if calls != 1 {
				t.Errorf("calls = %d, want 1", calls)
			}
		})
	}
}

func TestNewClientLeavesInjectedClientUnchanged(t *testing.T) {
	injected := &http.Client{Timeout: time.Minute}

	client := NewClient(ClientConfig{HTTPClient: injected})

	if injected.Transport != nil {
		t.Error("NewClient changed the caller's Transport")
	}

	if client.httpClient.Timeout != time.Minute {
		t.Errorf("timeout = %v, want the injected client's %v", client.httpClient.Timeout, time.Minute)
	}
}

// wrappedTransport returns the *http.Transport inside client's
// noRedirectTransport.
func wrappedTransport(t *testing.T, client *Client) *http.Transport {
	t.Helper()

	wrapper, ok := client.httpClient.Transport.(noRedirectTransport)
	if !ok {
		t.Fatalf("transport is %T, want noRedirectTransport", client.httpClient.Transport)
	}

	transport, ok := wrapper.next.(*http.Transport)
	if !ok {
		t.Fatalf("wrapped transport is %T, want *http.Transport", wrapper.next)
	}

	return transport
}

func TestNewClientDefaultTransport(t *testing.T) {
	client := NewClient(ClientConfig{})

	if client.httpClient.Timeout != defaultTimeout {
		t.Errorf("client timeout = %v, want %v", client.httpClient.Timeout, defaultTimeout)
	}

	transport := wrappedTransport(t, client)

	shared, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}

	if transport.Proxy == nil {
		t.Error("Proxy is nil, so the proxy environment variables are ignored")
	}

	if transport.TLSHandshakeTimeout != shared.TLSHandshakeTimeout {
		t.Errorf("TLSHandshakeTimeout = %v, want %v", transport.TLSHandshakeTimeout, shared.TLSHandshakeTimeout)
	}

	if transport == shared {
		t.Error("the client uses http.DefaultTransport itself, want a copy")
	}

	// Compared with the provider's value, not with one read before NewClient:
	// an earlier test's NewClient would already have changed that one.
	if shared.IdleConnTimeout == idleConnTimeout {
		t.Errorf("NewClient set http.DefaultTransport's IdleConnTimeout to %v", idleConnTimeout)
	}
}

func TestNewClientDefaults(t *testing.T) {
	client := NewClient(ClientConfig{Server: "s", Username: "u", APIKey: "k"})
	if client.baseURL != defaultBaseURL {
		t.Errorf("baseURL = %q, want %q", client.baseURL, defaultBaseURL)
	}

	if client.httpClient == nil {
		t.Error("httpClient is nil, want default")
	}

	trimmed := NewClient(ClientConfig{BaseURL: "https://example.test/"})
	if trimmed.baseURL != "https://example.test" {
		t.Errorf("baseURL = %q, want trailing slash trimmed", trimmed.baseURL)
	}
}

// idleClosingServer is an API whose connections close after sitting idle for
// idleTimeout. The close is modeled from the client's side of the race: a
// request that arrives too late is read but never answered, as when it crosses
// the server's close on the wire. It serves in-memory pipes, because a real
// socket would stop synctest's fake clock from advancing.
type idleClosingServer struct {
	idleTimeout time.Duration
	dials       atomic.Int32
	answered    atomic.Int32
}

func (s *idleClosingServer) dial(context.Context, string, string) (net.Conn, error) {
	s.dials.Add(1)

	clientEnd, serverEnd := net.Pipe()

	go s.serve(serverEnd)

	return clientEnd, nil
}

func (s *idleClosingServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	reader := bufio.NewReader(conn)
	idleSince := time.Now()

	for {
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}

		_, _ = io.Copy(io.Discard, req.Body)

		if time.Since(idleSince) >= s.idleTimeout {
			return
		}

		s.answered.Add(1)

		if _, err := io.WriteString(conn, "HTTP/1.1 204 No Content\r\n\r\n"); err != nil {
			return
		}

		idleSince = time.Now()
	}
}

func TestDoWriteAfterIdleGap(t *testing.T) {
	const serverIdleTimeout = 5 * time.Second // what api.mxroute.com advertises

	// The injected client has the idle timeout the provider used to run with. Its
	// failure shows that the server reproduces the race, and that a caller's
	// transport is used as given.
	injected := &http.Client{Transport: &http.Transport{IdleConnTimeout: 90 * time.Second}}

	tests := []struct {
		name       string
		httpClient *http.Client
		method     string
		gap        time.Duration
		wantDials  int32
		wantEOF    bool
	}{
		{"default client reuses a fresh connection", nil, http.MethodPost, time.Second, 1, false},
		{"default client POST well before the close", nil, http.MethodPost, 3 * time.Second, 2, false},
		{"default client POST just before the close", nil, http.MethodPost, serverIdleTimeout - time.Millisecond, 2, false},
		{"default client POST at the close", nil, http.MethodPost, serverIdleTimeout, 2, false},
		{"default client PATCH at the close", nil, http.MethodPatch, serverIdleTimeout, 2, false},
		{"default client DELETE at the close", nil, http.MethodDelete, serverIdleTimeout, 2, false},
		{"injected long-idle client POST at the close", injected, http.MethodPost, serverIdleTimeout, 1, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &idleClosingServer{idleTimeout: serverIdleTimeout}
				client := NewClient(ClientConfig{BaseURL: "http://mxroute.test", HTTPClient: tt.httpClient})

				// A clone, so that a shared transport is never redirected here.
				transport := wrappedTransport(t, client).Clone()
				transport.Proxy = nil
				transport.DialContext = server.dial
				client.httpClient.Transport = noRedirectTransport{transport}

				defer transport.CloseIdleConnections()

				const path = "/domains/example.com/pointers"

				if err := client.Do(t.Context(), http.MethodGet, path, nil, nil); err != nil {
					t.Fatalf("first request: %v", err)
				}

				time.Sleep(tt.gap)

				err := client.Do(t.Context(), tt.method, path, map[string]string{"pointer": "example.net"}, nil)

				wantAnswered := int32(2)

				if tt.wantEOF {
					wantAnswered = 1

					if !errors.Is(err, io.EOF) {
						t.Errorf("error = %v, want EOF", err)
					}
				} else if err != nil {
					t.Errorf("%s after %v idle: %v", tt.method, tt.gap, err)
				}

				if got := server.dials.Load(); got != tt.wantDials {
					t.Errorf("connections = %d, want %d", got, tt.wantDials)
				}

				if got := server.answered.Load(); got != wantAnswered {
					t.Errorf("requests answered = %d, want %d", got, wantAnswered)
				}
			})
		})
	}
}

func TestDoMapsAllErrorCodes(t *testing.T) {
	cases := []struct {
		code   string
		status int
	}{
		{"VALIDATION_ERROR", http.StatusBadRequest},
		{"UNAUTHORIZED", http.StatusUnauthorized},
		{"FORBIDDEN", http.StatusForbidden},
		{"NOT_FOUND", http.StatusNotFound},
		{"CONFLICT", http.StatusConflict},
		{"BUSINESS_ERROR", http.StatusUnprocessableEntity},
		{"RATE_LIMITED", http.StatusTooManyRequests},
		{"SERVER_ERROR", http.StatusInternalServerError},
	}

	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprintf(w, `{"success":false,"error":{"code":%q,"message":"boom"}}`, tc.code)
				})

				err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)

				var apiErr *APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("error = %v (%T), want *APIError", err, err)
				}

				if apiErr.Code != tc.code || apiErr.StatusCode != tc.status {
					t.Errorf("got code=%q status=%d, want code=%q status=%d", apiErr.Code, apiErr.StatusCode, tc.code, tc.status)
				}
			})
		})
	}
}

func TestDoRetriesOnRateLimit(t *testing.T) {
	var calls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++

		if calls == 1 {
			w.Header().Set("Retry-After", "1")
			writeRateLimited(w)

			return
		}

		_, _ = w.Write([]byte(`{"success":true,"data":{"ok":true}}`))
	}))
	defer srv.Close()

	client := newTestClient(srv)

	var out struct {
		OK bool `json:"ok"`
	}

	if err := client.Do(t.Context(), http.MethodGet, "/x", nil, &out); err != nil {
		t.Fatalf("Do returned error after a retryable 429: %v", err)
	}

	if calls != 2 {
		t.Errorf("calls = %d, want 2 (one 429 then one success)", calls)
	}

	if !out.OK {
		t.Error("response not decoded after retry")
	}
}

// A Retry-After of 0 on every response must not use up the retries at once.
func TestDoRateLimitExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int

		client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
			calls++

			w.Header().Set("Retry-After", "0")
			writeRateLimited(w)
		})

		start := time.Now()

		err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)
		if !IsRateLimited(err) {
			t.Fatalf("want RATE_LIMITED after exhausting retries, got %v", err)
		}

		if calls != maxRateLimitRetries+1 {
			t.Errorf("calls = %d, want %d (initial + retries)", calls, maxRateLimitRetries+1)
		}

		if got, want := time.Since(start), 7*defaultRetryDelay; got != want {
			t.Errorf("retries took %v, want %v (1s, 2s, 4s)", got, want)
		}

		if strings.Contains(err.Error(), "domain add or remove") {
			t.Errorf("error %q names the domain limit on another endpoint", err)
		}
	})
}

// A proxy in front of the API can answer 429 without the API's envelope.
func TestDoRetriesRateLimitWithoutErrorCode(t *testing.T) {
	bodies := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"HTML", "<html><body>429 Too Many Requests</body></html>"},
		{"foreign JSON", `{"message":"slow down"}`},
		{"JSON of another shape", `{"error":"slow down"}`},
		{"envelope without a code", `{"success":false,"error":{"message":"slow down"}}`},
	}

	requests := []struct {
		method     string
		path       string
		retryAfter string
		want       time.Duration
	}{
		{http.MethodGet, "/domains", "7", 7 * time.Second},
		{http.MethodPost, "/domains", "", domainChangeCooldown},
	}

	for _, body := range bodies {
		for _, req := range requests {
			t.Run(body.name+" "+req.method, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var calls int

					client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
						calls++

						if calls > 1 {
							w.WriteHeader(http.StatusNoContent)

							return
						}

						if req.retryAfter != "" {
							w.Header().Set("Retry-After", req.retryAfter)
						}

						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(body.body))
					})

					start := time.Now()

					if err := client.Do(t.Context(), req.method, req.path, nil, nil); err != nil {
						t.Fatalf("Do returned error after a retryable 429: %v", err)
					}

					if calls != 2 {
						t.Errorf("calls = %d, want 2 (one 429 then one success)", calls)
					}

					if got := time.Since(start); got != req.want {
						t.Errorf("waited %v, want %v", got, req.want)
					}
				})
			})
		}
	}
}

// A 429 that names another error is that error, not a rate limit.
func TestDoOtherErrorCodeOn429NotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int

		client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
			calls++

			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"error":{"code":"BUSINESS_ERROR","message":"m"}}`))
		})

		start := time.Now()

		err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)
		if !apiErrorHasCode(err, "BUSINESS_ERROR") {
			t.Errorf("error = %v, want BUSINESS_ERROR", err)
		}

		if calls != 1 {
			t.Errorf("calls = %d, want 1", calls)
		}

		if got := time.Since(start); got != 0 {
			t.Errorf("waited %v, want 0s", got)
		}
	})
}

func TestDoErrorWithoutMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"error":{}}`))
		})

		err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)

		const want = "mxroute API RATE_LIMITED (HTTP 429): Too Many Requests"
		if err == nil || err.Error() != want {
			t.Errorf("error = %v, want %q", err, want)
		}
	})
}

// A gateway in front of the API can fail with a page of its own, in place of
// the API's envelope.
func TestDoReportsStatusOfNonJSONError(t *testing.T) {
	const page = "<html>\n<body>page-content</body>\n</html>"

	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"400 HTML", http.StatusBadRequest, page, "mxroute API SERVER_ERROR (HTTP 400): Bad Request"},
		{"502 HTML", http.StatusBadGateway, page, "mxroute API SERVER_ERROR (HTTP 502): Bad Gateway"},
		{"503 HTML", http.StatusServiceUnavailable, page, "mxroute API SERVER_ERROR (HTTP 503): Service Unavailable"},
		{"503 plain text", http.StatusServiceUnavailable, "page-content", "mxroute API SERVER_ERROR (HTTP 503): Service Unavailable"},
		{"502 JSON of another shape", http.StatusBadGateway, `{"error":"page-content"}`, "mxroute API SERVER_ERROR (HTTP 502): Bad Gateway"},
		{"status without a standard text", 520, page, "mxroute API SERVER_ERROR (HTTP 520): no further details in the response"},
		{"404 HTML", http.StatusNotFound, page, "mxroute API SERVER_ERROR (HTTP 404): Not Found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int

			client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
				calls++

				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})

			err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)
			if err == nil || err.Error() != tt.want {
				t.Errorf("error = %v, want %q", err, tt.want)
			}

			// A page's 404 may be about the gateway, so it must not make a
			// Read drop the resource from state.
			if IsNotFound(err) {
				t.Error("IsNotFound = true, want false")
			}

			if calls != 1 {
				t.Errorf("calls = %d, want 1", calls)
			}
		})
	}
}

// The HTTP status decides when it contradicts the envelope.
func TestDoErrorStatusWithSuccessEnvelope(t *testing.T) {
	const body = `{"success":true,"data":{"ok":true}}`

	t.Run("429 is retried", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls int

			client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
				calls++

				if calls == 1 {
					w.Header().Set("Retry-After", "7")
					w.WriteHeader(http.StatusTooManyRequests)
				}

				_, _ = w.Write([]byte(body))
			})

			start := time.Now()

			if err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil); err != nil {
				t.Fatalf("Do returned error after a retryable 429: %v", err)
			}

			if calls != 2 {
				t.Errorf("calls = %d, want 2 (one 429 then one success)", calls)
			}

			if got, want := time.Since(start), 7*time.Second; got != want {
				t.Errorf("waited %v, want %v", got, want)
			}
		})
	})

	for status, want := range map[int]string{
		http.StatusBadRequest:          "mxroute API SERVER_ERROR (HTTP 400): Bad Request",
		http.StatusInternalServerError: "mxroute API SERVER_ERROR (HTTP 500): Internal Server Error",
	} {
		t.Run(fmt.Sprintf("%d is an error", status), func(t *testing.T) {
			client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			})

			err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)
			if err == nil || err.Error() != want {
				t.Errorf("error = %v, want %q", err, want)
			}
		})
	}
}

// cutOffTransport answers with each status in turn, and a body that breaks off
// before its end.
type cutOffTransport struct {
	statuses []int
	calls    int
}

func (c *cutOffTransport) RoundTrip(*http.Request) (*http.Response, error) {
	status := c.statuses[c.calls]
	c.calls++

	body := io.MultiReader(strings.NewReader(`{"succ`), iotest.ErrReader(io.ErrUnexpectedEOF))

	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}, nil
}

func TestDoBodyCutOff(t *testing.T) {
	tests := []struct {
		name     string
		statuses []int
		want     string
	}{
		{"502", []int{502}, "mxroute API SERVER_ERROR (HTTP 502): Bad Gateway"},
		{"429 is retried", []int{429, 502}, "mxroute API SERVER_ERROR (HTTP 502): Bad Gateway"},
		{"200", []int{200}, "reading response body: unexpected EOF"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &cutOffTransport{statuses: tt.statuses}
				client := NewClient(ClientConfig{HTTPClient: &http.Client{Transport: transport}})

				err := client.Do(t.Context(), http.MethodGet, "/x", nil, nil)
				if err == nil || err.Error() != tt.want {
					t.Errorf("error = %v, want %q", err, tt.want)
				}

				if transport.calls != len(tt.statuses) {
					t.Errorf("calls = %d, want %d", transport.calls, len(tt.statuses))
				}
			})
		})
	}
}

func TestErrorHelpers(t *testing.T) {
	if !IsConflict(&APIError{Code: "CONFLICT"}) {
		t.Error("IsConflict(CONFLICT) = false")
	}

	if IsConflict(&APIError{Code: "NOT_FOUND"}) {
		t.Error("IsConflict(NOT_FOUND) = true")
	}

	if !IsRateLimited(&APIError{Code: "RATE_LIMITED"}) {
		t.Error("IsRateLimited(RATE_LIMITED) = false")
	}

	if IsConflict(nil) || IsRateLimited(nil) || IsNotFound(nil) {
		t.Error("a nil error matched a code helper")
	}
}

func TestRateLimitWait(t *testing.T) {
	tests := []struct {
		name    string
		attempt int
		hinted  time.Duration
		want    time.Duration
	}{
		{"server hint honored", 0, 5 * time.Second, 5 * time.Second},
		{"server hint of zero backs off instead", 2, 0, 4 * defaultRetryDelay},
		{"server hint capped at max", 0, 5 * time.Minute, maxRetryWait},
		{"no hint backs off exponentially (attempt 0)", 0, -1, defaultRetryDelay},
		{"no hint backs off exponentially (attempt 1)", 1, -1, 2 * defaultRetryDelay},
		{"no hint backs off exponentially (attempt 2)", 2, -1, 4 * defaultRetryDelay},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rateLimitWait(tt.attempt, tt.hinted); got != tt.want {
				t.Errorf("rateLimitWait(%d, %v) = %v, want %v", tt.attempt, tt.hinted, got, tt.want)
			}
		})
	}
}

// handlerTransport serves requests from an in-process handler. A loopback
// socket would stop synctest's fake clock from advancing, so the tests that
// measure waits use this in place of an httptest server.
type handlerTransport struct {
	handler http.Handler
}

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// A real server never hands its handler a nil body.
	if req.Body == nil {
		req.Body = http.NoBody
	}

	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)

	return rec.Result(), nil
}

// newFakeClockClient returns a Client served by handler, for use inside a
// synctest bubble.
func newFakeClockClient(handler http.HandlerFunc) *Client {
	return NewClient(ClientConfig{
		BaseURL:    "https://mxroute.test",
		HTTPClient: &http.Client{Transport: handlerTransport{handler}},
	})
}

// writeRateLimited writes a 429 RATE_LIMITED envelope.
func writeRateLimited(w http.ResponseWriter) {
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"success":false,"error":{"code":"RATE_LIMITED","message":"slow down"}}`))
}

func TestDoRateLimitRetryWait(t *testing.T) {
	const (
		domains  = "/domains"
		domain   = "/domains/example.com"
		pointers = "/domains/example.com/pointers"
		pointer  = "/domains/example.com/pointers/example.net"
	)

	// resetIn is the X-RateLimit-Reset offset from now; zero omits the header.
	tests := []struct {
		name       string
		method     string
		path       string
		retryAfter string
		resetIn    time.Duration
		want       time.Duration
	}{
		{"domain add honors Retry-After", http.MethodPost, domains, "7", 0, 7 * time.Second},
		{"domain remove honors Retry-After", http.MethodDelete, domain, "7", 0, 7 * time.Second},
		{"Retry-After beats the general allowance reset", http.MethodPost, domains, "7", 45 * time.Second, 7 * time.Second},
		{"domain add without a hint waits out the cooldown", http.MethodPost, domains, "", 0, domainChangeCooldown},
		{"domain remove without a hint waits out the cooldown", http.MethodDelete, domain, "", 0, domainChangeCooldown},
		{"a reset sooner than the cooldown is not trusted", http.MethodPost, domains, "", 2 * time.Second, domainChangeCooldown},
		{"a reset already past is not trusted", http.MethodDelete, domain, "", -5 * time.Second, domainChangeCooldown},
		{"a reset later than the cooldown is honored", http.MethodPost, domains, "", 45 * time.Second, 45 * time.Second},
		{"pointer add keeps the default backoff", http.MethodPost, pointers, "", 0, defaultRetryDelay},
		{"pointer remove keeps the default backoff", http.MethodDelete, pointer, "", 0, defaultRetryDelay},
		{"domain read keeps the default backoff", http.MethodGet, domain, "", 0, defaultRetryDelay},
		{"zero Retry-After on a domain add waits out the cooldown", http.MethodPost, domains, "0", 0, domainChangeCooldown},
		{"zero Retry-After elsewhere backs off", http.MethodPost, pointers, "0", 0, defaultRetryDelay},
		{"negative Retry-After on a domain add waits out the cooldown", http.MethodPost, domains, "-5", 0, domainChangeCooldown},
		{"negative Retry-After falls through to the reset", http.MethodGet, domain, "-5", 20 * time.Second, 20 * time.Second},
		{"non-numeric Retry-After on a domain add waits out the cooldown", http.MethodPost, domains, "soon", 0, domainChangeCooldown},
		{"non-numeric Retry-After falls through to the reset", http.MethodGet, domain, "soon", 20 * time.Second, 20 * time.Second},
		{"reset is honored outside domain changes", http.MethodPost, pointers, "", 20 * time.Second, 20 * time.Second},
		{"reset already past backs off outside domain changes", http.MethodPost, pointers, "", -5 * time.Second, defaultRetryDelay},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int

				client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
					calls++

					if calls > 1 {
						w.WriteHeader(http.StatusNoContent)

						return
					}

					if tt.retryAfter != "" {
						w.Header().Set("Retry-After", tt.retryAfter)
					}

					if tt.resetIn != 0 {
						w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(tt.resetIn).Unix(), 10))
					}

					writeRateLimited(w)
				})

				start := time.Now()

				if err := client.Do(t.Context(), tt.method, tt.path, nil, nil); err != nil {
					t.Fatalf("Do returned error after a retryable 429: %v", err)
				}

				if calls != 2 {
					t.Errorf("calls = %d, want 2 (one 429 then one success)", calls)
				}

				if got := time.Since(start); got != tt.want {
					t.Errorf("waited %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// Terraform runs up to 10 operations at once by default, more than one
// request's retries could outlast if every change raced for the same slot.
func TestDoParallelDomainChanges(t *testing.T) {
	const changes = 10

	for _, sendRetryAfter := range []bool{true, false} {
		t.Run(fmt.Sprintf("Retry-After sent %t", sendRetryAfter), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					mu       sync.Mutex
					nextSlot time.Time
				)

				client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
					mu.Lock()
					defer mu.Unlock()

					if wait := time.Until(nextSlot); wait > 0 {
						if sendRetryAfter {
							w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)))
						}

						writeRateLimited(w)

						return
					}

					nextSlot = time.Now().Add(domainChangeCooldown)

					w.WriteHeader(http.StatusNoContent)
				})

				start := time.Now()

				var wg sync.WaitGroup

				for i := range changes {
					wg.Go(func() {
						method, path := http.MethodPost, "/domains"
						if i%2 == 1 {
							method, path = http.MethodDelete, fmt.Sprintf("/domains/d%d.example.com", i)
						}

						if err := client.Do(t.Context(), method, path, nil, nil); err != nil {
							t.Errorf("change %d (%s): %v", i, method, err)
						}
					})
				}

				wg.Wait()

				if got, want := time.Since(start), (changes-1)*domainChangeCooldown; got != want {
					t.Errorf("%d changes took %v, want %v", changes, got, want)
				}
			})
		})
	}
}

func TestDoDomainChangeRateLimitExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int

		client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
			calls++

			w.Header().Set("Retry-After", "10")
			writeRateLimited(w)
		})

		err := client.Do(t.Context(), http.MethodPost, "/domains", nil, nil)
		if !IsRateLimited(err) {
			t.Fatalf("want RATE_LIMITED after exhausting retries, got %v", err)
		}

		if calls != maxRateLimitRetries+1 {
			t.Errorf("calls = %d, want %d (initial + retries)", calls, maxRateLimitRetries+1)
		}

		for _, want := range []string{"slow down", "one domain add or remove every 10s per account on each server", "Wait for those to finish, then run Terraform again"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	})
}

func TestDoQueuedDomainChangeCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32

		client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)

			w.Header().Set("Retry-After", "10")
			writeRateLimited(w)
		})

		var wg sync.WaitGroup
		defer wg.Wait()

		wg.Go(func() { _ = client.Do(t.Context(), http.MethodPost, "/domains", nil, nil) })
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		start := time.Now()

		err := client.Do(ctx, http.MethodDelete, "/domains/example.com", nil, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want context.DeadlineExceeded", err)
		}

		if got := time.Since(start); got != time.Second {
			t.Errorf("returned after %v, want 1s", got)
		}

		if got := calls.Load(); got != 1 {
			t.Errorf("calls = %d, want 1 (the queued change must not be sent)", got)
		}
	})
}

func TestDoCanceledRetryWaitFreesQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int

		client := newFakeClockClient(func(w http.ResponseWriter, _ *http.Request) {
			calls++

			if calls == 1 {
				w.Header().Set("Retry-After", "10")
				writeRateLimited(w)

				return
			}

			w.WriteHeader(http.StatusNoContent)
		})

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		start := time.Now()

		err := client.Do(ctx, http.MethodPost, "/domains", nil, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want context.DeadlineExceeded", err)
		}

		if got := time.Since(start); got != time.Second {
			t.Errorf("returned after %v, want 1s", got)
		}

		// The deadline turns a queue that was never freed into a failure
		// here rather than a deadlock.
		next, cancelNext := context.WithTimeout(t.Context(), time.Minute)
		defer cancelNext()

		if err := client.Do(next, http.MethodDelete, "/domains/example.com", nil, nil); err != nil {
			t.Errorf("next domain change: %v", err)
		}
	})
}

func TestDoOtherRequestsSkipDomainQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeClockClient(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/domains" {
				w.Header().Set("Retry-After", "10")
				writeRateLimited(w)

				return
			}

			w.WriteHeader(http.StatusNoContent)
		})

		var wg sync.WaitGroup
		defer wg.Wait()

		wg.Go(func() { _ = client.Do(t.Context(), http.MethodPost, "/domains", nil, nil) })
		synctest.Wait()

		start := time.Now()

		if err := client.Do(t.Context(), http.MethodGet, "/domains/example.com", nil, nil); err != nil {
			t.Errorf("domain read: %v", err)
		}

		if err := client.Do(t.Context(), http.MethodPost, "/domains/example.com/pointers", nil, nil); err != nil {
			t.Errorf("pointer add: %v", err)
		}

		if got := time.Since(start); got != 0 {
			t.Errorf("waited %v behind a domain change, want 0s", got)
		}
	})
}

func TestPathSeg(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"plain", "plain"},
		{"a/b", "a%2Fb"},                       // a slash would otherwise become a path segment
		{"a b", "a%20b"},                       // spaces must be encoded
		{"a#b", "a%23b"},                       // fragment delimiter
		{"a?b", "a%3Fb"},                       // query delimiter
		{"*@spammer.test", "%2A@spammer.test"}, // wildcard "*" encoded; "@" left as valid pchar
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := pathSeg(tt.in); got != tt.want {
				t.Errorf("pathSeg(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
