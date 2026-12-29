package provider

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// These tests cover the acceptance check of bin/live-checks with a stub in
// place of docker, so they need no Docker and start no container.

// fakeDocker stands in for docker. It runs no image: a "container" is a file
// with its name and the test domain, and the suite in it prints SUITE_LOG.
//
// DOCKER_CLI is what the CLI in the image answers to "version". DOCKER_FAIL
// names a subcommand to refuse. DOCKER_KEEP has a removal do nothing, and
// DOCKER_KEEP_ONCE has only the first one. SUITE_EXIT is the suite's exit status.
// INTERRUPT_SUITE presses a key while the suite runs. The container outlives
// that, as a real one does, and adds the domain just before it is removed.
const fakeDocker = `#!/usr/bin/env bash
echo "$*" >> "$DIR/docker-calls"
[[ ${DOCKER_FAIL:-} == "$1" ]] && exit 1
[[ $1 == run && $* == *MXROUTE_* ]] || [[ -z "$MXROUTE_SERVER$MXROUTE_USERNAME$MXROUTE_API_KEY" ]] || exit 9
case $1 in
  build)
    while (($#)); do [[ $1 == --iidfile ]] && echo sha256:built > "$2"; shift; done
    cat > "$DIR/dockerfile" ;;
  run)
    [[ ${*: -1} == version ]] && { echo "$DOCKER_CLI"; echo on linux_amd64; exit; }
    while (($#)); do
      [[ $1 == --name ]] && echo "$2 $MXROUTE_TEST_DOMAIN" > "$DIR/container"
      [[ $1 == --env && $2 != *=* ]] && passed+="$2=${!2} "
      [[ $1 == --volume && ! -x ${2%%:*} ]] && exit 8
      shift
    done
    echo "container got $passed"
    if [[ -n ${INTERRUPT_SUITE:-} ]]; then
      until grep -qs 'container got' "$DIR"/tmp/*/acceptance.log; do sleep 0.01; done
      kill -s "$INTERRUPT_SUITE" 0
      exit 1
    fi
    printf '%s' "$SUITE_LOG"
    [[ -n ${DOCKER_KEEP:-}${DOCKER_KEEP_ONCE:-} ]] || rm "$DIR/container"
    [[ $SUITE_LOG == *'--- FAIL'* ]] && failed=1
    exit "${SUITE_EXIT:-${failed:-0}}" ;;
  rm)
    [[ -e $DIR/container && -z ${DOCKER_KEEP:-} ]] || exit 0
    [[ -n ${DOCKER_KEEP_ONCE:-} ]] && (($(grep -c '^rm ' "$DIR/docker-calls") == 1)) && exit 1
    if [[ -n ${INTERRUPT_SUITE:-} ]]; then
      read -r _ domain < "$DIR/container"
      address=${LIVE_CHECK_TEST_FAKE_API#http://}
      body="{\"domain\":\"$domain\"}"
      exec 3<> "/dev/tcp/${address/://}"
      printf 'POST /domains HTTP/1.1\r\nHost: fake\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s' "${#body}" "$body" >&3
      cat <&3 > /dev/null
    fi
    rm "$DIR/container" ;;
  ps)
    # Like docker, it lists a stopped container only with --all, and nothing at
    # all when the filter does not match.
    [[ -e $DIR/container ]] || exit 0
    read -r name _ < "$DIR/container"
    [[ $* == *' --all '* && $* == *" --filter name=^$name\$" ]] && echo 0123456789ab ;;
esac
exit 0
`

// acceptanceModes are the runs of the checks around the suite.
var acceptanceModes = []string{"guard", "dns-setup", "absent", "acceptance-finish", "dns-cleanup"}

// suiteLog is the log of a suite whose tests all pass, apart from those in
// other, which maps a name to its result, or to "" to leave it out.
func suiteLog(t *testing.T, other map[string]string) string {
	t.Helper()

	tests, err := listAcceptanceTests()
	if err != nil {
		t.Fatal(err)
	}

	if len(tests) < 20 || !slices.Contains(tests, writeOnlyTest) {
		t.Fatalf("the acceptance tests listed are only %v", tests)
	}

	var log strings.Builder

	for _, name := range tests {
		switch result, ok := other[name]; {
		case !ok:
			log.WriteString("--- PASS: " + name + " (0.00s)\n")

		case result != "":
			if result == "refused" {
				log.WriteString("    Error: " + writeOnlyError + "\n")

				result = "FAIL"
			}

			log.WriteString("--- " + result + ": " + name + " (0.00s)\n")
		}
	}

	return log.String()
}

func acceptanceEnv(t *testing.T, changes map[string]string) map[string]string {
	t.Helper()

	env := map[string]string{
		"DOCKER_CLI": "OpenTofu v1.12.3",
		"SUITE_LOG":  suiteLog(t, nil),

		// None is needed on the host.
		"TF_ACC_TERRAFORM_PATH": "",
	}

	maps.Copy(env, changes)

	return env
}

func TestLiveScript_acceptance(t *testing.T) {
	refused := suiteLog(t, map[string]string{writeOnlyTest: "refused"})

	cases := map[string]struct {
		cli, found, log, from, copied, host, verdict string
	}{
		"Terraform": {
			"terraform:1.11", "Terraform v1.11.4", "",
			"FROM docker.io/hashicorp/terraform:1.11 AS cli\n", "COPY --from=cli /bin/terraform /usr/local/bin/terraform\n",
			"registry.terraform.io", "VERDICT: the suite PASSES with Terraform v1.11.4 - ",
		},
		"OpenTofu": {
			"tofu:1.12.3", "OpenTofu v1.12.3", "",
			"FROM ghcr.io/opentofu/opentofu:1.12.3-minimal AS cli\n", "COPY --from=cli /usr/local/bin/tofu /usr/local/bin/tofu\n",
			"registry.opentofu.org", "VERDICT: the suite PASSES with OpenTofu v1.12.3 - ",
		},
		"OpenTofu below the minimum": {
			"tofu:1.10", "OpenTofu v1.10.10", refused,
			"FROM ghcr.io/opentofu/opentofu:1.10-minimal AS cli\n", "COPY --from=cli /usr/local/bin/tofu /usr/local/bin/tofu\n",
			"registry.opentofu.org", "VERDICT: REFUSED AS EXPECTED with OpenTofu v1.10.10",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := acceptanceEnv(t, map[string]string{"DOCKER_CLI": tc.found})
			if tc.log != "" {
				env["SUITE_LOG"] = tc.log
			}

			run := runLiveScript(t, scriptCase{args: []string{"--cli", tc.cli, "acceptance"}, typed: fakeLiveDomain + "\n", env: env})

			if run.code != 0 || !strings.Contains(run.record, tc.verdict) {
				t.Errorf("exit %d, want 0 and %q:\n%s", run.code, tc.verdict, run.output)
			}

			if got := run.modes(); !slices.Equal(got, acceptanceModes) {
				t.Errorf("ran %v, want %v", got, acceptanceModes)
			}

			if !strings.Contains(run.dockerfile, tc.from) || !strings.Contains(run.dockerfile, tc.copied) {
				t.Errorf("built the wrong image:\n%s", run.dockerfile)
			}

			// Every value arrived, and was then masked. runLiveScript has
			// checked that no command line holds one.
			if !strings.Contains(run.record, "container got MXROUTE_SERVER=[redacted] MXROUTE_USERNAME=[redacted] MXROUTE_API_KEY=[redacted] MXROUTE_TEST_DOMAIN="+fakeLiveDomain+" \n") {
				t.Errorf("the container did not get the environment:\n%s", run.record)
			}

			suite := suiteCall(t, run)
			tool, _, _ := strings.Cut(tc.cli, ":")

			for _, want := range []string{
				" --env TF_ACC_TERRAFORM_PATH=/usr/local/bin/" + tool + " ", " --env TF_ACC_PROVIDER_HOST=" + tc.host + " ",
				" --env TF_ACC=1 ", "/container.test:/container.test:ro sha256:built /container.test ",
				" -test.run " + acceptancePattern, " --rm ", " --init ", " --log-driver none ",
				fmt.Sprintf(" --user %d:%d ", os.Getuid(), os.Getgid()),
			} {
				if !strings.Contains(suite, want) {
					t.Errorf("docker %s\nlacks %q", suite, want)
				}
			}

			if !strings.Contains(run.docker[0], "build --pull ") || !strings.HasPrefix(run.docker[1], "run --rm --network none ") {
				t.Errorf("docker did not look for a newer image, or gave the version command a network: %q", run.docker[:2])
			}

			if !regexp.MustCompile(`\nFROM docker\.io/library/alpine:\S+@sha256:[0-9a-f]{64}\nCOPY .*\nWORKDIR /suite\n$`).MatchString(run.dockerfile) {
				t.Errorf("the base image is not pinned, or the suite has no directory of its own:\n%s", run.dockerfile)
			}
		})
	}
}

// suiteCall returns the docker call that ran the suite.
func suiteCall(t *testing.T, run scriptRun) string {
	t.Helper()

	i := slices.IndexFunc(run.docker, func(call string) bool { return strings.Contains(call, "/container.test") })
	if i < 0 {
		t.Fatalf("the suite did not run: %q\n%s", run.docker, run.output)
	}

	return run.docker[i]
}

func TestLiveScript_acceptanceRefuses(t *testing.T) {
	const yes = fakeLiveDomain + "\n"

	args := []string{"--cli", "tofu:1.12", "acceptance"}
	confirmed := append([]string{"--confirm", fakeLiveDomain}, args...)

	cases := map[string]struct {
		scriptCase
		want string

		// built is set where the refusal comes after the build has started.
		built bool
	}{
		"no tool":          {scriptCase{args: []string{"acceptance"}, typed: yes}, "needs --cli", false},
		"empty tool":       {scriptCase{args: []string{"acceptance", "--cli"}, typed: yes}, "--cli needs a tool and version", false},
		"unknown tool":     {scriptCase{args: []string{"--cli", "pulumi:1.12", "acceptance"}, typed: yes}, "needs --cli", false},
		"no version":       {scriptCase{args: []string{"--cli", "tofu", "acceptance"}, typed: yes}, "needs --cli", false},
		"not a version":    {scriptCase{args: []string{"--cli", "tofu:1.12 AS x", "acceptance"}, typed: yes}, "needs --cli", false},
		"another check":    {scriptCase{args: []string{"--cli", "tofu:1.12", "limit"}, typed: yes}, "--cli goes with the acceptance check only", false},
		"live domain":      {scriptCase{args: args, env: map[string]string{"MXROUTE_TEST_DOMAIN": "harleydev.com"}}, "not an e2e-<run>.harleydev.com name", false},
		"no terminal":      {scriptCase{args: args, stdin: yes, noTerminal: true}, "no terminal to confirm at", false},
		"image not built":  {scriptCase{args: args, typed: yes, env: map[string]string{"DOCKER_FAIL": "build"}}, "cannot build an image with OpenTofu 1.12;", true},
		"image not run":    {scriptCase{args: args, typed: yes, env: map[string]string{"DOCKER_FAIL": "run"}}, "OpenTofu 1.12 does not run", true},
		"another version":  {scriptCase{args: args, typed: yes, env: map[string]string{"DOCKER_CLI": "OpenTofu v1.1.2"}}, "the image has: OpenTofu v1.1.2", true},
		"a longer version": {scriptCase{args: args, typed: yes, env: map[string]string{"DOCKER_CLI": "OpenTofu v1.120.0"}}, "the image has: OpenTofu v1.120.0", true},
		"the other tool":   {scriptCase{args: args, typed: yes, env: map[string]string{"DOCKER_CLI": "Terraform v1.12.0"}}, "the image has: Terraform v1.12.0", true},
		"wrong answer":     {scriptCase{args: args, typed: "yes\n"}, "not confirmed", true},
	}

	for _, name := range automaticEnv {
		cases[name] = struct {
			scriptCase
			want  string
			built bool
		}{scriptCase{args: confirmed, noTerminal: true, env: map[string]string{name: "1"}}, name + " is set", false}
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.env = acceptanceEnv(t, tc.env)
			tc.fake = newFakeMXroute()

			run := runLiveScript(t, tc.scriptCase)

			if run.code != 2 || !strings.Contains(run.output, tc.want) {
				t.Errorf("exit %d, output:\n%s\nwant exit 2 and %q", run.code, run.output, tc.want)
			}

			// The Go guard would refuse these too, but only after a build.
			if slices.Contains(automaticEnv, name) && len(run.modes()) > 0 {
				t.Errorf("ran %v before refusing", run.modes())
			}

			if built := len(run.docker) > 0; built != tc.built {
				t.Errorf("called docker: %v, want %v: %q", built, tc.built, run.docker)
			}

			if strings.Contains(strings.Join(run.docker, "\n"), "/container.test") || len(tc.fake.requests) > 0 || len(run.dns) > 0 {
				t.Errorf("a refused run went on: docker %q, API %v, DNS %v", run.docker, tc.fake.requests, run.dns)
			}
		})
	}
}

func TestLiveScript_acceptanceReportsFailure(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"a test fails":          {map[string]string{"SUITE_LOG": suiteLog(t, map[string]string{"TestAccDomainResource": "FAIL"})}, "the suite FAILS with OpenTofu v1.12.3"},
		"the suite stops early": {map[string]string{"SUITE_LOG": suiteLog(t, map[string]string{"TestAccDomainResource": ""})}, "no result from: TestAccDomainResource"},
		"the suite is empty":    {map[string]string{"SUITE_LOG": "PASS\n"}, "INCONCLUSIVE"},
		"the container stays":   {map[string]string{"DOCKER_KEEP": "1"}, "CONTAINER NOT REMOVED"},
		"the suite panics":      {map[string]string{"SUITE_EXIT": "2"}, "INCONCLUSIVE with OpenTofu v1.12.3"},
		"docker cannot list":    {map[string]string{"DOCKER_FAIL": "ps"}, "CONTAINER NOT REMOVED"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args: []string{"--cli", "tofu:1.12", "acceptance"}, typed: fakeLiveDomain + "\n", env: acceptanceEnv(t, tc.env),
			})

			if run.code != 1 || !strings.Contains(run.record, tc.want) || !strings.Contains(run.record, "cleanup: confirmed") {
				t.Errorf("exit %d, want 1, %q and a cleaned account:\n%s", run.code, tc.want, run.record)
			}

			if got := run.modes(); !slices.Equal(got, acceptanceModes) {
				t.Errorf("ran %v, want %v", got, acceptanceModes)
			}
		})
	}
}

func TestLiveScript_acceptanceRemovesAgain(t *testing.T) {
	run := runLiveScript(t, scriptCase{
		args: []string{"--cli", "tofu:1.12", "acceptance"}, typed: fakeLiveDomain + "\n",
		env: acceptanceEnv(t, map[string]string{"DOCKER_KEEP_ONCE": "1"}),
	})

	if run.code != 0 || run.container != "" || countPrefix(run.docker, "rm --force ") != 2 {
		t.Errorf("exit %d, want 0 after a second removal; still there: %q, calls %q", run.code, run.container, run.docker)
	}
}

// TestLiveScript_acceptanceLateAdd covers an add by the suite that takes effect
// after the container is gone. Only the wait in the DNS setup moves the fake's
// clock before the cleanup.
func TestLiveScript_acceptanceLateAdd(t *testing.T) {
	fake := newFakeMXroute()
	fake.appearAt[fakeLiveDomain] = fake.now.Add(dnsFirstLook + 15*time.Second)

	run := runLiveScript(t, scriptCase{
		args: []string{"--cli", "tofu:1.12", "acceptance"}, typed: fakeLiveDomain + "\n", fake: fake, env: acceptanceEnv(t, nil),
	})

	if len(fake.appearAt) > 0 {
		t.Error("the cleanup ended before the late add took effect")
	}

	if want := "remove " + fakeLiveDomain + " -> HTTP 204"; run.code != 0 || !strings.Contains(run.record, want) {
		t.Errorf("exit %d, want 0 and %q:\n%s", run.code, want, run.record)
	}
}

// TestLiveScript_acceptanceInterrupt covers a container that outlives the
// docker command. The stub adds the domain as the container is removed, so an
// account cleaned before that would not stay clean. The key comes again while
// the cleanup lists the account, after the listing before the suite.
func TestLiveScript_acceptanceInterrupt(t *testing.T) {
	for signal, key := range map[string]string{"INT": "\x03", "QUIT": "\x1c"} {
		t.Run(signal, func(t *testing.T) {
			fake, started := interruptOn(key, http.MethodGet, 2)

			run := runLiveScript(t, scriptCase{
				args: []string{"--cli", "tofu:1.12", "acceptance"}, typed: fakeLiveDomain + "\n",
				fake: fake, started: started, env: acceptanceEnv(t, map[string]string{"INTERRUPT_SUITE": signal}),
			})

			if run.code != 1 || !strings.Contains(run.record, "cleanup: confirmed") || !strings.Contains(run.record, "VERDICT: INCONCLUSIVE") {
				t.Errorf("exit %d, want 1, no verdict and a confirmed cleanup:\n%s", run.code, run.record)
			}

			if got := run.modes(); !slices.Equal(got, acceptanceModes) {
				t.Errorf("ran %v, want %v", got, acceptanceModes)
			}

			name := regexp.MustCompile(` --name (\S+) `).FindStringSubmatch(suiteCall(t, run))
			if name == nil || !slices.Contains(run.docker, "rm --force "+name[1]) || run.container != "" {
				t.Errorf("the container is still there: %q, calls %q", run.container, run.docker)
			}

			if !slices.Contains(fake.requests, "POST /domains") || !slices.Contains(fake.requests, "DELETE /domains/"+fakeLiveDomain) {
				t.Errorf("the late add was not made or not removed: %v", fake.requests)
			}
		})
	}
}
