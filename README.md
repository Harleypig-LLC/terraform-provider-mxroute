# terraform-provider-mxroute

A [Terraform](https://www.terraform.io) and [OpenTofu](https://opentofu.org)
provider for [MXroute](https://mxroute.com) email hosting, built on the
[terraform-plugin-framework][fw]. It manages MXroute domains, mailboxes,
forwarders, pointers, and spam settings through the MXroute REST API
(`api.mxroute.com`).

> **Status: stable (1.x).** Targets MXroute API 1.x. Published on the Terraform
> and OpenTofu registries as `harleypig-llc/mxroute` from version 1.2.0, and
> as `harleypig/mxroute` before that.

## New provider address

The provider's registry address changes from `harleypig/mxroute` to
`harleypig-llc/mxroute`. Version 1.2.0 is the first release at the new
address. Until it is released, nothing can be installed from there, so stay on
`harleypig/mxroute`, which keeps working.

To upgrade to 1.2.0 or later:

1. Change `source` in your configuration, and in every module of yours that
   names the provider:

   ```hcl
   source = "harleypig-llc/mxroute" # was "harleypig/mxroute"
   ```

   If you also set a `version` there, make sure it allows 1.2.0 or later: a
   constraint such as `~> 1.1.0` does not.

2. If you already have state, point it at the new address:

   ```sh
   terraform state replace-provider harleypig/mxroute harleypig-llc/mxroute
   ```

   With OpenTofu, run `tofu state replace-provider` with the same two
   addresses.

3. Run `terraform init` (or `tofu init`) to install the provider from the new
   address.

Your MXroute account is not touched by any of this, and resource names and
settings stay the same. The old address keeps the versions it already has: up
to 1.0.0 on the Terraform Registry and up to 1.1.1 on the OpenTofu Registry.

## Why

MXroute shipped a public REST API (v1.0.0) but has no Terraform provider. This
brings MXroute account management under Terraform or OpenTofu, so email
hosting is managed as code alongside the rest of the infrastructure.

## Requirements

- **Terraform >= 1.11 or OpenTofu >= 1.11.** The `mxroute_email_account` and
  `mxroute_reseller_user` resources use write-only arguments, which
  [Terraform][wo] and [OpenTofu][tofu-wo] each added in 1.11. The provider has
  no other version-gated features, so 1.11 is the baseline for the whole
  provider.

The `source` address is the same for both tools, and each installs the
provider from its own registry. The [quick-start guide][quick-start] has a
*Using OpenTofu* section.

[wo]: https://developer.hashicorp.com/terraform/language/resources/ephemeral#write-only-arguments
[tofu-wo]: https://opentofu.org/docs/language/ephemerality/write-only-attributes/
[quick-start]: docs/guides/quick-start.md#using-opentofu

## Development

A local `go` **≥ 1.21** is enough — `go.mod` pins the toolchain and
`GOTOOLCHAIN=auto` fetches it. Terraform **≥ 1.11** (write-only arguments are
exercised by the docs generation and acceptance tests; see *Requirements*).

```sh
go build ./...     # build
go test ./...      # unit tests
make testacc       # acceptance tests (TF_ACC=1; hits a real MXroute account)
```

Acceptance tests need MXroute API credentials in the environment
(`X-Server` / `X-Username` / `X-API-Key`).

See [API-MAPPING.md](API-MAPPING.md) for how each MXroute API endpoint maps to
the provider's resources and data sources.

## License

[MIT](LICENSE).

[fw]: https://github.com/hashicorp/terraform-plugin-framework
