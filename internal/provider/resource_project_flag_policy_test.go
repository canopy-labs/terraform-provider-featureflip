package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestAccProjectFlagPolicy_basic(t *testing.T) {
	key := acctest.RandomWithPrefix("tf-acc-policy")
	project := fmt.Sprintf(`
resource "featureflip_project" "test" {
  key  = %q
  name = "Policy Acc"
}
`, key)
	addr := "featureflip_project_flag_policy.test"
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: project + `
resource "featureflip_project_flag_policy" "test" {
  project             = featureflip_project.test.key
  separator           = "hyphen"
  prefixes            = ["acc-", "ops-"]
  require_description = true
  require_tags        = true
  allowed_tags        = ["alpha", "beta"]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "id", key),
					resource.TestCheckResourceAttr(addr, "separator", "hyphen"),
					resource.TestCheckResourceAttr(addr, "prefixes.#", "2"),
					resource.TestCheckResourceAttr(addr, "require_description", "true"),
					resource.TestCheckResourceAttr(addr, "require_owner", "false"),
					resource.TestCheckResourceAttr(addr, "allowed_tags.#", "2"),
					resource.TestCheckNoResourceAttr(addr, "pattern"),
				),
			},
			{
				// A pattern policy, with the previous rules dropped.
				Config: project + `
resource "featureflip_project_flag_policy" "test" {
  project         = featureflip_project.test.key
  pattern         = "acc-[a-z0-9-]+"
  pattern_example = "acc-checkout"
  pattern_help    = "Start with acc- then lowercase words."
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "separator", "any"),
					resource.TestCheckResourceAttr(addr, "pattern", "acc-[a-z0-9-]+"),
					resource.TestCheckResourceAttr(addr, "require_description", "false"),
					resource.TestCheckNoResourceAttr(addr, "allowed_tags.#"),
				),
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     key,
				ImportStateVerify: true,
			},
		},
	})
}

// A flag that breaks the policy is refused with a 422 whose message says how to fix it.
func TestAccProjectFlagPolicy_violationReachesOutput(t *testing.T) {
	key := acctest.RandomWithPrefix("tf-acc-policy")
	config := func(flagKey string) string {
		return fmt.Sprintf(`
resource "featureflip_project" "test" {
  key  = %[1]q
  name = "Policy Violation Acc"
}

resource "featureflip_project_flag_policy" "test" {
  project             = featureflip_project.test.key
  prefixes            = ["acc-"]
  require_description = true
}

resource "featureflip_feature_flag" "test" {
  project    = featureflip_project.test.key
  key        = %[2]q
  name       = "Policy Flag"
  type       = "Boolean"
  depends_on = [featureflip_project_flag_policy.test]
}`, key, flagKey)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      config("no-prefix-flag"),
				ExpectError: regexp.MustCompile(`(?s)flag_policy_violation.*must\s+start\s+with\s+one\s+of.*description\s+is\s+required`),
			},
		},
	})
}
