package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file ends the acceptance check of bin/live-checks, which runs the whole
// acceptance suite in a container (#92 - live-account checks): it removes the
// container, gives the verdict on the suite's log, and cleans up the account.

const (
	// liveCLIEnv is the first line of the CLI's own version output, such as
	// "OpenTofu v1.12.3".
	liveCLIEnv = "MXROUTE_LIVE_CHECK_CLI"

	liveContainerEnv = "MXROUTE_LIVE_CHECK_CONTAINER"

	// liveSuiteExitEnv is the exit status of the suite's docker command.
	liveSuiteExitEnv = "MXROUTE_LIVE_CHECK_SUITE_EXIT"

	// writeOnlyTest creates a mailbox, so it needs the live account and a CLI
	// that has write-only attributes.
	writeOnlyTest = "TestAccEmailAccountResource"

	// acceptancePattern matches the suite. bin/live-checks runs the same one.
	acceptancePattern = "^TestAcc[A-Z]"

	// writeOnlyError starts the plugin framework's error for a CLI without
	// write-only attributes.
	writeOnlyError = "WriteOnly Attribute Not Allowed"

	// danglingError and checkError are what the test framework says when a
	// destroy failed, and when a test's own assertion did.
	danglingError = "there may be dangling resources"
	checkError    = "Check failed"
)

// maySkipRE matches the tests that need what the container is not given: a
// reseller account, or a domain that is not verified. Any other skip means that
// the suite did not do its work.
var maySkipRE = regexp.MustCompile(`^TestAcc(Reseller|DomainResource_unverified)`)

var cliVersionRE = regexp.MustCompile(` v(\d+)\.(\d+)`)

// hasWriteOnly reports whether a CLI has write-only attributes, which came
// with version 1.11 of both Terraform and OpenTofu.
func hasWriteOnly(cli string) (bool, error) {
	match := cliVersionRE.FindStringSubmatch(cli)
	if match == nil {
		return false, fmt.Errorf("no version in %s=%q", liveCLIEnv, cli)
	}

	major, majorErr := strconv.Atoi(match[1])
	minor, minorErr := strconv.Atoi(match[2])

	return major > 1 || (major == 1 && minor >= 11), errors.Join(majorErr, minorErr)
}

// listAcceptanceTests asks this binary, which has the same tests as the one in
// the container.
func listAcceptanceTests() ([]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}

	// #nosec G204 G702 -- this binary
	listed, err := exec.CommandContext(context.Background(), self, "-test.list", acceptancePattern).Output()
	if err != nil {
		return nil, fmt.Errorf("listing the acceptance tests: %w", err)
	}

	return strings.Fields(string(listed)), nil
}

// finishAcceptance removes the container before anything else: it outlives an
// interrupted docker command, and could add a domain after the cleanup.
func (p *liveProbe) finishAcceptance(container, cli, suiteExit string) error {
	removeErr := p.removeContainer(container)

	log, err := os.ReadFile(filepath.Join(p.dir, "acceptance.log")) // #nosec G304 G703 -- the script's own work directory

	tests, listErr := listAcceptanceTests()

	if err = errors.Join(err, listErr); err != nil {
		p.printVerdict("INCONCLUSIVE - %v", err)
	} else {
		err = p.acceptanceVerdict(string(log), cli, suiteExit, tests)
	}

	// Nothing here can tell whether the suite's last add was answered.
	p.unsettled = true

	return errors.Join(err, removeErr, p.sweep())
}

// removeContainer succeeds once Docker lists no container of that name, running
// or not. It tries again, because a removal already under way is an error.
func (p *liveProbe) removeContainer(name string) error {
	const tries = 5

	// As in sweep, an interrupt cannot stop this.
	ctx := context.Background()

	docker := execDNSCommand("docker", time.Minute, dnsCommandGrace)

	var err error

	for range tries {
		// The listing decides.
		_, _ = docker(ctx, "rm", "--force", name)

		var left []byte

		left, err = docker(ctx, "ps", "--all", "--quiet", "--filter", "name=^"+name+"$")
		if err == nil && len(bytes.TrimSpace(left)) == 0 {
			p.printf("cleanup: the container is gone")

			return nil
		}

		if err == nil {
			err = errors.New("it is still there")
		}

		_ = p.sleep(ctx, 2*time.Second)
	}

	return fmt.Errorf("CONTAINER NOT REMOVED, run `docker rm -f %s`, then check the panel for %s: %w", name, p.cfg.domain, err)
}

// acceptanceVerdict needs both the log and the suite's exit status. A suite
// whose live tests were all skipped succeeds too, and one can crash after its
// last result.
func (p *liveProbe) acceptanceVerdict(log, cli, suiteExit string, tests []string) error {
	supported, err := hasWriteOnly(cli)
	if err != nil {
		p.printVerdict("INCONCLUSIVE - %v", err)

		return err
	}

	logs, firstFailed := parseSpamLog(log)

	p.noteForeignDomain(logs[firstFailed])

	var failed, skipped, unduly, missing, unexplained []string

	passed := 0

	for _, name := range tests {
		switch logs[name].result {
		case "PASS":
			passed++

		case "SKIP":
			skipped = append(skipped, name)

			if !maySkipRE.MatchString(name) {
				unduly = append(unduly, name)
			}

		case "FAIL":
			failed = append(failed, name)

			if supported || !refusedWriteOnly(logs[name]) {
				unexplained = append(unexplained, name)
			}

		default:
			missing = append(missing, name)
		}
	}

	counts := fmt.Sprintf("%d passed, %d failed, %d skipped, %d did not finish", passed, len(failed), len(skipped), len(missing))
	if len(skipped) > 0 {
		counts += "; skipped: " + strings.Join(skipped, ", ")
	}

	// A test binary ends with 1 when a test failed, a refused one included.
	wantExit := "0"
	if len(failed) > 0 {
		wantExit = "1"
	}

	switch {
	case len(tests) == 0 || len(missing) > 0:
		p.printVerdict("INCONCLUSIVE with %s - %s; no result from: %s", cli, counts, strings.Join(missing, ", "))

		return errors.New("the acceptance suite did not run to its end")

	case len(unexplained) > 0:
		p.printVerdict("the suite FAILS with %s - %s; failed: %s", cli, counts, strings.Join(failed, ", "))

		return errors.New("the acceptance suite failed; read the errors above")

	case len(unduly) > 0:
		p.printVerdict("INCONCLUSIVE with %s - %s", cli, counts)

		return fmt.Errorf("skipped, but should have run: %s", strings.Join(unduly, ", "))

	case suiteExit != wantExit:
		p.printVerdict("INCONCLUSIVE with %s - %s; the suite ended with exit status %q, not %s", cli, counts, suiteExit, wantExit)

		return errors.New("the acceptance suite did not end as its results say it should")

	case supported:
		p.printVerdict("the suite PASSES with %s - %s", cli, counts)

	case !slices.Contains(failed, writeOnlyTest):
		p.printVerdict("UNEXPECTED with %s, which should lack write-only attributes - %s", cli, counts)

		return fmt.Errorf("%s was not refused", writeOnlyTest)

	default:
		p.printVerdict("REFUSED AS EXPECTED with %s, which lacks write-only attributes - %s; refused: %s",
			cli, counts, strings.Join(failed, ", "))
	}

	return nil
}

// refusedWriteOnly reports whether a test failed only because the CLI has no
// write-only attributes.
func refusedWriteOnly(test testLog) bool {
	if strings.Contains(test.text, danglingError) || strings.Contains(test.text, checkError) {
		return false
	}

	return len(test.errors) > 0 && !slices.ContainsFunc(test.errors, func(failure spamError) bool {
		return !strings.HasPrefix(failure.text, writeOnlyError)
	})
}
