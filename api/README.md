# MXroute API spec snapshot

[`openapi.yaml`](openapi.yaml) is a **committed snapshot** of the official
MXroute OpenAPI 3 document: the last one reviewed. The provider is built
against it, except for the changes listed in [`EXCLUSIONS.md`](EXCLUSIONS.md).
The snapshot backs [`../API-MAPPING.md`](../API-MAPPING.md) (the endpoint ↔
resource map) and every schema/`required`-array decision in the provider.

Keeping a copy in-repo means the provider's design intent is pinned to a
concrete spec: a change upstream shows up as a **diff against this file**, not
as a silent drift you only discover when a resource breaks.

## The official version

The canonical spec is served, unauthenticated, at:

```text
https://api.mxroute.com/openapi.yaml
```

(`https://api.mxroute.com/docs` renders the same document; there is **no**
`openapi.json` — that path 404s.) The spec declares its own version in
`info.version` (this snapshot: `1.0.0`), but see the check below — **do not
rely on that number to detect change.**

## Checking our copy against the official one

Run the check from the repository root:

```sh
bin/check-api-spec
```

It fetches the live spec and diffs it against this snapshot, which it never
modifies. It compares *content*, not the `info.version` string: upstream can
edit a path, body, or `required` array without bumping `info.version`, so a
version match does **not** prove the specs are identical.

| Exit | Meaning |
|------|---------|
| `0` | In sync; no spec changes to review. |
| `1` | Drift; the diff is printed. |
| `2` | The check could not run, which says nothing about the spec. |

Whatever the exit code, API-facing work also starts by
[re-checking the exclusions](#re-checking-the-exclusions).

**Drift means the document moved, not that the live API did.** The official
spec also carries staging and unreleased material, so each change is checked
against the [MXroute changelog][changelog] before it reaches the provider.

## Re-checking the exclusions

At the start of any API-facing work, check each entry in
[`EXCLUSIONS.md`](EXCLUSIONS.md) against the [MXroute changelog][changelog]
and the release pages its sidebar lists, whatever `bin/check-api-spec`
returned. The step is easy to miss when the spec is in sync: excluded changes
are already in the snapshot, so if MXroute releases one without touching the
document, no diff shows it. A check that could not run does not excuse it
either, because the changelog can still be read.

When a release entry shows an excluded change as live, bring the change into
the provider and remove it from the list; never mark it as moved. If the
changelog cannot be read, decide nothing yet.

Drift found at any other time calls for the same re-check, as step 5 below.
A status report never does it, even when it finds drift.

## When the spec has drifted

1. Keep the fetched copy, so the spec you review is the spec you commit:

   ```sh
   bin/check-api-spec -o /tmp/mxroute-openapi.yaml
   ```

2. Compare each change in the diff against the changelog and the release
   pages its sidebar lists.
3. **A release entry shows it as live:** update the provider, and
   [`../API-MAPPING.md`](../API-MAPPING.md) if the mapping changes.
4. **No release entry shows it as live:** leave it out of the provider and
   record it in [`EXCLUSIONS.md`](EXCLUSIONS.md). The exception is a change the
   live API is seen to enforce, with the evidence recorded on the issue that
   tracks the work: it may be merged as in step 3.
5. Check the entries already in `EXCLUSIONS.md` against the changelog too.
   Those changes are already in the snapshot, so they no longer show up in
   the diff. When one is merged into the provider, remove its entry.
6. Replace `api/openapi.yaml` with the whole fetched copy, excluded changes
   included, and commit it **with** the provider and exclusion changes, so
   they move together.

The same check is part of this repository's conventions: see "Tracking the
API spec" in [`../.claude/CONVENTIONS.md`](../.claude/CONVENTIONS.md).

[changelog]: https://docs.mxroute.com/docs/changelog/
