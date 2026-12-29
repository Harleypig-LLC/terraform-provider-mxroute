package provider

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// These tests cover how bin/live-checks brackets a run with the ownership TXT
// records. The fake API refuses a domain whose record is not in the zone file,
// and runLiveScript fails when a run leaves the zone other than it found it.

func countPrefix(lines []string, prefix string) int {
	n := 0

	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}

	return n
}

func TestLiveScript_managesDNS(t *testing.T) {
	cases := map[string]struct {
		check, command string
		records        int
	}{
		"one name":        {"limit", "", 1},
		"cooldown":        {"cooldown", "", 5},
		"another command": {"limit", " $DIR/dns-wrapper  run dns ", 1},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args: []string{tc.check}, typed: fakeLiveDomain + "\n",
				env: map[string]string{liveDNSCommandEnv: tc.command},
			})

			if run.code != 0 || !strings.Contains(run.record, "cleanup: DNS confirmed") {
				t.Errorf("exit %d, want 0 and a confirmed cleanup:\n%s", run.code, run.record)
			}

			for _, verb := range []string{"create", "delete"} {
				if got := countPrefix(run.dns, "domains records-"+verb+" 42 "); got != tc.records {
					t.Errorf("%d calls of records-%s, want %d: %v", got, verb, tc.records, run.dns)
				}
			}

			want := []string{"guard", "dns-setup", tc.check, "dns-cleanup"}
			if got := run.modes(); !slices.Equal(got, want) {
				t.Errorf("ran %v, want %v", got, want)
			}

			// The record is published; the account's verification name is not.
			if strings.Contains(run.output, fakeLabel) {
				t.Errorf("a run that worked shows the verification name:\n%s", run.output)
			}

			if tc.check == "cooldown" && !strings.Contains(run.record, "removing the 5 added at once") {
				t.Errorf("the check did not add every name:\n%s", run.record)
			}
		})
	}
}

// TestLiveScript_dnsFailure covers a DNS command that is missing, refuses, or
// answers with junk. Nothing but the verification key may be asked of MXroute.
func TestLiveScript_dnsFailure(t *testing.T) {
	const byHand = "by hand: add " + fakeLabel + "." + fakeLiveDomain + ` TXT "domain-verified"`

	cases := map[string]struct {
		env  map[string]string
		want []string
	}{
		"missing":        {map[string]string{liveDNSCommandEnv: "no-such-command run"}, []string{"the command was not found", byHand}},
		"list fails":     {map[string]string{"DNS_FAIL": "list"}, []string{`failed at "list": exit status 1`, byHand}},
		"list is junk":   {map[string]string{"DNS_JUNK": "list"}, []string{`did not answer "list"`, byHand}},
		"records fail":   {map[string]string{"DNS_FAIL": "records-list"}, []string{`failed at "records-list"`, byHand}},
		"create fails":   {map[string]string{"DNS_FAIL": "records-create"}, []string{`failed at "records-create"`, byHand}},
		"records junk":   {map[string]string{"DNS_JUNK": "records-list"}, []string{`did not answer "records-list"`, byHand}},
		"setup breaks":   {map[string]string{"FAIL_MODE": "dns-setup"}, []string{"this run created no record"}},
		"setup no test":  {map[string]string{"SILENT_MODE": "dns-setup"}, []string{"dns-setup ended without its result line"}},
		"cleanup breaks": {map[string]string{"FAIL_MODE": "dns-cleanup", "DNS_FAIL": "list"}, []string{`failed at "list"`}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeMXroute()
			run := runLiveScript(t, scriptCase{
				args: []string{"limit", "--confirm", fakeLiveDomain}, noTerminal: true, env: tc.env, fake: fake,
			})

			if run.code != 1 {
				t.Errorf("exit %d, want 1:\n%s", run.code, run.output)
			}

			for _, want := range tc.want {
				if !strings.Contains(run.output, want) {
					t.Errorf("output lacks %q:\n%s", want, run.output)
				}
			}

			if strings.Contains(run.output, "no-such-command") {
				t.Errorf("output names the DNS command:\n%s", run.output)
			}

			for _, request := range fake.requests {
				if request != "GET "+verificationKeyPath {
					t.Errorf("sent %s after the DNS setup failed", request)
				}
			}
		})
	}
}

// TestLiveScript_dnsCreatedUnseen covers a record that was created although
// the command failed or gave no ID. It is reported by name and not touched.
func TestLiveScript_dnsCreatedUnseen(t *testing.T) {
	for _, how := range []string{"DNS_LOST", "DNS_JUNK"} {
		t.Run(how, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args: []string{"limit"}, typed: fakeLiveDomain + "\n", env: map[string]string{how: "records-create"},
				zoneLeft: fmt.Sprintf("101 %s.e2e-unit domain-verified\n", fakeLabel),
			})

			want := "by hand: check " + fakeLabel + "." + fakeLiveDomain + " TXT (ID unknown"
			if run.code != 1 || !strings.Contains(run.record, want) ||
				!strings.Contains(run.record, "DNS CLEANUP NOT CONFIRMED in the zone harleydev.com") {
				t.Errorf("exit %d, want 1, a cleanup not confirmed and %q:\n%s", run.code, want, run.record)
			}

			if countPrefix(run.dns, "domains records-delete") > 0 {
				t.Errorf("a record with an unknown ID was removed: %v", run.dns)
			}
		})
	}
}

// TestLiveScript_dnsNotRemoved covers removals that fail, or claim to work.
func TestLiveScript_dnsNotRemoved(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"fails":             {"DNS_FAIL": "records-delete"},
		"has no effect":     {"DNS_KEEP": "1"},
		"mode does not run": {"SILENT_MODE": "dns-cleanup"},
		"mode crashes":      {"FAIL_MODE": "dns-cleanup"},
	} {
		t.Run(name, func(t *testing.T) {
			run := runLiveScript(t, scriptCase{
				args: []string{"limit"}, typed: fakeLiveDomain + "\n", env: env,
				zoneLeft: fmt.Sprintf("101 %s.e2e-unit domain-verified\n", fakeLabel),
			})

			if run.code != 1 || strings.Contains(run.record, "DNS confirmed") ||
				!strings.Contains(run.record, "live-checks: DNS CLEANUP NOT CONFIRMED") {
				t.Errorf("exit %d, want 1 and an unconfirmed DNS cleanup:\n%s", run.code, run.record)
			}

			if want := fakeLabel + "." + fakeLiveDomain + " TXT (ID 101)"; !strings.HasPrefix(name, "mode") && !strings.Contains(run.record, want) {
				t.Errorf("the record lacks %q:\n%s", want, run.record)
			}
		})
	}
}

// TestLiveScript_dnsOtherID covers a create that answers with the ID of a
// record that was there before. runLiveScript checks that it is still there.
func TestLiveScript_dnsOtherID(t *testing.T) {
	run := runLiveScript(t, scriptCase{
		args: []string{"limit"}, typed: fakeLiveDomain + "\n", env: map[string]string{"DNS_ID": "2"},
		zoneLeft: fmt.Sprintf("101 %s.e2e-unit domain-verified\n", fakeLabel),
	})

	if run.code != 1 || !strings.Contains(run.record, "DNS CLEANUP NOT CONFIRMED") || countPrefix(run.dns, "domains records-delete") > 0 {
		t.Errorf("exit %d, DNS calls %v; want 1, an unconfirmed cleanup and no removal:\n%s", run.code, run.dns, run.record)
	}
}

// TestLiveScript_dnsNotOurs covers a name that already has its record.
func TestLiveScript_dnsNotOurs(t *testing.T) {
	run := runLiveScript(t, scriptCase{
		args: []string{"cooldown"}, typed: fakeLiveDomain + "\n",
		zone: fmt.Sprintf("50 %s.cd3.e2e-unit domain-verified\n", fakeLabel),
	})

	if want := "cd3." + fakeLiveDomain + " already has an ownership record"; run.code != 1 || !strings.Contains(run.record, want) {
		t.Errorf("exit %d, want 1 and %q:\n%s", run.code, want, run.record)
	}

	if strings.Contains(run.record, "by hand") {
		t.Errorf("the record asks for one that exists:\n%s", run.record)
	}

	if countPrefix(run.dns, "domains records-create")+countPrefix(run.dns, "domains records-delete") > 0 {
		t.Errorf("the zone was changed: %v", run.dns)
	}
}

func TestLiveScript_noDNS(t *testing.T) {
	run := runLiveScript(t, scriptCase{args: []string{"--no-dns", "limit"}, typed: fakeLiveDomain + "\n"})

	if want := []string{"guard", "limit"}; run.code != 0 || !slices.Equal(run.modes(), want) || len(run.dns) > 0 {
		t.Errorf("exit %d, ran %v, DNS calls %v; want exit 0, %v and none:\n%s", run.code, run.modes(), run.dns, want, run.output)
	}
}

// TestLiveScript_confirmOption covers a run in a session without a terminal.
func TestLiveScript_confirmOption(t *testing.T) {
	for _, noTerminal := range []bool{true, false} {
		t.Run(fmt.Sprintf("no terminal: %v", noTerminal), func(t *testing.T) {
			run := runLiveScript(t, scriptCase{args: []string{"--confirm", fakeLiveDomain, "all"}, noTerminal: noTerminal})

			if run.code != 0 || strings.Count(run.record, "\nVERDICT: ") != 4 || strings.Contains(run.terminal, "Type the test domain") {
				t.Errorf("exit %d, want 0, four verdicts and no question:\n%s\n%s", run.code, run.output, run.terminal)
			}
		})
	}
}

// TestLiveScript_proposesName covers a run without MXROUTE_TEST_DOMAIN.
func TestLiveScript_proposesName(t *testing.T) {
	proposed := map[string]bool{}

	for range 2 {
		run := runLiveScript(t, scriptCase{
			args: []string{"limit"}, typeProposed: true, env: map[string]string{"MXROUTE_TEST_DOMAIN": ""},
		})

		match := regexp.MustCompile(`live check: limit \((e2e-[0-9a-f]{8}\.harleydev\.com)\)`).FindStringSubmatch(run.record)
		if run.code != 0 || match == nil {
			t.Fatalf("exit %d, want 0 and a check of a proposed name:\n%s\n%s", run.code, run.output, run.terminal)
		}

		proposed[match[1]] = true
	}

	if len(proposed) != 2 {
		t.Errorf("two runs were offered the same name: %v", proposed)
	}
}

// TestLiveScript_endDNS covers the signals of a closed terminal and a stopped
// session, which no key sends.
func TestLiveScript_endDNS(t *testing.T) {
	for _, signal := range []string{"TERM", "HUP"} {
		for call, created := range map[string]int{"records-create 2": 2, "records-delete 1": 5} {
			t.Run(call+", "+signal, func(t *testing.T) {
				run := runLiveScript(t, scriptCase{
					args: []string{"cooldown"}, typed: fakeLiveDomain + "\n",
					env: map[string]string{"DNS_KEY": signal + " " + call},
				})

				if deleted := countPrefix(run.dns, "domains records-delete"); run.code != 1 || deleted != created ||
					!strings.Contains(run.output, "cleanup: DNS confirmed") {
					t.Errorf("exit %d, removed %d; want 1, %d removed and a confirmed cleanup:\n%s", run.code, deleted, created, run.output)
				}
			})
		}
	}
}

// TestLiveScript_interruptDNS presses a key during each phase of the DNS work.
func TestLiveScript_interruptDNS(t *testing.T) {
	for signal, key := range map[string]string{"INT": "\x03", "QUIT": "\x1c"} {
		cases := map[string]struct {
			dnsKey  string
			lookup  int32
			created int
			checked bool
		}{
			"create": {signal + " records-create 2", 0, 2, false},
			"wait":   {"", 1, 5, false},
			"delete": {signal + " records-delete 1", 0, 5, true},
		}

		for name, tc := range cases {
			t.Run(name+", "+signal, func(t *testing.T) {
				fake, started := interruptOn(key, "lookup", tc.lookup)
				run := runLiveScript(t, scriptCase{
					args: []string{"cooldown"}, typed: fakeLiveDomain + "\n", fake: fake, started: started,
					env: map[string]string{"DNS_KEY": tc.dnsKey},
				})

				if _, end, _ := strings.Cut(run.output, "cleanup: DNS confirmed"); run.code != 1 || !strings.Contains(end, "The record is in") {
					t.Errorf("exit %d, want 1 and a cleanup the script waited for:\n%s", run.code, run.output)
				}

				created, deleted := countPrefix(run.dns, "domains records-create"), countPrefix(run.dns, "domains records-delete")
				if created != tc.created || deleted != tc.created {
					t.Errorf("%d created and %d removed, want %d of both", created, deleted, tc.created)
				}

				if checked := slices.Contains(run.modes(), "cooldown"); checked != tc.checked {
					t.Errorf("the check ran: %v, want %v", checked, tc.checked)
				}
			})
		}

		// A key in the middle of a check still has the records removed.
		t.Run("check, "+signal, func(t *testing.T) {
			fake, started := interruptOn(key, http.MethodPatch, 1)
			run := runLiveScript(t, scriptCase{args: []string{"limit"}, typed: fakeLiveDomain + "\n", fake: fake, started: started})

			if run.code != 1 || countPrefix(run.dns, "domains records-delete 42 101") != 1 {
				t.Errorf("exit %d, DNS calls %v; want 1 and the record removed", run.code, run.dns)
			}
		})

		for _, starting := range []string{"dns-setup", "dns-setup.log", "dns-cleanup", "dns-cleanup.log"} {
			t.Run(starting+" starts, "+signal, func(t *testing.T) {
				run := runLiveScript(t, scriptCase{
					args: []string{"limit"}, typed: fakeLiveDomain + "\n",
					env: map[string]string{interruptStartEnv: signal + " " + starting},
				})

				if run.code != 1 || !strings.Contains(run.output, "cleanup: DNS confirmed") {
					t.Errorf("exit %d, want 1 and a confirmed DNS cleanup:\n%s", run.code, run.output)
				}
			})
		}
	}
}
