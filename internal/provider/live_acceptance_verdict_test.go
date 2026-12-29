package provider

import (
	"strings"
	"testing"
)

func TestLiveAcceptanceVerdict(t *testing.T) {
	t.Parallel()

	const (
		other    = "TestAccDomainResource"
		spam     = "TestAccSpamSettingsResource"
		reseller = "TestAccResellerUsersDataSource"

		spamPass = "--- PASS: " + spam + " (1s)\n"
		rest     = spamPass + "--- SKIP: " + reseller + " (0s)\n"
		pass     = "--- PASS: " + writeOnlyTest + " (1s)\n--- PASS: " + other + " (1s)\n" + rest
		conflict = "    Error: " + domainAddError + "\n    Taken (HTTP\n    409)\n--- FAIL: " + other + " (1s)\n"
		refused  = "    Error: " + writeOnlyError + "\n    Only supported in 1.11 and later.\n"
	)

	cases := map[string]struct {
		cli, log, want string
		wantErr        bool
		foreign        bool
	}{
		"passes":       {"Terraform v1.11.4", pass, "PASSES with Terraform v1.11.4 - 3 passed, 0 failed, 1 skipped, 0 did not finish; skipped: " + reseller, false, false},
		"next major":   {"OpenTofu v2.0.0", pass, "PASSES", false, false},
		"spam skipped": {"OpenTofu v1.13.0", strings.Replace(pass, "PASS: "+spam, "SKIP: "+spam, 1), "INCONCLUSIVE with OpenTofu v1.13.0", true, false},
		"live skipped": {"OpenTofu v1.13.0", strings.Replace(pass, "PASS", "SKIP", 1), "INCONCLUSIVE", true, false},
		"fails":        {"OpenTofu v1.13.0", strings.Replace(pass, "PASS", "FAIL", 1), "FAILS with OpenTofu v1.13.0", true, false},
		"cut short":    {"OpenTofu v1.13.0", "--- PASS: " + writeOnlyTest + " (1s)\npanic: x\n", "no result from: " + other, true, false},
		"no version":   {"OpenTofu", pass, "INCONCLUSIVE", true, false},

		"refused below the minimum":       {"OpenTofu v1.10.10", refused + strings.Replace(pass, "PASS", "FAIL", 1), "REFUSED AS EXPECTED with OpenTofu v1.10.10", false, false},
		"refused at the minimum":          {"OpenTofu v1.11.0", refused + strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},
		"not refused below the minimum":   {"OpenTofu v1.10.10", pass, "UNEXPECTED", true, false},
		"fails below for another reason":  {"OpenTofu v1.10.10", strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},
		"refused below and another error": {"OpenTofu v1.10.10", refused + "Error: other\n" + strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},

		"refused below and not destroyed": {"OpenTofu v1.10.10", refused + "    Error retrieving state, there may be\n    dangling resources: x\n" + strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},
		"refused below and a check":       {"OpenTofu v1.10.10", refused + "    Step 1/3 error: Check\n    failed: x\n" + strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},

		"refused below and spam skipped": {"OpenTofu v1.10.10", refused + strings.Replace(strings.Replace(pass, "PASS", "FAIL", 1), "PASS: "+spam, "SKIP: "+spam, 1), "INCONCLUSIVE", true, false},
		"refused below and spam failed":  {"OpenTofu v1.10.10", refused + strings.Replace(strings.Replace(pass, "PASS", "FAIL", 1), spamPass, "    Error: Error applying spam settings\n--- FAIL: "+spam+" (1s)\n", 1), "FAILS", true, false},

		"someone else's domain":    {"OpenTofu v1.13.0", conflict, "INCONCLUSIVE", true, true},
		"added without an answer":  {"OpenTofu v1.13.0", "    Error: " + domainAddError + "\n    Client.Timeout exceeded\n--- FAIL: " + writeOnlyTest + " (1s)\n" + conflict + rest, "FAILS", true, false},
		"added but not read back":  {"OpenTofu v1.13.0", "    Error: Error reading domain after create\n--- FAIL: " + writeOnlyTest + " (1s)\n" + conflict + rest, "FAILS", true, false},
		"the suite's own leftover": {"OpenTofu v1.13.0", "Error running post-test destroy, there may be\n    dangling resources\n--- FAIL: " + writeOnlyTest + " (1s)\n" + conflict + rest, "FAILS", true, false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, out := newFakeMXroute().probe(t)

			err := p.acceptanceVerdict(tc.log, tc.cli, exitOf(tc.log), []string{writeOnlyTest, other, spam, reseller})
			if (err != nil) != tc.wantErr {
				t.Errorf("error = %v, want one: %v", err, tc.wantErr)
			}

			assertOutput(t, out, "VERDICT: ", tc.want)

			if p.foreign[p.cfg.domain] != tc.foreign {
				t.Errorf("the domain is taken for someone else's: %v, want %v", !tc.foreign, tc.foreign)
			}
		})
	}
}

// exitOf is the exit status the test framework gives a suite with this log.
func exitOf(log string) string {
	if strings.Contains(log, "panic: ") {
		return "2"
	}

	if strings.Contains(log, "--- FAIL") {
		return "1"
	}

	return "0"
}

// TestLiveAcceptanceVerdict_exit covers a log that reads well from a suite that
// did not end well.
func TestLiveAcceptanceVerdict_exit(t *testing.T) {
	t.Parallel()

	const (
		pass    = "--- PASS: " + writeOnlyTest + " (1s)\n"
		refused = "    Error: " + writeOnlyError + "\n--- FAIL: " + writeOnlyTest + " (1s)\n"
	)

	tests := []string{writeOnlyTest}

	cases := map[string]struct {
		cli, log, exit string
		tests          []string
		want           string
	}{
		"passes":            {"OpenTofu v1.12.0", pass, "0", tests, "PASSES"},
		"panics at the end": {"OpenTofu v1.12.0", pass + "panic: x\n", "2", tests, "INCONCLUSIVE"},
		"docker fails":      {"OpenTofu v1.12.0", pass, "125", tests, "INCONCLUSIVE"},
		"no status":         {"OpenTofu v1.12.0", pass, "", tests, "INCONCLUSIVE"},
		"refused":           {"OpenTofu v1.10.0", refused, "1", tests, "REFUSED AS EXPECTED"},
		"refused, panics":   {"OpenTofu v1.10.0", refused + "panic: x\n", "2", tests, "INCONCLUSIVE"},
		"refused, status 0": {"OpenTofu v1.10.0", refused, "0", tests, "INCONCLUSIVE"},
		"no tests":          {"OpenTofu v1.12.0", "PASS\n", "0", nil, "INCONCLUSIVE"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, out := newFakeMXroute().probe(t)

			err := p.acceptanceVerdict(tc.log, tc.cli, tc.exit, tc.tests)
			if (err != nil) != (tc.want == "INCONCLUSIVE") {
				t.Errorf("error = %v with the verdict %s", err, tc.want)
			}

			assertOutput(t, out, tc.want)
		})
	}
}

func TestMaySkip(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{
		"TestAccResellerUserResource":         true,
		"TestAccDomainResource_unverified422": true,
		"TestAccDomainResource":               false,
		"TestAccEmailResellerResource":        false,
		"XTestAccResellerUserResource":        false,
	} {
		if got := maySkipRE.MatchString(name); got != want {
			t.Errorf("%s may be skipped: %v, want %v", name, got, want)
		}
	}
}
