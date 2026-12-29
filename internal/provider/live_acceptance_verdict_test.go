package provider

import (
	"strings"
	"testing"
)

func TestLiveAcceptanceVerdict(t *testing.T) {
	t.Parallel()

	const (
		other = "TestAccDomainResource"

		pass     = "--- PASS: " + writeOnlyTest + " (1s)\n--- PASS: " + other + " (1s)\n"
		conflict = "    Error: " + domainAddError + "\n    Taken (HTTP\n    409)\n--- FAIL: " + other + " (1s)\n"
		refused  = "    Error: " + writeOnlyError + "\n    Only supported in 1.11 and later.\n"
	)

	cases := map[string]struct {
		cli, log, want string
		wantErr        bool
		foreign        bool
	}{
		"passes":       {"Terraform v1.11.4", pass, "PASSES with Terraform v1.11.4 - 2 passed, 0 failed", false, false},
		"next major":   {"OpenTofu v2.0.0", pass, "PASSES", false, false},
		"names a skip": {"OpenTofu v1.13.0", strings.Replace(pass, "PASS: "+other, "SKIP: "+other, 1), "1 skipped, 0 did not finish; skipped: " + other, false, false},
		"live skipped": {"OpenTofu v1.13.0", strings.Replace(pass, "PASS", "SKIP", 1), "INCONCLUSIVE", true, false},
		"fails":        {"OpenTofu v1.13.0", strings.Replace(pass, "PASS", "FAIL", 1), "FAILS with OpenTofu v1.13.0", true, false},
		"cut short":    {"OpenTofu v1.13.0", "--- PASS: " + writeOnlyTest + " (1s)\npanic: x\n", "no result from: " + other, true, false},
		"no version":   {"OpenTofu", pass, "INCONCLUSIVE", true, false},

		"refused below the minimum":       {"OpenTofu v1.10.10", refused + strings.Replace(pass, "PASS", "FAIL", 1), "REFUSED AS EXPECTED with OpenTofu v1.10.10", false, false},
		"refused at the minimum":          {"OpenTofu v1.11.0", refused + strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},
		"not refused below the minimum":   {"OpenTofu v1.10.10", pass, "UNEXPECTED", true, false},
		"fails below for another reason":  {"OpenTofu v1.10.10", strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},
		"refused below and another error": {"OpenTofu v1.10.10", refused + "Error: other\n" + strings.Replace(pass, "PASS", "FAIL", 1), "FAILS", true, false},

		"someone else's domain":    {"OpenTofu v1.13.0", conflict, "INCONCLUSIVE", true, true},
		"the suite's own leftover": {"OpenTofu v1.13.0", "Error running post-test destroy, there may be\n    dangling resources\n--- FAIL: " + writeOnlyTest + " (1s)\n" + conflict, "FAILS", true, false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, out := newFakeMXroute().probe(t)

			err := p.acceptanceVerdict(tc.log, tc.cli, []string{writeOnlyTest, other})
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
