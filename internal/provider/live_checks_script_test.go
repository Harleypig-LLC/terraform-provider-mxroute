package provider

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeGo stands in for the go command: its "compiled" test binary logs each
// call it gets, prints the credentials it was given, and plays the spam tests
// as SPAM_RESULT says. No test here builds or runs the real checks.
//
// The tests that use it are not parallel: a file another test has just written
// can fail to execute ("text file busy") while a third one is forking.
const fakeGo = `#!/usr/bin/env bash
while (($#)); do [[ $1 == -o ]] && out=$2; shift; done
cat > "$out" << 'STUB'
#!/usr/bin/env bash
echo "$MXROUTE_LIVE_CHECK confirmed=$MXROUTE_LIVE_CHECK_CONFIRMED tf=${TF_ACC_TERRAFORM_PATH:-} acc=${TF_ACC:-} log=${TF_LOG:-}" >> "$CALLS"
echo "leak $MXROUTE_API_KEY $MXROUTE_USERNAME $MXROUTE_SERVER on $MXROUTE_TEST_DOMAIN"
[[ $MXROUTE_LIVE_CHECK == "${FAIL_MODE:-}" ]] && exit 1
if [[ $MXROUTE_LIVE_CHECK == "${INTERRUPT_MODE:-}" ]]; then
  # As Ctrl-C does, this signals the whole process group: the script, the
  # output filter and this check, which then reports its cleanup.
  trap 'echo "cleaned up after the interrupt"' INT
  kill -INT 0
  exit 1
fi
[[ $MXROUTE_LIVE_CHECK == spam ]] || exit 0
for name in Settings BlacklistEntry WhitelistEntry; do
  case $SPAM_RESULT in
    pass) echo "--- PASS: TestAccSpam${name}Resource (1.00s)" ;;
    skip) echo "--- SKIP: TestAccSpam${name}Resource (0.00s)" ;;
    *)
      echo "    $SPAM_RESULT"
      echo "--- FAIL: TestAccSpam${name}Resource (1.00s)"
      ;;
  esac
done
STUB
chmod +x "$out"
`

type scriptRun struct {
	output string
	calls  []string
	code   int
}

// runLiveScript runs bin/live-checks with a fake go command. The environment
// is built from nothing, so neither the caller's credentials nor CI's own CI
// variable reach it.
func runLiveScript(t *testing.T, args []string, stdin string, changes map[string]string) scriptRun {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("bin/live-checks needs bash and POSIX signals")
	}

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")

	for name, content := range map[string]string{"go": fakeGo, "terraform": "#!/bin/sh\n", "sleep": "#!/bin/sh\n"} {
		// #nosec G306 -- the script runs these, so they need the exec bit.
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	env := map[string]string{
		"PATH":                  dir + ":" + os.Getenv("PATH"),
		"HOME":                  dir,
		"TMPDIR":                dir,
		"CALLS":                 calls,
		"SPAM_RESULT":           "pass",
		"TF_LOG":                "TRACE",
		"TF_ACC_TERRAFORM_PATH": filepath.Join(dir, "terraform"),
		"MXROUTE_TEST_DOMAIN":   fakeLiveDomain,
		"MXROUTE_SERVER":        fakeServer,
		"MXROUTE_USERNAME":      fakeUsername,
		"MXROUTE_API_KEY":       fakeAPIKey,
	}

	maps.Copy(env, changes)

	// Job control gives the script a process group of its own, so an interrupt
	// sent to that group does not reach this test.
	// #nosec G204 -- args are this file's own literals.
	cmd := exec.CommandContext(t.Context(), "bash",
		append([]string{"-c", `set -m; ../../bin/live-checks "$@" & wait "$!"`, "bash"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = []string{}

	for key, value := range env {
		if value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}

	raw, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}

	run := scriptRun{output: string(raw), code: cmd.ProcessState.ExitCode()}

	if logged, err := os.ReadFile(calls); err == nil {
		run.calls = strings.Split(strings.TrimSpace(string(logged)), "\n")
	}

	assertNoSecrets(t, run.output)

	if left, _ := filepath.Glob(filepath.Join(dir, "tmp.*")); len(left) > 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	return run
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

func TestLiveScript_refuses(t *testing.T) {
	cases := map[string]struct {
		args    []string
		stdin   string
		changes map[string]string
		want    string
	}{
		"no argument":   {nil, "", nil, "Usage:"},
		"unknown check": {[]string{"everything"}, "", nil, "unknown check: everything"},
		"CI set":        {[]string{"all"}, fakeLiveDomain, map[string]string{"CI": "true"}, "CI is set"},
		"no domain":     {[]string{"all"}, fakeLiveDomain, map[string]string{"MXROUTE_TEST_DOMAIN": ""}, "MXROUTE_TEST_DOMAIN is not set"},
		"no server":     {[]string{"limit"}, fakeLiveDomain, map[string]string{"MXROUTE_SERVER": ""}, "MXROUTE_SERVER is not set"},
		"no username":   {[]string{"limit"}, fakeLiveDomain, map[string]string{"MXROUTE_USERNAME": ""}, "MXROUTE_USERNAME is not set"},
		"no key":        {[]string{"limit"}, fakeLiveDomain, map[string]string{"MXROUTE_API_KEY": ""}, "MXROUTE_API_KEY is not set"},
		"no terraform":  {[]string{"spam"}, fakeLiveDomain, map[string]string{"TF_ACC_TERRAFORM_PATH": ""}, "no Terraform binary at"},
		"guard refuses": {[]string{"limit"}, fakeLiveDomain, map[string]string{"FAIL_MODE": "guard"}, "refused; the reason is above"},
		"wrong answer":  {[]string{"limit"}, "yes\n", nil, "not confirmed"},
		"no answer":     {[]string{"limit"}, "", nil, "not confirmed"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, tc.args, tc.stdin, tc.changes)

			if run.code != 2 || !strings.Contains(run.output, tc.want) {
				t.Errorf("exit %d, output:\n%s\nwant exit 2 and %q", run.code, run.output, tc.want)
			}

			// The offline guard is all that may run before a refusal.
			if modes := run.modes(); len(modes) > 0 && !slices.Equal(modes, []string{"guard"}) {
				t.Errorf("ran %v before refusing", modes)
			}
		})
	}
}

func TestLiveScript_runsAll(t *testing.T) {
	run := runLiveScript(t, []string{"all"}, fakeLiveDomain+"\n", nil)

	if run.code != 0 {
		t.Errorf("exit %d, output:\n%s", run.code, run.output)
	}

	want := []string{"guard", "absent", "spam", "sweep", "limit", "password", "cooldown"}
	if got := run.modes(); !slices.Equal(got, want) {
		t.Errorf("ran %v, want %v", got, want)
	}

	if !strings.Contains(run.output, "leak [redacted] [redacted] [redacted] on "+fakeLiveDomain) {
		t.Errorf("the masked line is missing:\n%s", run.output)
	}

	for _, call := range run.calls {
		mode, rest, _ := strings.Cut(call, " ")

		if isSpam := mode == liveCheckSpam; strings.Contains(rest, "acc=1") != isSpam {
			t.Errorf("TF_ACC must be set for the spam check alone: %s", call)
		}

		if mode == liveCheckSpam && !strings.HasSuffix(rest, "log=") {
			t.Errorf("Terraform logging, which is unmasked, stayed on: %s", call)
		}

		if confirmed := strings.Contains(rest, "confirmed="+fakeLiveDomain); confirmed == (mode == "guard") {
			t.Errorf("confirmation passed on wrongly: %s", call)
		}
	}
}

func TestLiveScript_spamVerdict(t *testing.T) {
	cases := map[string]struct {
		result, want string
		code         int
	}{
		"pass":       {"pass", "VERDICT: spam writes WORK", 0},
		"still 500":  {"mxroute API SERVER_ERROR (HTTP\n    500): Failed", "VERDICT: spam writes STILL FAIL with HTTP 500", 0},
		"unverified": {"(HTTP 422): Domain verification required", "INCONCLUSIVE - the test domain is not verified", 1},
		"other":      {"(HTTP 400): nope", "INCONCLUSIVE - failed, but not with HTTP 500", 1},

		// The test binary exits 0 when every test skips itself.
		"skipped": {"skip", "INCONCLUSIVE - not every test ran", 1},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, []string{"spam"}, fakeLiveDomain+"\n", map[string]string{"SPAM_RESULT": tc.result})

			if run.code != tc.code || !strings.Contains(run.output, tc.want) {
				t.Errorf("exit %d, output:\n%s\nwant exit %d and %q", run.code, run.output, tc.code, tc.want)
			}

			if modes := run.modes(); modes[len(modes)-1] != "sweep" {
				t.Errorf("ran %v, want the sweep last", modes)
			}
		})
	}
}

func TestLiveScript_reportsFailure(t *testing.T) {
	cases := map[string]struct {
		check string
		want  []string
	}{
		"limit":  {"limit", []string{"guard", "limit"}},
		"sweep":  {"spam", []string{"guard", "absent", "spam", "sweep"}},
		"absent": {"spam", []string{"guard", "absent"}},
	}

	for failing, tc := range cases {
		t.Run(failing, func(t *testing.T) {
			run := runLiveScript(t, []string{tc.check}, fakeLiveDomain+"\n", map[string]string{"FAIL_MODE": failing})

			if run.code != 1 {
				t.Errorf("exit %d, want 1; output:\n%s", run.code, run.output)
			}

			if got := run.modes(); !slices.Equal(got, tc.want) {
				t.Errorf("ran %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLiveScript_interrupt(t *testing.T) {
	cases := map[string][]string{
		// The spam check is swept by the script; the others sweep themselves.
		"spam":  {"guard", "absent", "spam", "sweep"},
		"limit": {"guard", "absent", "spam", "sweep", "limit"},
	}

	for interrupted, want := range cases {
		t.Run(interrupted, func(t *testing.T) {
			run := runLiveScript(t, []string{"all"}, fakeLiveDomain+"\n", map[string]string{"INTERRUPT_MODE": interrupted})

			if run.code != 1 {
				t.Errorf("exit %d, want 1; output:\n%s", run.code, run.output)
			}

			if got := run.modes(); !slices.Equal(got, want) {
				t.Errorf("ran %v, want %v", got, want)
			}

			if !strings.Contains(run.output, "cleaned up after the interrupt") {
				t.Errorf("output written after the interrupt was lost:\n%s", run.output)
			}
		})
	}
}
