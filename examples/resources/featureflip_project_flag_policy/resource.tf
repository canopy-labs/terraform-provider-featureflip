resource "featureflip_project" "web" {
  key  = "web"
  name = "Web App"
}

# Every new flag in the project must meet this policy. A flag that breaks it is
# refused with a 422 flag_policy_violation that says how to fix it.
# Key conventions need the Pro plan, required metadata the Business plan, and
# changing a policy needs an Admin or Owner token. Destroying the resource
# clears the policy.
resource "featureflip_project_flag_policy" "web" {
  project = featureflip_project.web.key

  # Key convention
  separator = "hyphen"
  prefixes  = ["web-", "ops-"]

  # Required metadata
  require_description = true
  require_owner       = true
  require_expiry      = true
  require_tags        = true
  allowed_tags        = ["frontend", "backend", "experiment"]
}

# Or a custom key pattern, which needs an example and help text:
# resource "featureflip_project_flag_policy" "api" {
#   project         = "api"
#   pattern         = "(team|platform)-[a-z0-9-]+"
#   pattern_example = "team-checkout-v2"
#   pattern_help    = "Start with team- or platform-, then lowercase words."
# }
