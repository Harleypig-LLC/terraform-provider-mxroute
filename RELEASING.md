# Releasing

How a signed release of `terraform-provider-mxroute` is cut and published to
the [Terraform Registry][registry] and the [OpenTofu Registry][tofu-registry].
One release serves both. The pipeline (`.goreleaser.yml` +
`.github/workflows/release.yml`) is already wired; this documents the one-time
setup and the per-release steps.

## One-time setup

### 1. GPG signing key

Releases are GPG-signed: the Terraform Registry requires it, and the OpenTofu
Registry takes the same public key. Generate a key once:

```sh
gpg --quick-generate-key "Alan Young <you@harleypig.com>" rsa4096 sign 0
gpg --list-secret-keys --keyid-format=long      # note the KEYID
```

### 2. Repo secrets

The release workflow imports the key from two secrets:

```sh
gh secret set GPG_PRIVATE_KEY --repo Harleypig-LLC/terraform-provider-mxroute \
  < <(gpg --armor --export-secret-key <KEYID>)
gh secret set PASSPHRASE --repo Harleypig-LLC/terraform-provider-mxroute
```

### 3. Register on the Terraform Registry

The provider is published as `harleypig-llc/mxroute`. Its namespace is managed
in [HCP Terraform][hcp], not on the registry website: once an HCP Terraform
organization has claimed a namespace, [HCP Terraform is the only place to
manage it][hcp-claim]. Only a member of the HCP Terraform organization's
owners team can create or claim a namespace.

1. Install the [Terraform Cloud GitHub App][hcp-app] on the `Harleypig-LLC`
   GitHub organization, with access to `terraform-provider-mxroute`.
2. In HCP Terraform, open **Registry → Public namespaces → New Namespace**,
   choose `Harleypig-LLC`, and create or claim the namespace.
3. In the namespace's **Settings**, choose [**New GPG Key**][hcp-key] and
   paste the GPG **public** key: `gpg --armor --export <KEYID>`. A key belongs
   to one namespace, so add it again for each new namespace.
4. Back in the namespace, choose [**Publish**][hcp-publish], pick the provider
   type, then select `Harleypig-LLC/terraform-provider-mxroute`.

### 4. Register on the OpenTofu Registry

The OpenTofu Registry takes submissions as GitHub issues on
[opentofu/registry][tofu-submit]. Its README links the forms and asks that
they be filled in on the website, not through the `gh` CLI or the API.

- Submit `Harleypig-LLC/terraform-provider-mxroute` with the *Submit new
  Provider* form.
- Submit the same GPG **public** key with the *Submit new Provider Signing
  Key* form, for the namespace `Harleypig-LLC`. The form requires your
  membership of the GitHub organization to be public.

## Cutting a release

Releases are **semver with the MAJOR aligned to the MXroute API's major** —
the full policy (and why literal API-lockstep is rejected) is in
[.claude/CONVENTIONS.md](.claude/CONVENTIONS.md) › *Versioning & tagging*. In
short:

- **MAJOR** = the API major you target (API `info.version` is `1.0.0` today →
  major `1`); a breaking API `2.0.0` makes the next release `2.0.0`.
- **MINOR / PATCH** move on the provider's own cadence — a new resource is a
  minor, a fix/deps/docs release is a patch, both **without** an API version
  change.
- **Stable (current):** the provider crossed the deliberate `0 → 1` jump at
  `v1.0.0`, adopting the API major into the tag (major `1` targets API `1.x`).
  `v1` is a compatibility promise, so a breaking change now requires a major
  bump (`git.md`: strict `y.z` once `X ≥ 1`).
- **Note the targeted API version** in the release — a `Compatibility: targets
  MXroute API 1.x` line.

**Do not tag before there is releasable code** — the Terraform Registry
[deletes a version][hcp-delete] only in its first 48 hours or while its
downloads are low, and the OpenTofu Registry [removes one only in exceptional
cases][tofu-policy].

**Do not tag `v1.2.0` until the new address is ready.** It is the first
release at `harleypig-llc/mxroute`, so the provider must first be set up there
on the Terraform Registry and submitted to the OpenTofu Registry (*One-time
setup*, steps 3 and 4).

1. Merge the work to `master`; ensure CI is green.
2. Cut an **annotated** tag at the merge commit and push it (use the
   `release-tag` skill, which automates this):

   ```sh
   git tag -a v1.0.0 -m "v1.0.0"
   git push origin v1.0.0
   ```

3. The `release` workflow builds all platforms, signs the `SHA256SUMS` with
   your key, and publishes the GitHub release. No separate step publishes to
   either registry: the Terraform Registry ingests the new version from the
   release, and the OpenTofu Registry finds it with a scheduled job that looks
   for new releases.
4. Check that both registries list the new version. Each publishes its version
   list for the provider:

   ```sh
   for host in registry.terraform.io registry.opentofu.org; do
     echo "$host"
     curl -fsS "https://$host/v1/providers/harleypig-llc/mxroute/versions" |
       jq -r '.versions[].version' | sort -V
   done
   ```

   A 404 means that the registry does not have the provider at that address.
   If the Terraform Registry has the provider but not the new version, open
   the namespace in HCP Terraform and choose [**Resync**][hcp-resync] from the
   provider's **…** menu.

## Artifacts (per `vX.Y.Z` tag)

GoReleaser produces:

- `terraform-provider-mxroute_<ver>_<os>_<arch>.zip`
- `terraform-provider-mxroute_<ver>_manifest.json`
- `terraform-provider-mxroute_<ver>_SHA256SUMS`
- `terraform-provider-mxroute_<ver>_SHA256SUMS.sig` (GPG detached signature)

[hcp]: https://app.terraform.io
[hcp-app]: https://developer.hashicorp.com/terraform/cloud-docs/vcs/github-app
[hcp-claim]: https://developer.hashicorp.com/terraform/cloud-docs/users-teams-organizations/organizations/public-namespace/create_or_claim
[hcp-delete]: https://developer.hashicorp.com/terraform/cloud-docs/users-teams-organizations/organizations/public-namespace/artifacts#deletion-requirements
[hcp-key]: https://developer.hashicorp.com/terraform/cloud-docs/users-teams-organizations/organizations/public-namespace/manage#manage-gpg-keys
[hcp-publish]: https://developer.hashicorp.com/terraform/cloud-docs/users-teams-organizations/organizations/public-namespace/artifacts#publish-artifacts
[hcp-resync]: https://developer.hashicorp.com/terraform/cloud-docs/users-teams-organizations/organizations/public-namespace/artifacts#resync-artifacts
[registry]: https://registry.terraform.io
[tofu-policy]: https://github.com/opentofu/registry/blob/main/POLICY.md#version-immutability
[tofu-registry]: https://search.opentofu.org
[tofu-submit]: https://github.com/opentofu/registry#adding-providers-modules-or-gpg-keys-to-the-opentofu-registry
