package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

	// fakeLabel is what the ownership record's name starts with.
	fakeLabel = "_da-verify-0123456789abcdef0123456789abcdef"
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
// response fails assertNoSecrets. Every error names a live domain.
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

	// extraListed is added to every listing, as it is.
	extraListed []string

	// lateAdds has an add drop the connection and take effect this much
	// later; appearAt holds those on their way. With lateStatus set, the add is
	// answered with that status and a failed envelope instead.
	lateAdds   time.Duration
	lateStatus int
	appearAt   map[string]time.Time

	// conflict answers an add with 409 and leaves the name on the account,
	// as if someone else had just added it.
	conflict func(name string) bool

	// lookup answers a TXT question, for a check in another process.
	lookup func(name string) string

	// verificationKey is the answer to GET /verification-key.
	verificationKey string
}

func newFakeMXroute() *fakeMXroute {
	return &fakeMXroute{
		now:         time.Unix(1_800_000_000, 0),
		domains:     map[string]bool{"live.example": true},
		mailboxes:   map[string]int64{},
		appearAt:    map[string]time.Time{},
		conflict:    func(string) bool { return false },
		unverified:  func(string) bool { return false },
		storeLimit:  func(_, requested int64, _ bool) (int64, int) { return requested, http.StatusOK },
		maxPassword: 64,

		verificationKey: `{"success":true,"data":{"key":"` + fakeLabel + `","record":{"type":"TXT","name":"` +
			fakeLabel + `","value":"domain-verified"}}}`,
	}
}

func (f *fakeMXroute) fail(w http.ResponseWriter, r *http.Request, status int, code string, extra map[string]any) {
	body := map[string]any{"code": code, "message": "echo " + r.Header.Get("X-API-Key") + " live.example " + strings.Join(f.passwords, " ")}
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

	// Not part of the API: a check in another process moves the clock.
	if seconds, ok := strings.CutPrefix(r.URL.Path, "/clock/"); ok {
		n, _ := strconv.Atoi(seconds)
		f.now = f.now.Add(time.Duration(n) * time.Second)

		return
	}

	if name, ok := strings.CutPrefix(r.URL.Path, "/lookup/"); ok {
		_, _ = io.WriteString(w, f.lookup(name))

		return
	}

	f.requests = append(f.requests, r.Method+" "+r.URL.Path)

	if r.URL.Path == verificationKeyPath {
		_, _ = io.WriteString(w, f.verificationKey)

		return
	}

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
		for name, at := range f.appearAt {
			if !f.now.Before(at) {
				f.domains[name] = true
				delete(f.appearAt, name)
			}
		}

		f.succeed(w, http.StatusOK, append(slices.Sorted(maps.Keys(f.domains)), f.extraListed...))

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

	if r.Method == http.MethodPost && f.conflict(name) {
		f.domains[name] = true
		f.fail(w, r, http.StatusConflict, errCodeConflict, nil)

		return
	}

	if r.Method == http.MethodPost && f.lateAdds > 0 {
		f.appearAt[name] = f.now.Add(f.lateAdds)

		if f.lateStatus != 0 {
			f.fail(w, r, f.lateStatus, "SERVER_ERROR", nil)

			return
		}

		panic(http.ErrAbortHandler)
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
		"GitHub Actions":       {map[string]string{"GITHUB_ACTIONS": "true"}, "GITHUB_ACTIONS is set"},
		"pre-commit hook":      {map[string]string{"PRE_COMMIT": "1"}, "PRE_COMMIT is set"},
		"git hook":             {map[string]string{"GIT_EXEC_PATH": "/usr/lib/git-core"}, "GIT_EXEC_PATH is set"},
		"no domain":            {map[string]string{"MXROUTE_TEST_DOMAIN": ""}, "not an e2e-<run>"},
		"live domain":          {map[string]string{"MXROUTE_TEST_DOMAIN": "harleydev.com"}, "not an e2e-<run>"},
		"other zone":           {map[string]string{"MXROUTE_TEST_DOMAIN": "example.com"}, "not an e2e-<run>"},
		"e2e name, other zone": {map[string]string{"MXROUTE_TEST_DOMAIN": "e2e-x.harleydev.com.example.org"}, "not an e2e-<run>"},
		"no server":            {map[string]string{"MXROUTE_SERVER": ""}, "MXROUTE_SERVER is not set"},
		"no username":          {map[string]string{"MXROUTE_USERNAME": ""}, "MXROUTE_USERNAME is not set"},
		"no key":               {map[string]string{"MXROUTE_API_KEY": ""}, "MXROUTE_API_KEY is not set"},
		"space after server":   {map[string]string{"MXROUTE_SERVER": fakeServer + " "}, "MXROUTE_SERVER starts or ends with white space"},
		"tab before username":  {map[string]string{"MXROUTE_USERNAME": "\t" + fakeUsername}, "MXROUTE_USERNAME starts or ends with white space"},
		"space before key":     {map[string]string{"MXROUTE_API_KEY": " " + fakeAPIKey}, "MXROUTE_API_KEY starts or ends with white space"},
		"newline after key":    {map[string]string{"MXROUTE_API_KEY": fakeAPIKey + "\n"}, "MXROUTE_API_KEY starts or ends with white space"},
		"not confirmed":        {map[string]string{liveConfirmEnv: ""}, "not confirmed"},
		"other confirmation":   {map[string]string{liveConfirmEnv: "e2e-other.harleydev.com"}, "not confirmed"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			server := httptest.NewServer(fake)

			defer server.Close()

			// The script runs the spam tests and the suite only after this mode.
			err := runLiveCheck("absent", liveEnv(tc.changes), new(bytes.Buffer), server.URL)

			if tc.want == "" && err != nil {
				t.Errorf("refused: %v", err)
			}

			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want one containing %q", err, tc.want)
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
		{"GET", "/verification-key", "", true},
		{"POST", "/verification-key", "", false},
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

// TestMasker_keepsTestDomain covers a username that is part of the test
// domain: masking it there would give it away.
func TestMasker_keepsTestDomain(t *testing.T) {
	t.Parallel()

	p := newLiveProbe(liveConfig{domain: fakeLiveDomain, username: "harleydev", server: "srv", apiKey: "harleydev-key"},
		"", new(bytes.Buffer))

	got := p.mask.apply("add " + fakeLiveDomain + " as harleydev on srv with harleydev-key")
	if want := "add " + fakeLiveDomain + " as [redacted] on [redacted] with [redacted]"; got != want {
		t.Errorf("masked = %q, want %q", got, want)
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

// TestLiveCheckLimit_undecided pins that a write refused for another reason,
// or one the server failed to handle, is not reported as limit being ignored.
func TestLiveCheckLimit_undecided(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.storeLimit = func(old, requested int64, withPassword bool) (int64, int) {
				if !withPassword {
					return old, status
				}

				return requested, http.StatusOK
			}

			p, out := fake.probe(t)

			if err := p.run(t.Context(), p.checkLimit); err == nil {
				t.Error("an undecided check returned no error")
			}

			assertOutput(t, out, "VERDICT: INCONCLUSIVE - limit held at 6 of 7 writes; no clear answer at: PATCH without a password")
		})
	}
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

	assertOutput(t, out, "VERDICT: INCONCLUSIVE - PATCH /domains/", "delete mailbox limitprobe -> HTTP 204", "cleanup: confirmed")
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

// TestLiveCheck_cleansUpOnSignal sends this process a real signal while a
// check runs. It is not parallel, because a signal is process-wide.
func TestLiveCheck_cleansUpOnSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows cannot send these signals")
	}

	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE} {
		t.Run(sig.String(), func(t *testing.T) { testLiveCheckSignal(t, sig) })
	}
}

func testLiveCheckSignal(t *testing.T, sig os.Signal) {
	t.Helper()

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

			if err := self.Signal(sig); err != nil {
				t.Errorf("cannot send the signal: %v", err)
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

// TestLiveCheck_lateAdd covers an add that gets no clear answer and takes
// effect after the first listing: the cleanup must not confirm too early.
func TestLiveCheck_lateAdd(t *testing.T) {
	t.Parallel()

	// A status of 0 drops the connection.
	for _, status := range []int{0, http.StatusOK, http.StatusRequestTimeout, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.lateAdds = 15 * time.Second
			fake.lateStatus = status
			p, out := fake.probe(t)

			if err := p.run(t.Context(), p.checkPassword); err == nil {
				t.Error("a check whose add got no clear answer returned no error")
			}

			assertLateAddRemoved(t, fake, out)
		})
	}
}

func assertLateAddRemoved(t *testing.T, fake *fakeMXroute, out *bytes.Buffer) {
	t.Helper()

	if len(fake.appearAt) > 0 {
		t.Error("the cleanup ended before the late add took effect")
	}

	assertOutput(t, out, "watching for 30s", "remove "+fakeLiveDomain+" -> HTTP 204", "cleanup: confirmed")
}

// TestLiveCheck_spamLateAdd covers an add by Terraform that takes effect after
// the spam tests have ended.
func TestLiveCheck_spamLateAdd(t *testing.T) {
	t.Parallel()

	fake := newFakeMXroute()
	fake.appearAt[fakeLiveDomain] = fake.now.Add(15 * time.Second)
	p, out := fake.probe(t)
	p.dir = t.TempDir()

	if err := os.WriteFile(filepath.Join(p.dir, "spam.log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.finishSpam(); err == nil {
		t.Error("an empty test log returned no error")
	}

	assertLateAddRemoved(t, fake, out)
}

// TestLiveCheck_malformedNames covers listed names that end in the test domain
// but would address another domain in a URL.
func TestLiveCheck_malformedNames(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"victim.example?x=", "victim.example#", "%2e%2e%2fvictim.example", "victim.example/"} {
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.extraListed = []string{prefix + "." + fakeLiveDomain}
			p, out := fake.probe(t)

			err := p.sweep()
			if err == nil || !strings.Contains(err.Error(), "NOT CONFIRMED") || !strings.Contains(err.Error(), "not valid host names") {
				t.Errorf("error = %v, want one reporting the name", err)
			}

			if absentErr := p.requireAbsent(t.Context()); absentErr == nil {
				t.Error("a check would start with such a name listed")
			}

			for _, request := range fake.requests {
				if !strings.HasPrefix(request, http.MethodGet) {
					t.Errorf("sent %s", request)
				}
			}

			if text := out.String() + p.mask.apply(fmt.Sprint(err)+" "+fake.extraListed[0]); strings.Contains(text, "victim") {
				t.Errorf("output names the other domain:\n%s", text)
			}
		})
	}
}

// TestLiveCheck_listingFailsClosed covers answers that hold no usable list. If
// one read as an empty account, a check would start over a live domain or
// confirm a cleanup that did not happen.
func TestLiveCheck_listingFailsClosed(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		status int
		body   string
	}{
		"server error":  {http.StatusBadGateway, `{"success":true,"data":[]}`},
		"unauthorized":  {http.StatusUnauthorized, `{"success":false,"error":{"message":"live.example"}}`},
		"null data":     {http.StatusOK, `{"success":true,"data":null}`},
		"success false": {http.StatusOK, `{"success":false,"data":[]}`},
		"no success":    {http.StatusOK, `{"data":[]}`},
		"no envelope":   {http.StatusOK, `[]`},
		"other shape":   {http.StatusOK, `{"success":true,"data":{"live.example":1}}`},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			var out bytes.Buffer

			p := newLiveProbe(liveConfig{fakeLiveDomain, fakeServer, fakeUsername, fakeAPIKey}, server.URL, &out)
			p.sleep = func(context.Context, time.Duration) error { return nil }

			absent, swept := p.requireAbsent(t.Context()), p.sweep()
			if absent == nil {
				t.Error("the check would start")
			}

			if swept == nil || strings.Contains(out.String(), "confirmed") {
				t.Errorf("the cleanup was confirmed (error %v):\n%s", swept, out.String())
			}

			if text := fmt.Sprint(absent, swept, out.String()); strings.Contains(text, "live.example") {
				t.Errorf("output names a live domain:\n%s", text)
			}
		})
	}
}

// TestLiveCheck_leavesForeignDomain covers a name someone else adds between
// the check's first listing and its own add.
func TestLiveCheck_leavesForeignDomain(t *testing.T) {
	t.Parallel()

	for _, name := range []string{fakeLiveDomain, "cd2." + fakeLiveDomain} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.cooldown = true
			fake.conflict = func(added string) bool { return added == name }
			p, _ := fake.probe(t)

			err := p.run(t.Context(), p.checkCooldown)
			if err == nil || !strings.Contains(err.Error(), "left alone, because this check did not add it: "+name) {
				t.Errorf("error = %v, want one saying %s was left alone", err, name)
			}

			if !fake.domains[name] || len(fake.domains) != 2 {
				t.Errorf("domains = %v, want the live one and %s", fake.domains, name)
			}

			delete(fake.domains, name)
		})
	}
}

// TestLiveCheck_listedSpelling covers a leftover listed in another spelling.
func TestLiveCheck_listedSpelling(t *testing.T) {
	t.Parallel()

	for _, listed := range []string{"E2E-Unit.HarleyDev.com", fakeLiveDomain + "."} {
		fake := newFakeMXroute()
		fake.extraListed = []string{listed}
		p, _ := fake.probe(t)

		err := p.requireAbsent(t.Context())
		if err == nil || !strings.Contains(err.Error(), "already on the account: "+fakeLiveDomain) {
			t.Errorf("listed as %q: error = %v, want a refusal", listed, err)
		}

		if err := p.sweep(); err == nil || !slices.Contains(fake.requests, "DELETE /domains/"+fakeLiveDomain) {
			t.Errorf("listed as %q: sweep error = %v, requests %v; want it removed and still reported", listed, err, fake.requests)
		}
	}
}

func TestMasker_encodings(t *testing.T) {
	t.Parallel()

	const key = `k"1\2&3/4+5<6>7'8`

	m := newMasker(liveConfig{domain: fakeLiveDomain, server: "heron.fake.test", username: "heron", apiKey: key})

	marshaled, err := json.Marshal(key)
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"plain":             key,
		"other case":        strings.ToUpper(key),
		"JSON":              string(marshaled),
		"JSON, plain HTML":  `k\"1\\2&3/4+5<6>7'8`,
		"JSON, PHP slashes": `k\"1\\2&3\/4+5<6>7'8`,
		"HTML, Go":          `k&#34;1\2&amp;3/4+5&lt;6&gt;7&#39;8`,
		"HTML, PHP":         `k&quot;1\2&amp;3/4+5&lt;6&gt;7&#039;8`,
		"HTML in JSON":      `k&quot;1\\2&amp;3\/4+5&lt;6&gt;7&#039;8`,
		"URL query":         "k%221%5C2%263%2F4%2B5%3C6%3E7%278",
		"URL, lower case":   "k%221%5c2%263%2f4%2b5%3c6%3e7%278",
		"base64":            base64.StdEncoding.EncodeToString([]byte(key)),
		"base64, 1 before":  base64.StdEncoding.EncodeToString([]byte("u" + key + "z")),
		"base64, 2 before":  base64.URLEncoding.EncodeToString([]byte("u:" + key + "zz")),
	}

	for name, text := range cases {
		masked := m.apply("<" + text + ">")

		// In base64 the characters that also encode a neighbor stay.
		rest := strings.NewReplacer("[redacted]", "", "<", "", ">", "", `"`, "", "=", "").Replace(masked)
		if !strings.Contains(masked, "[redacted]") || len(rest) > 6 {
			t.Errorf("%s: %q masked to %q", name, text, masked)
		}
	}

	// The username starts the server name; neither may leave a part behind.
	if got := m.apply("heron at heron.fake.test"); got != "[redacted] at [redacted]" {
		t.Errorf("masked = %q", got)
	}
}

// TestMasker_parts covers the parts of a credential that may appear alone: each
// half of the username, and the short server name as a word of its own.
func TestMasker_parts(t *testing.T) {
	t.Parallel()

	m := newMasker(liveConfig{domain: fakeLiveDomain, server: "mail.fake.test", username: "heron|quartz", apiKey: fakeAPIKey})

	cases := map[string]string{
		"user heron|quartz":              "user [redacted]",
		"user quartz of heron":           "user [redacted] of [redacted]",
		"/home/quartz/x":                 "/home/[redacted]/x",
		"on mail.fake.test":              "on [redacted]",
		`{"host":"Mail"}`:                `{"host":"[redacted]"}`,
		"POST /domains/x/email-accounts": "POST /domains/x/email-accounts",
		"create mailbox pwprobe64":       "create mailbox pwprobe64",
	}

	for text, want := range cases {
		if got := m.apply(text); got != want {
			t.Errorf("%q masked to %q, want %q", text, got, want)
		}
	}
}

// TestLiveProbe_masksBeforeCutting puts the key across the point where a long
// body is cut short.
func TestLiveProbe_masksBeforeCutting(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(strings.Repeat("x", 293) + fakeAPIKey))
	}))
	defer server.Close()

	var out bytes.Buffer

	p := newLiveProbe(liveConfig{fakeLiveDomain, fakeServer, fakeUsername, fakeAPIKey}, server.URL, &out)

	resp, err := p.do(t.Context(), http.MethodGet, "/domains", nil)
	if err != nil {
		t.Fatal(err)
	}

	p.printf("%s", resp)

	if strings.Contains(out.String(), "sentin") {
		t.Errorf("output contains part of the key:\n%s", out.String())
	}
}

// spamLog imitates one failed acceptance test, with Terraform's wrapping.
func spamLog(name, resource, summary, detail string) string {
	return fmt.Sprintf(`=== RUN   %[1]s
    x_test.go:1: Step 1/3 error: Error running apply: exit status 1

        Error: %[3]s

          with %[2]s,
          on terraform_plugin_test.tf line 6, in resource:

        %[4]s
--- FAIL: %[1]s (1.00s)
`, name, resource, summary, detail)
}

func TestSpamVerdict(t *testing.T) {
	t.Parallel()

	const (
		settings  = "TestAccSpamSettingsResource"
		blacklist = "TestAccSpamBlacklistEntryResource"
		whitelist = "TestAccSpamWhitelistEntryResource"
	)

	pass := func(name string) string { return "--- PASS: " + name + " (1.00s)\n" }
	http500 := "mxroute API SERVER_ERROR (HTTP\n        500): Failed"
	settings500 := spamLog(settings, "mxroute_spam_settings.test", "Error applying spam settings", http500)

	cases := map[string]struct {
		log, want string
		wantErr   bool
		foreign   bool
	}{
		"all pass": {pass(settings) + pass(blacklist) + pass(whitelist), "spam writes WORK", false, false},
		"every write 500": {
			settings500 +
				spamLog(blacklist, "mxroute_spam_blacklist_entry.test", "Error creating spam blacklist entry", http500) +
				spamLog(whitelist, "mxroute_spam_whitelist_entry.test", "Error creating spam whitelist entry", http500),
			"spam writes STILL FAIL with HTTP 500", false, false,
		},
		"write 500 without an envelope": {
			spamLog(settings, "mxroute_spam_settings.test", "Error applying spam settings",
				"mxroute API SERVER_ERROR (HTTP 500): Internal Server Error") + pass(blacklist) + pass(whitelist),
			"STILL FAIL with HTTP 500", false, false,
		},
		"one write 500": {
			settings500 + pass(blacklist) + pass(whitelist),
			"STILL FAIL with HTTP 500 - TestAccSpamSettingsResource FAIL (the spam write got HTTP 500); TestAccSpamBlacklistEntryResource PASS", false, false,
		},
		"domain add 500": {
			spamLog(settings, "mxroute_domain.test", "Error creating domain", http500) + pass(blacklist) + pass(whitelist),
			"INCONCLUSIVE", true, false,
		},
		"domain add 500 in one, spam write in the others": {
			spamLog(settings, "mxroute_domain.test", "Error creating domain", http500) +
				spamLog(blacklist, "mxroute_spam_blacklist_entry.test", "Error creating spam blacklist entry", http500) + pass(whitelist),
			"to get HTTP 500 in: TestAccSpamSettingsResource", true, false,
		},
		"spam read 500": {
			spamLog(settings, "mxroute_spam_settings.test", "Error reading spam settings after apply", http500) + pass(blacklist) + pass(whitelist),
			"INCONCLUSIVE", true, false,
		},
		"spam write 400": {
			spamLog(settings, "mxroute_spam_settings.test", "Error applying spam settings", "(HTTP 400): nope") + pass(blacklist) + pass(whitelist),
			"INCONCLUSIVE", true, false,
		},
		"domain add 409": {
			spamLog(settings, "mxroute_domain.test", "Error creating domain", "mxroute API CONFLICT (HTTP 409): exists") + pass(blacklist) + pass(whitelist),
			"INCONCLUSIVE", true, true,
		},

		// The tests run in the order of their files, so blacklist is first.
		"domain add 409 after one that was cut off": {
			spamLog(blacklist, "mxroute_domain.test", "Error creating domain", "Client.Timeout exceeded while awaiting headers") +
				spamLog(settings, "mxroute_domain.test", "Error creating domain", "mxroute API CONFLICT (HTTP 409): exists") + pass(whitelist),
			"INCONCLUSIVE", true, false,
		},
		"domain add 409 before another failure": {
			spamLog(blacklist, "mxroute_domain.test", "Error creating domain", "mxroute API CONFLICT (HTTP 409): exists") +
				spamLog(settings, "mxroute_domain.test", "Error creating domain", "Client.Timeout exceeded while awaiting headers") + pass(whitelist),
			"INCONCLUSIVE", true, true,
		},
		"skipped": {"--- SKIP: " + settings + " (0.00s)\n", "TestAccSpamSettingsResource SKIP; TestAccSpamBlacklistEntryResource DID NOT RUN", true, false},
		"empty":   {"", "INCONCLUSIVE", true, false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMXroute()
			fake.domains[fakeLiveDomain] = true
			p, out := fake.probe(t)
			p.dir = t.TempDir()

			if err := os.WriteFile(filepath.Join(p.dir, "spam.log"), []byte(tc.log), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := p.finishSpam(); (err != nil) != tc.wantErr {
				t.Errorf("error = %v, want one: %v", err, tc.wantErr)
			}

			assertOutput(t, out, "VERDICT: ", tc.want)

			// A domain the test did not add stays; any other is removed.
			if fake.domains[fakeLiveDomain] != tc.foreign {
				t.Errorf("the test domain is still there: %v, want %v", fake.domains[fakeLiveDomain], tc.foreign)
			}

			delete(fake.domains, fakeLiveDomain)
		})
	}
}

// TestSpamVerdict_summaries pins the error summaries the verdict looks for to
// the ones the provider writes.
func TestSpamVerdict_summaries(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*_resource.go")
	if err != nil {
		t.Fatal(err)
	}

	var source strings.Builder

	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		source.Write(content)
	}

	summaries := []string{domainAddError}
	for _, test := range spamWriteTests {
		summaries = append(summaries, test.writes...)
	}

	for _, summary := range summaries {
		if !strings.Contains(source.String(), `AddError("`+summary+`", err.Error())`) {
			t.Errorf("no resource reports %q", summary)
		}
	}
}
