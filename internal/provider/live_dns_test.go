package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file manages the ownership TXT records MXroute wants before it adds a
// domain (#92 - live-account checks). bin/live-checks creates them before the
// first check of a run and removes them after the last.

const (
	// liveDNSCommandEnv replaces defaultDNSCommand, arguments included.
	liveDNSCommandEnv = "LIVE_CHECKS_DNS_COMMAND"
	defaultDNSCommand = "linode-cli"

	// liveRecordsFile carries the records of a run from the setup to the
	// cleanup, which are separate processes.
	liveRecordsFile = "dns-records.json"

	verificationKeyPath = "/verification-key"

	dnsCommandTimeout = time.Minute
	dnsCommandGrace   = 5 * time.Second

	// A listing of a zone with thousands of records stays far below this.
	dnsOutputLimit = 16 << 20

	// The first question waits for longer than the zone usually needs. A
	// server asked too early may keep the wildcard's answer.
	dnsFirstLook = time.Minute
	dnsInterval  = 15 * time.Second
	dnsRounds    = 80
)

// liveDNS is what the records are managed and looked up with. Tests replace
// all of it.
type liveDNS struct {
	// command runs the DNS command and returns its stdout.
	command func(ctx context.Context, args ...string) ([]byte, error)

	// nameservers returns the addresses of the servers that are authoritative
	// for a zone, each with its port.
	nameservers func(ctx context.Context, zone string) ([]string, error)

	// txt asks one nameserver for the TXT values of a name.
	txt func(ctx context.Context, nameserver, name string) ([]string, error)
}

var (
	liveNameservers = lookupNameservers
	liveTXT         = lookupTXT
)

func lookupNameservers(ctx context.Context, zone string) ([]string, error) {
	records, err := net.DefaultResolver.LookupNS(ctx, zone+".")

	hosts := make([]string, 0, len(records))
	for _, record := range records {
		hosts = append(hosts, net.JoinHostPort(strings.TrimSuffix(record.Host, "."), "53"))
	}

	return hosts, err
}

// lookupTXT goes to the nameserver itself. A resolver in between would keep
// the wildcard's answer for a name that has no record yet.
func lookupTXT(ctx context.Context, nameserver, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, nameserver)
		},
	}

	return resolver.LookupTXT(ctx, name+".")
}

// cappedOutput keeps at most limit bytes, and calls stop on the first one more.
// It has no other method: a ReadFrom, such as an embedded bytes.Buffer brings,
// is what io.Copy would use instead of Write, past the limit.
type cappedOutput struct {
	kept  []byte
	limit int
	over  bool
	stop  func()
}

func (o *cappedOutput) Write(data []byte) (int, error) {
	if len(o.kept)+len(data) > o.limit {
		o.over = true
		o.stop()

		return 0, errors.New("too much output")
	}

	o.kept = append(o.kept, data...)

	return len(data), nil
}

// execDNSCommand returns the function that runs the DNS command, for at most
// limit. Its errors name neither the command nor its output: a record is made
// to be published, and the output may hold the token of the DNS account.
func execDNSCommand(command string, limit, grace time.Duration) func(ctx context.Context, args ...string) ([]byte, error) {
	words := strings.Fields(cmp.Or(strings.TrimSpace(command), defaultDNSCommand))

	return func(ctx context.Context, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()

		// #nosec G204 G702 -- the maintainer names the command; no shell reads it.
		cmd := exec.CommandContext(ctx, words[0], append(words[1:len(words):len(words)], args...)...)

		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			return strings.HasPrefix(entry, "MXROUTE_")
		})

		out := &cappedOutput{limit: dnsOutputLimit, stop: cancel}
		cmd.Stdout = out

		// A child that keeps the output open must not hold up the run.
		cmd.WaitDelay = grace

		detach(cmd)

		err := cmd.Run()

		if errors.Is(err, exec.ErrWaitDelay) {
			// That child could still create a record after the cleanup.
			_ = cmd.Cancel()
		}

		var exited *exec.ExitError

		switch {
		case err == nil:
			return out.kept, nil

		case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("the command was not found; install %s, or set %s", defaultDNSCommand, liveDNSCommandEnv)

		case out.over:
			return nil, fmt.Errorf("it answered with more than %d bytes", dnsOutputLimit)

		case ctx.Err() != nil:
			return nil, fmt.Errorf("no answer within %s", limit)

		case errors.As(err, &exited):
			return nil, fmt.Errorf("%s; run it by hand to see why, its output is not shown here", exited.ProcessState)

		default:
			return nil, errors.New("the command could not be run to its end")
		}
	}
}

// ownershipRecord is a TXT record a run needs. ID is 0 until the DNS command
// has confirmed that it created the record.
type ownershipRecord struct {
	Domain string `json:"domain"`
	Label  string `json:"label"` // goes in front of Domain
	Value  string `json:"value"`
	ID     int64  `json:"id"`
}

func (r *ownershipRecord) name() string { return r.Label + "." + r.Domain }

// runRecords is the content of liveRecordsFile.
type runRecords struct {
	Zone    dnsZone            `json:"zone"`
	Records []*ownershipRecord `json:"records"`
}

type dnsZone struct {
	ID     int64  `json:"id"`
	Domain string `json:"domain"`
}

// relative returns a name as the DNS host takes it for the zone.
func (z dnsZone) relative(name string) string {
	return strings.TrimSuffix(name, "."+z.Domain)
}

// lists reports whether a listing has a record called name. A DNS command may
// list names in full instead of relative to the zone.
func (z dnsZone) lists(listed []listedRecord, name string) bool {
	return slices.ContainsFunc(listed, func(l listedRecord) bool { return z.isNamed(l, name) })
}

func (z dnsZone) isNamed(l listedRecord, name string) bool {
	listed := strings.TrimSuffix(*l.Name, ".")

	return strings.EqualFold(listed, name) || strings.EqualFold(listed, z.relative(name))
}

// checkedNames returns the names the listed checks add to the account.
func (p *liveProbe) checkedNames(checks string) []string {
	if slices.Contains(strings.Fields(checks), "cooldown") {
		return p.cooldownNames()
	}

	return []string{p.cfg.domain}
}

func (p *liveProbe) setupDNS(ctx context.Context, names []string) error {
	label, value, err := p.verificationRecord(ctx)
	if err != nil {
		return err
	}

	run := &runRecords{}
	for _, name := range names {
		run.Records = append(run.Records, &ownershipRecord{Domain: name, Label: label, Value: value})
	}

	if err := p.createRecords(ctx, run); err != nil {
		if ctx.Err() == nil && !errors.Is(err, errRecordExists) {
			p.printf("To add the records by hand, create these, then run again with --no-dns:")

			for _, record := range run.Records {
				p.printByHand("add %s TXT %q", record.name(), record.Value)
			}
		}

		return err
	}

	if err := p.awaitRecords(ctx, run); err != nil {
		return err
	}

	p.printf("dns: ready")

	return nil
}

var (
	// These end up as arguments of the DNS command, so neither may start with
	// a dash.
	recordLabelRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)
	recordValueRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._=-]*$`)
)

// verificationRecord asks MXroute which record proves ownership.
func (p *liveProbe) verificationRecord(ctx context.Context) (label, value string, err error) {
	resp, err := p.do(ctx, http.MethodGet, verificationKeyPath, nil)
	if err != nil {
		return "", "", err
	}

	if !resp.ok() {
		return "", "", fmt.Errorf("reading the verification key: %s", resp)
	}

	var key VerificationKey

	if err := json.Unmarshal(resp.data, &key); err != nil || key.Record.Type != "TXT" ||
		!recordLabelRE.MatchString(key.Record.Name) || !recordValueRE.MatchString(key.Record.Value) {
		return "", "", errors.New("reading the verification key: the response holds no usable TXT record")
	}

	p.mask.addLabel(key.Record.Name)

	return key.Record.Name, key.Record.Value, nil
}

// byHandPrefix starts the only lines that show the verification name: those
// about a record the reader has to add or check.
const byHandPrefix = "by hand: "

func (p *liveProbe) printByHand(format string, args ...any) {
	_, _ = io.WriteString(p.out, p.mask.applyByHand(byHandPrefix+fmt.Sprintf(format, args...))+"\n")
}

// labelInUse returns the start of the ownership records' names if this run has
// created any, and "" otherwise.
func labelInUse(dir string) string {
	var run runRecords

	content, err := os.ReadFile(filepath.Join(dir, liveRecordsFile)) // #nosec G304 G703 -- the script's own work directory
	if err != nil || json.Unmarshal(content, &run) != nil || len(run.Records) == 0 {
		return ""
	}

	return run.Records[0].Label
}

// dnsCall runs one DNS command and decodes its answer into out, unless out is
// nil.
func (p *liveProbe) dnsCall(ctx context.Context, out any, args ...string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped before the DNS command %q: %w", args[1], err)
	}

	// As with a request, an interrupt never stops a command that has started.
	answer, err := p.dns.command(context.WithoutCancel(ctx), args...)
	if err != nil {
		return fmt.Errorf("the DNS command failed at %q: %w", args[1], err)
	}

	if out == nil {
		return nil
	}

	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("the DNS command did not answer %q with the expected JSON", args[1])
	}

	return nil
}

// findZone returns the zone at the DNS host that holds the test domain.
func (p *liveProbe) findZone(ctx context.Context) (dnsZone, error) {
	var zones []dnsZone

	if err := p.dnsCall(ctx, &zones, "domains", "list", "--all-rows", "--json"); err != nil {
		return dnsZone{}, err
	}

	var found dnsZone

	for _, zone := range zones {
		if zone.ID > 0 && zone.Domain != "" && strings.HasSuffix(p.cfg.domain, "."+zone.Domain) &&
			len(zone.Domain) > len(found.Domain) {
			found = zone
		}
	}

	if found.ID == 0 {
		return dnsZone{}, fmt.Errorf("the DNS host has no zone for %s", p.cfg.domain)
	}

	return found, nil
}

type listedRecord struct {
	ID     int64   `json:"id"`
	Type   string  `json:"type"`
	Name   *string `json:"name"` // empty for the zone itself, nil if left out
	Target string  `json:"target"`
}

func (p *liveProbe) listRecords(ctx context.Context, zone dnsZone) ([]listedRecord, error) {
	var listed []listedRecord

	err := p.dnsCall(ctx, &listed, "domains", "records-list", strconv.FormatInt(zone.ID, 10), "--all-rows", "--json")
	if err != nil {
		return nil, err
	}

	// A zone that holds a run's records, or a wildcard, is never empty, and
	// other JSON than a list of records decodes without these fields.
	if len(listed) == 0 || slices.ContainsFunc(listed, func(r listedRecord) bool {
		return r.ID <= 0 || r.Type == "" || r.Name == nil
	}) {
		return nil, errors.New("the DNS command listed no usable records")
	}

	return listed, nil
}

var errRecordExists = errors.New("already has an ownership record, which this run did not create; use a new test domain, " +
	"or --no-dns if the record is right")

func (p *liveProbe) createRecords(ctx context.Context, run *runRecords) error {
	zone, err := p.findZone(ctx)
	if err != nil {
		return err
	}

	listed, err := p.listRecords(ctx, zone)
	if err != nil {
		return err
	}

	for _, record := range run.Records {
		if zone.lists(listed, record.name()) {
			return fmt.Errorf("%s %w", record.Domain, errRecordExists)
		}
	}

	created := &runRecords{Zone: zone}

	for _, record := range run.Records {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped before creating the record for %s: %w", record.Domain, err)
		}

		// Saved before the command runs, which may create the record without
		// saying so.
		created.Records = append(created.Records, record)

		if err := p.saveRecords(created); err != nil {
			return err
		}

		if err := p.createRecord(ctx, zone, listed, record); err != nil {
			return err
		}

		if err := p.saveRecords(created); err != nil {
			return err
		}
	}

	run.Zone = zone

	return nil
}

// createRecord creates one record. An ID that was in the zone before is not
// taken for the new record's.
func (p *liveProbe) createRecord(ctx context.Context, zone dnsZone, before []listedRecord, record *ownershipRecord) error {
	var answer []listedRecord

	err := p.dnsCall(ctx, &answer, "domains", "records-create", strconv.FormatInt(zone.ID, 10),
		"--type", "TXT", "--name", zone.relative(record.name()), "--target", record.Value, "--ttl_sec", "300", "--json")
	if err != nil {
		return err
	}

	if len(answer) != 1 || answer[0].ID <= 0 ||
		slices.ContainsFunc(before, func(l listedRecord) bool { return l.ID == answer[0].ID }) {
		return fmt.Errorf("the DNS command gave no usable ID for the record it created for %s", record.Domain)
	}

	record.ID = answer[0].ID

	p.printf("dns: created TXT record %d, the ownership record of %s", record.ID, record.Domain)

	return nil
}

func (p *liveProbe) saveRecords(run *runRecords) error {
	content, err := json.Marshal(run)
	if err != nil {
		return err
	}

	// #nosec G703 -- the script's own work directory
	if err := os.WriteFile(filepath.Join(p.dir, liveRecordsFile), content, 0o600); err != nil {
		return fmt.Errorf("saving the DNS records of this run: %w", err)
	}

	return nil
}

// awaitRecords waits until every nameserver of the zone serves every record.
// MXroute must not look one up before that: see lookupTXT.
func (p *liveProbe) awaitRecords(ctx context.Context, run *runRecords) error {
	servers, err := p.dns.nameservers(ctx, run.Zone.Domain)
	if err != nil || len(servers) == 0 {
		return fmt.Errorf("the nameservers of %s could not be found", run.Zone.Domain)
	}

	p.printf("dns: waiting until all %d nameservers of %s serve %d record(s)", len(servers), run.Zone.Domain, len(run.Records))

	wait := dnsFirstLook

	var missing string

	for range dnsRounds {
		if err := p.sleep(ctx, wait); err != nil {
			return fmt.Errorf("stopped while waiting for DNS: %w", err)
		}

		if missing = p.firstUnserved(ctx, servers, run.Records); missing == "" {
			p.printf("dns: served by all %d nameservers", len(servers))

			return ctx.Err()
		}

		wait = dnsInterval
	}

	return fmt.Errorf("after %d looks, %s apart, %s; no domain was added", dnsRounds, dnsInterval, missing)
}

// firstUnserved describes the first record a nameserver does not serve, or
// returns "" when they all serve them all.
func (p *liveProbe) firstUnserved(ctx context.Context, servers []string, records []*ownershipRecord) string {
	for _, server := range servers {
		for _, record := range records {
			values, _ := p.dns.txt(ctx, server, record.name())
			if !slices.Contains(values, record.Value) {
				return fmt.Sprintf("%s did not serve the ownership record of %s", server, record.Domain)
			}
		}
	}

	return ""
}

// cleanupDNS removes the records the run created and confirms they are gone.
// Like sweep, it takes no context, so an interrupt cannot stop it.
func (p *liveProbe) cleanupDNS() error {
	const (
		// The last look only checks what the tries before it did.
		maxLooks = 5

		// How long a create without an answer may take to show up.
		settleWait = 30 * time.Second
	)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	content, err := os.ReadFile(filepath.Join(p.dir, liveRecordsFile)) // #nosec G703 -- the script's own work directory
	if errors.Is(err, os.ErrNotExist) {
		p.printf("cleanup: DNS confirmed, this run created no record")

		return nil
	}

	var run runRecords

	if err == nil {
		err = json.Unmarshal(content, &run)
	}

	if err != nil {
		return fmt.Errorf("DNS CLEANUP NOT CONFIRMED: the list of this run's records cannot be read; check the ones named above by hand: %w", err)
	}

	p.printf("cleanup: removing only the DNS records this run created, by their IDs")

	if slices.ContainsFunc(run.Records, func(r *ownershipRecord) bool { return r.ID == 0 }) {
		p.printf("cleanup: a record may still appear; waiting for %s", settleWait)

		_ = p.sleep(ctx, settleWait)
	}

	left := run.Records

	for look := range maxLooks {
		if look > 0 {
			_ = p.sleep(ctx, 5*time.Second)
		}

		var listed []listedRecord

		if listed, err = p.listRecords(ctx, run.Zone); err != nil {
			continue
		}

		if left = run.Zone.remaining(listed, left); len(left) == 0 {
			p.printf("cleanup: DNS confirmed, no record this run created is left")

			return nil
		}

		if look < maxLooks-1 {
			p.deleteRecords(ctx, run.Zone, listed, left)
		}
	}

	for _, record := range left {
		id := fmt.Sprintf("ID %d", record.ID)
		if record.ID == 0 {
			id = "ID unknown, so it was not touched"
		}

		p.printByHand("check %s TXT (%s)", record.name(), id)
	}

	return errors.Join(
		fmt.Errorf("DNS CLEANUP NOT CONFIRMED in the zone %s; check the records in the lines above that start with %q",
			run.Zone.Domain, byHandPrefix),
		err)
}

// remaining returns the records of a run that a listing still holds. A record
// of the same name under another ID counts: it may be a second one that a
// retried create made. Nothing shows that it is ours, so its ID is not kept.
func (z dnsZone) remaining(listed []listedRecord, records []*ownershipRecord) []*ownershipRecord {
	return slices.DeleteFunc(slices.Clone(records), func(r *ownershipRecord) bool {
		if slices.ContainsFunc(listed, func(l listedRecord) bool { return l.ID == r.ID }) {
			return false
		}

		r.ID = 0

		return !z.lists(listed, r.name())
	})
}

// deleteRecords removes the records that listed shows to be the run's own: the
// ID alone is only what the DNS command said it created. Whether a removal
// worked is for the next listing to say.
func (p *liveProbe) deleteRecords(ctx context.Context, zone dnsZone, listed []listedRecord, records []*ownershipRecord) {
	for _, record := range records {
		if record.ID == 0 {
			continue
		}

		if !slices.ContainsFunc(listed, func(l listedRecord) bool {
			return l.ID == record.ID && l.Type == "TXT" && zone.isNamed(l, record.name()) && l.Target == record.Value
		}) {
			p.printf("dns: record %d is not the one this run created for %s; left alone", record.ID, record.Domain)

			continue
		}

		err := p.dnsCall(ctx, nil, "domains", "records-delete", strconv.FormatInt(zone.ID, 10), strconv.FormatInt(record.ID, 10))
		if err != nil {
			p.printf("dns: removing TXT record %d failed: %v", record.ID, err)

			continue
		}

		p.printf("dns: removed TXT record %d, the ownership record of %s", record.ID, record.Domain)
	}
}
