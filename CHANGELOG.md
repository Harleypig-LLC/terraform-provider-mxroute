## Unreleased

Compatibility: targets MXroute API 1.x.

NEW PROVIDER ADDRESS:

* The provider moves from `harleypig/mxroute` to `harleypig-llc/mxroute` on
  both the Terraform and OpenTofu registries, and this is the first release at
  the new address. To upgrade, change `source` to `"harleypig-llc/mxroute"` in
  your configuration and in every module of yours that names the provider. If
  you also set a `version` there, make sure it allows 1.2.0 or later: a
  constraint such as `~> 1.1.0` does not. Next, if you already have state, run
  `terraform state replace-provider harleypig/mxroute harleypig-llc/mxroute`
  (with OpenTofu, `tofu state replace-provider` and the same two addresses).
  Finish with `terraform init` or `tofu init`. The old address keeps the
  versions it already has: up to 1.0.0 on the Terraform Registry and up to
  1.1.1 on the OpenTofu Registry. Your MXroute account is not touched by the
  move, and resource names and settings stay the same.

SECURITY:

* provider: redirects are no longer followed. Previously, if the API address,
  or a proxy in front of it, answered with a redirect, the provider sent your
  MXroute server name, username and API key on to the address it named, even
  on another host. Such a response is now an error that gives the HTTP status
  and says the redirect was not followed. The MXroute API does not document
  any redirects, so normal use is not affected.

ENHANCEMENTS:

* resource/mxroute_domain: creating or destroying several domains in one run
  now works with MXroute's limit of one domain add or remove every 10 seconds
  per account on each server. The provider makes these changes one at a time
  and waits whenever MXroute says it is too soon, so allow about 10 seconds
  per domain. If the limit still blocks a change, for example because domains
  are also being changed in the panel or by another Terraform run, the error
  now says so and what to do.

BUG FIXES:

* resource/mxroute_email_account: `password_wo` is now limited to 64 bytes,
  the most the MXroute API accepts, instead of 72. A configuration with a
  mailbox password over 64 bytes now fails at plan time, where it used to
  fail at apply with the API's error. This includes a longer password still
  in the configuration of an existing mailbox: remove `password_wo`, or set a
  shorter one and bump `password_wo_version`. The limit is in bytes, not
  characters: an accented letter or an emoji counts as two to four. The
  minimum is still 8 bytes.
* provider: a request that is rate limited (HTTP 429) is now retried even when
  the response does not carry MXroute's own error code, for example when a
  proxy in front of the API answers with an empty response or an HTML page.
  Previously such a request failed at once.
* provider: a rate-limited response that says to wait 0 seconds, or gives a
  reset time already past, no longer uses up all the retries at once. If
  the response gives no other usable wait, the provider now waits 1 second
  before the first retry and doubles the wait for each one after that. For a
  domain add or remove it waits 10 seconds before every retry.
* provider: when a proxy in front of the API answers with an error page, for
  example an HTML page with HTTP 502 or 503, the error now names that HTTP
  error, for example "(HTTP 502): Bad Gateway". Previously it was reported as
  a JSON decoding problem, such as "invalid character '<'".
* provider: a response with an HTTP error status is now always treated as a
  failure, even if its body says that the request succeeded. A rate-limited
  one (HTTP 429) is retried. Previously the provider took it as a success.
* provider: a create, update or delete that follows a pause of about 5 seconds
  in the same run should no longer fail with an error ending in `EOF`, such as
  `POST /domains: Post "https://api.mxroute.com/domains": EOF`. The MXroute
  API closes a connection that has been idle for about 5 seconds, and
  previously the provider could send a change on one just as it closed. The
  provider now stops using a connection that has been idle for 2 seconds and
  opens a new one.

NOTES:

* The provider has been reviewed against the MXroute API spec as served on
  2026-12-28. Spec changes that MXroute's changelog does not yet show as live
  are not implemented; `api/EXCLUSIONS.md` in the repository lists them. The
  64-byte mailbox password limit is an exception: the changelog does not
  mention it, but the live API was seen to enforce it on 2026-12-29.
* resource/mxroute_email_account: `limit` stays read-only. In a live re-test on
  2026-12-29 the MXroute API accepted every attempt to set it and ignored them
  all, so the attribute's description now says so.
* resource/mxroute_spam_settings, resource/mxroute_spam_blacklist_entry,
  resource/mxroute_spam_whitelist_entry: spam settings and list entries can
  now be managed. The MXroute API used to answer every spam write with
  `HTTP 500`, the known limitation noted under 1.0.0. In a live re-test on
  2026-12-29 the writes worked, so that limitation no longer applies. The fix
  is on MXroute's side: the resources themselves have not changed.
* The documentation now covers OpenTofu 1.11 or newer alongside Terraform. The
  quick-start guide has a new section, *Using OpenTofu*, and its example now
  asks for version 1.x of the provider. Both guides now say that a mailbox
  with no `quota` gets 1024 MB, not unlimited storage; `0` is unlimited.

## 1.1.1

Compatibility: targets MXroute API 1.x.

SECURITY:

* Build with Go 1.26.12 and update `golang.org/x/net` to v0.65.0, clearing
  three known vulnerabilities that `govulncheck` reported as reachable from
  the provider (GO-2026-7049, GO-2026-7051 and GO-2026-7052, in the
  standard-library `net/http` and in `golang.org/x/net`).

## 1.1.0

Compatibility: targets MXroute API 1.x.

SECURITY:

* Build with Go 1.26.11 and update `golang.org/x/net`, `golang.org/x/text` and
  `google.golang.org/grpc`, clearing 16 known vulnerabilities that
  `govulncheck` reported as reachable from the provider (standard-library
  `net/http`, `crypto/tls` and `crypto/x509`, plus the three modules).

ENHANCEMENTS:

* resource/mxroute_email_account: `password_wo` is now validated at plan time
  as 8 to 72 characters, the bounds the API declares (previously only the
  8-character minimum was checked).
* resource/mxroute_spam_blacklist_entry, resource/mxroute_spam_whitelist_entry:
  `entry` is now validated at plan time against the length (at most 254
  characters) and character set the API declares.

NOTES:

* The provider is now built against the MXroute API spec as published on
  2026-12-06. That revision reworked spam writes and email account updates;
  the spam-write and read-only `limit` limitations noted under 1.0.0 remain
  until they are re-tested against the live API.

## 1.0.0

Compatibility: targets MXroute API 1.x.

BREAKING CHANGES:

* resource/mxroute_email_account: `limit` is now **read-only**. The MXroute API
  does not reliably honor a user-set limit — it ignores the value at create,
  rejects a change sent without a password, and applies a change sent with a
  password rotation only intermittently — so the provider reports the server's
  value but no longer writes it. Remove `limit` from configuration; a new
  mailbox starts at the `9600` default (also the maximum). Previously `limit`
  was settable.

ENHANCEMENTS:

* resource/mxroute_forwarder: `alias` is now validated at plan time against the
  character set the API enforces (it must start with a letter or number, then
  allow only letters, numbers, dots, underscores, and hyphens). An invalid
  alias fails on plan with a clear message instead of an HTTP 400
  `VALIDATION_ERROR` at apply. The API enforces this server-side but does not
  declare it in its OpenAPI spec.

NOTES:

* resource/mxroute_spam_settings, resource/mxroute_spam_blacklist_entry,
  resource/mxroute_spam_whitelist_entry: spam **writes** currently fail with
  `HTTP 500` on the MXroute API (both spam data sources read fine) — a
  documented known limitation pending an MXroute fix. The spam-write acceptance
  tests are skipped in the meantime.

## 0.4.0

Compatibility: targets MXroute API 1.x.

BUG FIXES:

* resource/mxroute_domain, data-source/mxroute_domain: reading a domain that
  has one or more pointers no longer fails with `cannot unmarshal object into
  Go struct field Domain.pointers of type []string`. The live API returns a
  domain's `pointers` as an object keyed by pointer name (not the documented
  array of strings); both shapes now decode to the list of pointer names.

NOTES:

* docs: added two provider guides — **Quick Start** (stand up a domain,
  mailbox, and forwarder) and **Email Management** (mailboxes, forwarders,
  catch-all, and spam filtering) — rendered to the Registry from
  `templates/guides/`, using the provider's resources directly.
* resource/mxroute_email_account: the `password_wo` documentation now notes
  that the API enforces password complexity (a mix of uppercase, lowercase,
  numbers, and special characters) at create.
* resource/mxroute_domain, data-source/mxroute_domain: the `ssl_enabled`
  documentation is corrected — the MXroute API has no operation to request or
  issue a certificate, so the attribute is read-only status (certificates are
  provisioned out-of-band). Drops the previous unverifiable AutoSSL / ~24-hour
  timing claims.

## 0.3.0

Compatibility: targets MXroute API 1.x.

BREAKING CHANGES:

* resource/mxroute_forwarder: `destinations` is now a **set** rather than a
  list, so the API returning the addresses in a different order than configured
  no longer forces a spurious destroy/recreate of a live forwarder.

FEATURES:

* **New Data Source:** `mxroute_forwarders`
* **New Data Source:** `mxroute_pointers`
* **New Data Source:** `mxroute_spam_blacklist`
* **New Data Source:** `mxroute_spam_whitelist`
* **New Data Source:** `mxroute_reseller_package`
* **New Data Source:** `mxroute_reseller_user`

ENHANCEMENTS:

* resource/mxroute_email_account: `limit` is now sent on create (previously a
  `limit` set at create was silently dropped); `limit` gains a plan-time upper
  bound (9600) and `password_wo` a minimum length (8).
* resource/mxroute_reseller_user: `password_wo` is now optional — required only
  when creating a user — mirroring `mxroute_email_account`, with a create-time
  presence guard and a rotation guard, plus a minimum length (8).
* provider: rate-limited (429) responses with no `Retry-After` hint now back
  off exponentially instead of using a flat delay.

BUG FIXES:

* provider: user-controlled URL path segments (spam entries, forwarder aliases,
  mailbox and reseller names) are now percent-encoded, so a value containing
  `/`, `#`, `?`, or a space no longer breaks the request — most notably a delete
  that silently missed and left the resource in place.
* resource/mxroute_catch_all: an empty-string `address` is now treated as unset
  — `type = "address"` with `address = ""` is rejected, and `type =
  "fail"`/`"blackhole"` with `""` no longer errors.

NOTES:

* Internal DRY refactor — shared Configure / fetch / schema / ImportState
  helpers across the resources and data sources; no user-facing behavior change.

## 0.2.0

Compatibility: targets MXroute API 1.x.

ENHANCEMENTS:

* resource/mxroute_email_account: `password_wo` is now optional, so an existing
  mailbox no longer needs a password in its configuration. It is still required
  when **creating** a mailbox (enforced with a clear error, matching the API,
  which requires a password on create but not on update), and bumping
  `password_wo_version` without supplying a password is now rejected rather than
  silently setting an empty password.
