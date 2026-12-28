# Spec changes the provider leaves out

Changes seen in the official MXroute API spec that this provider deliberately
does **not** implement, and why.

The spec served at `api.mxroute.com` carries staging and unreleased material
as well as what is in production, so a change appearing there does not show
that it is live. A change is merged into the provider only when a release
entry in the [MXroute changelog][changelog], or on one of the release pages
its sidebar lists, shows it as live. Every other change that would affect the
provider is listed below.

[`openapi.yaml`](openapi.yaml) is the last spec document reviewed, copied
whole, so it contains everything listed here. How a review runs is in
[`README.md`](README.md).

## Keeping this list

- Each entry records what the spec says, the date the change was **first
  seen** in a diff, **why** it is excluded, and what would **bring it in**.
- **Remove an entry once its change has been added to the code.** Never keep
  it and mark it as moved or done: this list holds only what is excluded now.
  The history is in git and in [`CHANGELOG.md`](../CHANGELOG.md).
- A change that only rewords the spec, with no effect on the provider, needs
  no entry.

A changelog entry that MXroute marks as planned or in development does not
show a change as live. Statements below about that changelog are from reading
it on 2026-12-28.

## Farpoint staging servers

**First seen:** 2026-12-28

The spec has a new section, "Native staging provider": "A registered Farpoint
staging node accepts its selector or `farpoint.mxrouting.net` in `X-Server`."
It describes scoped customer keys, the scopes the WHMCS integration needs, and
a list of supported operations, and says that "Other native operations return
501."

- **Affects:** the provider's `server` setting, which is sent as `X-Server`.
  The provider does not check the value against a list of servers, so it does
  not reject a Farpoint name, but Farpoint is not a supported target. Many
  resources use operations missing from the spec's supported list, such as
  forwarders and spam settings.
- **Why excluded:** the spec itself calls this staging, and no changelog entry
  mentions Farpoint. The changelog lists replacing DirectAdmin with a new
  panel under release 4.1 as "In Development".
- **Would bring it in:** a changelog release entry showing it as live.

## Domain pointer verification

**First seen:** 2026-12-28

Creating a pointer can now answer `202`: "Farpoint claim pending TXT
verification. Publish the returned record and repeat the POST." To support
this, `DomainPointer` gains `verified` and `verification` (the TXT record to
publish), and `pointer`, `target` and `type` are marked as required in it.
`POST /domains/{domain}/pointers` also gains `409`, `422`, `501` and `503`
responses. The spec describes the `503` as "State or DNS is temporarily
unavailable" and says to "Observe Retry-After" before retrying. Redirects
(`alias: false`) are described as DirectAdmin only: "Farpoint supports
incoming mail aliases only."

- **Affects:** the `mxroute_pointer` resource and the `mxroute_pointers` data
  source. Neither exposes the new fields. The resource treats any successful
  create as finished, so it would record a pending pointer as created. The
  API client retries, and reads `Retry-After`, only on a rate-limit error, so
  retrying on this `503` has to be added along with the rest of the change.
- **Why excluded:** the spec describes the verification step as Farpoint
  behaviour, and no changelog entry mentions pointer verification.
- **Would bring it in:** a changelog release entry showing it as live. A live
  check would be needed as well, to see what the pointer list returns while a
  claim is pending.

## Mailbox password maximum of 64 bytes

**First seen:** 2026-12-28

`password` on mailbox create and update changes from `maxLength: 72` to
`maxLength: 64`, described on create as "DirectAdmin mailbox passwords must be
8–64 bytes in UTF-8".

- **Affects:** `password_wo` on `mxroute_email_account`, which is documented
  and validated as 8 to 72 characters. If the API enforces the new limit, a
  longer password passes `terraform plan` and is rejected on apply.
- **Why excluded:** no changelog entry mentions password length. The spec has
  also moved this limit recently: the 72 maximum first appeared in the
  document reviewed on 2026-12-06.
- **Would bring it in:** a changelog release entry showing it as live. A live
  check would be needed as well, to confirm the limit and that it counts bytes
  and not characters.

## Response fields that may be null

**First seen:** 2026-12-28

These response fields are newly marked `nullable: true`:

| Spec field | Provider attribute |
|------------|--------------------|
| `Domain.ssl_enabled` | `ssl_enabled` on `mxroute_domain` (resource and data source) |
| `EmailAccount.usage`, `sent` | `usage`, `sent` on `mxroute_email_account` and `mxroute_email_accounts` |
| `ResellerUser.domain`, `quota.used` | `domain`, `quota_used` on `mxroute_reseller_user` (resource and data source) |
| `GET /quota`: `total_used`, `percent_used`, `breakdown`, `updated_at` | the same names on `mxroute_quota` |

The spec gives a meaning for two of them. `ssl_enabled` is "Null when the
provider does not report domain certificate state", where "provider" means
the mail platform behind the API, not this Terraform provider. `quota.used`
is "Measured usage in MiB, or null when unavailable."

- **Affects:** the attributes in the table. A null does not cause an error,
  but it is reported as `false`, `0` or an empty string, so an unknown value
  looks like a real one.
- **Why excluded:** no changelog entry mentions null response fields.
- **Would bring it in:** a changelog release entry showing it as live. A live
  check would be needed as well, to see which fields come back null.

## `503` when adding or removing a domain

**First seen:** 2026-12-28

`POST /domains` and `DELETE /domains/{domain}` gain a `503` response,
`DomainChangeUnavailable`: "The domain change could not be safely submitted.
Try again later." It carries a new error code, `SERVICE_UNAVAILABLE`.

- **Affects:** creating and destroying `mxroute_domain`. The provider has no
  special handling for this code. It reports the API's error and stops, as it
  does for any other failed request, and does not retry.
- **Why excluded:** no changelog entry mentions this response.
- **Would bring it in:** a changelog release entry showing it as live.

## `retry_after` in the error body

**First seen:** 2026-12-28

The `error` object gains an integer `retry_after`: "Seconds to wait before
retrying. Present only on HTTP 429."

- **Affects:** the API client's handling of rate limits, which takes the wait
  from the `Retry-After` response header and does not read this field.
- **Why excluded:** it adds nothing the provider needs. The spec says the
  header "Matches error.retry_after", and no changelog entry mentions the
  field.
- **Would bring it in:** a changelog release entry showing it as live.

[changelog]: https://docs.mxroute.com/docs/changelog/
