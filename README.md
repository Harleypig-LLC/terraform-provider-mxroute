# terraform-provider-mxroute

> [!IMPORTANT]
> **This provider is moving to the `Harleypig-LLC` organization
> ([#101][move]). You do not need to do anything yet:** `harleypig/mxroute`
> keeps working. After the move, set `source = "harleypig-llc/mxroute"` and run
> `terraform state replace-provider harleypig/mxroute harleypig-llc/mxroute`.
> The Terraform Registry has versions up to 1.0.0 only; the next release is
> planned for the new address.

A [Terraform](https://www.terraform.io) and [OpenTofu](https://opentofu.org)
provider for [MXroute](https://mxroute.com) email hosting, built on the
[terraform-plugin-framework][fw]. It manages MXroute domains, mailboxes,
forwarders, pointers, and spam settings through the MXroute REST API
(`api.mxroute.com`).

> **Status: stable (1.x).** Targets MXroute API 1.x. Published on the Terraform
> and OpenTofu registries as `harleypig/mxroute`.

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
[move]: https://github.com/harleypig/terraform-provider-mxroute/issues/101
