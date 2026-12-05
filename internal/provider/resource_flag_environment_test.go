package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func testAccFlagEnvBase(proj string) string {
	return fmt.Sprintf(`
resource "featureflip_project" "test" {
  key  = %q
  name = "FlagEnv Acc"
}

resource "featureflip_environment" "prod" {
  project = featureflip_project.test.key
  key     = "acctest"
  name    = "Acc Test Env"
}

resource "featureflip_segment" "beta" {
  project = featureflip_project.test.key
  key     = "beta"
  name    = "Beta"
  conditions = [
    { attribute = "email", operator = "EndsWith", values = ["@acme.io"] },
  ]
}

resource "featureflip_feature_flag" "test" {
  project = featureflip_project.test.key
  key     = "rollout-test"
  name    = "Rollout Test"
  type    = "Boolean"
}`, proj)
}

func TestAccFlagEnvironment_rulesLifecycle(t *testing.T) {
	proj := acctest.RandomWithPrefix("tf-acc-proj")
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccFlagEnvBase(proj) + `
resource "featureflip_flag_environment" "prod" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = true
  default_variation = "false"
  prerequisites     = []
  rules = [
    {
      description = "beta users get true"
      variation   = "true"
      segment     = featureflip_segment.beta.key
    },
    {
      description = "germany 50% rollout"
      variation   = "true"
      rollout_percentage = 50
      condition_groups = [
        {
          operator = "And"
          conditions = [
            { attribute = "country", operator = "Equals", values = ["DE"] },
            { attribute = "plan", operator = "Equals", values = ["premium"] },
          ]
        },
        {
          operator = "Or"
          conditions = [
            { attribute = "beta", operator = "Equals", values = ["true"] },
          ]
        },
      ]
    },
    {
      variation          = "false"
      rollout_percentage = 10
    },
  ]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "enabled", "true"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.#", "3"),
					resource.TestCheckResourceAttrSet("featureflip_flag_environment.prod", "rules.0.id"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.1.rollout_percentage", "50"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.1.condition_groups.#", "2"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.1.condition_groups.0.conditions.#", "2"),
					resource.TestCheckNoResourceAttr("featureflip_flag_environment.prod", "rules.2.description"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.2.rollout_percentage", "10"),
					// Unset bucket_by reads back the server default, fixed rules included.
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.0.bucket_by", "user_id"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.1.bucket_by", "user_id"),
				),
			},
			{
				// Reorder (swap) + drop segment rule's description + remove rollout rule → reconcile
				Config: testAccFlagEnvBase(proj) + `
resource "featureflip_flag_environment" "prod" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = false
  default_variation = "false"
  rules = [
    {
      description = "germany 50% rollout"
      variation   = "true"
      rollout_percentage = 50
      condition_groups = [
        {
          operator = "And"
          conditions = [
            { attribute = "country", operator = "Equals", values = ["DE"] },
          ]
        },
      ]
    },
  ]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "enabled", "false"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.#", "1"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.0.description", "germany 50% rollout"),
				),
			},
			{
				// bucket_by re-buckets the rollout; setting it is an in-place update.
				Config: testAccFlagEnvBase(proj) + `
resource "featureflip_flag_environment" "prod" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = false
  default_variation = "false"
  rules = [
    {
      description        = "germany 50% rollout"
      variation          = "true"
      rollout_percentage = 50
      bucket_by          = "account_id"
      condition_groups = [
        {
          operator = "And"
          conditions = [
            { attribute = "country", operator = "Equals", values = ["DE"] },
          ]
        },
      ]
    },
  ]
}`,
				Check: resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.0.bucket_by", "account_id"),
			},
			{
				Config: testAccFlagEnvBase(proj) + `
resource "featureflip_flag_environment" "prod" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = false
  default_variation = "false"
  rules = [
    {
      description        = "germany 50% rollout"
      variation          = "true"
      rollout_percentage = 50
      bucket_by          = "account_id"
      condition_groups = [
        { operator = "And", conditions = [{ attribute = "country", operator = "Equals", values = ["DE"] }] },
      ]
    },
    {
      description        = "france 20% rollout"
      variation          = "true"
      rollout_percentage = 20
      condition_groups = [
        { operator = "And", conditions = [{ attribute = "country", operator = "Equals", values = ["FR"] }] },
      ]
    },
  ]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.0.bucket_by", "account_id"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.1.bucket_by", "user_id"),
				),
			},
			{
				// Regression: rules map to server rules by position, so removing the
				// account_id rule slides the FR rule into its slot. Its omitted
				// bucket_by must come out user_id, not inherit account_id.
				Config: testAccFlagEnvBase(proj) + `
resource "featureflip_flag_environment" "prod" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = false
  default_variation = "false"
  rules = [
    {
      description        = "france 20% rollout"
      variation          = "true"
      rollout_percentage = 20
      condition_groups = [
        { operator = "And", conditions = [{ attribute = "country", operator = "Equals", values = ["FR"] }] },
      ]
    },
  ]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.#", "1"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.0.description", "france 20% rollout"),
					resource.TestCheckResourceAttr("featureflip_flag_environment.prod", "rules.0.bucket_by", "user_id"),
				),
			},
			{
				ResourceName:            "featureflip_flag_environment.prod",
				ImportState:             true,
				ImportStateId:           proj + "/rollout-test/acctest",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"rules", "prerequisites"},
			},
		},
	})
}

// Two writers of one flag-environment: both refresh the same ETag, the first
// applies, and the second's PUT, still carrying the ETag from before that
// change, is refused with 412 instead of silently overwriting it. (Managing one
// object twice is a misconfiguration; it is just the simplest way to land a
// change between a refresh and an apply.)
func TestAccFlagEnvironment_changeSincePlanIsRefused(t *testing.T) {
	proj := acctest.RandomWithPrefix("tf-acc-proj")
	twins := func(firstEnabled bool, secondDefault string) string {
		return testAccFlagEnvBase(proj) + fmt.Sprintf(`
resource "featureflip_flag_environment" "first" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = %t
  default_variation = "false"
}

resource "featureflip_flag_environment" "second" {
  project           = featureflip_project.test.key
  flag              = featureflip_feature_flag.test.key
  environment       = featureflip_environment.prod.key
  enabled           = false
  default_variation = %q
  depends_on        = [featureflip_flag_environment.first]
}`, firstEnabled, secondDefault)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: twins(false, "false")},
			{
				Config:      twins(true, "true"),
				ExpectError: regexp.MustCompile(`featureflip_flag_environment\s+".+/rollout-test/acctest"\s+changed\s+in\s+Featureflip\s+since\s+Terraform\s+last\s+read\s+it(.|\n)*Changed:\s+enabled`),
			},
		},
	})
}
