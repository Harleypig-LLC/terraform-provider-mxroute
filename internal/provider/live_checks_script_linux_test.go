package provider

import (
	"bytes"
	"cmp"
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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// These tests run bin/live-checks at a pseudo-terminal, with this test binary
// as the checks it "compiles" and a fake API behind them. The terminal is set
// up with Linux ioctls, hence the file name.

// fakeGo stands in for the go command. The binary it "compiles" logs each
// call, prints the spam tests' output from SPAM_LOG when no mode is set, as the
// spam tests are run without one, and hands every other
// mode to this test binary: the filter as it is, a check through
// TestLiveCheckOnFake.
//
// FAIL_FILTER names the log whose filter works but reports lost output.
// INTERRUPT_AFTER names a mode that succeeds, but during which the script alone
// gets a signal.
//
// The tests that use it are not parallel: a file another test has just written
// can fail to execute ("text file busy") while a third one is forking.
const fakeGo = `#!/usr/bin/env bash
while (($#)); do [[ $1 == -o ]] && out=$2; shift; done
[[ $out == */container.test && "${CGO_ENABLED:-} ${GOOS:-}" != '0 linux' ]] && exit 1
cat > "$out" << 'STUB'
#!/usr/bin/env bash
if [[ ${MXROUTE_LIVE_CHECK:-} == filter ]]; then
  [[ ${MXROUTE_LIVE_CHECK_LOG##*/} == "${FAIL_FILTER:-}" ]] || exec "$REAL" "$@"
  "$REAL" "$@"
  exit 1
fi
mode=${MXROUTE_LIVE_CHECK:-spam}
echo "$mode confirmed=${MXROUTE_LIVE_CHECK_CONFIRMED:-} tf=${TF_ACC_TERRAFORM_PATH:-} acc=${TF_ACC:-} host=${TF_ACC_PROVIDER_HOST:-} log=${TF_LOG:-}${TF_ACC_LOG_PATH:-}." >> "$CALLS"
[[ $mode == spam-finish ]] && grep SigIgn "/proc/$PPID/status" > "$DIR/ignored"
[[ $mode == "${FAIL_MODE:-}" ]] && exit 1
[[ $mode == "${SILENT_MODE:-}" ]] && exit 0
if [[ $mode == "${INTERRUPT_AFTER:-}" ]]; then
  "$REAL" -test.run '^TestLiveCheckOnFake$' || exit
  kill -s INT "$PPID"
  exit 0
fi
[[ $mode == spam ]] || exec "$REAL" -test.run '^TestLiveCheckOnFake$'
echo "leak $MXROUTE_API_KEY $MXROUTE_USERNAME $MXROUTE_SERVER live.example on $MXROUTE_TEST_DOMAIN"
if [[ -n ${INTERRUPT_SPAM:-} ]]; then
  mktemp -d "${TMPDIR:-/tmp}/plugin.XXXXXX" > /dev/null
  mktemp -d "${TF_ACC_TEMP_DIR:-${TMPDIR:-/tmp}}/plugintest.XXXXXX" > /dev/null
  # The filter must be reading: a real run is interrupted after its start.
  until grep -qs leak "$DIR"/tmp/*/spam.log; do sleep 0.01; done
  trap 'echo "written after the interrupt"; exit 1' "$INTERRUPT_SPAM"
  kill -s "$INTERRUPT_SPAM" 0
fi
printf '%s' "$SPAM_LOG"
STUB
chmod +x "$out"
`

// fakeTerraform prints a version, but fails when it can see a credential.
const fakeTerraform = `#!/bin/sh
[ -z "$MXROUTE_SERVER$MXROUTE_USERNAME$MXROUTE_API_KEY" ] && echo '%s'
`

// fakeDNSToken stands for a credential the DNS command prints when it fails.
const fakeDNSToken = "sentinel-dns-token"

// fakeDNS stands in for linode-cli. The zone is a file with one record per
// line: ID, name and value.
//
// Each of the DNS_* variables names the subcommand it applies to: DNS_FAIL
// refuses it, DNS_LOST does the work but reports a failure, DNS_JUNK does it
// and answers with something other than JSON. DNS_KEEP has a removal do
// nothing, and DNS_ID is the ID a create claims to have made. DNS_KEY, "<signal> <subcommand> <n>", presses a key at the terminal
// before the nth such call does its work.
const fakeDNS = `#!/usr/bin/env bash
env | grep -q '^MXROUTE_' && exit 9
: < /dev/tty && exit 8
echo "$*" >> "$DIR/dns-calls"
echo 'a newer version is available' >&2
[[ ${DNS_FAIL:-} == "$2" ]] && { echo ` + fakeDNSToken + ` | tee /dev/stderr; exit 1; }
read -r signal verb nth <<< "${DNS_KEY:-}"
if [[ $verb == "$2" ]] && (($(grep -c "^domains $verb " "$DIR/dns-calls") == nth)); then
  read -r stat < "/proc/$PPID/stat"
  read -r _ _ _ _ _ foreground _ <<< "${stat##*) }"
  kill -s "$signal" -- "-$foreground"
  sleep 0.3
fi
[[ $3 == 42 || $2 == list ]] || exit 7
answer='[{}]'
case $2 in
  list) answer='[{"id":7,"domain":"example.org"},{"id":42,"domain":"harleydev.com"}]' ;;
  records-list)
    answer=''
    while read -r id name value; do [[ $value == domain-verified ]] && type=TXT || type=CNAME; answer+=",{\"id\":$id,\"type\":\"$type\",\"name\":\"$name\",\"target\":\"$value\"}"; done < "$DIR/zone"
    answer="[${answer#,}]" ;;
  records-create)
    [[ "$4 $5 $6 $8 ${10} ${11} ${12}" == '--type TXT --name --target --ttl_sec 300 --json' ]] || exit 6
    id=$((100 + $(grep -c '^domains records-create' "$DIR/dns-calls")))
    echo "$id $7 $9" >> "$DIR/zone"
    answer="[{\"id\":${DNS_ID:-$id}}]" ;;
  records-delete)
    [[ -n ${DNS_KEEP:-} ]] || { grep -v "^$4 " "$DIR/zone" > "$DIR/zone.new"; mv "$DIR/zone.new" "$DIR/zone"; } ;;
  *) exit 5 ;;
esac
[[ ${DNS_LOST:-} == "$2" ]] && exit 1
[[ ${DNS_JUNK:-} == "$2" ]] && answer='junk '` + fakeDNSToken + `
echo "$answer"
`

// fakeDNSWrapper runs fakeDNS, but only when its own arguments came through.
const fakeDNSWrapper = `#!/bin/sh
[ "$1 $2" = "run dns" ] && shift 2 && exec linode-cli "$@"
`

// emptyZone is the zone before a run: a wildcard, and a name of someone else.
const emptyZone = "1 * elsewhere.example\n2 www elsewhere.example\n"

const spamAllPass = `--- PASS: TestAccSpamSettingsResource (1.00s)
--- PASS: TestAccSpamBlacklistEntryResource (1.00s)
--- PASS: TestAccSpamWhitelistEntryResource (1.00s)
`

// fakeAPIEnv holds the address of the fake API for TestLiveCheckOnFake.
const fakeAPIEnv = "LIVE_CHECK_TEST_FAKE_API"

// interruptStartEnv makes one run of this binary press a key as it starts,
// before main: "<signal> <run>", where a check's run is its mode and a filter's
// is the name of the log it writes.
const interruptStartEnv = "LIVE_CHECK_TEST_INTERRUPT_START"

// A Go program already handles SIGQUIT in its own way here, whatever it
// inherited, and nothing in this package has had the chance to change that.
var _ = interruptAtStart()

func interruptAtStart() error {
	starting := os.Getenv(liveCheckEnv)
	if starting == "filter" {
		starting = filepath.Base(os.Getenv(liveLogEnv))
	}

	name, run, _ := strings.Cut(os.Getenv(interruptStartEnv), " ")
	if run == "" || run != starting {
		return nil
	}

	signals := map[string]syscall.Signal{"INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT}

	terminal, err := os.Open("/dev/tty")
	if err != nil {
		panic(err)
	}

	defer func() { _ = terminal.Close() }()

	// A key signals the terminal's foreground process group. Doing the same
	// here delivers the signal before this function returns.
	var group int32

	// #nosec G103 -- an ioctl takes a pointer.
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, terminal.Fd(), syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&group)))
	if errno != 0 {
		panic(errno)
	}

	if err := syscall.Kill(-int(group), signals[name]); err != nil {
		panic(err)
	}

	return nil
}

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

	liveNameservers = func(_ context.Context, zone string) ([]string, error) {
		return []string{"ns1." + zone, "ns2." + zone}, nil
	}

	liveTXT = func(_ context.Context, _, name string) ([]string, error) {
		resp, err := http.Get(fakeAPI + "/lookup/" + name) // #nosec G107 G704 -- the fake's own address
		if err != nil {
			return nil, err
		}

		value, err := io.ReadAll(resp.Body)

		return []string{string(value)}, errors.Join(err, resp.Body.Close())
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

	// typeProposed answers the prompt with the name it proposes.
	typeProposed bool

	// zone is added to emptyZone before the run.
	zone string

	// zoneLeft is what the run is expected to leave besides the zone it found.
	zoneLeft string

	stdin      string
	env        map[string]string
	fake       *fakeMXroute
	noTerminal bool

	// started is given the terminal just before the script starts.
	started func(terminal *os.File)

	// signalAtFork is sent to the script alone, at the moment it has started
	// the spam tests but not yet their filter.
	signalAtFork syscall.Signal
}

type scriptRun struct {
	output, terminal, record string

	// ignored is the mask of signals the spam cleanup's shell ignores.
	ignored uint64

	calls []string
	code  int

	// dns holds the calls of the DNS command.
	dns []string

	// docker holds the calls of docker, dockerfile what it was given to build,
	// and container the name of a container that is still there.
	docker                []string
	dockerfile, container string
}

// useZone has the fake look names up in the zone file, and refuse a domain
// whose ownership record is not there.
func (f *fakeMXroute) useZone(file string, unmanaged bool) {
	f.lookup = func(name string) string {
		zone, _ := os.ReadFile(file) // #nosec G304 -- in the test's own directory

		for line := range strings.Lines(string(zone)) {
			if fields := strings.Fields(line); fields[1]+".harleydev.com" == name {
				return fields[2]
			}
		}

		return "wildcard"
	}

	if !unmanaged {
		f.unverified = func(name string) bool { return f.lookup(fakeLabel+"."+name) != "domain-verified" }
	}
}

// terminalWriter keeps what the script writes to the terminal, and can answer
// the prompt.
type terminalWriter struct {
	kept     *bytes.Buffer
	terminal *os.File
	answer   bool
}

var promptRE = regexp.MustCompile(`Type the test domain \((\S+)\) to continue: $`)

func (w terminalWriter) Write(b []byte) (int, error) {
	w.kept.Write(b)

	if match := promptRE.FindSubmatch(w.kept.Bytes()); w.answer && match != nil {
		if _, err := w.terminal.Write(append(match[1], '\n')); err != nil {
			return 0, err
		}
	}

	return len(b), nil
}

// openTerminal returns the two ends of a new pseudo-terminal.
func openTerminal(t *testing.T) (master, slave *os.File) {
	t.Helper()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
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
		"terraform": fmt.Sprintf(fakeTerraform, "Terraform v1.14.0"),
		"other":     fmt.Sprintf(fakeTerraform, "OpenTofu v1.11.0"),
		"broken":    "#!/bin/sh\nexit 1\n",

		"docker":      fakeDocker,
		"linode-cli":  fakeDNS,
		"dns-wrapper": fakeDNSWrapper,
		"zone":        emptyZone + tc.zone,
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

// sessionProcesses returns the live processes of a session, whatever their
// process group.
func sessionProcesses(session int) ([]int, error) {
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return nil, err
	}

	var pids []int

	for _, file := range stats {
		stat, err := os.ReadFile(file) // #nosec G304 -- a path under /proc
		if err != nil {
			continue // it has ended since the listing
		}

		// The name, in parentheses, may itself hold spaces and parentheses. The
		// state, parent, group and session follow it.
		text := string(stat)
		fields := strings.Fields(text[strings.LastIndex(text, ")")+1:])

		if len(fields) < 4 || fields[3] != strconv.Itoa(session) || fields[0] == "Z" || fields[0] == "X" {
			continue
		}

		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(file)))
		if err != nil {
			return nil, err
		}

		pids = append(pids, pid)
	}

	return pids, nil
}

// killSession kills every process of a session. It looks again until none is
// left, because one may fork while the others are being killed.
func killSession(session int) error {
	for range 100 {
		pids, err := sessionProcesses(session)
		if err != nil || len(pids) == 0 {
			return err
		}

		for _, pid := range pids {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	return fmt.Errorf("session %d still has processes", session)
}

// runWithDeadline runs cmd, which must have a session of its own, and kills all
// of that session if it is not done in time. If started is set, it is called
// with the process ID first.
func runWithDeadline(cmd *exec.Cmd, limit time.Duration, started func(pid int) error) error {
	// A backstop: a process that escapes the kill and holds the output open
	// must not keep Wait from returning.
	cmd.WaitDelay = 10 * time.Second

	if err := cmd.Start(); err != nil {
		return err
	}

	killed := make(chan error, 1)

	// The children share the output, so killing cmd alone would leave Wait
	// waiting for them. The script gives some of them a process group of their
	// own, so killing its group is not enough either.
	timer := time.AfterFunc(limit, func() { killed <- killSession(cmd.Process.Pid) })

	if started != nil {
		if err := started(cmd.Process.Pid); err != nil {
			return errors.Join(err, killSession(cmd.Process.Pid), cmd.Wait())
		}
	}

	err := cmd.Wait()
	if !timer.Stop() {
		return errors.Join(fmt.Errorf("killed after %s", limit), <-killed)
	}

	return err
}

// signalAtNextFork traces pid, which must have been started with
// SysProcAttr.Ptrace by this thread. Once ready reports true, it sends the
// signal at the next fork, while the parent is stopped there, and lets go.
func signalAtNextFork(pid int, signal syscall.Signal, ready func() bool) error {
	var status syscall.WaitStatus

	if _, err := syscall.Wait4(pid, &status, 0, nil); err != nil {
		return err
	}

	const forks = syscall.PTRACE_O_TRACEFORK | syscall.PTRACE_O_TRACEVFORK | syscall.PTRACE_O_TRACECLONE
	if err := syscall.PtraceSetOptions(pid, forks); err != nil {
		return err
	}

	pass := 0

	for {
		if err := syscall.PtraceCont(pid, pass); err != nil {
			return err
		}

		if _, err := syscall.Wait4(pid, &status, 0, nil); err != nil {
			return err
		}

		if !status.Stopped() {
			return fmt.Errorf("the script ended before the fork: %#x", status)
		}

		pass = int(status.StopSignal())
		if status.StopSignal() == syscall.SIGTRAP {
			pass = 0
		}

		if status.TrapCause() <= 0 {
			continue
		}

		// The new process is traced too, and starts stopped.
		child, err := syscall.PtraceGetEventMsg(pid)
		if err != nil {
			return err
		}

		if _, err := syscall.Wait4(int(child), &status, syscall.WALL, nil); err != nil {
			return err
		}

		if err := syscall.PtraceDetach(int(child)); err != nil {
			return err
		}

		if ready() {
			return errors.Join(syscall.Kill(pid, signal), syscall.PtraceDetach(pid))
		}
	}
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
	tc.fake.useZone(filepath.Join(dir, "zone"), slices.Contains(tc.args, "--no-dns"))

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

	var atStart func(pid int) error

	if tc.signalAtFork != 0 {
		// Only the thread that started a process may trace it.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		cmd.SysProcAttr.Ptrace = true

		// The script forks next for the spam tests once it has said this.
		atStart = func(pid int) error {
			return signalAtNextFork(pid, tc.signalAtFork, func() bool {
				records, _ := filepath.Glob(filepath.Join(dir, "tmp", "live-checks-record.*"))

				return slices.ContainsFunc(records, func(file string) bool {
					record, err := os.ReadFile(file) // #nosec G304 G703 -- in the test's own directory

					return err == nil && strings.Contains(string(record), "The spam tests run through Terraform")
				})
			})
		}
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
		_, _ = io.Copy(terminalWriter{&terminal, master, tc.typeProposed}, master)
	}()

	// A run takes a second or two.
	err := runWithDeadline(cmd, time.Minute, atStart)
	_ = slave.Close()

	<-copied

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("%v; output:\n%s", err, output.String())
	}

	run := scriptRun{output: output.String(), terminal: terminal.String(), code: cmd.ProcessState.ExitCode()}

	run.readFiles(t, dir)

	zone, err := os.ReadFile(filepath.Join(dir, "zone")) // #nosec G304 -- in the test's own directory
	if want := emptyZone + tc.zone + tc.zoneLeft; err != nil || string(zone) != want {
		t.Errorf("the DNS zone holds (error %v):\n%s\nwant:\n%s", err, zone, want)
	}

	// A command line is public, so it counts as output.
	all := run.output + run.terminal + run.record + strings.Join(run.docker, "\n") + run.dockerfile
	assertNoSecrets(t, all)

	if strings.Contains(all, fakeDNSToken) || strings.Contains(all, "newer version") {
		t.Errorf("output shows what the DNS command printed:\n%s", all)
	}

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

	if status, err := os.ReadFile(filepath.Join(dir, "ignored")); err == nil {
		if _, err := fmt.Sscanf(string(status), "SigIgn: %x", &r.ignored); err != nil {
			t.Fatalf("%v in %q", err, status)
		}
	}

	if logged, err := os.ReadFile(filepath.Join(dir, "dns-calls")); err == nil {
		r.dns = strings.Split(strings.TrimSpace(string(logged)), "\n")
	}

	if logged, err := os.ReadFile(filepath.Join(dir, "docker-calls")); err == nil {
		r.docker = strings.Split(strings.TrimSpace(string(logged)), "\n")
	}

	for name, content := range map[string]*string{"dockerfile": &r.dockerfile, "container": &r.container} {
		if text, err := os.ReadFile(filepath.Join(dir, name)); err == nil { // #nosec G304 -- in the test's own directory
			*content = string(text)
		}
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

		// Without a terminal, stderr has to name it.
		if text := cmp.Or(r.terminal, r.output); !strings.Contains(text, "Saving the record to "+file) {
			t.Errorf("the terminal does not name the record %s:\n%s", file, text)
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

func TestRunWithDeadline(t *testing.T) {
	var output bytes.Buffer

	// With `set -m`, the first child gets a process group of its own.
	cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -m; sleep 20 & set +m; echo started; sleep 20")
	cmd.Stdout = &output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	start := time.Now()

	err := runWithDeadline(cmd, 500*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), "killed after") || output.String() != "started\n" {
		t.Errorf("error = %v, output %q; want it killed, with its output kept", err, output.String())
	}

	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s: a child outlived the deadline", took)
	}

	if left, err := sessionProcesses(cmd.Process.Pid); err != nil || len(left) > 0 {
		t.Errorf("processes left behind: %v (%v)", left, err)
	}
}

func TestLiveScript_refuses(t *testing.T) {
	const yes = fakeLiveDomain + "\n"

	confirmed := []string{"--confirm", fakeLiveDomain, "limit"}

	cases := map[string]struct {
		scriptCase
		want string

		// guardRuns is set where the refusal comes after the offline guard,
		// not before anything is built.
		guardRuns bool
	}{
		"no argument":    {scriptCase{typed: yes}, "no check given\n\nUsage:", false},
		"two checks":     {scriptCase{args: []string{"limit", "spam"}, typed: yes}, "more than one check given", false},
		"unknown option": {scriptCase{args: []string{"--yes", "limit"}, typed: yes}, "unknown option: --yes", false},
		"unknown check":  {scriptCase{args: []string{"everything"}, typed: yes}, "unknown check: everything", false},
		"CI set":         {scriptCase{args: []string{"all"}, typed: yes, env: map[string]string{"CI": "true"}}, "CI is set", false},
		"GitHub Actions": {scriptCase{args: confirmed, noTerminal: true, env: map[string]string{"GITHUB_ACTIONS": "true"}}, "GITHUB_ACTIONS is set", false},
		"CI, confirmed":  {scriptCase{args: confirmed, noTerminal: true, env: map[string]string{"CI": "true"}}, "CI is set", false},
		"pre-commit":     {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"PRE_COMMIT": "1"}}, "PRE_COMMIT is set", false},
		"pre-commit, confirmed": {
			scriptCase{args: confirmed, noTerminal: true, env: map[string]string{"PRE_COMMIT": "1"}}, "PRE_COMMIT is set", false,
		},
		"git hook, confirmed": {
			scriptCase{args: confirmed, noTerminal: true, env: map[string]string{"GIT_EXEC_PATH": "/usr/lib/git-core"}}, "GIT_EXEC_PATH is set", false,
		},
		"other domain confirmed": {
			scriptCase{args: []string{"--confirm", "e2e-other.harleydev.com", "limit"}, typed: yes}, "--confirm does not name the test domain", false,
		},
		"nothing confirmed":  {scriptCase{args: []string{"limit", "--confirm"}, typed: yes}, "--confirm needs the test domain", false},
		"empty confirmation": {scriptCase{args: []string{"--confirm", "", "limit"}, typed: yes}, "--confirm needs the test domain", false},
		"live domain confirmed": {
			scriptCase{args: []string{"--confirm", "harleydev.com", "limit"}, env: map[string]string{"MXROUTE_TEST_DOMAIN": "harleydev.com"}},
			"not an e2e-<run>.harleydev.com name", true,
		},
		"no domain, confirmed": {
			scriptCase{args: confirmed, env: map[string]string{"MXROUTE_TEST_DOMAIN": ""}}, "a new name to use for both: e2e-", false,
		},
		"no domain, no DNS": {
			scriptCase{args: []string{"--no-dns", "limit"}, env: map[string]string{"MXROUTE_TEST_DOMAIN": ""}}, "MXROUTE_TEST_DOMAIN is not set", false,
		},
		"proposed name not typed": {
			scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_TEST_DOMAIN": ""}}, "not confirmed", true,
		},
		"no server":        {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_SERVER": ""}}, "MXROUTE_SERVER is not set", false},
		"no username":      {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_USERNAME": ""}}, "MXROUTE_USERNAME is not set", false},
		"no key":           {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_API_KEY": ""}}, "MXROUTE_API_KEY is not set", false},
		"padded key":       {scriptCase{args: []string{"limit"}, typed: yes, env: map[string]string{"MXROUTE_API_KEY": fakeAPIKey + " "}}, "MXROUTE_API_KEY starts or ends with white space", true},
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

			if len(run.dns) > 0 {
				t.Errorf("a refused run called the DNS command: %v", run.dns)
			}
		})
	}
}

func TestLiveScript_runsAll(t *testing.T) {
	run := runLiveScript(t, scriptCase{args: []string{"all"}, typed: fakeLiveDomain + "\n"})

	if run.code != 0 {
		t.Errorf("exit %d, output:\n%s", run.code, run.output)
	}

	want := []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "limit", "password", "cooldown", "dns-cleanup"}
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

		if isSpam := mode == "spam"; strings.Contains(rest, "acc=1") != isSpam {
			t.Errorf("TF_ACC must be set for the spam check alone: %s", call)
		}

		if mode == "spam" && !strings.HasSuffix(rest, "log=.") {
			t.Errorf("Terraform logging, which is unmasked, stayed on: %s", call)
		}

		if confirmed := strings.Contains(rest, "confirmed="+fakeLiveDomain); confirmed == (mode == "guard" || mode == "spam") {
			t.Errorf("confirmation passed on wrongly: %s", call)
		}
	}
}

// TestLiveScript_noTrace covers a shell trace, which would print the
// credentials as the script tests for them.
func TestLiveScript_noTrace(t *testing.T) {
	run := runLiveScript(t, scriptCase{
		args:    []string{"password"},
		command: `exec bash -x ../../bin/live-checks "$@"`,
		typed:   fakeLiveDomain + "\n",
	})

	if run.code != 0 || !strings.Contains(run.output, "+ set +x") {
		t.Errorf("exit %d, want 0 and a trace that stops at once; output:\n%s", run.code, run.output)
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

			if call := run.call(t, "spam"); !strings.Contains(call, " host="+tc.want+" ") {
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
		"check fails":         {"password", map[string]string{"FAIL_MODE": "password"}, []string{"guard", "dns-setup", "password", "dns-cleanup"}},
		"check is no test":    {"password", map[string]string{"SILENT_MODE": "password"}, []string{"guard", "dns-setup", "password", "dns-cleanup"}},
		"verdict is masked":   {"password", map[string]string{"MXROUTE_USERNAME": "verdict"}, []string{"guard", "dns-setup", "password", "dns-cleanup"}},
		"absent fails":        {"spam", map[string]string{"FAIL_MODE": "absent"}, []string{"guard", "dns-setup", "absent", "dns-cleanup"}},
		"absent is no test":   {"spam", map[string]string{"SILENT_MODE": "absent"}, []string{"guard", "dns-setup", "absent", "dns-cleanup"}},
		"finish fails":        {"spam", map[string]string{"FAIL_MODE": "spam-finish"}, []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}},
		"finish is no test":   {"spam", map[string]string{"SILENT_MODE": "spam-finish"}, []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}},
		"spam tests not run":  {"spam", map[string]string{"SPAM_LOG": "testing: warning: no tests to run\nPASS\n"}, []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}},
		"spam tests all skip": {"spam", map[string]string{"SPAM_LOG": strings.ReplaceAll(spamAllPass, "PASS", "SKIP")}, []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}},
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

// interruptOn returns a fake API that types key at the terminal while a check
// waits for the answer to its nth request with method, or its nth DNS question
// if method is "lookup", and the hook that gives it the terminal.
func interruptOn(key, method string, nth int32) (fake *fakeMXroute, started func(*os.File)) {
	fake = newFakeMXroute()

	terminal := make(chan *os.File, 1)

	var seen atomic.Int32

	fake.before = func(r *http.Request) {
		kind := r.Method

		switch path := r.URL.Path; {
		case strings.HasPrefix(path, "/lookup/"):
			kind = "lookup"

		case strings.HasPrefix(path, "/clock/"), path == verificationKeyPath:
			return
		}

		if kind != method || seen.Add(1) != nth {
			return
		}

		_, _ = (<-terminal).WriteString(key)

		time.Sleep(300 * time.Millisecond) // let the signal arrive
	}

	return fake, func(f *os.File) { terminal <- f }
}

func TestLiveScript_interrupt(t *testing.T) {
	// Ctrl-C and Ctrl-\, with the signals they send.
	for signal, key := range map[string]string{"INT": "\x03", "QUIT": "\x1c"} {
		t.Run("limit, "+signal, func(t *testing.T) {
			fake, started := interruptOn(key, http.MethodPatch, 1)
			run := runLiveScript(t, scriptCase{args: []string{"limit"}, typed: fakeLiveDomain + "\n", fake: fake, started: started})

			if run.code != 1 || !strings.Contains(run.record, "cleanup: confirmed") {
				t.Errorf("exit %d, want 1 and a confirmed cleanup; record:\n%s", run.code, run.record)
			}
		})

		// What Terraform leaves in its temporary directory must go too. The key
		// comes again during the cleanup, whose listing is the second one.
		t.Run("spam, "+signal, func(t *testing.T) {
			fake, started := interruptOn(key, http.MethodGet, 2)
			run := runLiveScript(t, scriptCase{
				args: []string{"all"}, typed: fakeLiveDomain + "\n", fake: fake, started: started,
				env: map[string]string{"INTERRUPT_SPAM": signal, "TF_ACC_TEMP_DIR": "$DIR/tmp"},
			})

			if want := []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}; run.code != 1 || !slices.Equal(run.modes(), want) {
				t.Errorf("exit %d, ran %v; want exit 1 and %v", run.code, run.modes(), want)
			}

			if !strings.Contains(run.output, "written after the interrupt") {
				t.Errorf("output written after the interrupt was lost:\n%s", run.output)
			}

			if _, end, _ := strings.Cut(run.output, "cleanup: confirmed"); !strings.Contains(end, "The record is in") {
				t.Errorf("the script did not wait for the cleanup:\n%s", run.output)
			}
		})
	}
}

// TestLiveScript_interruptBeforeTests covers a signal that the step before the
// tests did not see: it succeeds, and the tests must not start all the same.
func TestLiveScript_interruptBeforeTests(t *testing.T) {
	for check, args := range map[string][]string{"spam": {"spam"}, "acceptance": {"--cli", "tofu:1.12", "acceptance"}} {
		t.Run(check, func(t *testing.T) {
			env := map[string]string{"INTERRUPT_AFTER": "absent"}
			if check == "acceptance" {
				env = acceptanceEnv(t, env)
			}

			run := runLiveScript(t, scriptCase{args: args, typed: fakeLiveDomain + "\n", env: env})

			if want := []string{"guard", "dns-setup", "absent", "dns-cleanup"}; run.code != 1 || !slices.Equal(run.modes(), want) {
				t.Errorf("exit %d, ran %v; want exit 1 and %v", run.code, run.modes(), want)
			}

			if !strings.Contains(run.record, "absent: confirmed") || strings.Contains(strings.Join(run.docker, "\n"), "/container.test") {
				t.Errorf("the suite started after the signal, or the step before it failed: %q\n%s", run.docker, run.record)
			}
		})
	}
}

// TestLiveScript_testOutputLost covers output that is lost only while the tests
// run. Everything else works, so nothing but this can fail the run.
func TestLiveScript_testOutputLost(t *testing.T) {
	for check, args := range map[string][]string{"spam": {"spam"}, "acceptance": {"--cli", "tofu:1.12", "acceptance"}} {
		t.Run(check, func(t *testing.T) {
			env := map[string]string{"FAIL_FILTER": check + ".log"}
			if check == "acceptance" {
				env = acceptanceEnv(t, env)
			}

			run := runLiveScript(t, scriptCase{args: args, typed: fakeLiveDomain + "\n", env: env})

			if run.code != 1 || !strings.Contains(run.output, "part of the output was lost") || !strings.Contains(run.record, "cleanup: confirmed") {
				t.Errorf("exit %d, want 1, a cleaned account and the loss reported:\n%s", run.code, run.output)
			}
		})
	}
}

// TestLiveScript_interruptAtStart covers a key pressed while the cleanup, or a
// filter, is still starting and cannot handle a signal yet.
func TestLiveScript_interruptAtStart(t *testing.T) {
	for _, signal := range []string{"INT", "QUIT"} {
		for _, starting := range []string{"spam-finish", "spam-finish.log"} {
			t.Run(starting+", "+signal, func(t *testing.T) {
				run := runLiveScript(t, scriptCase{
					args: []string{"all"}, typed: fakeLiveDomain + "\n",
					env: map[string]string{interruptStartEnv: signal + " " + starting},
				})

				if want := []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}; run.code != 1 || !slices.Equal(run.modes(), want) {
					t.Errorf("exit %d, ran %v; want exit 1 and %v", run.code, run.modes(), want)
				}

				if _, end, _ := strings.Cut(run.output, "cleanup: confirmed"); !strings.Contains(end, "The record is in") {
					t.Errorf("the script did not wait for the cleanup:\n%s", run.output)
				}
			})
		}

		// The check may or may not have started, but its output has a reader.
		t.Run("limit.log, "+signal, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args: []string{"limit"}, typed: fakeLiveDomain + "\n",
				env: map[string]string{interruptStartEnv: signal + " limit.log"},
			})

			if run.code != 1 || strings.Contains(run.output, "part of the output was lost") {
				t.Errorf("exit %d, want 1 and no lost output:\n%s", run.code, run.output)
			}
		})
	}
}

// TestLiveScript_interruptBetweenForks covers a signal that reaches the script
// after it has started the spam tests, but before it has started their filter.
// The tests fail here, as interrupted ones do.
func TestLiveScript_interruptBetweenForks(t *testing.T) {
	for name, signal := range map[string]syscall.Signal{"INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT} {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args: []string{"all"}, typed: fakeLiveDomain + "\n", signalAtFork: signal,
				env: map[string]string{"FAIL_MODE": "spam"},
			})

			if want := []string{"guard", "dns-setup", "absent", "spam", "spam-finish", "dns-cleanup"}; run.code != 1 || !slices.Equal(run.modes(), want) {
				t.Errorf("exit %d, ran %v; want exit 1 and %v", run.code, run.modes(), want)
			}

			if _, end, _ := strings.Cut(run.output, "cleanup: confirmed"); !strings.Contains(end, "The record is in") {
				t.Errorf("the script did not run the cleanup:\n%s", run.output)
			}
		})
	}
}

// TestLiveScript_cleanupIgnoresSignals covers a key pressed while the spam
// cleanup is being forked. Its shell can only have the signals ignored this
// way if the script ignored them before the fork: a trap would be reset.
func TestLiveScript_cleanupIgnoresSignals(t *testing.T) {
	run := runLiveScript(t, scriptCase{args: []string{"spam"}, typed: fakeLiveDomain + "\n"})

	for _, signal := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM} {
		if run.ignored&(1<<(signal-1)) == 0 {
			t.Errorf("the cleanup starts with %v not ignored (mask %#x)", signal, run.ignored)
		}
	}
}

// TestLiveScript_tostop covers a terminal that stops background writers, which
// is what the filter and the cleanup of the spam check are to it.
func TestLiveScript_tostop(t *testing.T) {
	for silent, want := range map[string]string{"": "cleanup: confirmed", "spam-finish": "spam-finish ended without its result line"} {
		t.Run("silent: "+silent, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args:    []string{"spam"},
				command: `stty tostop < /dev/tty && exec ../../bin/live-checks "$@" > /dev/tty 2>&1`,
				typed:   fakeLiveDomain + "\n",
				env:     map[string]string{"SILENT_MODE": silent},
			})

			if !strings.Contains(run.terminal, want) {
				t.Errorf("exit %d, the terminal lacks %q:\n%s", run.code, want, run.terminal)
			}
		})
	}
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
				command: `../../bin/live-checks "$@" 2> "$DIR/stderr" | head -n 4; code=${PIPESTATUS[0]}; cat "$DIR/stderr"; exit "$code"`,
				typed:   fakeLiveDomain + "\n",
			})

			assertCleaned(t, run)

			for _, want := range []string{"part of the output was lost", "The record is in "} {
				if !strings.Contains(run.output, want) {
					t.Errorf("stderr lacks %q:\n%s", want, run.output)
				}
			}

			if got := strings.Count(run.record, "\nVERDICT: "); got != verdicts {
				t.Errorf("the record holds %d verdicts, want %d:\n%s", got, verdicts, run.record)
			}
		})
	}

	t.Run("tee and Ctrl-C", func(t *testing.T) {
		fake, started := interruptOn("\x03", http.MethodPatch, 1)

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

	// The pattern of the acceptance check, a prefix rather than a name. Its
	// verdict is inconclusive unless every test it matches has a result.
	names = slices.DeleteFunc(names, func(name string) bool { return name == "TestAcc" })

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
