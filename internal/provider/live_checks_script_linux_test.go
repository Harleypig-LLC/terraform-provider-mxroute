package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// These tests run bin/live-checks at a pseudo-terminal, with this test binary
// as the checks it "compiles" and a fake API behind them. The terminal is set
// up with Linux ioctls, hence the file name.

// fakeGo stands in for the go command. The binary it "compiles" logs each
// call, prints the spam tests' output from SPAM_LOG, and hands every other
// mode to this test binary: the filter as it is, a check through
// TestLiveCheckOnFake.
//
// The tests that use it are not parallel: a file another test has just written
// can fail to execute ("text file busy") while a third one is forking.
const fakeGo = `#!/usr/bin/env bash
while (($#)); do [[ $1 == -o ]] && out=$2; shift; done
cat > "$out" << 'STUB'
#!/usr/bin/env bash
[[ $MXROUTE_LIVE_CHECK == filter ]] && exec "$REAL" "$@"
echo "$MXROUTE_LIVE_CHECK confirmed=$MXROUTE_LIVE_CHECK_CONFIRMED tf=${TF_ACC_TERRAFORM_PATH:-} acc=${TF_ACC:-} host=${TF_ACC_PROVIDER_HOST:-} log=${TF_LOG:-}${TF_ACC_LOG_PATH:-}." >> "$CALLS"
[[ $MXROUTE_LIVE_CHECK == "${FAIL_MODE:-}" ]] && exit 1
[[ $MXROUTE_LIVE_CHECK == "${SILENT_MODE:-}" ]] && exit 0
[[ $MXROUTE_LIVE_CHECK == spam ]] || exec "$REAL" -test.run '^TestLiveCheckOnFake$'
echo "leak $MXROUTE_API_KEY $MXROUTE_USERNAME $MXROUTE_SERVER live.example on $MXROUTE_TEST_DOMAIN"
if [[ -n ${INTERRUPT_SPAM:-} ]]; then
  trap 'echo "written after the interrupt"; exit 1' INT
  kill -INT 0
fi
printf '%s' "$SPAM_LOG"
STUB
chmod +x "$out"
`

const spamAllPass = `--- PASS: TestAccSpamSettingsResource (1.00s)
--- PASS: TestAccSpamBlacklistEntryResource (1.00s)
--- PASS: TestAccSpamWhitelistEntryResource (1.00s)
`

// fakeAPIEnv holds the address of the fake API for TestLiveCheckOnFake.
const fakeAPIEnv = "LIVE_CHECK_TEST_FAKE_API"

// TestLiveCheckOnFake is not a test: it is TestLiveCheck pointed at the fake
// API of a script test, which runs it in a process of its own.
func TestLiveCheckOnFake(t *testing.T) {
	fakeAPI := os.Getenv(fakeAPIEnv)
	if fakeAPI == "" {
		t.Skip("only the script tests run this")
	}

	// A wait moves the fake's clock instead.
	liveSleep = func(ctx context.Context, d time.Duration) error {
		resp, err := http.Get(fmt.Sprintf("%s/clock/%d", fakeAPI, int(d.Seconds()))) // #nosec G107 G704 -- the fake's own address
		if err != nil {
			return err
		}

		return errors.Join(resp.Body.Close(), ctx.Err())
	}

	if err := runLiveCheck(os.Getenv(liveCheckEnv), os.Getenv, os.Stdout, fakeAPI); err != nil {
		t.Fatal(err)
	}
}

type scriptCase struct {
	args []string

	// command is the shell command that runs the script; empty means the
	// script alone.
	command string

	// typed is sent to the terminal before the script starts.
	typed string

	stdin      string
	env        map[string]string
	fake       *fakeMXroute
	noTerminal bool

	// started is given the terminal just before the script starts.
	started func(terminal *os.File)
}

type scriptRun struct {
	output, terminal, record string
	calls                    []string
	code                     int
}

// openTerminal returns the two ends of a new pseudo-terminal.
func openTerminal(t *testing.T) (master, slave *os.File) {
	t.Helper()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = master.Close() })

	var unlock, number int32

	for request, arg := range map[uintptr]*int32{syscall.TIOCSPTLCK: &unlock, syscall.TIOCGPTN: &number} {
		// #nosec G103 -- an ioctl takes a pointer.
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), request, uintptr(unsafe.Pointer(arg)))
		if errno != 0 {
			t.Fatal(errno)
		}
	}

	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}

	return master, slave
}

// scriptEnv puts the fake programs in dir and returns the environment of the
// script. It is built from nothing, so neither the caller's credentials nor
// CI's own CI variable reach the script.
func scriptEnv(t *testing.T, tc scriptCase, dir, fakeAPI string) []string {
	t.Helper()

	for name, content := range map[string]string{
		"go":        fakeGo,
		"terraform": "#!/bin/sh\necho 'Terraform v1.14.0'\n",
		"other":     "#!/bin/sh\necho 'OpenTofu v1.11.0'\n",
		"broken":    "#!/bin/sh\nexit 1\n",
	} {
		// #nosec G306 -- the script runs these, so they need the exec bit.
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"PATH":                  dir + ":" + os.Getenv("PATH"),
		"HOME":                  dir,
		"TMPDIR":                tmp,
		"DIR":                   dir,
		"REAL":                  self,
		"CALLS":                 filepath.Join(dir, "calls"),
		"SPAM_LOG":              spamAllPass,
		"TF_LOG":                "TRACE",
		"TF_ACC_LOG_PATH":       filepath.Join(dir, "tf-log"),
		"TF_ACC_TERRAFORM_PATH": filepath.Join(dir, "terraform"),
		"MXROUTE_TEST_DOMAIN":   fakeLiveDomain,
		"MXROUTE_SERVER":        fakeServer,
		"MXROUTE_USERNAME":      fakeUsername,
		"MXROUTE_API_KEY":       fakeAPIKey,
		fakeAPIEnv:              fakeAPI,

		// Under -race every process otherwise waits a second before it exits.
		"GORACE": "atexit_sleep_ms=0",
	}

	for key, value := range tc.env {
		env[key] = strings.ReplaceAll(value, "$DIR", dir)
	}

	list := []string{}

	for key, value := range env {
		if value != "" {
			list = append(list, key+"="+value)
		}
	}

	return list
}

// runLiveScript runs the script and checks what holds for every run: no
// secret in the output, and nothing left behind here or on the account.
func runLiveScript(t *testing.T, tc scriptCase) scriptRun {
	t.Helper()

	dir := t.TempDir()

	if tc.fake == nil {
		tc.fake = newFakeMXroute()
		tc.fake.cooldown = true
	}

	server := httptest.NewServer(tc.fake)
	defer server.Close()

	env := scriptEnv(t, tc, dir, server.URL)

	command := tc.command
	if command == "" {
		command = `exec ../../bin/live-checks "$@"`
	}

	// #nosec G204 -- the commands are this file's own literals.
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{"-c", command, "bash"}, tc.args...)...)

	var output bytes.Buffer

	cmd.Stdin = strings.NewReader(tc.stdin)
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.Env = env

	master, slave := openTerminal(t)

	// A session of its own detaches the script from any terminal this test
	// has. The new one becomes its controlling terminal as descriptor 3.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if !tc.noTerminal {
		cmd.ExtraFiles = []*os.File{slave}
		cmd.SysProcAttr.Setctty = true
		cmd.SysProcAttr.Ctty = 3
	}

	if _, err := io.WriteString(master, tc.typed); err != nil {
		t.Fatal(err)
	}

	if tc.started != nil {
		tc.started(master)
	}

	var terminal bytes.Buffer

	copied := make(chan struct{})

	go func() {
		defer close(copied)

		// Ends with an error once the last user of the slave closes it.
		_, _ = io.Copy(&terminal, master)
	}()

	err := cmd.Run()
	_ = slave.Close()

	<-copied

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}

	run := scriptRun{output: output.String(), terminal: terminal.String(), code: cmd.ProcessState.ExitCode()}

	run.readFiles(t, dir)

	all := run.output + run.terminal + run.record
	assertNoSecrets(t, all)

	if strings.Contains(all, "live.example") {
		t.Errorf("output names a live domain:\n%s", all)
	}

	tc.fake.mu.Lock()
	defer tc.fake.mu.Unlock()

	if len(tc.fake.domains) != 1 || len(tc.fake.mailboxes) > 0 {
		t.Errorf("left on the account: domains %v, mailboxes %v", tc.fake.domains, tc.fake.mailboxes)
	}

	return run
}

// readFiles reads the call log and the record from dir. Nothing else may be
// left in the script's temporary directory.
func (r *scriptRun) readFiles(t *testing.T, dir string) {
	t.Helper()

	if logged, err := os.ReadFile(filepath.Join(dir, "calls")); err == nil {
		r.calls = strings.Split(strings.TrimSpace(string(logged)), "\n")
	}

	left, err := filepath.Glob(filepath.Join(dir, "tmp", "*"))
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range left {
		if !strings.Contains(file, "live-checks-record.") || r.record != "" {
			t.Errorf("left behind: %s", file)

			continue
		}

		record, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		r.record = string(record)

		if !strings.Contains(r.terminal, file) {
			t.Errorf("the terminal does not name the record %s:\n%s", file, r.terminal)
		}
	}
}

// modes returns which checks ran, in order.
func (r scriptRun) modes() []string {
	var modes []string

	for _, call := range r.calls {
		mode, _, _ := strings.Cut(call, " ")
		modes = append(modes, mode)
	}

	return modes
}

func (r scriptRun) call(t *testing.T, mode string) string {
	t.Helper()

	for _, call := range r.calls {
		if strings.HasPrefix(call, mode+" ") {
			return call
		}
	}

	t.Fatalf("%s did not run: %v\n%s", mode, r.calls, r.output)

	return ""
}

func TestLiveScript_refuses(t *testing.T) {
	const yes = fakeLiveDomain + "\n"

	cases := map[string]struct {
		scriptCase
		want string

		// guardRuns is set where the refusal comes after the offline guard,
		// not before anything is built.
		guardRuns bool
	}{
		"no argument":      {scriptCase{typed: yes}, "Usage:", false},
		"unknown check":    {scriptCase{args: []string{"everything"}, typed: yes}, "unknown check: everything", false},
		"CI set":           {scriptCase{args: []string{"all"}, typed: yes, env: map[string]string{"CI": "true"}}, "CI is set", false},
		"no domain":        {scriptCase{args: []string{"all"}, typed: yes, env: map[string]string{"MXROUTE_TEST_DOMAIN": ""}}, "MXROUTE_TEST_DOMAIN is not set", false},
		"no server":        {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_SERVER": ""}}, "MXROUTE_SERVER is not set", false},
		"no username":      {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_USERNAME": ""}}, "MXROUTE_USERNAME is not set", false},
		"no key":           {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_API_KEY": ""}}, "MXROUTE_API_KEY is not set", false},
		"no terraform":     {scriptCase{args: []string{"spam"}, typed: yes, env: map[string]string{"TF_ACC_TERRAFORM_PATH": ""}}, "no Terraform binary at", false},
		"broken terraform": {scriptCase{args: []string{"spam"}, typed: yes, env: map[string]string{"TF_ACC_TERRAFORM_PATH": "$DIR/broken"}}, "its version command failed", false},
		"live domain":      {scriptCase{args: []string{"limit"}, typed: "harleydev.com\n", env: map[string]string{"MXROUTE_TEST_DOMAIN": "harleydev.com"}}, "not an e2e-<run>.harleydev.com name", true},
		"guard fails":      {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"FAIL_MODE": "guard"}}, "refused; the reason is above", true},
		"guard is no test": {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"SILENT_MODE": "guard"}}, "guard ended without its result line", true},
		"wrong answer":     {scriptCase{args: []string{"limit"}, typed: "yes\n"}, "not confirmed", true},
		"no answer":        {scriptCase{args: []string{"limit"}, typed: "\x04"}, "not confirmed", true},
		"piped answer":     {scriptCase{args: []string{"limit"}, typed: "\x04", stdin: yes}, "not confirmed", true},
		"no terminal":      {scriptCase{args: []string{"limit"}, stdin: yes, noTerminal: true}, "no terminal to confirm at", false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.fake = newFakeMXroute()

			run := runLiveScript(t, tc.scriptCase)

			if run.code != 2 || !strings.Contains(run.output, tc.want) {
				t.Errorf("exit %d, output:\n%s\nwant exit 2 and %q", run.code, run.output, tc.want)
			}

			var want []string
			if tc.guardRuns {
				want = []string{"guard"}
			}

			if modes := run.modes(); !slices.Equal(modes, want) {
				t.Errorf("ran %v before refusing, want %v", modes, want)
			}

			if len(tc.fake.requests) > 0 {
				t.Errorf("a refused run sent %v", tc.fake.requests)
			}
		})
	}
}

func TestLiveScript_runsAll(t *testing.T) {
	run := runLiveScript(t, scriptCase{args: []string{"all"}, typed: fakeLiveDomain + "\n"})

	if run.code != 0 {
		t.Errorf("exit %d, output:\n%s", run.code, run.output)
	}

	want := []string{"guard", "absent", "spam", "spam-finish", "limit", "password", "cooldown"}
	if got := run.modes(); !slices.Equal(got, want) {
		t.Errorf("ran %v, want %v", got, want)
	}

	if !strings.Contains(run.output, "leak [redacted] [redacted] [redacted] [other domain] on "+fakeLiveDomain) {
		t.Errorf("the masked line is missing:\n%s", run.output)
	}

	// The record holds the same text as the output, apart from the guard's
	// lines before it and the script's own message after it.
	if len(run.record) < 1000 || !strings.Contains(run.output, run.record) {
		t.Errorf("the record differs from the output:\n%s\n--- output:\n%s", run.record, run.output)
	}

	if got := strings.Count(run.record, "\nVERDICT: "); got != 4 {
		t.Errorf("the record holds %d verdicts, want 4:\n%s", got, run.record)
	}

	for _, call := range run.calls {
		mode, rest, _ := strings.Cut(call, " ")

		if isSpam := mode == liveCheckSpam; strings.Contains(rest, "acc=1") != isSpam {
			t.Errorf("TF_ACC must be set for the spam check alone: %s", call)
		}

		if mode == liveCheckSpam && !strings.HasSuffix(rest, "log=.") {
			t.Errorf("Terraform logging, which is unmasked, stayed on: %s", call)
		}

		if confirmed := strings.Contains(rest, "confirmed="+fakeLiveDomain); confirmed == (mode == "guard") {
			t.Errorf("confirmation passed on wrongly: %s", call)
		}
	}
}

// TestLiveScript_providerHost covers the provider host OpenTofu needs. The
// binary's own version output decides, not its name.
func TestLiveScript_providerHost(t *testing.T) {
	cases := map[string]struct {
		binary, set, want string
	}{
		"Terraform":                {"terraform", "", ""},
		"OpenTofu":                 {"other", "", "registry.opentofu.org"},
		"OpenTofu, caller's host":  {"other", "registry.example.org", "registry.example.org"},
		"Terraform, caller's host": {"terraform", "registry.example.org", "registry.example.org"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args:  []string{"spam"},
				typed: fakeLiveDomain + "\n",
				env:   map[string]string{"TF_ACC_TERRAFORM_PATH": "$DIR/" + tc.binary, "TF_ACC_PROVIDER_HOST": tc.set},
			})

			if call := run.call(t, liveCheckSpam); !strings.Contains(call, " host="+tc.want+" ") {
				t.Errorf("call = %s, want host %q", call, tc.want)
			}

			said := strings.Contains(run.record, "OpenTofu binary: using TF_ACC_PROVIDER_HOST=registry.opentofu.org")
			if want := tc.set == "" && tc.want != ""; said != want {
				t.Errorf("the record says so: %v, want %v:\n%s", said, want, run.record)
			}
		})
	}
}

func TestLiveScript_reportsFailure(t *testing.T) {
	cases := map[string]struct {
		check string
		env   map[string]string
		want  []string
	}{
		"check fails":         {"password", map[string]string{"FAIL_MODE": "password"}, []string{"guard", "password"}},
		"check is no test":    {"password", map[string]string{"SILENT_MODE": "password"}, []string{"guard", "password"}},
		"absent fails":        {"spam", map[string]string{"FAIL_MODE": "absent"}, []string{"guard", "absent"}},
		"absent is no test":   {"spam", map[string]string{"SILENT_MODE": "absent"}, []string{"guard", "absent"}},
		"finish fails":        {"spam", map[string]string{"FAIL_MODE": "spam-finish"}, []string{"guard", "absent", "spam", "spam-finish"}},
		"finish is no test":   {"spam", map[string]string{"SILENT_MODE": "spam-finish"}, []string{"guard", "absent", "spam", "spam-finish"}},
		"spam tests not run":  {"spam", map[string]string{"SPAM_LOG": "testing: warning: no tests to run\nPASS\n"}, []string{"guard", "absent", "spam", "spam-finish"}},
		"spam tests all skip": {"spam", map[string]string{"SPAM_LOG": strings.ReplaceAll(spamAllPass, "PASS", "SKIP")}, []string{"guard", "absent", "spam", "spam-finish"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{args: []string{tc.check}, typed: fakeLiveDomain + "\n", env: tc.env})

			if run.code != 1 {
				t.Errorf("exit %d, want 1; output:\n%s", run.code, run.output)
			}

			if got := run.modes(); !slices.Equal(got, tc.want) {
				t.Errorf("ran %v, want %v", got, tc.want)
			}
		})
	}
}

// interruptOnPatch returns a fake API that types Ctrl-C at the terminal while
// the limit check waits for its first PATCH, and the hook that gives it the
// terminal.
func interruptOnPatch() (fake *fakeMXroute, started func(*os.File)) {
	fake = newFakeMXroute()

	terminal := make(chan *os.File, 1)

	var once sync.Once

	fake.before = func(r *http.Request) {
		if r.Method != http.MethodPatch {
			return
		}

		once.Do(func() {
			_, _ = (<-terminal).WriteString("\x03")

			time.Sleep(300 * time.Millisecond) // let the signal arrive
		})
	}

	return fake, func(f *os.File) { terminal <- f }
}

func TestLiveScript_interrupt(t *testing.T) {
	t.Run("limit", func(t *testing.T) {
		fake, started := interruptOnPatch()
		run := runLiveScript(t, scriptCase{args: []string{"limit"}, typed: fakeLiveDomain + "\n", fake: fake, started: started})

		if run.code != 1 || !strings.Contains(run.record, "cleanup: confirmed") {
			t.Errorf("exit %d, want 1 and a confirmed cleanup; record:\n%s", run.code, run.record)
		}
	})

	t.Run("spam", func(t *testing.T) {
		run := runLiveScript(t, scriptCase{
			args: []string{"all"}, typed: fakeLiveDomain + "\n", env: map[string]string{"INTERRUPT_SPAM": "1"},
		})

		if want := []string{"guard", "absent", "spam", "spam-finish"}; run.code != 1 || !slices.Equal(run.modes(), want) {
			t.Errorf("exit %d, ran %v; want exit 1 and %v", run.code, run.modes(), want)
		}

		if !strings.Contains(run.output, "written after the interrupt") {
			t.Errorf("output written after the interrupt was lost:\n%s", run.output)
		}
	})
}

// TestLiveScript_outputReaderGone covers piped output whose reader goes away.
// The cleanup must still run, the record must be whole, and the run must not
// look like a success.
func TestLiveScript_outputReaderGone(t *testing.T) {
	assertCleaned := func(t *testing.T, run scriptRun) {
		t.Helper()

		if run.code != 1 {
			t.Errorf("exit %d, want 1", run.code)
		}

		if !strings.Contains(run.record, "delete mailbox limitprobe -> HTTP 204") ||
			!strings.Contains(run.record, "cleanup: confirmed") {
			t.Errorf("the record does not show the cleanup:\n%s", run.record)
		}
	}

	// With one check the filter alone meets the closed output; with all of them
	// the script's own lines do too.
	for check, verdicts := range map[string]int{"limit": 1, "all": 4} {
		t.Run("head, "+check, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args:    []string{check},
				command: `../../bin/live-checks "$@" 2>&1 | head -n 4; exit "${PIPESTATUS[0]}"`,
				typed:   fakeLiveDomain + "\n",
			})

			assertCleaned(t, run)

			if got := strings.Count(run.record, "\nVERDICT: "); got != verdicts {
				t.Errorf("the record holds %d verdicts, want %d:\n%s", got, verdicts, run.record)
			}
		})
	}

	t.Run("tee and Ctrl-C", func(t *testing.T) {
		fake, started := interruptOnPatch()

		assertCleaned(t, runLiveScript(t, scriptCase{
			args:    []string{"limit"},
			command: `trap : INT; ../../bin/live-checks "$@" 2>&1 | tee "$DIR/out"; exit "${PIPESTATUS[0]}"`,
			typed:   fakeLiveDomain + "\n",
			fake:    fake,
			started: started,
		}))
	})
}

// TestLiveScript_namesRealTests pins every test name the script runs to a test
// that exists. A test binary asked for an unknown name succeeds.
func TestLiveScript_namesRealTests(t *testing.T) {
	script, err := os.ReadFile("../../bin/live-checks")
	if err != nil {
		t.Fatal(err)
	}

	names := regexp.MustCompile(`\bTest[A-Z]\w+`).FindAllString(string(script), -1)
	slices.Sort(names)
	names = slices.Compact(names)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	listed, err := exec.CommandContext(t.Context(), self, "-test.list", ".").Output() // #nosec G204 -- this binary
	if err != nil {
		t.Fatal(err)
	}

	existing := map[string]bool{}
	for name := range strings.Lines(string(listed)) {
		existing[strings.TrimSpace(name)] = true
	}

	want := map[string]bool{"TestLiveCheck": true}
	for _, test := range spamWriteTests {
		want[test.name] = true
	}

	if got := slices.Sorted(maps.Keys(want)); !slices.Equal(names, got) {
		t.Errorf("the script names %v, want %v", names, got)
	}

	for _, name := range names {
		if !existing[name] {
			t.Errorf("the script runs %s, which does not exist", name)
		}
	}
}
