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
