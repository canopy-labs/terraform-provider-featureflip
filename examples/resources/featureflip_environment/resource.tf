# NOTE: Featureflip auto-creates development/staging/production environments
# on every new project — import those (see import.sh) rather than declaring
# them, and use this resource for additional environments.
resource "featureflip_environment" "qa" {
  project    = featureflip_project.web.key
  key        = "qa"
  name       = "QA"
  color      = "#e53935"
  sort_order = 10
}

# Production needs two approvals, and only an Owner may write directly.
# Business plan and above. Arming needs an Admin or Owner token; turning it
# off again needs an Owner token and the provider's change_reason.
resource "featureflip_environment" "protected" {
  project            = featureflip_project.web.key
  key                = "protected"
  name               = "Protected"
  require_approval   = true
  required_approvals = 2
  min_approver_role  = "Admin"
  min_bypass_role    = "Owner" # "nobody" lets no role skip approval
}
