# Freeze production in the web project over the release weekend. Flag changes
# there are refused while the window is active; scheduled changes due inside it
# fail instead of waiting for it to end.
resource "featureflip_change_freeze" "release_weekend" {
  name                    = "Release weekend"
  reason                  = "v2 launch: no flag changes until the release is verified."
  project                 = featureflip_project.web.key
  environment_keys        = ["production"]
  starts_at               = "2027-01-15T18:00:00+01:00"
  ends_at                 = "2027-01-18T08:00:00+01:00"
  scheduled_change_policy = "Fail"
}

# Freeze every project's production environment now, until this resource is
# destroyed. Destroying it ends the freeze.
resource "featureflip_change_freeze" "incident" {
  name             = "Incident 4521"
  reason           = "Investigating elevated error rates."
  environment_keys = ["production"]
}
