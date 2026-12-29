package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// TestAccSpamSettingsResource_highScoreValidator asserts the plan-time bound on
// high_score (spec range 1–50). Fires during plan — no PreCheck, credentials,
// or test domain, so it runs in the default CI gate.
func TestAccSpamSettingsResource_highScoreValidator(t *testing.T) {
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "mxroute_spam_settings" "test" {
  domain     = "example.com"
  high_score = 99
}`,
				ExpectError: regexp.MustCompile("between 1 and 50"),
			},
		},
	})
}

func TestAccSpamSettingsResource(t *testing.T) {
	domain := testAccTestDomain(t)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		// Spam settings have no reset endpoint; they go when their domain does.
		CheckDestroy: testAccCheckDomainDestroy(t, domain),
		Steps: []resource.TestStep{
			{
				Config: testAccSpamSettingsResourceConfig(domain, 10),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("mxroute_spam_settings.test", "domain", domain),
					resource.TestCheckResourceAttr("mxroute_spam_settings.test", "id", domain),
					resource.TestCheckResourceAttr("mxroute_spam_settings.test", "high_score", "10"),
				),
			},
			{
				Config: testAccSpamSettingsResourceConfig(domain, 25),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("mxroute_spam_settings.test", "high_score", "25"),
				),
			},
			{
				ResourceName:      "mxroute_spam_settings.test",
				ImportState:       true,
				ImportStateId:     domain,
				ImportStateVerify: true,
			},
		},
	})
}

func testAccSpamSettingsResourceConfig(domain string, highScore int) string {
	return fmt.Sprintf(`
resource "mxroute_domain" "test" {
  domain = %[1]q
}

resource "mxroute_spam_settings" "test" {
  domain     = mxroute_domain.test.domain
  high_score = %[2]d
}
`, domain, highScore)
}
