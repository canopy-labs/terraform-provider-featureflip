package provider

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

// Project windows on the test's own project only: an organization-wide window
// would freeze every other acceptance test's environments while it runs.
func changeFreezeAccBase(proj string) string {
	return fmt.Sprintf(`
resource "featureflip_project" "test" {
  key  = %q
  name = "Change Freeze Acc"
}

resource "featureflip_environment" "acc" {
  project = featureflip_project.test.key
  key     = "acctest"
  name    = "Acc Test Env"
}
`, proj)
}

func changeFreezeScheduled(name, startsAt, endsAt, policy string) string {
	return fmt.Sprintf(`
resource "featureflip_change_freeze" "scheduled" {
  name                    = %q
  reason                  = "Acceptance test window"
  project                 = featureflip_project.test.key
  environment_keys        = [featureflip_environment.acc.key]
  starts_at               = %q
  ends_at                 = %q
  scheduled_change_policy = %q
}
`, name, startsAt, endsAt, policy)
}

// changeFreezeNow is an open-ended freeze-now window; project is the
// featureflip_project.test attribute naming it (key or id).
func changeFreezeNow(project string) string {
	return fmt.Sprintf(`
resource "featureflip_change_freeze" "now" {
  name             = "Freeze now"
  reason           = "Acceptance test, open-ended"
  project          = featureflip_project.test.%s
  environment_keys = [featureflip_environment.acc.key]
}
`, project)
}

func testAccFreezeClient() (*client.Client, error) {
	return client.New(os.Getenv("FEATUREFLIP_BASE_URL"), os.Getenv("FEATUREFLIP_TOKEN"), os.Getenv("FEATUREFLIP_ORGANIZATION"), "acctest")
}

// testAccFreezeEnded checks the window with the captured id still exists and has ended.
func testAccFreezeEnded(id *string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		c, err := testAccFreezeClient()
		if err != nil {
			return err
		}
		f, _, err := c.GetChangeFreeze(context.Background(), *id)
		if err != nil {
			return err
		}
		if f.Status != client.FreezeEnded || f.EndedAt == nil {
			return fmt.Errorf("destroyed freeze-now window %s: status %s, endedAt %v; want it ended", *id, f.Status, f.EndedAt)
		}
		return nil
	}
}

func testAccCaptureID(name string, id *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[name]
		if !ok {
			return fmt.Errorf("%s not found in state", name)
		}
		*id = rs.Primary.ID
		return nil
	}
}

// A destroyed window is deleted (upcoming), ended (active), or gone with its project.
func testAccCheckChangeFreezeDestroyed(s *terraform.State) error {
	c, err := testAccFreezeClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "featureflip_change_freeze" {
			continue
		}
		f, _, err := c.GetChangeFreeze(context.Background(), rs.Primary.ID)
		if client.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if f.Status != client.FreezeEnded {
			return fmt.Errorf("change freeze %s is still %s after destroy", rs.Primary.ID, f.Status)
		}
	}
	return nil
}

func TestAccChangeFreeze_lifecycle(t *testing.T) {
	base := changeFreezeAccBase(acctest.RandomWithPrefix("tf-acc-proj"))
	// Two days out, on the hour: spelled with an offset to prove the API's UTC
	// answer reads back without a diff.
	start := time.Now().Add(48 * time.Hour).Truncate(time.Hour)
	plus2 := time.FixedZone("", 2*60*60)
	startsAt := start.In(plus2).Format(time.RFC3339)
	endsAt := start.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	laterEnd := start.Add(30 * time.Hour).UTC().Format(time.RFC3339)
	const sched, now = "featureflip_change_freeze.scheduled", "featureflip_change_freeze.now"
	var nowID string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckChangeFreezeDestroyed,
		Steps: []resource.TestStep{
			{
				Config: base + changeFreezeScheduled("Release weekend", startsAt, endsAt, "Hold"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(sched, "id"),
					resource.TestCheckResourceAttr(sched, "status", "Upcoming"),
					resource.TestCheckResourceAttr(sched, "enforcing", "false"),
					resource.TestCheckResourceAttr(sched, "starts_at", startsAt),
					resource.TestCheckResourceAttr(sched, "ends_at", endsAt),
					resource.TestCheckResourceAttr(sched, "all_environments", "false"),
					resource.TestCheckResourceAttr(sched, "environment_keys.#", "1"),
					resource.TestCheckNoResourceAttr(sched, "ended_at"),
				),
			},
			{
				// Rename, extend and switch policy in place: an upcoming window can be edited freely.
				Config: base + changeFreezeScheduled("Release weekend (extended)", startsAt, laterEnd, "Fail"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(sched, "name", "Release weekend (extended)"),
					resource.TestCheckResourceAttr(sched, "ends_at", laterEnd),
					resource.TestCheckResourceAttr(sched, "scheduled_change_policy", "Fail"),
					resource.TestCheckResourceAttr(sched, "status", "Upcoming"),
				),
			},
			{
				ResourceName:      sched,
				ImportState:       true,
				ImportStateVerify: true,
				// The API answers in UTC; the config spells the start with an offset.
				ImportStateVerifyIgnore: []string{"starts_at"},
			},
			{
				// Freeze now, open-ended: starts_at is read back.
				Config: base + changeFreezeScheduled("Release weekend (extended)", startsAt, laterEnd, "Fail") + changeFreezeNow("key"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(now, "status", "Active"),
					resource.TestCheckResourceAttr(now, "enforcing", "true"),
					resource.TestCheckResourceAttrSet(now, "starts_at"),
					resource.TestCheckNoResourceAttr(now, "ends_at"),
					resource.TestCheckResourceAttr(now, "scheduled_change_policy", "Hold"),
					testAccCaptureID(now, &nowID),
				),
			},
			{
				// The same project by id instead of key: an in-place update, not a
				// replacement that would end the live freeze.
				Config: base + changeFreezeScheduled("Release weekend (extended)", startsAt, laterEnd, "Fail") + changeFreezeNow("id"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(now, plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrPair(now, "project", "featureflip_project.test", "id"),
					resource.TestCheckResourceAttrPtr(now, "id", &nowID),
					resource.TestCheckResourceAttr(now, "status", "Active"),
				),
			},
			{
				// Destroying an active window ends it; the API keeps it as history.
				Config: base + changeFreezeScheduled("Release weekend (extended)", startsAt, laterEnd, "Fail"),
				Check:  testAccFreezeEnded(&nowID),
			},
		},
	})
}

func TestAccChangeFreeze_allEnvironments(t *testing.T) {
	// No environment resource: the window covers the project's seeded ones, and
	// nothing has to be deleted while it is active.
	base := fmt.Sprintf(`
resource "featureflip_project" "test" {
  key  = %q
  name = "Change Freeze Acc"
}
`, acctest.RandomWithPrefix("tf-acc-proj"))
	const res = "featureflip_change_freeze.all"
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckChangeFreezeDestroyed,
		Steps: []resource.TestStep{
			{
				Config: base + `
resource "featureflip_change_freeze" "all" {
  name             = "Whole project"
  reason           = "Acceptance test"
  project          = featureflip_project.test.id
  all_environments = true
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "all_environments", "true"),
					resource.TestCheckNoResourceAttr(res, "environment_keys.#"),
					resource.TestCheckResourceAttr(res, "status", "Active"),
					// Given by id, read back by key: the id must stay in state.
					resource.TestCheckResourceAttrPair(res, "project", "featureflip_project.test", "id"),
				),
			},
			{
				// Import reads the project back by key; the config names it by id.
				ResourceName:            res,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"project"},
			},
			{
				// The same import through an import block, planned against the
				// config: the imported key and the configured id are the same
				// project, so the plan adopts the id in place instead of replacing
				// (ending) the live window.
				ResourceName:       res,
				ImportState:        true,
				ImportStateKind:    resource.ImportBlockWithID,
				ExpectNonEmptyPlan: true,
				ImportPlanChecks: resource.ImportPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate)},
				},
			},
		},
	})
}
