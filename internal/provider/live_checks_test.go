package provider

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// This file holds the live-account checks that bin/live-checks runs by hand
// (#92 - live-account checks). They are test code so that they share the
// acceptance suite's domain guard and never ship in the provider binary. They
// send raw HTTP rather than use Client, which hides response headers and
// retries the very 429 the cooldown check has to record.

////////////////////////////////////////////////////////////////////////////////
// Gates

const (
	// liveCheckEnv selects a check. Unset, which is the default, every check
	// is off.
	liveCheckEnv = "MXROUTE_LIVE_CHECK"

	// liveConfirmEnv repeats the test domain. bin/live-checks sets it once the
	// maintainer has typed the name, so liveCheckEnv alone reaches nothing.
	liveConfirmEnv = "MXROUTE_LIVE_CHECK_CONFIRMED"

	// liveCheckSpam lifts the skip on the spam-write acceptance tests instead
	// of selecting a check in this file.
	liveCheckSpam = "spam"
)

// liveConfig is the environment a live check runs with. The three credentials
// must never reach any output; see liveProbe.redact.
type liveConfig struct {
	domain, server, username, apiKey string
}

// liveCheckOffline applies every guard that needs no confirmation: it refuses
// under CI, on a name that is not an ephemeral e2e one, and on a missing
// credential, which it names without its value.
func liveCheckOffline(getenv func(string) string) (liveConfig, error) {
	cfg := liveConfig{
		domain:   getenv("MXROUTE_TEST_DOMAIN"),
		server:   getenv("MXROUTE_SERVER"),
		username: getenv("MXROUTE_USERNAME"),
		apiKey:   getenv("MXROUTE_API_KEY"),
	}

	if getenv("CI") != "" {
		return liveConfig{}, errors.New("CI is set; live checks are run by hand only")
	}

	// testDomainAllowed also passes a contributor's own domain. A live check
	// deletes everything under its domain, so it takes only the e2e names.
	if !testDomainAllowed(cfg.domain) || !e2eDomainRE.MatchString(cfg.domain) {
		return liveConfig{}, fmt.Errorf("MXROUTE_TEST_DOMAIN=%q is not an e2e-<run>.harleydev.com name", cfg.domain)
	}

	for _, credential := range []struct{ name, value string }{
		{"MXROUTE_SERVER", cfg.server},
		{"MXROUTE_USERNAME", cfg.username},
		{"MXROUTE_API_KEY", cfg.apiKey},
	} {
		if credential.value == "" {
			return liveConfig{}, fmt.Errorf("%s is not set", credential.name)
		}
	}

	return cfg, nil
}

// liveCheckConfirmed is liveCheckOffline plus the typed confirmation. Nothing
// contacts the account before it passes.
func liveCheckConfirmed(getenv func(string) string) (liveConfig, error) {
	cfg, err := liveCheckOffline(getenv)
	if err != nil {
		return liveConfig{}, err
	}

	if getenv(liveConfirmEnv) != cfg.domain {
		return liveConfig{}, errors.New("not confirmed; run this through bin/live-checks")
	}

	return cfg, nil
}

// spamWriteGate reports whether the spam-write acceptance tests stay skipped.
// Selecting the spam check lifts the skip, under the same guards as the rest.
func spamWriteGate(getenv func(string) string) (skip bool, err error) {
	if getenv(liveCheckEnv) != liveCheckSpam {
		return true, nil
	}

	_, err = liveCheckConfirmed(getenv)

	return false, err
}

// TestLiveCheck is the entry point bin/live-checks runs. It is off unless
// liveCheckEnv names a check.
func TestLiveCheck(t *testing.T) {
	mode := os.Getenv(liveCheckEnv)
	if mode == "" || mode == liveCheckSpam {
		t.Skipf("%s selects no check here; run bin/live-checks", liveCheckEnv)
	}

	if err := runLiveCheck(mode, os.Getenv, os.Stdout, defaultBaseURL); err != nil {
		t.Fatal(err)
	}
}

// runLiveCheck runs one mode. "guard" is offline; "absent" and "sweep"
// bracket the spam check, whose resources Terraform creates.
func runLiveCheck(mode string, getenv func(string) string, out io.Writer, baseURL string) error {
	if mode == "guard" {
		_, err := liveCheckOffline(getenv)

		return err
	}

	cfg, err := liveCheckConfirmed(getenv)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	p := newLiveProbe(cfg, baseURL, out)

	switch mode {
	case "absent":
		err = p.requireAbsent(ctx)
	case "sweep":
		err = p.sweep()
	case "limit":
		err = p.run(ctx, p.checkLimit)
	case "password":
		err = p.run(ctx, p.checkPassword)
	case "cooldown":
		err = p.run(ctx, p.checkCooldown)
	default:
		err = fmt.Errorf("unknown %s %q", liveCheckEnv, mode)
	}

	if err != nil {
		return errors.New(p.redact(err.Error()))
	}

	return nil
}

////////////////////////////////////////////////////////////////////////////////
// Probe client

// liveProbe sends raw API requests confined to the test domain and writes a
// redacted, pasteable record of them.
type liveProbe struct {
	cfg        liveConfig
	baseURL    string
	httpClient *http.Client
	out        io.Writer
	sleep      func(context.Context, time.Duration) error

	// secrets holds every value redact masks, longest first so that one
	// secret inside another cannot leave the rest of it readable.
	secrets []string

	// rateLimited collects every 429 a domain change drew.
	rateLimited []*liveResponse
}

func newLiveProbe(cfg liveConfig, baseURL string, out io.Writer) *liveProbe {
	p := &liveProbe{
		cfg:     cfg,
		baseURL: baseURL,
		out:     out,
		sleep:   sleepContext,
		httpClient: &http.Client{
			// Go re-sends custom headers, X-API-Key included, to whatever
			// host a redirect names.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}

	p.addSecret(cfg.server)
	p.addSecret(cfg.username)
	p.addSecret(cfg.apiKey)

	return p
}

func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-time.After(d):
		return nil
	}
}

func (p *liveProbe) addSecret(secret string) {
	p.secrets = append(p.secrets, secret)

	// A response body may echo the value back JSON-escaped.
	if quoted, err := json.Marshal(secret); err == nil {
		p.secrets = append(p.secrets, strings.Trim(string(quoted), `"`))
	}

	slices.SortFunc(p.secrets, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
}

// redact masks every secret in text. The test domain is set aside first: a
// username that is part of it would otherwise be masked there, which garbles
// the record and gives the username away.
func (p *liveProbe) redact(text string) string {
	const domainMark = "\x01"

	text = strings.ReplaceAll(text, p.cfg.domain, domainMark)

	for _, secret := range p.secrets {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}

	return strings.ReplaceAll(text, domainMark, p.cfg.domain)
}

// printf is the only way a probe writes output.
func (p *liveProbe) printf(format string, args ...any) {
	// A lost terminal must not stop a check before it has cleaned up.
	_, _ = io.WriteString(p.out, p.redact(fmt.Sprintf(format, args...))+"\n")
}

// liveError is the error object of a failed envelope, with the retry_after
// the provider itself does not read.
type liveError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Field      string `json:"field"`
	RetryAfter *int   `json:"retry_after"`
}

type liveResponse struct {
	status int
	header http.Header
	body   []byte
	data   json.RawMessage
	err    liveError
}

func (r *liveResponse) ok() bool { return r.status >= 200 && r.status < 300 }

func (r *liveResponse) String() string {
	text := fmt.Sprintf("HTTP %d", r.status)

	switch {
	case r.ok():
		return text

	case r.err.Code == "" && r.err.Message == "":
		return fmt.Sprintf("%s, no error object; body: %.300q", text, r.body)
	}

	text += fmt.Sprintf(" %s: %s", r.err.Code, r.err.Message)

	if r.err.Field != "" {
		text += fmt.Sprintf(" [field: %s]", r.err.Field)
	}

	return text
}

// owns reports whether name is the test domain or a name under it.
func (p *liveProbe) owns(name string) bool {
	return name == p.cfg.domain || strings.HasSuffix(name, "."+p.cfg.domain)
}

// inScope reports whether a request stays inside the test domain. Listing the
// account's domains is the one read outside it.
func (p *liveProbe) inScope(method, path string, body map[string]any) bool {
	if path == "/domains" {
		name, _ := body["domain"].(string)

		return method == http.MethodGet || (method == http.MethodPost && p.owns(name))
	}

	rest, ok := strings.CutPrefix(path, "/domains/")
	name, _, _ := strings.Cut(rest, "/")

	return ok && p.owns(name) && !strings.Contains(path, "..")
}

// do sends one request. Cancelling ctx stops the next request, never one in
// flight: an abandoned create could still succeed after the cleanup.
func (p *liveProbe) do(ctx context.Context, method, path string, body map[string]any) (*liveResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("stopped before %s %s: %w", method, path, err)
	}

	if !p.inScope(method, path, body) {
		return nil, fmt.Errorf("refusing %s %s: outside the test domain %s", method, path, p.cfg.domain)
	}

	var reqBody io.Reader

	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encoding request body: %w", err)
		}

		reqBody = bytes.NewReader(encoded)
	}

	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, p.baseURL+path, reqBody)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}

	req.Header.Set("X-Server", p.cfg.server)
	req.Header.Set("X-Username", p.cfg.username)
	req.Header.Set("X-API-Key", p.cfg.apiKey)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response to %s %s: %w", method, path, err)
	}

	var env struct {
		Data  json.RawMessage `json:"data"`
		Error liveError       `json:"error"`
	}

	// A body that is no envelope is left for String to show as it came.
	_ = json.Unmarshal(raw, &env)

	return &liveResponse{status: resp.StatusCode, header: resp.Header, body: raw, data: env.Data, err: env.Error}, nil
}

////////////////////////////////////////////////////////////////////////////////
// Domains and cleanup

// maxDomainTries bounds how often one domain change is sent while the
// cooldown rejects it.
const maxDomainTries = 6

// run brackets a check with the two halves of the cleanup promise: it starts
// only when nothing exists under the test domain, so everything found there
// afterwards is the check's own and is removed.
func (p *liveProbe) run(ctx context.Context, check func(context.Context) error) (err error) {
	if err := p.requireAbsent(ctx); err != nil {
		return err
	}

	defer func() { err = errors.Join(err, p.sweep()) }()

	return check(ctx)
}

// ownedDomains lists the account's domains at or under the test domain,
// longest first so that sub-names go before their parent. The other names are
// live and are never printed.
func (p *liveProbe) ownedDomains(ctx context.Context) ([]string, error) {
	resp, err := p.do(ctx, http.MethodGet, "/domains", nil)
	if err != nil {
		return nil, err
	}

	if !resp.ok() {
		return nil, fmt.Errorf("listing domains: %s", resp)
	}

	var names []string

	// The body is not quoted in the error, because it lists live domains.
	if err := json.Unmarshal(resp.data, &names); err != nil || names == nil {
		return nil, errors.New("listing domains: the response holds no list of names")
	}

	names = slices.DeleteFunc(names, func(name string) bool { return !p.owns(name) })
	slices.SortFunc(names, func(a, b string) int { return cmp.Compare(len(b), len(a)) })

	return names, nil
}

func (p *liveProbe) requireAbsent(ctx context.Context) error {
	names, err := p.ownedDomains(ctx)
	if err != nil {
		return err
	}

	if len(names) > 0 {
		return fmt.Errorf("already on the account: %s. A check removes everything under its test domain, "+
			"so it starts only when nothing is there; remove it or use a new e2e name", strings.Join(names, ", "))
	}

	return nil
}

// sweep removes every domain at or under the test domain and confirms it is
// gone. It takes no context, so an interrupt cannot stop it.
func (p *liveProbe) sweep() error {
	const rounds = 4

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	p.printf("cleanup: removing anything left under %s", p.cfg.domain)

	var left error

	for round := range rounds {
		// The second round confirms the first; only a later one is a retry.
		if round > 1 {
			_ = p.sleep(ctx, 5*time.Second)
		}

		names, err := p.ownedDomains(ctx)
		if err != nil {
			left = err

			continue
		}

		if len(names) == 0 {
			p.printf("cleanup: confirmed, nothing is left")

			return nil
		}

		left = fmt.Errorf("still on the account: %s", strings.Join(names, ", "))

		for _, name := range names {
			_, _ = p.changeDomain(ctx, http.MethodDelete, name)
		}
	}

	return fmt.Errorf("CLEANUP NOT CONFIRMED for %s, check the panel: %w", p.cfg.domain, left)
}

func (p *liveProbe) sendDomainChange(ctx context.Context, method, name string) (*liveResponse, error) {
	if method == http.MethodPost {
		return p.do(ctx, method, "/domains", map[string]any{"domain": name})
	}

	return p.do(ctx, method, "/domains/"+name, nil)
}

// noteDomainChange prints the outcome of a domain change and keeps a 429.
func (p *liveProbe) noteDomainChange(method, name string, resp *liveResponse, err error) {
	verb := "add"
	if method == http.MethodDelete {
		verb = "remove"
	}

	if err != nil {
		p.printf("%s %s -> %v", verb, name, err)

		return
	}

	p.printf("%s %s -> %s", verb, name, resp)

	if resp.status == http.StatusTooManyRequests {
		p.rateLimited = append(p.rateLimited, resp)
	}
}

// changeDomain adds or removes a domain, waiting out the cooldown.
func (p *liveProbe) changeDomain(ctx context.Context, method, name string) (*liveResponse, error) {
	resp, err := p.sendDomainChange(ctx, method, name)
	p.noteDomainChange(method, name, resp, err)

	return p.settleDomainChange(ctx, method, name, resp, err)
}

// settleDomainChange re-sends a rate-limited domain change until it is
// answered, or maxDomainTries is reached.
func (p *liveProbe) settleDomainChange(ctx context.Context, method, name string, resp *liveResponse, err error) (*liveResponse, error) {
	for try := 1; err == nil && resp.status == http.StatusTooManyRequests && try < maxDomainTries; try++ {
		if err := p.sleep(ctx, cooldownWait(resp)); err != nil {
			return nil, err
		}

		resp, err = p.sendDomainChange(ctx, method, name)
		p.noteDomainChange(method, name, resp, err)
	}

	return resp, err
}

// cooldownWait is how long to wait out a 429. It does not share the client's
// header parsing, whose assumptions the cooldown check is there to test.
func cooldownWait(resp *liveResponse) time.Duration {
	wait := domainChangeCooldown

	if secs, err := strconv.Atoi(resp.header.Get("Retry-After")); err == nil && secs >= 0 {
		// One second more, since a whole number of seconds may be rounded down.
		wait = time.Duration(secs+1) * time.Second
	}

	return min(wait, maxRetryWait)
}

func (p *liveProbe) addTestDomain(ctx context.Context) error {
	resp, err := p.changeDomain(ctx, http.MethodPost, p.cfg.domain)
	if err != nil {
		return err
	}

	if !resp.ok() {
		p.printf("VERDICT: INCONCLUSIVE - the test domain could not be added")

		return fmt.Errorf("adding %s: %s (does its ownership TXT record exist?)", p.cfg.domain, resp)
	}

	return nil
}

////////////////////////////////////////////////////////////////////////////////
// Mailboxes

// mailboxPassword returns a random password of exactly length ASCII bytes and
// registers it as a secret.
func (p *liveProbe) mailboxPassword(length int) string {
	var b strings.Builder

	b.WriteString("Aa1")

	for b.Len() < length {
		b.WriteString(rand.Text())
		b.WriteString(strings.ToLower(rand.Text()))
	}

	password := b.String()[:length]
	p.addSecret(password)

	return password
}

func (p *liveProbe) mailboxPath(user string) string {
	return "/domains/" + p.cfg.domain + "/email-accounts/" + user
}

func (p *liveProbe) createMailbox(ctx context.Context, user string, body map[string]any) (*liveResponse, error) {
	body["username"] = user

	return p.do(ctx, http.MethodPost, "/domains/"+p.cfg.domain+"/email-accounts", body)
}

// removeMailbox deletes a mailbox, interrupted or not. A failure is only
// reported: sweep then removes the domain that holds it.
func (p *liveProbe) removeMailbox(user string) {
	resp, err := p.do(context.Background(), http.MethodDelete, p.mailboxPath(user), nil)
	if err != nil {
		p.printf("delete mailbox %s -> %v", user, err)

		return
	}

	p.printf("delete mailbox %s -> %s", user, resp)
}

////////////////////////////////////////////////////////////////////////////////
// Check: mailbox limit

// limitStep is one write of a mailbox limit and what was read back after it.
type limitStep struct {
	label     string
	requested int64
	write     *liveResponse
	observed  *int64
}

func (s limitStep) honored() bool {
	return s.write.ok() && s.observed != nil && *s.observed == s.requested
}

// decided reports whether the step says anything about how MXroute treats
// limit. A read that failed, or a write refused for another reason, does not.
func (s limitStep) decided() bool {
	switch s.write.status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return false
	}

	return s.observed != nil
}

func (p *liveProbe) checkLimit(ctx context.Context) error {
	const (
		user            = "limitprobe"
		passwordPatches = 5
	)

	if err := p.addTestDomain(ctx); err != nil {
		return err
	}

	// Deferred before the create, which may succeed without saying so.
	defer p.removeMailbox(user)

	resp, err := p.createMailbox(ctx, user, map[string]any{"password": p.mailboxPassword(24), "limit": 5000})
	if err != nil {
		return err
	}

	if !resp.ok() {
		p.printf("create mailbox %s with limit 5000 -> %s", user, resp)
		p.printf("VERDICT: INCONCLUSIVE - the mailbox could not be created")

		return errors.New("creating the mailbox failed")
	}

	steps := []limitStep{p.readLimit(ctx, user, "create", 5000, resp)}

	for i := range 1 + passwordPatches {
		label, requested := "PATCH without a password", int64(4000)
		body := map[string]any{}

		if i > 0 {
			label, requested = fmt.Sprintf("PATCH %d with a new password", i), int64(3000+i)
			body["password"] = p.mailboxPassword(24)
		}

		body["limit"] = requested

		resp, err := p.do(ctx, http.MethodPatch, p.mailboxPath(user), body)
		if err != nil {
			return err
		}

		steps = append(steps, p.readLimit(ctx, user, label, requested, resp))
	}

	return p.limitVerdict(steps)
}

// readLimit reads the mailbox back after a write and prints the pair.
func (p *liveProbe) readLimit(ctx context.Context, user, label string, requested int64, write *liveResponse) limitStep {
	step := limitStep{label: label, requested: requested, write: write}
	observed := "unknown"

	resp, err := p.do(ctx, http.MethodGet, p.mailboxPath(user), nil)

	switch {
	case err != nil:
		observed = fmt.Sprintf("unknown (%v)", err)

	case !resp.ok():
		observed = fmt.Sprintf("unknown (%s)", resp)

	default:
		var account struct {
			Limit *int64 `json:"limit"`
		}

		if err := json.Unmarshal(resp.data, &account); err == nil && account.Limit != nil {
			step.observed = account.Limit
			observed = strconv.FormatInt(*account.Limit, 10)
		}
	}

	p.printf("%s: requested limit %d -> %s; read back %s", label, requested, write, observed)

	return step
}

func (p *liveProbe) limitVerdict(steps []limitStep) error {
	var honored, ignored, undecided []string

	for _, step := range steps {
		switch {
		case step.honored():
			honored = append(honored, step.label)

		case step.decided():
			ignored = append(ignored, step.label)

		default:
			undecided = append(undecided, step.label)
		}
	}

	switch {
	case len(ignored) > 0:
		p.printf("VERDICT: NOT RELIABLE - limit held at %d of %d writes; not at: %s",
			len(honored), len(steps), strings.Join(ignored, ", "))

	case len(undecided) > 0:
		p.printf("VERDICT: INCONCLUSIVE - no answer at: %s", strings.Join(undecided, ", "))

		return errors.New("the limit check did not reach a verdict")

	default:
		p.printf("VERDICT: HONORED - limit held at all %d writes", len(steps))
	}

	return nil
}

////////////////////////////////////////////////////////////////////////////////
// Check: password length

func (p *liveProbe) checkPassword(ctx context.Context) error {
	if err := p.addTestDomain(ctx); err != nil {
		return err
	}

	var results []string

	decided := true

	for _, length := range []int{64, 65, 72} {
		result, err := p.tryPassword(ctx, length)
		if err != nil {
			return err
		}

		switch result {
		case "undecided":
			decided = false

		case "rejected":
			// Then the longer ones may be refused for the same reason, and
			// say nothing about length.
			if length == 64 {
				decided = false
			}
		}

		results = append(results, fmt.Sprintf("%d bytes %s", length, result))
	}

	summary := strings.Join(results, "; ")

	if !decided {
		p.printf("VERDICT: INCONCLUSIVE - %s", summary)

		return errors.New("the password check did not reach a verdict")
	}

	p.printf("VERDICT: %s", summary)

	return nil
}

// tryPassword creates and removes a mailbox whose password has length bytes.
func (p *liveProbe) tryPassword(ctx context.Context, length int) (string, error) {
	user := fmt.Sprintf("pwprobe%d", length)

	defer p.removeMailbox(user)

	resp, err := p.createMailbox(ctx, user, map[string]any{"password": p.mailboxPassword(length)})
	if err != nil {
		return "", err
	}

	p.printf("create mailbox %s with a password of %d ASCII bytes -> %s", user, length, resp)

	switch {
	case resp.ok():
		return "accepted", nil

	case resp.status == http.StatusBadRequest, resp.status == http.StatusUnprocessableEntity:
		return "rejected", nil

	default:
		return "undecided", nil
	}
}

////////////////////////////////////////////////////////////////////////////////
// Check: domain cooldown

func (p *liveProbe) checkCooldown(ctx context.Context) error {
	names := []string{p.cfg.domain}

	for i := range 4 {
		names = append(names, fmt.Sprintf("cd%d.%s", i+1, p.cfg.domain))
	}

	p.printf("adding %d domains at once, then retrying each until it is answered", len(names))

	added := p.burst(ctx, http.MethodPost, names)

	// The last add has just started a cooldown, so even one domain is enough
	// to draw a 429 here.
	p.printf("removing the %d added at once, then retrying each until it is answered", len(added))

	p.burst(ctx, http.MethodDelete, added)

	if err := p.cooldownVerdict(); err != nil {
		return errors.Join(err, ctx.Err())
	}

	return ctx.Err()
}

// burst sends one domain change per name concurrently, so that a slow answer
// to one cannot outlast the cooldown. It then settles the rate-limited ones in
// turn and returns the names whose change succeeded.
func (p *liveProbe) burst(ctx context.Context, method string, names []string) []string {
	type outcome struct {
		resp *liveResponse
		err  error
	}

	outcomes := make([]outcome, len(names))

	var wg sync.WaitGroup

	for i, name := range names {
		wg.Go(func() {
			resp, err := p.sendDomainChange(ctx, method, name)
			outcomes[i] = outcome{resp, err}
		})
	}

	wg.Wait()

	shown := false

	for i, name := range names {
		resp := outcomes[i].resp
		p.noteDomainChange(method, name, resp, outcomes[i].err)

		if !shown && resp != nil && resp.status == http.StatusTooManyRequests {
			p.printResponse(resp)

			shown = true
		}
	}

	var succeeded []string

	for i, name := range names {
		resp, err := p.settleDomainChange(ctx, method, name, outcomes[i].resp, outcomes[i].err)
		if err == nil && resp.ok() {
			succeeded = append(succeeded, name)
		}
	}

	return succeeded
}

// printResponse prints a response whole, apart from cookie values, which are
// session credentials.
func (p *liveProbe) printResponse(resp *liveResponse) {
	p.printf("  full response: HTTP %d", resp.status)

	for _, key := range slices.Sorted(maps.Keys(resp.header)) {
		for _, value := range resp.header[key] {
			if key == "Set-Cookie" {
				value = "[redacted]"
			}

			p.printf("  %s: %s", key, value)
		}
	}

	p.printf("  body: %s", bytes.TrimSpace(resp.body))
}

func (p *liveProbe) cooldownVerdict() error {
	total := len(p.rateLimited)

	if total == 0 {
		p.printf("VERDICT: INCONCLUSIVE - no HTTP 429 was seen")

		return errors.New("the cooldown check saw no 429")
	}

	var retryAfter, reset, code, bodyRetry int

	for _, resp := range p.rateLimited {
		if resp.header.Get("Retry-After") != "" {
			retryAfter++
		}

		if resp.header.Get("X-RateLimit-Reset") != "" {
			reset++
		}

		if resp.err.Code == errCodeRateLimited {
			code++
		}

		if resp.err.RetryAfter != nil {
			bodyRetry++
		}
	}

	p.printf("VERDICT: %d HTTP 429 seen; Retry-After on %d, X-RateLimit-Reset on %d, code %s on %d, error.retry_after on %d",
		total, retryAfter, reset, errCodeRateLimited, code, bodyRetry)

	return nil
}
