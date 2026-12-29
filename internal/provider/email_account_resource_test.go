package provider

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// testAccEmailAccountUsername is the throwaway mailbox created and destroyed by
// the email account acceptance test.
const testAccEmailAccountUsername = "tfacctest"

// testAccCheckEmailAccountDestroy confirms the mailbox is gone after the test.
func testAccCheckEmailAccountDestroy(t *testing.T, domain, username string) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		return checkGoneSingle[EmailAccount](t, "/domains/"+domain+"/email-accounts/"+username, fmt.Sprintf("email account %q on %q", username, domain))
	}
}

func TestAccEmailAccountResource(t *testing.T) {
	domain := testAccTestDomain(t)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckEmailAccountDestroy(t, domain, testAccEmailAccountUsername),
		Steps: []resource.TestStep{
			{
				// The API enforces password complexity at create (uppercase,
				// lowercase, numbers, and a special character), so the fixture
				// must satisfy all four — a lowercase+digit-only value is
				// rejected with HTTP 400 VALIDATION_ERROR.
				Config: testAccEmailAccountResourceConfig(domain, testAccEmailAccountUsername, "Tf-Acc3ss-P4ss!", 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("mxroute_email_account.test", "domain", domain),
					resource.TestCheckResourceAttr("mxroute_email_account.test", "username", testAccEmailAccountUsername),
					resource.TestCheckResourceAttr("mxroute_email_account.test", "id", domain+"/"+testAccEmailAccountUsername),
					resource.TestCheckResourceAttr("mxroute_email_account.test", "email", testAccEmailAccountUsername+"@"+domain),
					// `limit` is read-only (the API won't reliably honor a set
					// value — see the limit comment in email_account_resource.go);
					// a fresh mailbox reports the 9600 default.
					resource.TestCheckResourceAttr("mxroute_email_account.test", "limit", "9600"),
					// The write-only password is never stored in state.
					resource.TestCheckNoResourceAttr("mxroute_email_account.test", "password_wo"),
				),
			},
			{
				// An existing mailbox updates with password_wo omitted (the
				// password is left unchanged): quota changes, the version
				// trigger is unchanged, so no password is required.
				Config: testAccEmailAccountResourceConfigNoPassword(domain, testAccEmailAccountUsername, 2048, 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("mxroute_email_account.test", "quota", "2048"),
					resource.TestCheckNoResourceAttr("mxroute_email_account.test", "password_wo"),
				),
			},
			{
				ResourceName:            "mxroute_email_account.test",
				ImportState:             true,
				ImportStateId:           domain + "/" + testAccEmailAccountUsername,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"password_wo", "password_wo_version"},
			},
		},
	})
}

// TestAccEmailAccountResource_createRequiresPassword verifies that creating a
// mailbox without password_wo fails with a clear error — password_wo is
// optional in the schema (so an existing mailbox need not carry it) but the
// API requires a password to create one.
func TestAccEmailAccountResource_createRequiresPassword(t *testing.T) {
	domain := testAccTestDomain(t)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      testAccEmailAccountResourceConfigCreateNoPassword(domain, testAccEmailAccountUsername),
				ExpectError: regexp.MustCompile("Missing password for new mailbox"),
			},
		},
	})
}

// TestAccEmailAccountResource_passwordLengthValidator asserts the plan-time
// password length bounds (8 to 64 bytes). Fires during plan.
func TestAccEmailAccountResource_passwordLengthValidator(t *testing.T) {
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "mxroute_email_account" "test" {
  domain      = "example.com"
  username    = "tfacctest"
  password_wo = "short"
}`,
				ExpectError: regexp.MustCompile(`8\s+to\s+64\s+bytes`),
			},
			{
				Config: fmt.Sprintf(`
resource "mxroute_email_account" "test" {
  domain      = "example.com"
  username    = "tfacctest"
  password_wo = %q
}`, strings.Repeat("Aa1!", 16)+"x"),
				ExpectError: regexp.MustCompile(`8\s+to\s+64\s+bytes`),
			},
		},
	})
}

// validateEmailAccountPassword sends a mailbox configuration with the given
// password_wo to the provider's own config validation, the call Terraform makes
// during plan, and returns the error diagnostics. It needs no Terraform binary
// and no network.
func validateEmailAccountPassword(t *testing.T, password tftypes.Value) []*tfprotov6.Diagnostic {
	t.Helper()

	server, err := testAccProtoV6ProviderFactories["mxroute"]()
	if err != nil {
		t.Fatalf("starting the provider server: %v", err)
	}

	var schemaResp fwresource.SchemaResponse

	NewEmailAccountResource().Schema(t.Context(), fwresource.SchemaRequest{}, &schemaResp)

	objectType, ok := schemaResp.Schema.Type().TerraformType(t.Context()).(tftypes.Object)
	if !ok {
		t.Fatal("the email account schema is not an object")
	}

	values := make(map[string]tftypes.Value, len(objectType.AttributeTypes))
	for name, attrType := range objectType.AttributeTypes {
		values[name] = tftypes.NewValue(attrType, nil)
	}

	values["domain"] = tftypes.NewValue(tftypes.String, "example.com")
	values["username"] = tftypes.NewValue(tftypes.String, "tfacctest")
	values["password_wo"] = password

	config, err := tfprotov6.NewDynamicValue(objectType, tftypes.NewValue(objectType, values))
	if err != nil {
		t.Fatalf("encoding the configuration: %v", err)
	}

	resp, err := server.ValidateResourceConfig(t.Context(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName:           "mxroute_email_account",
		Config:             &config,
		ClientCapabilities: &tfprotov6.ValidateResourceConfigClientCapabilities{WriteOnlyAttributesAllowed: true},
	})
	if err != nil {
		t.Fatalf("validating the configuration: %v", err)
	}

	return resp.Diagnostics
}

// TestEmailAccountResource_passwordLength covers the password length limits.
// The characters column shows where a character count would answer differently.
func TestEmailAccountResource_passwordLength(t *testing.T) {
	const limits = "must be 8 to 64 bytes long in UTF-8"

	tests := map[string]struct {
		password   string
		characters int
		bytes      int
		valid      bool
	}{
		"ASCII below the minimum":               {strings.Repeat("a", 7), 7, 7, false},
		"ASCII at the minimum":                  {strings.Repeat("a", 8), 8, 8, true},
		"multi-byte below the minimum":          {strings.Repeat("é", 3) + "a", 4, 7, false},
		"multi-byte minimum counts bytes":       {strings.Repeat("é", 4), 4, 8, true},
		"ASCII at the maximum":                  {strings.Repeat("a", 64), 64, 64, true},
		"ASCII one byte over":                   {strings.Repeat("a", 65), 65, 65, false},
		"ASCII at the former maximum":           {strings.Repeat("a", 72), 72, 72, false},
		"multi-byte at the maximum":             {strings.Repeat("é", 32), 32, 64, true},
		"multi-byte over, under 64 characters":  {strings.Repeat("é", 32) + "a", 33, 65, false},
		"four-byte characters over the maximum": {strings.Repeat("🔒", 17), 17, 68, false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := utf8.RuneCountInString(tt.password); got != tt.characters {
				t.Fatalf("the test password has %d characters, want %d", got, tt.characters)
			}

			if got := len(tt.password); got != tt.bytes {
				t.Fatalf("the test password has %d bytes, want %d", got, tt.bytes)
			}

			diags := validateEmailAccountPassword(t, tftypes.NewValue(tftypes.String, tt.password))

			if tt.valid {
				if len(diags) != 0 {
					t.Fatalf("got %d diagnostics, want none; first: %s", len(diags), diags[0].Detail)
				}

				return
			}

			if len(diags) != 1 {
				t.Fatalf("got %d diagnostics, want 1", len(diags))
			}

			got := diags[0]

			if want := tftypes.NewAttributePath().WithAttributeName("password_wo"); !got.Attribute.Equal(want) {
				t.Errorf("diagnostic is on %s, want %s", got.Attribute, want)
			}

			if !strings.Contains(got.Detail, limits) {
				t.Errorf("detail %q does not say %q", got.Detail, limits)
			}

			if want := fmt.Sprintf("got: %d bytes", tt.bytes); !strings.Contains(got.Detail, want) {
				t.Errorf("detail %q does not say %q", got.Detail, want)
			}

			if strings.Contains(got.Detail, tt.password) {
				t.Error("the diagnostic repeats the password")
			}
		})
	}
}

// TestEmailAccountResource_passwordLengthSkipped checks that a password that is
// omitted, or not known until apply, is not measured.
func TestEmailAccountResource_passwordLengthSkipped(t *testing.T) {
	for name, value := range map[string]any{"null": nil, "unknown": tftypes.UnknownValue} {
		t.Run(name, func(t *testing.T) {
			if diags := validateEmailAccountPassword(t, tftypes.NewValue(tftypes.String, value)); len(diags) != 0 {
				t.Fatalf("got %d diagnostics, want none; first: %s", len(diags), diags[0].Detail)
			}
		})
	}
}

// TestAccEmailAccountResource_passwordRotation exercises the write-only
// password rotate path: bumping password_wo_version with a new password_wo
// sends the new password on update (a write-only value cannot be diffed, so the
// version trigger is what drives it). The password never lands in state, so the
// assertions are that the rotation applies cleanly, the version advances, and
// password_wo stays absent from state.
func TestAccEmailAccountResource_passwordRotation(t *testing.T) {
	domain := testAccTestDomain(t)

	const username = "tfaccrotate"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckEmailAccountDestroy(t, domain, username),
		Steps: []resource.TestStep{
			{
				Config: testAccEmailAccountResourceConfig(domain, username, "Tf-Acc3ss-P4ss!", 1),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("mxroute_email_account.test", "username", username),
					resource.TestCheckResourceAttr("mxroute_email_account.test", "password_wo_version", "1"),
					resource.TestCheckNoResourceAttr("mxroute_email_account.test", "password_wo"),
				),
			},
			{
				// Rotate: new password, version bumped 1 -> 2.
				Config: testAccEmailAccountResourceConfig(domain, username, "N3w-R0tated-P4ss!", 2),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("mxroute_email_account.test", "password_wo_version", "2"),
					resource.TestCheckNoResourceAttr("mxroute_email_account.test", "password_wo"),
				),
			},
		},
	})
}

func testAccEmailAccountResourceConfig(domain, username, password string, passwordVersion int) string {
	return fmt.Sprintf(`
resource "mxroute_domain" "test" {
  domain = %[1]q
}

resource "mxroute_email_account" "test" {
  domain              = mxroute_domain.test.domain
  username            = %[2]q
  password_wo         = %[3]q
  password_wo_version = %[4]d
}
`, domain, username, password, passwordVersion)
}

// testAccEmailAccountResourceConfigNoPassword configures an existing mailbox
// with password_wo omitted (left unchanged) — the version trigger is held
// steady so no rotation is attempted.
func testAccEmailAccountResourceConfigNoPassword(domain, username string, quota, passwordVersion int) string {
	return fmt.Sprintf(`
resource "mxroute_domain" "test" {
  domain = %[1]q
}

resource "mxroute_email_account" "test" {
  domain              = mxroute_domain.test.domain
  username            = %[2]q
  quota               = %[3]d
  password_wo_version = %[4]d
}
`, domain, username, quota, passwordVersion)
}

// testAccEmailAccountResourceConfigCreateNoPassword configures a brand-new
// mailbox with no password_wo at all — used to assert create fails.
func testAccEmailAccountResourceConfigCreateNoPassword(domain, username string) string {
	return fmt.Sprintf(`
resource "mxroute_domain" "test" {
  domain = %[1]q
}

resource "mxroute_email_account" "test" {
  domain   = mxroute_domain.test.domain
  username = %[2]q
}
`, domain, username)
}
