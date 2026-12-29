package provider

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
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
	// name has been typed or given to --confirm, so liveCheckEnv alone reaches nothing.
	liveConfirmEnv = "MXROUTE_LIVE_CHECK_CONFIRMED"

	// liveDirEnv names the script's work directory, through which its separate
	// runs of this binary share the log of a run and the names to mask.
	liveDirEnv = "MXROUTE_LIVE_CHECK_DIR"

	// liveLogEnv and liveRecordEnv name the files the filter writes beside its
	// output: the log of one run, and the record of them all.
	liveLogEnv    = "MXROUTE_LIVE_CHECK_LOG"
	liveRecordEnv = "MXROUTE_LIVE_CHECK_RECORD"

	// liveListEnv lists the checks of the whole run, for the DNS records they
	// need.
	liveListEnv = "MXROUTE_LIVE_CHECK_LIST"
)

// liveConfig is the environment a live check runs with. The three credentials
// must never reach any output; see masker.
type liveConfig struct {
	domain, server, username, apiKey string
}

// automaticEnv lists the variables that show something other than a person
// started the run: a CI service, pre-commit, or git, for a hook or an alias.
var automaticEnv = []string{"CI", "GITHUB_ACTIONS", "PRE_COMMIT", "GIT_EXEC_PATH"}

// liveCheckOffline applies every guard that needs no confirmation: it refuses
// an automatic run, on a name that is not an ephemeral e2e one, and on a missing or
// padded credential, which it names without its value.
func liveCheckOffline(getenv func(string) string) (liveConfig, error) {
	cfg := liveConfig{
		domain:   getenv("MXROUTE_TEST_DOMAIN"),
		server:   getenv("MXROUTE_SERVER"),
		username: getenv("MXROUTE_USERNAME"),
		apiKey:   getenv("MXROUTE_API_KEY"),
	}

	for _, name := range automaticEnv {
		if getenv(name) != "" {
			return liveConfig{}, fmt.Errorf("%s is set; live checks are run by hand only", name)
		}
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

		// Go trims header values, so a server would echo the trimmed one, which
		// the masker does not know.
		if credential.value != strings.TrimSpace(credential.value) {
			return liveConfig{}, fmt.Errorf("%s starts or ends with white space; remove it", credential.name)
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

// TestLiveCheck is the entry point bin/live-checks runs. It is off unless
// liveCheckEnv names a check.
func TestLiveCheck(t *testing.T) {
	mode := os.Getenv(liveCheckEnv)
	if mode == "" {
		t.Skipf("%s selects no check here; run bin/live-checks", liveCheckEnv)
	}

	if mode == "filter" {
		// Descriptor 3 is the script's output; the test framework's own lines
		// go to descriptor 1.
		if err := runLiveFilter(os.Getenv, os.Stdin, os.NewFile(3, "output")); err != nil {
			t.Fatal(err)
		}

		return
	}

	if err := runLiveCheck(mode, os.Getenv, os.Stdout, defaultBaseURL); err != nil {
		t.Fatal(err)
	}
}

// runLiveCheck runs one mode. "guard" is offline; "absent" and "spam-finish"
// bracket the spam check, whose resources Terraform creates, "absent" and
// "acceptance-finish" the acceptance check, and "dns-setup" and "dns-cleanup"
// the whole run. Each mode ends a
// successful run with a line the script waits for, because a test binary that
// runs no test succeeds too.
func runLiveCheck(mode string, getenv func(string) string, out io.Writer, baseURL string) error {
	if mode == "guard" {
		if _, err := liveCheckOffline(getenv); err != nil {
			return err
		}

		_, err := io.WriteString(out, "guard: passed\n")

		return err
	}

	cfg, err := liveCheckConfirmed(getenv)
	if err != nil {
		return err
	}

	// SIGPIPE is here because Go otherwise dies on a write to a closed
	// output, before any cleanup.
	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	defer stop()

	p := newLiveProbe(cfg, baseURL, out)
	p.dir = getenv(liveDirEnv)
	p.dns.command = execDNSCommand(getenv(liveDNSCommandEnv), dnsCommandTimeout, dnsCommandGrace)
	p.mask.addLabel(labelInUse(p.dir))

	switch mode {
	case "dns-setup":
		err = p.setupDNS(ctx, p.checkedNames(getenv(liveListEnv)))
	case "dns-cleanup":
		err = p.cleanupDNS()
	case "absent":
		err = p.requireAbsent(ctx)
		if err == nil {
			p.printf("absent: confirmed, nothing exists under %s", cfg.domain)
		}
	case "spam-finish":
		err = p.finishSpam()
	case "acceptance-finish":
		err = p.finishAcceptance(getenv(liveContainerEnv), getenv(liveCLIEnv), getenv(liveSuiteExitEnv))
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
		return errors.New(p.mask.apply(err.Error()))
	}

	return nil
}

////////////////////////////////////////////////////////////////////////////////
// Masking

const (
	maskSecret = "[redacted]"
	maskDomain = "[other domain]"
	maskLabel  = "[verification name]"

	// testDomainMark stands in for the test domain while text is masked. A
	// username that is part of the domain would otherwise be masked there,
	// which garbles the record and gives the username away.
	testDomainMark = "\x01"
)

// masker hides credentials and live domain names in output.
type masker struct {
	testDomain *regexp.Regexp
	domain     string
	entries    []maskEntry

	// labels match the verification name, which only applyByHand shows.
	labels []*regexp.Regexp
}

// verificationNameRE matches the form the API spec gives the name, so that it
// is masked even where nothing has read it.
var verificationNameRE = regexp.MustCompile(`(?i)_da-verify-[a-z0-9_-]+`)

type maskEntry struct {
	value, label string
	re           *regexp.Regexp
}

func newMasker(cfg liveConfig) *masker {
	m := &masker{domain: cfg.domain, testDomain: regexp.MustCompile("(?i)" + regexp.QuoteMeta(cfg.domain)), labels: []*regexp.Regexp{verificationNameRE}}

	m.addSecret(cfg.server)
	m.addSecret(cfg.username)
	m.addSecret(cfg.apiKey)

	// A "reseller|user" username is two names, and either may appear alone.
	for part := range strings.SplitSeq(cfg.username, "|") {
		m.addSecret(strings.TrimSpace(part))
	}

	// So may the first label of the server name. It can be an ordinary word, so
	// it is masked only where it stands alone.
	label, _, _ := strings.Cut(cfg.server, ".")
	m.addPattern(label, maskSecret, `\b`+regexp.QuoteMeta(label)+`\b`)

	return m
}

// markTestDomain puts testDomainMark in place of the test domain.
func (m *masker) markTestDomain(text string) string {
	if m.domain == "" {
		return text
	}

	return m.testDomain.ReplaceAllLiteralString(text, testDomainMark)
}

// add masks value in any letter case, wherever it appears.
func (m *masker) add(value, label string) {
	value = m.markTestDomain(value)
	m.addPattern(value, label, regexp.QuoteMeta(value))
}

// addPattern masks what pattern matches, which is value. Entries stay longest
// first, so that one value inside another cannot leave the rest of it readable.
func (m *masker) addPattern(value, label, pattern string) {
	if value == "" || value == testDomainMark ||
		slices.ContainsFunc(m.entries, func(e maskEntry) bool { return e.value == value }) {
		return
	}

	m.entries = append(m.entries, maskEntry{value, label, regexp.MustCompile("(?i)" + pattern)})
	slices.SortStableFunc(m.entries, func(a, b maskEntry) int { return cmp.Compare(len(b.value), len(a.value)) })
}

// addSecret masks a secret as it is and in the encodings a server may echo it
// in: URL, HTML and base64, and each of those inside a JSON string.
func (m *masker) addSecret(secret string) {
	if secret == "" {
		return
	}

	forms := []string{
		secret,
		url.PathEscape(secret),
		url.QueryEscape(secret),
		html.EscapeString(secret),
		strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#039;").Replace(secret),
	}

	forms = append(forms, base64Forms(secret)...)

	for _, form := range forms {
		m.add(form, maskSecret)

		for _, escapeHTML := range []bool{true, false} {
			var b bytes.Buffer

			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(escapeHTML)

			// Encoding a string cannot fail.
			_ = enc.Encode(form)

			quoted := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(b.String()), `"`), `"`)
			m.add(quoted, maskSecret)
			m.add(strings.ReplaceAll(quoted, "/", `\/`), maskSecret)
		}
	}
}

// base64Forms returns the part of secret's base64 encoding that does not
// depend on what surrounds it, for each of the three positions it can take in
// a longer encoded text such as "user:key".
func base64Forms(secret string) []string {
	// Shorter than this it would match ordinary words.
	const shortest = 8

	var forms []string

	for offset, skip := range []int{0, 2, 3} {
		padded := append(make([]byte, offset), secret...)
		end := len(padded) * 8 / 6

		if end-skip < shortest {
			continue
		}

		for _, encoding := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			forms = append(forms, encoding.EncodeToString(padded)[skip:end])
		}
	}

	return forms
}

// addLabel masks the verification name, whatever its form.
func (m *masker) addLabel(label string) {
	if label != "" {
		m.labels = append(m.labels, regexp.MustCompile("(?i)"+regexp.QuoteMeta(label)))
	}
}

func (m *masker) apply(text string) string {
	for _, label := range m.labels {
		text = label.ReplaceAllLiteralString(text, maskLabel)
	}

	return m.applyByHand(text)
}

// applyByHand masks everything but the verification name.
func (m *masker) applyByHand(text string) string {
	text = m.markTestDomain(text)

	for _, entry := range m.entries {
		text = entry.re.ReplaceAllLiteralString(text, entry.label)
	}

	return strings.ReplaceAll(text, testDomainMark, m.domain)
}

// liveNamesFile lists the account's other domains, one per line. A check that
// lists the account writes it, for the filter to mask in a later run.
const liveNamesFile = "names"

// runLiveFilter copies in to out line by line with everything secret masked,
// and to the log and the record. Every run of the script goes through it.
//
// It outlives Ctrl-C and a closed output, since the check that feeds it must
// still be able to write while it cleans up. A lost output or file is an
// error, but only once in is exhausted.
func runLiveFilter(getenv func(string) string, in io.Reader, out io.Writer) error {
	signal.Ignore(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)

	return runLiveFilterLines(getenv, in, out)
}

// runLiveFilterLines is runLiveFilter without its effect on the process.
func runLiveFilterLines(getenv func(string) string, in io.Reader, out io.Writer) error {
	m := newMasker(liveConfig{
		domain:   getenv("MXROUTE_TEST_DOMAIN"),
		server:   getenv("MXROUTE_SERVER"),
		username: getenv("MXROUTE_USERNAME"),
		apiKey:   getenv("MXROUTE_API_KEY"),
	})

	// The file is missing until a check has listed the account.
	names, err := os.ReadFile(filepath.Join(getenv(liveDirEnv), liveNamesFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	for name := range strings.Lines(string(names)) {
		m.add(strings.TrimSuffix(name, "\n"), maskDomain)
	}

	m.addLabel(labelInUse(getenv(liveDirEnv)))

	outputs := []io.Writer{out}

	var failures error

	for _, key := range []string{liveLogEnv, liveRecordEnv} {
		file, err := os.OpenFile(getenv(key), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			failures = errors.Join(failures, err)

			continue
		}

		defer func() { _ = file.Close() }()

		outputs = append(outputs, file)
	}

	lines := bufio.NewReader(in)

	for {
		line, readErr := lines.ReadString('\n')

		if line != "" {
			mask := m.apply
			if strings.HasPrefix(line, byHandPrefix) {
				mask = m.applyByHand
			}

			line = mask(strings.TrimSuffix(line, "\n")) + "\n"

			outputs = slices.DeleteFunc(outputs, func(w io.Writer) bool {
				_, err := io.WriteString(w, line)
				failures = errors.Join(failures, err)

				return err != nil
			})
		}

		if readErr != nil {
			return failures
		}
	}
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

	mask *masker
	dns  liveDNS

	// dir is the script's work directory, or empty.
	dir string

	// unsettled is set when a domain add got no clear answer, so the domain
	// may still appear after a listing that lacks it.
	unsettled bool

	// foreign holds names under the test domain that someone else added while
	// a check ran.
	foreign map[string]bool

	// verdict reports whether a verdict was printed.
	verdict bool

	// rateLimited collects every 429 a domain change drew.
	rateLimited []*liveResponse
}

func newLiveProbe(cfg liveConfig, baseURL string, out io.Writer) *liveProbe {
	return &liveProbe{
		cfg:     cfg,
		baseURL: baseURL,
		out:     out,
		sleep:   liveSleep,
		mask:    newMasker(cfg),
		foreign: map[string]bool{},
		dns:     liveDNS{nameservers: liveNameservers, txt: liveTXT},
		httpClient: &http.Client{
			// Not the shared default, whose idle connections the tests' servers
			// close as they end, breaking requests of other tests.
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true},

			// Go re-sends custom headers, X-API-Key included, to whatever
			// host a redirect names.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// liveSleep waits between requests. Tests replace it.
var liveSleep = sleepContext

func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-time.After(d):
		return nil
	}
}

// printf is the only way a probe writes output.
func (p *liveProbe) printf(format string, args ...any) {
	// A lost terminal must not stop a check before it has cleaned up.
	_, _ = io.WriteString(p.out, p.mask.apply(fmt.Sprintf(format, args...))+"\n")
}

// printVerdict prints the line a check ends with. The script takes a check
// without one as failed.
func (p *liveProbe) printVerdict(format string, args ...any) {
	p.verdict = true
	p.printf("VERDICT: "+format, args...)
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
	status  int
	header  http.Header
	body    string // masked, so that it can be cut short safely
	data    json.RawMessage
	success *bool // nil when the body is no envelope
	err     liveError
}

// ok reports whether the request succeeded. A 2xx whose envelope says
// otherwise did not.
func (r *liveResponse) ok() bool {
	return r.status >= 200 && r.status < 300 && (r.success == nil || *r.success)
}

// unclear reports whether the request may have taken effect, or may still do
// so, although it did not succeed.
func (r *liveResponse) unclear() bool {
	return !r.ok() && (r.status < 300 || r.status >= 500 || r.status == http.StatusRequestTimeout)
}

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

// normalizeDomain gives a listed name the one spelling names are compared in.
func normalizeDomain(name string) string {
	return strings.TrimSuffix(strings.ToLower(name), ".")
}

// under reports whether name ends in the test domain, well-formed or not.
func (p *liveProbe) under(name string) bool {
	return name == p.cfg.domain || strings.HasSuffix(name, "."+p.cfg.domain)
}

// owns reports whether name is the test domain or a name under it. It must
// also be a plain host name: a listed "live.example?x=.<test domain>" ends the
// same way, and in a URL it would address live.example.
func (p *liveProbe) owns(name string) bool {
	return p.under(name) && e2eDomainRE.MatchString(name)
}

// domainPath returns the URL path of a domain, or of something below it.
func domainPath(name string, below ...string) string {
	path := "/domains/" + pathSeg(name)

	for _, segment := range below {
		path += "/" + pathSeg(segment)
	}

	return path
}

// inScope reports whether a request stays inside the test domain. Listing the
// account's domains and reading its verification key are the reads outside it.
func (p *liveProbe) inScope(method, path string, body map[string]any) bool {
	if path == verificationKeyPath {
		return method == http.MethodGet
	}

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

	// #nosec G704 -- baseURL is a constant outside tests; inScope has just
	// checked the path.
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

	resp, err := p.httpClient.Do(req) // #nosec G704 -- as above
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response to %s %s: %w", method, path, err)
	}

	var env struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   liveError       `json:"error"`
	}

	// A body that is no envelope is left for String to show as it came.
	_ = json.Unmarshal(raw, &env)

	// The spec leaves open whether every endpoint uses the envelope.
	if env.Success == nil && env.Data == nil {
		env.Data = raw
	}

	return &liveResponse{
		status:  resp.StatusCode,
		header:  resp.Header,
		body:    p.mask.apply(string(raw)),
		data:    env.Data,
		success: env.Success,
		err:     env.Error,
	}, nil
}

////////////////////////////////////////////////////////////////////////////////
// Domains and cleanup

// maxDomainTries bounds how often one domain change is sent while the
// cooldown rejects it.
const maxDomainTries = 6

// run brackets a check with the two halves of the cleanup promise: it starts
// only when nothing exists under the test domain, so what is found there
// afterwards is the check's own and is removed.
func (p *liveProbe) run(ctx context.Context, check func(context.Context) error) (err error) {
	if err := p.requireAbsent(ctx); err != nil {
		return err
	}

	defer func() {
		if err != nil && !p.verdict {
			p.printVerdict("INCONCLUSIVE - %v", err)
		}

		err = errors.Join(err, p.sweep())
	}()

	return check(ctx)
}

// ownedDomains lists the account's domains at or under the test domain,
// longest first so that sub-names go before their parent. The other names are
// live, so it has them masked in all later output.
//
// It fails closed: whatever is not plainly a list of names is an error, never
// an empty account.
func (p *liveProbe) ownedDomains(ctx context.Context) ([]string, error) {
	resp, err := p.do(ctx, http.MethodGet, "/domains", nil)
	if err != nil {
		return nil, err
	}

	// Neither error quotes the response, which may name live domains that
	// nothing masks yet.
	if !resp.ok() {
		return nil, fmt.Errorf("listing domains failed: HTTP %d", resp.status)
	}

	var listed []string

	if err := json.Unmarshal(resp.data, &listed); err != nil || listed == nil || resp.success == nil {
		return nil, errors.New("listing domains failed: the response holds no list of names")
	}

	var owned, others []string

	malformed := 0

	for _, raw := range listed {
		name := normalizeDomain(raw)

		if p.owns(name) {
			owned = append(owned, name)

			continue
		}

		if p.under(name) {
			malformed++
		}

		others = append(others, raw, name)
	}

	for _, name := range others {
		p.mask.add(name, maskDomain)
	}

	if p.dir != "" {
		// #nosec G703 -- the script's own work directory
		if err := os.WriteFile(filepath.Join(p.dir, liveNamesFile), []byte(strings.Join(others, "\n")), 0o600); err != nil {
			return nil, fmt.Errorf("saving the names to mask: %w", err)
		}
	}

	if malformed > 0 {
		return nil, fmt.Errorf("the account lists %d name(s) that end in %s but are not valid host names; they are left alone, check the panel",
			malformed, p.cfg.domain)
	}

	slices.SortFunc(owned, func(a, b string) int { return cmp.Compare(len(b), len(a)) })

	return owned, nil
}

func (p *liveProbe) requireAbsent(ctx context.Context) error {
	names, err := p.ownedDomains(ctx)
	if err != nil {
		return err
	}

	if len(names) > 0 {
		return fmt.Errorf("already on the account: %s. Cleanup removes everything under the test domain, "+
			"so a check starts only when nothing is there; remove it or use a new e2e name", strings.Join(names, ", "))
	}

	return nil
}

// sweep removes every domain at or under the test domain and confirms it is
// gone. It takes no context, so an interrupt cannot stop it.
func (p *liveProbe) sweep() error {
	const (
		maxFailures = 4

		// An add that got no clear answer is watched for as long as a request
		// may take (defaultTimeout).
		settleRounds = 3
		settleWait   = 10 * time.Second
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	p.printf("cleanup: removing anything left under %s", p.cfg.domain)

	var left error

	quiet, failures := 0, 0

	for failures < maxFailures {
		names, err := p.ownedDomains(ctx)

		names = slices.DeleteFunc(names, func(name string) bool { return p.foreign[name] })

		switch {
		case err != nil:
			left = err
			failures++

			_ = p.sleep(ctx, 5*time.Second)

		case len(names) > 0:
			left = fmt.Errorf("still on the account: %s", strings.Join(names, ", "))
			failures++

			for _, name := range names {
				_, _ = p.changeDomain(ctx, http.MethodDelete, name)
			}

		case p.unsettled && quiet < settleRounds:
			if quiet == 0 {
				p.printf("cleanup: an add may still take effect; watching for %s", settleRounds*settleWait)
			}

			quiet++

			_ = p.sleep(ctx, settleWait)

		case len(p.foreign) > 0:
			return fmt.Errorf("left alone, because this check did not add it: %s",
				strings.Join(slices.Sorted(maps.Keys(p.foreign)), ", "))

		default:
			p.printf("cleanup: confirmed, nothing is left")

			return nil
		}
	}

	return fmt.Errorf("CLEANUP NOT CONFIRMED for %s, check the panel: %w", p.cfg.domain, left)
}

func (p *liveProbe) sendDomainChange(ctx context.Context, method, name string) (*liveResponse, error) {
	if method == http.MethodPost {
		return p.do(ctx, method, "/domains", map[string]any{"domain": name})
	}

	return p.do(ctx, method, domainPath(name), nil)
}

// noteDomainChange prints the outcome of a domain change and keeps a 429.
func (p *liveProbe) noteDomainChange(method, name string, resp *liveResponse, err error) {
	verb := "add"
	if method == http.MethodDelete {
		verb = "remove"
	}

	if method == http.MethodPost && (err != nil || resp.unclear()) {
		p.unsettled = true
	}

	if err != nil {
		p.printf("%s %s -> %v", verb, name, err)

		return
	}

	p.printf("%s %s -> %s", verb, name, resp)

	switch {
	case resp.status == http.StatusTooManyRequests:
		p.rateLimited = append(p.rateLimited, resp)

	case resp.status == http.StatusConflict && method == http.MethodPost:
		// Nothing was there when the check started, so this one is not ours.
		p.foreign[name] = true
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
		p.printVerdict("INCONCLUSIVE - the test domain could not be added")

		if resp.status == http.StatusUnprocessableEntity {
			return fmt.Errorf("adding %s: %s (does its ownership TXT record exist?)", p.cfg.domain, resp)
		}

		return fmt.Errorf("adding %s: %s", p.cfg.domain, resp)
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
	p.mask.addSecret(password)

	return password
}

func (p *liveProbe) mailboxPath(user string) string {
	return domainPath(p.cfg.domain, "email-accounts", user)
}

func (p *liveProbe) createMailbox(ctx context.Context, user string, body map[string]any) (*liveResponse, error) {
	body["username"] = user

	return p.do(ctx, http.MethodPost, domainPath(p.cfg.domain, "email-accounts"), body)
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
// limit. A read that failed does not, nor does a write that was refused for
// another reason or that the server failed to handle.
func (s limitStep) decided() bool {
	switch s.write.status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return false
	}

	return s.observed != nil && !s.write.unclear()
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
		p.printVerdict("INCONCLUSIVE - the mailbox could not be created")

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
	case len(undecided) > 0:
		p.printVerdict("INCONCLUSIVE - limit held at %d of %d writes; no clear answer at: %s",
			len(honored), len(steps), strings.Join(undecided, ", "))

		return errors.New("the limit check did not reach a verdict")

	case len(ignored) > 0:
		p.printVerdict("NOT RELIABLE - limit held at %d of %d writes; not at: %s",
			len(honored), len(steps), strings.Join(ignored, ", "))

	default:
		p.printVerdict("HONORED - limit held at all %d writes", len(steps))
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
		p.printVerdict("INCONCLUSIVE - %s", summary)

		return errors.New("the password check did not reach a verdict")
	}

	p.printVerdict("%s", summary)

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

// cooldownNames returns the test domain and the four names under it that the
// cooldown check adds.
func (p *liveProbe) cooldownNames() []string {
	names := []string{p.cfg.domain}

	for i := range 4 {
		names = append(names, fmt.Sprintf("cd%d.%s", i+1, p.cfg.domain))
	}

	return names
}

func (p *liveProbe) checkCooldown(ctx context.Context) error {
	names := p.cooldownNames()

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
				value = maskSecret
			}

			p.printf("  %s: %s", key, value)
		}
	}

	p.printf("  body: %s", strings.TrimSpace(resp.body))
}

func (p *liveProbe) cooldownVerdict() error {
	total := len(p.rateLimited)

	if total == 0 {
		p.printVerdict("INCONCLUSIVE - no HTTP 429 was seen")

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

	p.printVerdict("%d HTTP 429 seen; Retry-After on %d, X-RateLimit-Reset on %d, code %s on %d, error.retry_after on %d",
		total, retryAfter, reset, errCodeRateLimited, code, bodyRetry)

	return nil
}

////////////////////////////////////////////////////////////////////////////////
// Check: spam writes

// spamWriteTests are the acceptance tests the spam check runs, with the
// summaries the provider gives an error of the write each of them tests.
var spamWriteTests = []struct {
	name   string
	writes []string
}{
	{"TestAccSpamSettingsResource", []string{"Error applying spam settings"}},
	{"TestAccSpamBlacklistEntryResource", []string{"Error creating spam blacklist entry", "Error deleting spam blacklist entry"}},
	{"TestAccSpamWhitelistEntryResource", []string{"Error creating spam whitelist entry", "Error deleting spam whitelist entry"}},
}

const domainAddError = "Error creating domain"

// httpStatusRE matches both ways the provider's client reports a status:
// "(HTTP 500)", and "(PATCH /path, HTTP 200)" for a success it cannot decode.
var httpStatusRE = regexp.MustCompile(`[( ]HTTP (\d{3})\)`)

// spamError is one Terraform error in the test log: its text, which starts
// with the summary, and the HTTP status in it, if any.
type spamError struct {
	text, status string
}

// testLog is what one test left in the log. Its text is on one line, because
// Terraform wraps its errors.
type testLog struct {
	result, text string
	errors       []spamError
}

// parseSpamLog returns what each test left, and the name of the first test that
// failed.
func parseSpamLog(log string) (tests map[string]testLog, firstFailed string) {
	tests = map[string]testLog{}

	var pending strings.Builder

	for line := range strings.Lines(log) {
		rest, isResult := strings.CutPrefix(line, "--- ")
		if !isResult {
			pending.WriteString(line)

			continue
		}

		result, rest, _ := strings.Cut(rest, ": ")
		name, _, _ := strings.Cut(rest, " ")

		if result == "FAIL" && firstFailed == "" {
			firstFailed = name
		}

		test := testLog{result: result, text: strings.Join(strings.Fields(pending.String()), " ")}
		pending.Reset()

		for _, block := range strings.Split(test.text, "Error: ")[1:] {
			failure := spamError{text: block}

			if match := httpStatusRE.FindStringSubmatch(block); match != nil {
				failure.status = match[1]
			}

			test.errors = append(test.errors, failure)
		}

		tests[name] = test
	}

	return tests, firstFailed
}

// noteForeignDomain keeps the cleanup away from a test domain that someone else
// added. The domain was absent before the tests, so a conflict in the first one
// that fails is over another's domain. After a failure it may be over the
// tests' own: an add can take effect and still fail, and then Terraform does
// not know the domain and leaves it.
func (p *liveProbe) noteForeignDomain(firstFailed testLog) {
	for _, failure := range firstFailed.errors {
		if strings.HasPrefix(failure.text, domainAddError) && failure.status == "409" {
			p.foreign[p.cfg.domain] = true
		}
	}
}

// finishSpam gives the verdict on the acceptance tests Terraform has just run
// and removes what they left. The log decides, not the tests' exit status: a
// skipped test succeeds as a passed one does.
func (p *liveProbe) finishSpam() error {
	log, err := os.ReadFile(filepath.Join(p.dir, "spam.log")) // #nosec G703 -- the script's own work directory
	if err != nil {
		p.printVerdict("INCONCLUSIVE - the test log cannot be read")
	} else {
		err = p.spamVerdict(string(log))
	}

	// Nothing here can tell whether Terraform's last add was answered.
	p.unsettled = true

	return errors.Join(err, p.sweep())
}

func (p *liveProbe) spamVerdict(log string) error {
	tests, firstFailed := parseSpamLog(log)

	p.noteForeignDomain(tests[firstFailed])

	var outcomes, unexplained []string

	passed := 0

	for _, test := range spamWriteTests {
		outcome := cmp.Or(tests[test.name].result, "DID NOT RUN")
		rejected := false

		for _, failure := range tests[test.name].errors {
			isWrite := slices.ContainsFunc(test.writes, func(summary string) bool {
				return strings.HasPrefix(failure.text, summary)
			})

			rejected = rejected || (isWrite && failure.status == "500")
		}

		switch {
		case outcome == "PASS":
			passed++

		case outcome == "FAIL" && rejected:
			outcome = "FAIL (the spam write got HTTP 500)"

		default:
			unexplained = append(unexplained, test.name)
		}

		outcomes = append(outcomes, test.name+" "+outcome)
	}

	summary := strings.Join(outcomes, "; ")

	switch {
	case len(unexplained) > 0:
		p.printVerdict("INCONCLUSIVE - %s. No spam write is shown to work or to get HTTP 500 in: %s",
			summary, strings.Join(unexplained, ", "))

		return errors.New("the spam check did not reach a verdict; read the errors above")

	case passed == len(spamWriteTests):
		p.printVerdict("spam writes WORK - %s", summary)

	default:
		p.printVerdict("spam writes STILL FAIL with HTTP 500 - %s", summary)
	}

	return nil
}
