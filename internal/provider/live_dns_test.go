package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// execDNSCommand returns the function that runs the DNS command. Its errors
// name neither the command nor its output: a record is made to be published,
// and the output may hold the token of the DNS account.
func execDNSCommand(command string) func(ctx context.Context, args ...string) ([]byte, error) {
	words := strings.Fields(cmp.Or(strings.TrimSpace(command), defaultDNSCommand))

	return func(ctx context.Context, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, dnsCommandTimeout)
		defer cancel()

		// #nosec G204 G702 -- the maintainer names the command; no shell reads it.
		cmd := exec.CommandContext(ctx, words[0], append(words[1:len(words):len(words)], args...)...)

		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			return strings.HasPrefix(entry, "MXROUTE_")
		})

		// A child that keeps the output open must not hold up the run.
		cmd.WaitDelay = 5 * time.Second

		detach(cmd)

		out, err := cmd.Output()

		var exited *exec.ExitError

		switch {
		case err == nil:
			return out, nil

		case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("the command was not found; install %s, or set %s", defaultDNSCommand, liveDNSCommandEnv)

		case ctx.Err() != nil:
			return nil, fmt.Errorf("no answer within %s", dnsCommandTimeout)

		case errors.As(err, &exited):
			return nil, fmt.Errorf("%s; run it by hand to see why, its output is not shown here", exited.ProcessState)

		default:
			return nil, errors.New("the command could not be run")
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

// relative returns a name as the DNS host lists it in the zone.
func (z dnsZone) relative(name string) string {
	return strings.TrimSuffix(name, "."+z.Domain)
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
		if ctx.Err() == nil {
			p.printf("To add the records by hand, create these, then run again with --no-dns:")

			for _, record := range run.Records {
				p.printf("  %s TXT %q", record.name(), record.Value)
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

	return key.Record.Name, key.Record.Value, nil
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
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (p *liveProbe) listRecords(ctx context.Context, zone dnsZone) ([]listedRecord, error) {
	var listed []listedRecord

	err := p.dnsCall(ctx, &listed, "domains", "records-list", strconv.FormatInt(zone.ID, 10), "--all-rows", "--json")
	if err != nil {
		return nil, err
	}

	// A zone that holds a run's records, or a wildcard, is never empty, and
	// other JSON than a list of records decodes without an ID.
	if len(listed) == 0 || slices.ContainsFunc(listed, func(r listedRecord) bool { return r.ID <= 0 }) {
		return nil, errors.New("the DNS command listed no usable records")
	}

	return listed, nil
}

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
		if hasRecordNamed(listed, zone.relative(record.name())) {
			return fmt.Errorf("%s already has an ownership record, which this run did not create; use a new test domain, or --no-dns", record.Domain)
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

		if err := p.createRecord(ctx, zone, record); err != nil {
			return err
		}

		if err := p.saveRecords(created); err != nil {
			return err
		}
	}

	run.Zone = zone

	return nil
}

func (p *liveProbe) createRecord(ctx context.Context, zone dnsZone, record *ownershipRecord) error {
	var answer []listedRecord

	err := p.dnsCall(ctx, &answer, "domains", "records-create", strconv.FormatInt(zone.ID, 10),
		"--type", "TXT", "--name", zone.relative(record.name()), "--target", record.Value, "--ttl_sec", "300", "--json")
	if err != nil {
		return err
	}

	if len(answer) != 1 || answer[0].ID <= 0 {
		return fmt.Errorf("the DNS command gave no ID for the record it created for %s", record.Domain)
	}

	record.ID = answer[0].ID

	p.printf("dns: created TXT record %d, the ownership record of %s", record.ID, record.Domain)

	return nil
}

func hasRecordNamed(listed []listedRecord, name string) bool {
	return slices.ContainsFunc(listed, func(r listedRecord) bool { return strings.EqualFold(r.Name, name) })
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

	return fmt.Errorf("after %s, %s; no domain was added", dnsFirstLook+(dnsRounds-1)*dnsInterval, missing)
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
		maxTries = 4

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
		return fmt.Errorf("DNS CLEANUP NOT CONFIRMED: the list of this run's records cannot be read; remove the ones named above by hand: %w", err)
	}

	p.printf("cleanup: removing only the DNS records this run created, by their IDs")

	if slices.ContainsFunc(run.Records, func(r *ownershipRecord) bool { return r.ID == 0 }) {
		p.printf("cleanup: a record may still appear; waiting for %s", settleWait)

		_ = p.sleep(ctx, settleWait)
	}

	left := run.Records

	for try := range maxTries {
		if try > 0 {
			_ = p.sleep(ctx, 5*time.Second)
		}

		p.deleteRecords(ctx, run.Zone, left)

		var listed []listedRecord

		if listed, err = p.listRecords(ctx, run.Zone); err != nil {
			continue
		}

		// A record of that name with another ID may be a second one that a
		// retried create made. Nothing shows that it is ours, so it stays.
		left = slices.DeleteFunc(slices.Clone(left), func(r *ownershipRecord) bool {
			if slices.ContainsFunc(listed, func(l listedRecord) bool { return l.ID == r.ID }) {
				return false
			}

			r.ID = 0

			return !hasRecordNamed(listed, run.Zone.relative(r.name()))
		})

		if len(left) == 0 {
			p.printf("cleanup: DNS confirmed, no record this run created is left")

			return nil
		}
	}

	var names []string

	for _, record := range left {
		id := fmt.Sprintf("record %d", record.ID)
		if record.ID == 0 {
			id = "ID unknown, so it was not touched"
		}

		names = append(names, fmt.Sprintf("%s TXT (%s)", record.name(), id))
	}

	return errors.Join(
		fmt.Errorf("DNS CLEANUP NOT CONFIRMED in the zone %s; check these and remove them by hand: %s",
			run.Zone.Domain, strings.Join(names, ", ")),
		err)
}

// deleteRecords removes the records whose IDs are known. Whether a removal
// worked is for the next listing to say.
func (p *liveProbe) deleteRecords(ctx context.Context, zone dnsZone, records []*ownershipRecord) {
	for _, record := range records {
		if record.ID == 0 {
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
