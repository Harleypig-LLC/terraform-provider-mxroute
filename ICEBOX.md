# Icebox

Deferred "not now / maybe-someday" work — revisited **only on the trigger
noted**, not on the general [`TODO.md`](TODO.md) cadence. Per the maintainer's
`code-style.md` (the `ICEBOX:` convention) and `todo.md` (deferred work is not
a TODO item). Each entry carries an `ICEBOX:` tag so a
`grep -rn "ICEBOX:"` scan for prior deferred decisions surfaces it.

## Reseller support

`ICEBOX:` reseller — **trigger: this account (or any wired-up account) gains
reseller API access.** The harleypig account has no reseller privileges, so
none of the reseller surface can be built, verified, or exercised live (the
endpoints return `HTTP 403`). Revisit the whole cluster when a
reseller-capable account is available.

- **`mxroute_reseller_user` `username` bounds.** Add
  `stringvalidator.LengthBetween(1, 10)` + `RegexMatches(^[a-z0-9_]+$)` in
  `reseller_user_resource.go`. The constraint is on `username` in the request
  body of `POST /reseller/users` (`api/openapi.yaml`). It is prose-only, in
  the `description` ("1-10 chars, lowercase letters, numbers, underscores"),
  with no `minLength`/`maxLength`/`pattern` keyword. Confirm the exact bounds
  live before enforcing, so the validator can't reject a username the API
  accepts.
- **Per-user quota PATCH.** Determine whether the reseller API accepts a
  per-user quota PATCH. If it does not, the settable `mxroute_reseller_user`
  quota input is a misleading no-op and should become `Computed` (as
  `demon-tf-provider-mxroute` models it).

## Date-form `Retry-After` header

`ICEBOX:` Retry-After HTTP-date — **trigger: MXroute, or a proxy in front of
it, is seen sending a date in `Retry-After`, or the spec declares one.**
Deferred 2026-12-28. When a request is rate limited (HTTP 429,
`RATE_LIMITED`), the API client reads `Retry-After` only as a whole number of
seconds (delay-seconds). HTTP also allows a calendar date there (HTTP-date),
which the client ignores, as if the header were missing. The retry wait then
comes from `X-RateLimit-Reset` or, if that is missing too, from exponential
backoff (1, 2, then 4 seconds). A domain add or remove never backs off: it
waits until the reset time or for the 10-second cooldown, whichever is longer.
Every wait is capped at 60 seconds.

The spec's `RateLimited` response declares the header as an integer, and
nothing is known to send the date form. The parsing is in
`retryAfterFromHeaders` in `internal/provider/client.go`.
