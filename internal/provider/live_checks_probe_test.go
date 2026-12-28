package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests cover the live checks against a fake API; nothing here reaches
// the network.

const (
	fakeLiveDomain = "e2e-unit.harleydev.com"
	fakeServer     = "sentinel-server"
	fakeUsername   = "sentinel-username"
	fakeAPIKey     = "sentinel-key"
)

// liveEnv returns a getenv for a complete, confirmed environment, with
// changes applied on top.
func liveEnv(changes map[string]string) func(string) string {
	env := map[string]string{
		"MXROUTE_TEST_DOMAIN": fakeLiveDomain,
		"MXROUTE_SERVER":      fakeServer,
		"MXROUTE_USERNAME":    fakeUsername,
		"MXROUTE_API_KEY":     fakeAPIKey,
		liveConfirmEnv:        fakeLiveDomain,
	}

	maps.Copy(env, changes)

	return func(key string) string { return env[key] }
}

func assertNoSecrets(t *testing.T, text string) {
	t.Helper()

	for _, secret := range []string{fakeServer, fakeUsername, fakeAPIKey} {
		if strings.Contains(text, secret) {
			t.Errorf("output contains %s:\n%s", secret, text)
		}
	}
}

// fakeMXroute imitates the parts of the API the checks use. Every response
// echoes the credentials it was sent, so output that shows an unmasked
// response fails assertNoSecrets.
type fakeMXroute struct {
	mu         sync.Mutex
	now        time.Time
	nextChange time.Time
	domains    map[string]bool
	mailboxes  map[string]int64
	passwords  []string
	requests   []string

	// Behavior, set before the first request.
	cooldown    bool
	unverified  func(name string) bool
	storeLimit  func(old, requested int64, withPassword bool) (stored int64, status int)
	maxPassword int
	keepDomains bool
	before      func(r *http.Request)
}

func newFakeMXroute() *fakeMXroute {
	return &fakeMXroute{
		now:         time.Unix(1_800_000_000, 0),
		domains:     map[string]bool{"live.example": true},
		mailboxes:   map[string]int64{},
		unverified:  func(string) bool { return false },
		storeLimit:  func(_, requested int64, _ bool) (int64, int) { return requested, http.StatusOK },
		maxPassword: 72,
	}
}

func (f *fakeMXroute) fail(w http.ResponseWriter, r *http.Request, status int, code string, extra map[string]any) {
	body := map[string]any{"code": code, "message": "echo " + r.Header.Get("X-API-Key") + strings.Join(f.passwords, " ")}
	maps.Copy(body, extra)

	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": body})
}

func (f *fakeMXroute) succeed(w http.ResponseWriter, status int, data any) {
	w.WriteHeader(status)

	if status != http.StatusNoContent {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}
}

func (f *fakeMXroute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.before != nil {
		f.before(r)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests = append(f.requests, r.Method+" "+r.URL.Path)

	w.Header().Set("X-Echo", r.Header.Get("X-Server")+r.Header.Get("X-Username")+r.Header.Get("X-API-Key"))
	w.Header().Set("Set-Cookie", "session=cookie-value")

	var body struct {
		Domain   string `json:"domain"`
		Username string `json:"username"`
		Password string `json:"password"`
		Limit    int64  `json:"limit"`
	}

	_ = json.NewDecoder(r.Body).Decode(&body)

	if body.Password != "" {
		f.passwords = append(f.passwords, body.Password)
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")

	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		f.succeed(w, http.StatusOK, slices.Sorted(maps.Keys(f.domains)))

	case len(parts) == 1:
		f.changeDomain(w, r, body.Domain)

	case len(parts) == 2:
		f.changeDomain(w, r, parts[1])

	case r.Method == http.MethodPost:
		if len(body.Password) > f.maxPassword {
			f.fail(w, r, http.StatusBadRequest, "VALIDATION_ERROR", nil)

			return
		}

		f.mailboxes[body.Username], _ = f.storeLimit(9600, body.Limit, true)
		f.succeed(w, http.StatusCreated, nil)

	default:
		f.mailbox(w, r, parts[3], body.Limit, body.Password != "")
	}
}

func (f *fakeMXroute) mailbox(w http.ResponseWriter, r *http.Request, user string, limit int64, withPassword bool) {
	old, ok := f.mailboxes[user]
	if !ok {
		f.fail(w, r, http.StatusNotFound, "NOT_FOUND", nil)

		return
	}

	switch r.Method {
	case http.MethodGet:
		f.succeed(w, http.StatusOK, map[string]any{"username": user, "limit": old})

	case http.MethodDelete:
		delete(f.mailboxes, user)
		f.succeed(w, http.StatusNoContent, nil)

	case http.MethodPatch:
		stored, status := f.storeLimit(old, limit, withPassword)
		f.mailboxes[user] = stored

		if status != http.StatusOK {
			f.fail(w, r, status, "VALIDATION_ERROR", nil)

			return
		}

		f.succeed(w, status, nil)
	}
}

func (f *fakeMXroute) changeDomain(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method == http.MethodPost && f.unverified(name) {
		f.fail(w, r, http.StatusUnprocessableEntity, "VERIFICATION_REQUIRED", nil)

		return
	}

	if f.cooldown && f.now.Before(f.nextChange) {
		wait := int(f.nextChange.Sub(f.now).Seconds())
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		f.fail(w, r, http.StatusTooManyRequests, errCodeRateLimited, map[string]any{"retry_after": wait})

		return
	}

	f.nextChange = f.now.Add(domainChangeCooldown)

	if r.Method == http.MethodPost {
		f.domains[name] = true
		f.succeed(w, http.StatusCreated, nil)

		return
	}

	if !f.keepDomains {
		delete(f.domains, name)
	}

	f.succeed(w, http.StatusNoContent, nil)
}

// probe starts the fake and returns a probe for it whose sleeps only advance
// the fake's clock.
func (f *fakeMXroute) probe(t *testing.T) (*liveProbe, *bytes.Buffer) {
	t.Helper()

	server := httptest.NewServer(f)
	t.Cleanup(server.Close)

	cfg, err := liveCheckConfirmed(liveEnv(nil))
	if err != nil {
		t.Fatal(err)
	}

	out := new(bytes.Buffer)
	p := newLiveProbe(cfg, server.URL, out)

	p.sleep = func(ctx context.Context, d time.Duration) error {
		f.mu.Lock()
		defer f.mu.Unlock()

		f.now = f.now.Add(d)

		return ctx.Err()
	}

	// Every test that builds a probe gets the secrecy and cleanup checks.
	t.Cleanup(func() {
		assertNoSecrets(t, out.String())

		for _, password := range f.passwords {
			if strings.Contains(out.String(), password) {
				t.Errorf("output contains a mailbox password:\n%s", out)
			}
		}

		if strings.Contains(out.String(), "cookie-value") {
			t.Errorf("output contains a cookie:\n%s", out)
		}

		if strings.Contains(out.String(), "live.example") {
			t.Errorf("output names a live domain:\n%s", out)
		}

		if !f.domains["live.example"] {
			t.Error("a domain outside the test domain was removed")
		}

		if !f.keepDomains && len(f.domains) != 1 {
			t.Errorf("domains left behind: %v", f.domains)
		}
	})

	return p, out
}

func assertOutput(t *testing.T, out *bytes.Buffer, wants ...string) {
	t.Helper()

	for _, want := range wants {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestLiveCheckGuards(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		changes map[string]string
		want    string // "" means allowed
	}{
		"complete":             {nil, ""},
		"CI set":               {map[string]string{"CI": "true"}, "CI is set"},
		"no domain":            {map[string]string{"MXROUTE_TEST_DOMAIN": ""}, "not an e2e-<run>"},
		"live domain":          {map[string]string{"MXROUTE_TEST_DOMAIN": "harleydev.com"}, "not an e2e-<run>"},
		"other zone":           {map[string]string{"MXROUTE_TEST_DOMAIN": "example.com"}, "not an e2e-<run>"},
		"e2e name, other zone": {map[string]string{"MXROUTE_TEST_DOMAIN": "e2e-x.harleydev.com.example.org"}, "not an e2e-<run>"},
		"no server":            {map[string]string{"MXROUTE_SERVER": ""}, "MXROUTE_SERVER is not set"},
		"no username":          {map[string]string{"MXROUTE_USERNAME": ""}, "MXROUTE_USERNAME is not set"},
		"no key":               {map[string]string{"MXROUTE_API_KEY": ""}, "MXROUTE_API_KEY is not set"},
		"not confirmed":        {map[string]string{liveConfirmEnv: ""}, "not confirmed"},
		"other confirmation":   {map[string]string{liveConfirmEnv: "e2e-other.harleydev.com"}, "not confirmed"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			server := httptest.NewServer(fake)

			defer server.Close()

			// Each guard has to hold on the way into the API and into the
			// spam-write tests alike.
			var out bytes.Buffer

			env := liveEnv(tc.changes)
			err := runLiveCheck("absent", env, &out, server.URL)

			withSpam := func(key string) string {
				if key == liveCheckEnv {
					return liveCheckSpam
				}

				return env(key)
			}

			skip, spamErr := spamWriteGate(withSpam)
			if skip {
				t.Error("the spam-write tests stayed skipped with the spam check selected")
			}

			for _, err := range []error{err, spamErr} {
				if tc.want == "" {
					if err != nil {
						t.Errorf("refused: %v", err)
					}

					continue
				}

				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want one containing %q", err, tc.want)

					continue
				}

				assertNoSecrets(t, err.Error())
			}

			if tc.want != "" && len(fake.requests) > 0 {
				t.Errorf("a refused check sent %v", fake.requests)
			}
		})
	}
}

// TestLiveCheckGuard_offline pins that the mode run before the confirmation
// needs none, and sends nothing.
func TestLiveCheckGuard_offline(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	server := httptest.NewServer(fake)

	defer server.Close()

	env := liveEnv(map[string]string{liveConfirmEnv: ""})

	if err := runLiveCheck("guard", env, new(bytes.Buffer), server.URL); err != nil {
		t.Errorf("guard refused a complete environment: %v", err)
	}

	if len(fake.requests) > 0 {
		t.Errorf("guard sent %v", fake.requests)
	}
}

func TestSpamWriteGate_skipsByDefault(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"", "limit"} {
		skip, err := spamWriteGate(liveEnv(map[string]string{liveCheckEnv: mode}))
		if !skip || err != nil {
			t.Errorf("%s=%q: skip = %v, err = %v; want a plain skip", liveCheckEnv, mode, skip, err)
		}
	}
}

func TestLiveProbe_scope(t *testing.T) {
	t.Parallel()

	cases := []struct {
		method, path, domain string
		want                 bool
	}{
		{"GET", "/domains", "", true},
		{"POST", "/domains", fakeLiveDomain, true},
		{"POST", "/domains", "cd1." + fakeLiveDomain, true},
		{"DELETE", "/domains/" + fakeLiveDomain, "", true},
		{"POST", "/domains/" + fakeLiveDomain + "/email-accounts", "", true},
		{"POST", "/domains", "live.example", false},
		{"POST", "/domains", "x" + fakeLiveDomain, false},
		{"POST", "/domains", "", false},
		{"DELETE", "/domains", "", false},
		{"DELETE", "/domains/live.example", "", false},
		{"DELETE", "/domains/" + fakeLiveDomain + "/../live.example", "", false},
		{"GET", "/reseller/users", "", false},
	}

	for _, tc := range cases {
		fake := newFakeMXroute()
		p, _ := fake.probe(t)

		_, err := p.do(t.Context(), tc.method, tc.path, map[string]any{"domain": tc.domain})
		if got := err == nil; got != tc.want {
			t.Errorf("%s %s (domain %q) allowed = %v, want %v", tc.method, tc.path, tc.domain, got, tc.want)
		}

		if !tc.want && len(fake.requests) > 0 {
			t.Errorf("%s %s was refused after it was sent", tc.method, tc.path)
		}

		delete(fake.domains, fakeLiveDomain)
		delete(fake.domains, "cd1."+fakeLiveDomain)
	}
}

func TestLiveProbe_doesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	followed := false

	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()

	server := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer server.Close()

	p := newLiveProbe(liveConfig{domain: fakeLiveDomain, apiKey: fakeAPIKey, server: fakeServer, username: fakeUsername},
		server.URL, new(bytes.Buffer))

	resp, err := p.do(t.Context(), http.MethodGet, "/domains", nil)
	if err != nil || resp.status != http.StatusFound || followed {
		t.Errorf("resp = %v, err = %v, followed = %v; want the 302 itself", resp, err, followed)
	}
}

// TestLiveProbe_redactKeepsDomain covers a username that is part of the test
// domain: masking it there would give it away.
func TestLiveProbe_redactKeepsDomain(t *testing.T) {
	t.Parallel()

	p := newLiveProbe(liveConfig{domain: fakeLiveDomain, username: "harleydev", server: "srv", apiKey: "harleydev-key"},
		"", new(bytes.Buffer))

	got := p.redact("add " + fakeLiveDomain + " as harleydev on srv with harleydev-key")
	if want := "add " + fakeLiveDomain + " as [redacted] on [redacted] with [redacted]"; got != want {
		t.Errorf("redact = %q, want %q", got, want)
	}
}

func TestLiveCheck_refusesExistingDomain(t *testing.T) {
	t.Parallel()

	for _, name := range []string{fakeLiveDomain, "cd1." + fakeLiveDomain} {
		fake := newFakeMXroute()
		fake.domains[name] = true
		p, _ := fake.probe(t)

		err := p.run(t.Context(), p.checkLimit)
		if err == nil || !strings.Contains(err.Error(), "already on the account: "+name) {
			t.Errorf("error = %v, want a refusal naming %s", err, name)
		}

		if !fake.domains[name] {
			t.Errorf("%s was there before the check and was removed", name)
		}

		delete(fake.domains, name)
	}
}

func TestLiveCheckLimit(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		storeLimit func(old, requested int64, withPassword bool) (int64, int)
		want       []string
	}{
		"honored": {
			func(_, requested int64, _ bool) (int64, int) { return requested, http.StatusOK },
			[]string{
				"create: requested limit 5000 -> HTTP 201; read back 5000",
				"PATCH without a password: requested limit 4000 -> HTTP 200; read back 4000",
				"PATCH 5 with a new password: requested limit 3005 -> HTTP 200; read back 3005",
				"VERDICT: HONORED - limit held at all 7 writes",
			},
		},
		"ignored without a password": {
			func(old, requested int64, withPassword bool) (int64, int) {
				if !withPassword {
					return old, http.StatusBadRequest
				}

				return requested, http.StatusOK
			},
			[]string{
				"PATCH without a password: requested limit 4000 -> HTTP 400 VALIDATION_ERROR",
				"read back 5000",
				"VERDICT: NOT RELIABLE - limit held at 6 of 7 writes; not at: PATCH without a password",
			},
		},
		"intermittent": {
			func(_, requested int64, _ bool) (int64, int) {
				if requested == 3003 {
					return 9600, http.StatusOK
				}

				return requested, http.StatusOK
			},
			[]string{
				"PATCH 3 with a new password: requested limit 3003 -> HTTP 200; read back 9600",
				"VERDICT: NOT RELIABLE - limit held at 6 of 7 writes; not at: PATCH 3 with a new password",
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.storeLimit = tc.storeLimit
			p, out := fake.probe(t)

			if err := p.run(t.Context(), p.checkLimit); err != nil {
				t.Errorf("error = %v", err)
			}

			assertOutput(t, out, tc.want...)

			if len(fake.mailboxes) > 0 {
				t.Errorf("mailboxes left behind: %v", fake.mailboxes)
			}

			if unique := slices.Compact(slices.Sorted(slices.Values(fake.passwords))); len(unique) != 6 {
				t.Errorf("sent %d distinct passwords, want 6: each PATCH has to rotate it", len(unique))
			}
		})
	}
}

// TestLiveCheckLimit_undecided pins that a write refused for another reason is
// not reported as limit being ignored.
func TestLiveCheckLimit_undecided(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	fake.storeLimit = func(old, requested int64, withPassword bool) (int64, int) {
		if !withPassword {
			return old, http.StatusForbidden
		}

		return requested, http.StatusOK
	}

	p, out := fake.probe(t)

	if err := p.run(t.Context(), p.checkLimit); err == nil {
		t.Error("an undecided check returned no error")
	}

	assertOutput(t, out, "VERDICT: INCONCLUSIVE - no answer at: PATCH without a password")
}

func TestLiveCheck_unverifiedDomain(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	fake.unverified = func(string) bool { return true }
	p, out := fake.probe(t)

	err := p.run(t.Context(), p.checkLimit)
	if err == nil || !strings.Contains(err.Error(), "ownership TXT record") {
		t.Errorf("error = %v, want one that points at the TXT record", err)
	}

	assertOutput(t, out, "VERDICT: INCONCLUSIVE - the test domain could not be added")
}

func TestLiveCheckPassword(t *testing.T) {
	t.Parallel()

	cases := []struct {
		maxPassword int
		want        string
		wantErr     bool
	}{
		{72, "VERDICT: 64 bytes accepted; 65 bytes accepted; 72 bytes accepted", false},
		{64, "VERDICT: 64 bytes accepted; 65 bytes rejected; 72 bytes rejected", false},
		{20, "VERDICT: INCONCLUSIVE - 64 bytes rejected; 65 bytes rejected; 72 bytes rejected", true},
	}

	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.maxPassword), func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.maxPassword = tc.maxPassword
			p, out := fake.probe(t)

			if err := p.run(t.Context(), p.checkPassword); (err != nil) != tc.wantErr {
				t.Errorf("error = %v, want one: %v", err, tc.wantErr)
			}

			assertOutput(t, out, tc.want)

			var lengths []int

			for _, password := range fake.passwords {
				lengths = append(lengths, len(password))
			}

			if !slices.Equal(lengths, []int{64, 65, 72}) {
				t.Errorf("password lengths sent = %v", lengths)
			}

			if len(fake.mailboxes) > 0 {
				t.Errorf("mailboxes left behind: %v", fake.mailboxes)
			}
		})
	}
}

func TestLiveCheckCooldown(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		unverified func(string) bool
		wantAdded  int
	}{
		"every name verified":  {func(string) bool { return false }, 5},
		"only the test domain": {func(name string) bool { return name != fakeLiveDomain }, 1},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.cooldown = true
			fake.unverified = tc.unverified
			p, out := fake.probe(t)

			if err := p.run(t.Context(), p.checkCooldown); err != nil {
				t.Errorf("error = %v", err)
			}

			assertOutput(
				t, out,
				fmt.Sprintf("removing the %d added at once", tc.wantAdded),
				"  Retry-After: 10",
				"  X-Echo: [redacted][redacted][redacted]",
				"  Set-Cookie: [redacted]",
				`"code":"RATE_LIMITED"`,
				`"retry_after":10`,
			)

			n := len(p.rateLimited)
			assertOutput(t, out, fmt.Sprintf(
				"VERDICT: %d HTTP 429 seen; Retry-After on %d, X-RateLimit-Reset on 0, code RATE_LIMITED on %d, error.retry_after on %d",
				n, n, n, n))
		})
	}
}

func TestLiveCheckCooldown_no429(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	p, out := fake.probe(t)

	if err := p.run(t.Context(), p.checkCooldown); err == nil {
		t.Error("a check that saw no 429 returned no error")
	}

	assertOutput(t, out, "VERDICT: INCONCLUSIVE - no HTTP 429 was seen")
}

func TestCooldownWait(t *testing.T) {
	t.Parallel()

	cases := map[string]time.Duration{
		"":     domainChangeCooldown,
		"soon": domainChangeCooldown,
		"7":    8 * time.Second,
		"9999": maxRetryWait,
	}

	for value, want := range cases {
		resp := &liveResponse{header: http.Header{"Retry-After": {value}}}
		if got := cooldownWait(resp); got != want {
			t.Errorf("Retry-After %q: wait = %s, want %s", value, got, want)
		}
	}
}

// TestLiveCheck_cleansUpOnFailure drops the connection partway through a
// check; the probe's own cleanup assertion does the rest.
func TestLiveCheck_cleansUpOnFailure(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	fake.before = func(r *http.Request) {
		if r.Method == http.MethodPatch {
			panic(http.ErrAbortHandler)
		}
	}

	p, out := fake.probe(t)

	if err := p.run(t.Context(), p.checkLimit); err == nil {
		t.Error("a check that broke off returned no error")
	}

	if len(fake.mailboxes) > 0 {
		t.Errorf("mailboxes left behind: %v", fake.mailboxes)
	}

	assertOutput(t, out, "delete mailbox limitprobe -> HTTP 204", "cleanup: confirmed")
}

func TestLiveCheck_reportsFailedCleanup(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	fake.keepDomains = true
	p, _ := fake.probe(t)

	err := p.run(t.Context(), p.checkPassword)
	if err == nil || !strings.Contains(err.Error(), "CLEANUP NOT CONFIRMED for "+fakeLiveDomain) {
		t.Errorf("error = %v, want one saying the cleanup is not confirmed", err)
	}
}

// TestLiveCheck_cleansUpOnInterrupt sends this process a real SIGINT while a
// check runs. It is not parallel, because the signal is process-wide.
func TestLiveCheck_cleansUpOnInterrupt(t *testing.T) {
	fake := newFakeMXroute()

	var once sync.Once

	fake.before = func(r *http.Request) {
		if r.Method != http.MethodPatch {
			return
		}

		once.Do(func() {
			self, err := os.FindProcess(os.Getpid())
			if err != nil {
				t.Error(err)

				return
			}

			if err := self.Signal(os.Interrupt); err != nil {
				t.Errorf("cannot send the interrupt: %v", err)
			}

			time.Sleep(200 * time.Millisecond) // let the handler run
		})
	}

	server := httptest.NewServer(fake)
	defer server.Close()

	var out bytes.Buffer

	err := runLiveCheck("limit", liveEnv(nil), &out, server.URL)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("error = %v, want the interrupt", err)
	}

	if len(fake.domains) != 1 || len(fake.mailboxes) > 0 {
		t.Errorf("left behind: domains %v, mailboxes %v", fake.domains, fake.mailboxes)
	}

	patches := 0

	for _, request := range fake.requests {
		if strings.HasPrefix(request, http.MethodPatch) {
			patches++
		}
	}

	if patches != 1 {
		t.Errorf("sent %d PATCH requests, want the check to stop after 1", patches)
	}

	assertNoSecrets(t, out.String()+err.Error())
}

// TestLiveCheck_errorsAreMasked covers an API error that quotes a credential
// and ends up in the returned error rather than in the record.
func TestLiveCheck_errorsAreMasked(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	fake.unverified = func(string) bool { return true }

	server := httptest.NewServer(fake)
	defer server.Close()

	var out bytes.Buffer

	err := runLiveCheck("limit", liveEnv(nil), &out, server.URL)
	if err == nil || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error = %v, want one quoting the masked API error", err)
	}

	assertNoSecrets(t, out.String()+err.Error())
}
