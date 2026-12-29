# 4. Don't run live acceptance tests in CI (run them locally on demand)

- Status: accepted
- Date: 2026-07-08
- Note (2026-12-11): the test domain named under *Context* is out of date.
  `harleypig.dev` became a real server, so the runner now requires
  `MXROUTE_TEST_DOMAIN` and accepts only `e2e-<run>.harleydev.com` names. The
  decision is unchanged.
- Note (2026-12-29): *Context* and *Decision* stay as written in 2026-07, when
  harleydev's runner was the only guarded way to do a live run. This
  repository now has a second guarded one, `bin/live-checks`, which answers
  specific questions about the live API. It too is run by hand, accepts only
  an `e2e-<run>.harleydev.com` test domain, asks for confirmation, and refuses
  to run in CI. The decision is unchanged.
- Note (2026-12-29, later): a `bin/live-checks` run no longer needs a person
  at a terminal. The maintainer may ask for one in a session, which confirms
  by naming the test domain on the command line, so the confirmation under
  *Consequences* can be the maintainer's request instead of a typed answer.
  The script also refuses to run in a pre-commit or git hook. The decision is
  unchanged: nothing runs live automatically.

## Context

The domain-lifecycle acceptance tests need `MXROUTE_TEST_DOMAIN` set to create
and destroy real domains, and all live tests need the MXroute credentials. The
`Acceptance Tests` CI job skips them without those, so it currently runs
reporting-only. Setting `MXROUTE_TEST_DOMAIN` (and the credentials) as CI
secrets was considered, so every PR would exercise real domain create/destroy.

The live account is the same one hosting `harleypig.com` **production mail**.
Wiring the secrets into CI means every PR run mutates that account
automatically and unattended.

harleydev's `bin/mxroute-provider-testacc` now wraps `make testacc` into one
guarded command. It bakes in the run-mechanics that the first live run
(2026-07-09) surfaced: a **real** terraform binary via
`TF_ACC_TERRAFORM_PATH` (the PATH terraform is a docker wrapper that breaks
plugin-testing's reattach), `MXROUTE_TEST_DOMAIN=harleypig.dev`, the
`{harleypig.dev, harleydev.com}` allow-list guard, credential loading via
`set_env`, and a confirmation prompt before anything touches the account.

## Decision

**Don't add `MXROUTE_TEST_DOMAIN` or the MXroute credentials as CI secrets.**
Keep the `Acceptance Tests` CI job reporting-only (it skips the live tests
without them). Run the live acceptance suite **deliberately, on demand**, via
harleydev's `bin/mxroute-provider-testacc`.

## Consequences

- CI never mutates the production-mail account unattended; a human
  confirmation gate always precedes a live run.
- Live regressions are not caught automatically per-PR — the maintainer runs
  the suite when touching provider internals or before a release. The required
  `Build` and `generate` checks still gate every PR.
- The run-mechanics (env vars, the real-terraform requirement, domain
  allow-list, creds) live in the runner, so "run the live suite" is one safe
  command instead of a remembered incantation.
- Revisit if the provider gains a dedicated **non-production** test account,
  where automated per-PR live runs would carry no risk to real mail.
