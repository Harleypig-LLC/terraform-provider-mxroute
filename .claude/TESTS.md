# terraform-provider-mxroute Test Layout

The global `testing.md` carries the bar (success + failure paths, a regression
test per bug); the `terraform-provider-patterns` skill carries the acceptance-
test recipe. This file records what exists here.

## Two tiers

1. **Unit tests** (`*_test.go` beside the code) — table-driven, no network.
   The default gate; run in CI on every PR. Cover the client's envelope
   handling, schema/plan logic, and error mapping.
2. **Acceptance tests** (`TF_ACC=1`, `terraform-plugin-testing`) — stand up
   **real** MXroute resources against the **live account**. They mutate real
   state; run manually (`make testacc`), **never** in the default CI gate.

A **complementary third tier lives out of repo**, in harleydev, a separate,
private repository of the maintainer's. Its e2e suite (`e2e/mxroute.md`
there) applies the mxroute-foundation-fabric modules against real ephemeral
resources — the provider's *applied* CRUD path through module composition.
This repo's acceptance tests stay scoped to provider-internals the fabric
can't surface (ImportState, write-only `password_wo`, error paths, data
sources); the shared enabler is the verified test domain: an
`e2e-<run>.harleydev.com` name, set in `MXROUTE_TEST_DOMAIN`.
Recipe skills: `terraform-provider-patterns` (this repo's acceptance tier),
`terraform-e2e-patterns` (the apply-mode e2e tier).

## Acceptance-test credentials & safety

- Credentials come from the harleydev `bin/set_env` (the three `MXROUTE_*` env
  vars → `X-Server` / `X-Username` / `X-API-Key`). `TF_ACC=1` is required, so a
  plain `go test` never touches the account.
- Every acceptance test sets **`CheckDestroy`** to confirm cleanup.
- The account carries live mail (`harleypig.com`), and `harleypig.dev` is a
  real server, not a test domain. The suite runs only against an
  `e2e-<run>.harleydev.com` name; tests that create mailboxes / forwarders /
  pointers must tear them down and must not disturb live mail.

## Running

```sh
go test ./...      # unit (credential-free)
make testacc       # acceptance (TF_ACC=1; needs `. bin/set_env` from harleydev)
```

The acceptance suite needs a real Terraform binary, which is provisioned by
hand: see *A real Terraform binary* in [CONVENTIONS.md](CONVENTIONS.md) for
the folder and the steps. For a bare `make testacc`, set
`TF_ACC_TERRAFORM_PATH` to that binary's full path; without it, the tests use
the first `terraform` on `PATH`. harleydev's runner, described next, looks for
`$HOME/.cache/tf-acc/terraform` and does not read `XDG_CACHE_HOME`. If
`XDG_CACHE_HOME` is set to anything but `$HOME/.cache`, set
`TF_ACC_TERRAFORM_PATH` for the runner too.

For the acceptance suite, prefer harleydev's
**`bin/mxroute-provider-testacc`** over a bare `make testacc`: it bakes in the
run-mechanics — a **real** terraform binary via `TF_ACC_TERRAFORM_PATH` (on
the maintainer's machine, the PATH `terraform` is a docker wrapper that breaks
plugin-testing's reattach), a required `MXROUTE_TEST_DOMAIN` (it has no
default; the operator picks the `e2e-<run>.harleydev.com` name), the
allow-list guard that accepts only such names, credential loading, and a
confirmation gate before it touches the live account. Live tests run
**on demand** this way, never in CI —
see [ADR 0004](../adr/0004-no-live-acceptance-tests-in-ci.md).

## Live checks

`bin/live-checks` answers questions about the live API that neither the spec
nor a fake server can settle (#92 - live-account checks). It is **manual only,
never automatic**: the maintainer runs it, or asks for a run in a session. An
agent never starts one on its own, and nothing in CI, pre-commit or a git hook
may call it. The script refuses to start when `CI`, `GITHUB_ACTIONS`,
`PRE_COMMIT` or `GIT_EXEC_PATH` is set (git sets the last one for hooks and
aliases).

A unit test, `TestNothingAutomaticRunsLive`, backs that up. It reads the
workflows and composite actions, `GNUmakefile`, `.goreleaser.yml` and both
pre-commit configs, and fails if a line that is not a comment names the script
or an `MXROUTE_` variable, or, in a pre-commit config, `TF_ACC` or `testacc`.
It compares text, so it cannot see:

- another script that calls this one,
- a name split by a backslash or written as a glob,
- a reusable workflow that is given the repository's secrets,
- cron, a timer, or anything else outside the repository.

```sh
bin/live-checks <spam|limit|cooldown|password|all>    # with the credentials set
bin/live-checks --cli <terraform|tofu>:<version> acceptance
```

At a terminal, the script proposes a new random test domain and asks you to
type it before it contacts the account. To choose the name yourself, set
`MXROUTE_TEST_DOMAIN` to an `e2e-<run>.harleydev.com` name, where `<run>` is
made of lowercase letters, digits and hyphens and does not start or end with a
hyphen. Use a new name for every run.

A session without a terminal confirms on the command line instead. The name
must be written out there, equal to `MXROUTE_TEST_DOMAIN`:

```sh
MXROUTE_TEST_DOMAIN=e2e-<run>.harleydev.com \
  bin/live-checks --confirm e2e-<run>.harleydev.com limit
```

With `MXROUTE_TEST_DOMAIN` unset, `--confirm` refuses and prints a new name to
use for both.

`bin/live-checks --help` documents each check, the environment and the exit
codes. A run removes what it created. It prints a record in which each check
ends with a `VERDICT` line, and saves the same text to a file it names.
Credentials and the account's other domains are masked in the record, so it
can be pasted into the issue after a read-through. Take out any line that
starts with `by hand:` first: it shows the account's verification name, which
is masked everywhere else.

**DNS.** MXroute adds a domain only if its ownership TXT record is in DNS. The
script creates one for each name the checks will add, waits until every
nameserver of the zone serves them, and removes them after the last check. It
removes a record only if it was not there before the run, and its ID, type,
name and value are all what the run created. It does this with `linode-cli`,
or with the command in `LIVE_CHECKS_DNS_COMMAND`, which may have arguments.
`--no-dns` leaves DNS alone, for records that already exist. If the DNS command
is missing or fails, the script names the records to create and adds nothing
to the account.

**Acceptance suite in a container.** `acceptance` runs the whole acceptance
suite with a Terraform or OpenTofu release of your choice, and needs neither
on the machine, only Docker:

```sh
bin/live-checks --cli tofu:1.12 acceptance         # the newest 1.12 patch
bin/live-checks --cli terraform:1.11.4 acceptance
```

It has the same refusals, confirmation, DNS records and cleanup as the other
checks, and `all` does not include it. The test framework starts the CLI on the
machine the tests run on, and the CLI connects back to the provider inside the
tests. So both go into the container: the CLI comes from its official image,
and the suite is compiled first and mounted read-only as a single file. The
repository is not mounted. The credentials are passed by name, so their values
are in no command line, but whoever may use Docker on the machine can read them
from the container while it exists.

The verdict is `PASSES`, `FAILS`, or `INCONCLUSIVE`, and lists the tests that
were skipped. Only those that need a reseller account or an unverified domain
may be; any other skip is `INCONCLUSIVE`, and so is a suite whose exit status
does not fit its results. Below 1.11 it is `REFUSED AS EXPECTED` when the tests
that send a mailbox password are refused for want of write-only attributes and
nothing else fails. Only `PASSES` and `REFUSED AS EXPECTED` exit with 0.

Known limits:

- **A late add can be missed.** After an add that got no clear answer, cleanup
  watches the account for 30 seconds. A domain that appears later than that
  stays on the account.
- **Someone else's domain can be removed.** Cleanup removes everything at or
  under the test domain. A name that another run adds there is spared only if
  the check's own attempt to add it got a `409`. In the `spam` and `acceptance`
  checks that attempt must also be in the first test that fails: after a
  failure, the domain may be one the tests added themselves.
- **The short server name** (the first label of `MXROUTE_SERVER`) is masked
  only where it stands as a separate word. `--help` lists what else the
  masking does not cover.
- **A key can be missed.** One pressed in the instant the spam cleanup starts
  is ignored; if the next check starts, press it again. So can one pressed
  while the container of the `acceptance` check starts; if the suite goes on,
  press it again.
- **A reused name can fail.** The zone has a wildcard record. A name that is
  looked up while it has no TXT record gets the wildcard's answer, and
  resolvers may keep that for a day. The script cannot see what a resolver has
  kept, so it cannot refuse such a name.
- **A nameserver is asked in one place.** Each may run in many locations, and
  the script sees the one nearest to it. MXroute may reach another that does
  not have the record yet.
- **A record that is not provably the run's own stays.** If the DNS command
  creates a record but does not give its ID, or the record under that ID has
  changed, the script says `DNS CLEANUP NOT CONFIRMED`, names the record, and
  leaves it to you.
- **A record can appear after the cleanup.** After a create that got no clear
  answer, the cleanup waits 30 seconds before it looks. A later one stays.
- **`--confirm` does not prove consent.** It catches a wrong name. Nothing
  shows whether the maintainer asked for the run.
- **A killed run cleans up nothing.** Never put a time limit on one. After
  `SIGKILL`, use the saved record: it holds the IDs of the DNS records and the
  test domain. It also names the container of the acceptance check, which goes
  on running: remove that first, with `docker rm -f`.
- **The container is tested with a stub.** The unit tests replace `docker`, so
  only a run by hand shows whether the image builds and the suite starts in it.
- **The script's tests can skip unnoticed.** Those that run the script skip
  on a Linux host with no `/dev/ptmx`, and `go test` reports that only with
  `-v`.

The `spam` check needs the real Terraform binary from *A real Terraform
binary* in [CONVENTIONS.md](CONVENTIONS.md), and finds it there by default. It
also takes an OpenTofu binary through `TF_ACC_TERRAFORM_PATH`. For the
acceptance suite that binary is optional: the `acceptance` check brings its own.

The checks are Go test code in `internal/provider/live_checks_test.go`, with
the DNS handling in `live_dns_test.go` and the verdict on the acceptance suite
in `live_acceptance_test.go` beside it, so they share the acceptance
suite's domain guard and never ship in the provider. A plain `go test ./...`
skips them, and so does the `TF_ACC=1` run in CI; the `live_checks_*_test.go`
and `live_acceptance_*_test.go` files beside them test them, and the script,
against a fake API, a fake DNS command and a fake `docker`.
