package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeDNSHost imitates the DNS command and the nameservers in this process.
type fakeDNSHost struct {
	zones   string
	records map[int64]string
	next    int64
	calls   []string

	// twice has every create make a second record, as a retried one may.
	twice bool

	// serves reports whether a nameserver serves a name at the nth question.
	serves func(server, name string, nth int) bool
	asked  int
}

func (f *fakeDNSHost) command(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))

	switch args[1] {
	case "list":
		return []byte(f.zones), nil

	case "records-list":
		var list []listedRecord
		for id, name := range f.records {
			list = append(list, listedRecord{ID: id, Name: name})
		}

		return json.Marshal(list)

	case "records-create":
		for range map[bool]int{false: 1, true: 2}[f.twice] {
			f.next++
			f.records[f.next] = args[slices.Index(args, "--name")+1]
		}

		return fmt.Appendf(nil, `[{"id":%d}]`, f.next), nil

	default:
		id, err := strconv.ParseInt(args[3], 10, 64)
		delete(f.records, id)

		return nil, err
	}
}

func (f *fakeDNSHost) probe(t *testing.T) (*liveProbe, *fakeMXroute, *bytes.Buffer) {
	t.Helper()

	f.next = 100

	if f.records == nil {
		f.records = map[int64]string{1: "*"}
	}

	if f.zones == "" {
		f.zones = `[{"id":7,"domain":"dev.com"},{"id":8,"domain":"com"},{"id":42,"domain":"harleydev.com"}]`
	}

	api := newFakeMXroute()
	p, out := api.probe(t)
	p.dir = t.TempDir()

	p.dns = liveDNS{
		command:     f.command,
		nameservers: func(context.Context, string) ([]string, error) { return []string{"ns1.test:53", "ns2.test:53"}, nil },
		txt: func(_ context.Context, server, name string) ([]string, error) {
			f.asked++

			if f.serves != nil && !f.serves(server, name, f.asked) {
				return nil, errors.New("no such host: " + name)
			}

			return []string{"other", "domain-verified"}, nil
		},
	}

	return p, api, out
}

func TestSetupDNS(t *testing.T) {
	t.Parallel()

	host := &fakeDNSHost{}
	p, _, out := host.probe(t)

	if err := p.setupDNS(t.Context(), p.checkedNames("spam cooldown")); err != nil {
		t.Fatal(err)
	}

	// The longest zone that holds the name is the one to use, and the names are
	// relative to it.
	want := "domains records-create 42 --type TXT --name " + fakeLabel + ".cd4.e2e-unit --target domain-verified --ttl_sec 300 --json"
	if !slices.Contains(host.calls, want) || len(host.records) != 6 {
		t.Errorf("calls %q, records %v; want 5 creates and %q", host.calls, host.records, want)
	}

	assertOutput(t, out, "dns: created TXT record 105, the ownership record of cd4."+fakeLiveDomain, "dns: ready")

	if err := p.cleanupDNS(); err != nil || len(host.records) != 1 {
		t.Errorf("cleanup: error %v, records left %v", err, host.records)
	}
}

func TestCheckedNames(t *testing.T) {
	t.Parallel()

	p, _, _ := new(fakeDNSHost).probe(t)

	for checks, want := range map[string]int{"limit": 1, "spam limit password cooldown": 5} {
		if got := p.checkedNames(checks); len(got) != want || got[0] != fakeLiveDomain {
			t.Errorf("%s: names = %v, want %d", checks, got, want)
		}
	}
}

// TestAwaitRecords covers a nameserver that lags behind the others, and one
// that never answers.
func TestAwaitRecords(t *testing.T) {
	t.Parallel()

	t.Run("one lags", func(t *testing.T) {
		t.Parallel()

		host := &fakeDNSHost{serves: func(server, _ string, nth int) bool { return server == "ns1.test:53" || nth > 6 }}
		p, api, _ := host.probe(t)
		start := api.now

		if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err != nil {
			t.Fatal(err)
		}

		// Questions 2, 4 and 6 go unanswered.
		if waited, want := api.now.Sub(start), dnsFirstLook+3*dnsInterval; host.asked != 8 || waited != want {
			t.Errorf("asked %d times over %s, want 8 over %s", host.asked, waited, want)
		}
	})

	t.Run("never", func(t *testing.T) {
		t.Parallel()

		host := &fakeDNSHost{serves: func(server, name string, _ int) bool {
			return server == "ns1.test:53" || !strings.Contains(name, "cd2")
		}}
		p, _, out := host.probe(t)

		err := p.setupDNS(t.Context(), p.cooldownNames())
		if err == nil || !strings.Contains(err.Error(), "ns2.test:53 did not serve the ownership record of cd2."+fakeLiveDomain) {
			t.Errorf("error = %v, want one naming the server and the domain", err)
		}

		if strings.Contains(out.String()+fmt.Sprint(err), fakeLabel) || strings.Contains(out.String(), "dns: ready") {
			t.Errorf("output shows the verification name, or says ready:\n%s", out)
		}
	})
}

func TestSetupDNS_refuses(t *testing.T) {
	t.Parallel()

	key := func(kind, name, value string) string {
		return fmt.Sprintf(`{"success":true,"data":{"record":{"type":%q,"name":%q,"value":%q}}}`, kind, name, value)
	}

	cases := map[string]struct {
		key, zones, want string
	}{
		"failed key":      {`{"success":false,"error":{"code":"X"}}`, "", "reading the verification key: HTTP 200 X"},
		"empty key":       {`{"success":true,"data":{}}`, "", "no usable TXT record"},
		"other type":      {key("CNAME", fakeLabel, "domain-verified"), "", "no usable TXT record"},
		"option as name":  {key("TXT", "--raw-body", "domain-verified"), "", "no usable TXT record"},
		"dots in name":    {key("TXT", "a.b", "domain-verified"), "", "no usable TXT record"},
		"option as value": {key("TXT", fakeLabel, "--help"), "", "no usable TXT record"},
		"no zone":         {"", `[{"id":8,"domain":"example.org"},{"id":9,"domain":"leydev.com"}]`, "no zone for " + fakeLiveDomain},
		"other JSON":      {"", `[{"errors":"x"}]`, "no zone for " + fakeLiveDomain},
		"object":          {"", `{"id":42}`, "expected JSON"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := &fakeDNSHost{zones: tc.zones}
			p, api, _ := host.probe(t)

			if tc.key != "" {
				api.verificationKey = tc.key
			}

			err := p.setupDNS(t.Context(), []string{fakeLiveDomain})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}

			if len(host.records) != 1 {
				t.Errorf("created %v", host.records)
			}
		})
	}
}

// TestSetupDNS_bareKey covers a verification key outside the usual envelope,
// which the spec's wording allows for.
func TestSetupDNS_bareKey(t *testing.T) {
	t.Parallel()

	p, api, _ := new(fakeDNSHost).probe(t)
	api.verificationKey = `{"record":{"type":"TXT","name":"` + fakeLabel + `","value":"domain-verified"}}`

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err != nil {
		t.Error(err)
	}
}

// TestCleanupDNS_second covers a retried create that made two records. The one
// with an unknown ID stays, and is reported.
func TestCleanupDNS_second(t *testing.T) {
	t.Parallel()

	host := &fakeDNSHost{twice: true}
	p, _, out := host.probe(t)

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err != nil {
		t.Fatal(err)
	}

	err := p.cleanupDNS()
	if err == nil || !strings.Contains(err.Error(), "NOT CONFIRMED") || !strings.Contains(err.Error(), "ID unknown") {
		t.Errorf("error = %v, want the second record reported", err)
	}

	if _, first := host.records[101]; !first || len(host.records) != 2 {
		t.Errorf("records = %v, want the first of the two left", host.records)
	}

	if n := strings.Count(out.String(), "dns: removed"); n != 1 {
		t.Errorf("removed %d times, want once:\n%s", n, out)
	}
}

func TestCleanupDNS_unreadable(t *testing.T) {
	t.Parallel()

	p, _, _ := new(fakeDNSHost).probe(t)

	if err := os.WriteFile(filepath.Join(p.dir, liveRecordsFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.cleanupDNS(); err == nil || !strings.Contains(err.Error(), "NOT CONFIRMED") {
		t.Errorf("error = %v, want one saying the cleanup is not confirmed", err)
	}
}

// TestExecDNSCommand_hidesOutput covers the errors of the real runner.
func TestExecDNSCommand_hidesOutput(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}

	file := filepath.Join(t.TempDir(), "private-name")
	if err := os.WriteFile(file, []byte("echo private-output >&2; exit 3"), 0o600); err != nil {
		t.Fatal(err)
	}

	for command, want := range map[string]string{
		"sh " + file:               "exit status 3",
		file + "-missing":          "not found",
		"private-name-not-there x": "not found",
		file:                       "could not be run",
	} {
		_, err := execDNSCommand(command)(t.Context(), "domains", "list")
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: error = %v, want %q and neither the command nor its output", command, err, want)
		}
	}
}

// TestLookupTXT asks a nameserver on the loopback interface, which answers one
// name with a TXT record and any other as a wildcard CNAME would.
func TestLookupTXT(t *testing.T) {
	t.Parallel()

	server, err := new(net.ListenConfig).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})

	t.Cleanup(func() {
		_ = server.Close()
		<-done
	})

	go func() {
		defer close(done)

		buffer := make([]byte, 1500)

		for {
			n, from, err := server.ReadFrom(buffer)
			if err != nil {
				return
			}

			_, _ = server.WriteTo(answerTXT(buffer[:n]), from)
		}
	}()

	for name, want := range map[string][]string{"right.example.org": {"domain-verified"}, "wrong.example.org": nil} {
		got, err := lookupTXT(t.Context(), server.LocalAddr().String(), name)
		if !slices.Equal(got, want) {
			t.Errorf("%s: values = %q (error %v), want %q", name, got, err, want)
		}
	}
}

// answerTXT builds the answer to a DNS query.
func answerTXT(query []byte) []byte {
	const header = 12

	end := header + bytes.IndexByte(query[header:], 0) + 5 // the root label, type and class

	answer := slices.Clone(query[:2])
	answer = append(answer, 0x84, 0, 0, 1, 0, 1, 0, 0, 0, 0) // an authoritative answer with one record
	answer = append(answer, query[header:end]...)

	kind, data := byte(16), append([]byte{15}, "domain-verified"...) // TXT
	if !bytes.Contains(query, []byte("right")) {
		kind, data = 5, []byte{1, 'x', 0} // CNAME
	}

	// #nosec G115 -- the data is one of the two short values above.
	answer = append(answer, 0xc0, header, 0, kind, 0, 1, 0, 0, 0, 60, 0, byte(len(data)))

	return append(answer, data...)
}
