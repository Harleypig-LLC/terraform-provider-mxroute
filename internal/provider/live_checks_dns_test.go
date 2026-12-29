package provider

import (
	"bytes"
	"cmp"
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
	"time"
)

// fakeDNSHost imitates the DNS command and the nameservers in this process.
type fakeDNSHost struct {
	zones   string
	records map[int64]string
	next    int64
	calls   []string

	// targets replaces the value a record is listed with.
	targets map[int64]string

	// answer, if set, may replace what a call returns. It gets the subcommand.
	answer func(verb string, out []byte) ([]byte, error)

	// fullNames lists names in full, as some DNS commands may.
	fullNames bool

	// twice has every create make a second record, as a retried one may.
	twice bool

	// serves reports whether a nameserver serves a name at the nth question.
	serves func(server, name string, nth int) bool
	asked  int
}

func (f *fakeDNSHost) command(ctx context.Context, args ...string) ([]byte, error) {
	out, err := f.run(ctx, args...)
	if err == nil && f.answer != nil {
		return f.answer(args[1], out)
	}

	return out, err
}

func (f *fakeDNSHost) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))

	switch args[1] {
	case "list":
		return []byte(f.zones), nil

	case "records-list":
		var list []listedRecord
		for id, name := range f.records {
			record := listedRecord{ID: id, Type: "TXT", Target: cmp.Or(f.targets[id], "domain-verified")}
			if id <= 100 {
				record.Type, record.Target = "CNAME", "elsewhere.example"
			}

			if f.fullNames {
				name = strings.ToUpper(name) + ".harleydev.com."
			}

			record.Name = &name
			list = append(list, record)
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
		"no name":         {key("TXT", "", "domain-verified"), "", "no usable TXT record"},
		"wildcard name":   {key("TXT", "*", "domain-verified"), "", "no usable TXT record"},
		"space in name":   {key("TXT", "a b", "domain-verified"), "", "no usable TXT record"},
		"no value":        {key("TXT", fakeLabel, ""), "", "no usable TXT record"},
		"space in value":  {key("TXT", fakeLabel, "a b"), "", "no usable TXT record"},
		"shell in value":  {key("TXT", fakeLabel, "a;b$(c)"), "", "no usable TXT record"},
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
	if err == nil || !strings.Contains(err.Error(), "NOT CONFIRMED") || !strings.Contains(out.String(), "ID unknown") {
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

// TestCleanupDNS_oddAnswers covers creates and listings that make no sense.
// None may end in a confirmed cleanup, or cost a record of someone else.
func TestCleanupDNS_oddAnswers(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ create, list string }{
		"another record's ID": {create: `[{"id":1}]`},
		"two records":         {create: `[{"id":101},{"id":1}]`},
		"ID 0":                {create: `[{"id":0}]`},
		"negative ID":         {create: `[{"id":-1}]`},
		"empty list":          {list: `[]`},
		"list without IDs":    {list: `[{"type":"A","name":"x"}]`},
		"list without names":  {list: `[{"id":1,"type":"A"}]`},
		"list without types":  {list: `[{"id":1,"name":"x"}]`},
		"failed list":         {list: "fail"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := &fakeDNSHost{}
			p, _, out := host.probe(t)
			created := false

			host.answer = func(verb string, answer []byte) ([]byte, error) {
				switch {
				case verb == "records-create":
					created = true

					return []byte(cmp.Or(tc.create, string(answer))), nil

				case verb == "records-list" && created && tc.list == "fail":
					return nil, errors.New("refused")

				case verb == "records-list" && created:
					return []byte(cmp.Or(tc.list, string(answer))), nil
				}

				return answer, nil
			}

			if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); (err == nil) != (tc.create == "") {
				t.Errorf("setup error = %v", err)
			}

			err := p.cleanupDNS()
			if err == nil || !strings.Contains(err.Error(), "NOT CONFIRMED") {
				t.Errorf("error = %v, want one saying the cleanup is not confirmed", err)
			}

			if host.records[1] == "" || len(host.records) != 2 {
				t.Errorf("records = %v, want both left", host.records)
			}

			assertOutput(t, out, "by hand: check "+fakeLabel+"."+fakeLiveDomain)
		})
	}
}

// TestCleanupDNS_provesOwnership covers an ID that now belongs to a record
// with another value or name: it is left alone, and reported.
func TestCleanupDNS_provesOwnership(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*fakeDNSHost){
		"value": func(h *fakeDNSHost) { h.targets = map[int64]string{101: "v=spf1 -all"} },
		"name":  func(h *fakeDNSHost) { h.records[101] = "mail" },
		"type": func(h *fakeDNSHost) {
			h.answer = func(_ string, out []byte) ([]byte, error) {
				return bytes.ReplaceAll(out, []byte("TXT"), []byte("A")), nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := &fakeDNSHost{}
			p, _, out := host.probe(t)

			if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err != nil {
				t.Fatal(err)
			}

			change(host)

			if err := p.cleanupDNS(); err == nil || host.records[101] == "" {
				t.Errorf("error %v, records %v; want an error and the record left", err, host.records)
			}

			assertOutput(t, out, "record 101 is not the one this run created")
		})
	}
}

// TestCleanupDNS_lateRecord covers a create that fails, but whose record shows
// up a little later.
func TestCleanupDNS_lateRecord(t *testing.T) {
	t.Parallel()

	host := &fakeDNSHost{}
	p, api, _ := host.probe(t)
	due := api.now.Add(20 * time.Second)

	host.answer = func(verb string, out []byte) ([]byte, error) {
		if verb == "records-create" {
			delete(host.records, 101)

			return nil, errors.New("no answer")
		}

		return out, nil
	}

	list := p.dns.command
	p.dns.command = func(ctx context.Context, args ...string) ([]byte, error) {
		if !api.now.Before(due) {
			host.records[101] = fakeLabel + ".e2e-unit"
		}

		return list(ctx, args...)
	}

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err == nil {
		t.Error("the setup accepted a failed create")
	}

	if err := p.cleanupDNS(); err == nil {
		t.Error("the cleanup was confirmed before the late record appeared")
	}
}

// TestCleanupDNS_triesOn covers removals that fail: at first only, and for one
// record of several.
func TestCleanupDNS_triesOn(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		failures  int // of the removals of record 101
		confirmed bool
		left      int
	}{
		"at first": {3, true, 1},
		"always":   {100, false, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := &fakeDNSHost{}
			p, _, _ := host.probe(t)

			if err := p.setupDNS(t.Context(), p.cooldownNames()); err != nil {
				t.Fatal(err)
			}

			failed := 0
			p.dns.command = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[1] == "records-delete" && args[3] == "101" && failed < tc.failures {
					failed++

					return nil, errors.New("refused")
				}

				return host.command(ctx, args...)
			}

			if err := p.cleanupDNS(); (err == nil) != tc.confirmed || len(host.records) != tc.left {
				t.Errorf("error %v, records left %v; want confirmed: %v, and %d left", err, host.records, tc.confirmed, tc.left)
			}
		})
	}
}

// TestDNS_fullNames covers a DNS command that lists names in full, in another
// letter case.
func TestDNS_fullNames(t *testing.T) {
	t.Parallel()

	host := &fakeDNSHost{fullNames: true}
	p, _, _ := host.probe(t)

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err != nil {
		t.Fatal(err)
	}

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); !errors.Is(err, errRecordExists) {
		t.Errorf("error = %v, want the existing record found", err)
	}

	if err := p.cleanupDNS(); err != nil || len(host.records) != 1 {
		t.Errorf("error %v, records left %v", err, host.records)
	}
}

// TestDNS_masksVerificationName covers the places the name can come from.
func TestDNS_masksVerificationName(t *testing.T) {
	t.Parallel()

	const odd = "proof-of-ownership"

	host := &fakeDNSHost{}
	p, api, out := host.probe(t)

	api.verificationKey = `{"success":false,"note":"` + fakeLabel + `"}`

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err == nil || strings.Contains(p.mask.apply(err.Error()), fakeLabel) {
		t.Errorf("error = %v, want one without the name", err)
	}

	api.verificationKey = `{"record":{"type":"TXT","name":"` + odd + `","value":"domain-verified"}}`

	if err := p.setupDNS(t.Context(), []string{fakeLiveDomain}); err != nil {
		t.Fatal(err)
	}

	p.printf("add it as %s, or %s", fakeLabel, odd)

	// The filter is another process, and learns the name from the run's files.
	var filtered bytes.Buffer

	env := liveEnv(map[string]string{
		liveDirEnv: p.dir, liveLogEnv: filepath.Join(p.dir, "log"), liveRecordEnv: filepath.Join(p.dir, "record"),
	})

	in := strings.NewReader("message: " + odd + " " + fakeLabel + "\nby hand: add " + odd + "." + fakeLiveDomain + "\n")
	if err := runLiveFilterLines(env, in, &filtered); err != nil {
		t.Fatal(err)
	}

	if want := "message: [verification name] [verification name]\nby hand: add " + odd + "." + fakeLiveDomain + "\n"; filtered.String() != want {
		t.Errorf("filtered to %q, want %q", filtered.String(), want)
	}

	if text := out.String(); strings.Contains(text, odd) || strings.Contains(text, fakeLabel) {
		t.Errorf("output shows the verification name:\n%s", text)
	}
}

// TestExecDNSCommand_stops covers a command that hangs, or whose child does,
// with that child about to do something late.
func TestExecDNSCommand_stops(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}

	for name, tc := range map[string]struct {
		script, want string
		limit        time.Duration
	}{
		"hangs":           {`(sleep 2; echo late > "$1") & sleep 60`, "no answer within", 300 * time.Millisecond},
		"child holds on":  {`(sleep 2; echo late > "$1") & echo '[]'`, "could not be run to its end", time.Minute},
		"output too long": {`head -c 17000000 /dev/zero; sleep 60`, "more than 16777216 bytes", 20 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			script, late := filepath.Join(dir, "script"), filepath.Join(dir, "late")

			if err := os.WriteFile(script, []byte(tc.script), 0o600); err != nil {
				t.Fatal(err)
			}

			start := time.Now()

			_, err := execDNSCommand("sh "+script+" "+late, tc.limit, 300*time.Millisecond)(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}

			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("took %s", took)
			}

			if name == "output too long" {
				return
			}

			time.Sleep(3*time.Second - time.Since(start))

			if _, err := os.Stat(late); err == nil {
				t.Error("the child went on after the command was given up")
			}
		})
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
		_, err := execDNSCommand(command, dnsCommandTimeout, dnsCommandGrace)(t.Context(), "domains", "list")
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
