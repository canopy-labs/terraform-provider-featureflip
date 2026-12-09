---
page_title: "Featureflip Provider"
description: |-
  Manage Featureflip projects, environments, feature flags, targeting rules, segments, SDK keys, webhooks, flag triggers, rollout ramps, and change freezes as code.
---

# Featureflip Provider

The Featureflip provider manages [Featureflip](https://featureflip.io) resources through the public Management API: projects, environments, feature flags (including variations and per-environment targeting), user segments, SDK keys, outbound webhook subscriptions, flag triggers that let a monitoring tool turn a flag on or off, rollout ramps that raise a percentage rollout step by step, and change freezes that stop flag changes in chosen environments for a window.

## Authentication

Create an API token in the Featureflip dashboard:

- **Service token (`ffs_…`) — recommended.** Organization Settings → Service Tokens. Scoped to one organization with a role (use Member or Admin; Viewer tokens cannot write, and webhooks require Admin) and an optional project allowlist.
- **Personal access token (`ffp_…`).** Acts as your user across your organizations.

Tokens cannot be created through the public API — only through the dashboard.

Set the token via the `FEATUREFLIP_TOKEN` environment variable rather than in configuration where possible.

## Example Usage

```terraform
terraform {
  required_providers {
    featureflip = {
      source  = "canopy-labs/featureflip"
      version = "~> 0.1"
    }
  }
}

provider "featureflip" {
  organization = "acme-corp"
  # token via FEATUREFLIP_TOKEN environment variable (recommended),
  # or: token = var.featureflip_token

  # Why this run makes its changes; required by environments that require
  # change reasons. Or set FEATUREFLIP_CHANGE_REASON.
  # change_reason = var.change_reason
}
```

## Change reasons and critical environments

An environment with `require_change_reason` set (Business plan and above) refuses any write that
changes its flags unless the request carries a change reason, which is recorded in the audit log.
Project-wide writes are refused too while *any* environment in the project requires one: segments,
variations, flag archive/restore/delete, a `client_side_visible` change, and deleting the project
itself (so `terraform destroy` as well). A refused write fails with `change_reason_required`.

On a Business plan a new project's `production` environment starts with `require_change_reason`
set, including a project created by `featureflip_project`.

Set the reason on the provider, and pass a new one each run:

```terraform
variable "change_reason" {
  type    = string
  default = null
}

provider "featureflip" {
  organization  = "acme-corp"
  change_reason = var.change_reason
}
```

```shell
terraform apply -var 'change_reason=Roll out new checkout to EU (CHG-1234)'
```

Or set `FEATUREFLIP_CHANGE_REASON` in CI. The reason goes with every write in the run, including
writes to environments that don't require one.

`featureflip_environment` manages the setting through `require_change_reason` and
`require_confirmation`. Leave either out and Terraform won't touch what is set in the dashboard.
Turning either one off needs a token with the Admin or Owner role, and a change reason.
`require_confirmation` only affects the dashboard.

## Approval workflows and protected environments

An environment with `require_approval` set (Business plan and above) sends flag changes through a
change request that needs approval. Terraform can't open or approve a change request. A flag write
to a protected environment (`featureflip_flag_environment`, targeting rules, toggles, flag triggers,
archive and delete) is refused with `409 approval_required` unless the token's role is at or above
the environment's `min_bypass_role`. On `/api/v1` the bypass is implicit: there is no header to
send. The error carries `approval: {environment_keys, can_propose}`.

So a pipeline that manages a protected environment needs a token whose role may bypass. With
`min_bypass_role = "nobody"` no role may, and every flag write fails until someone changes the
setting. Deleting the environment is refused the same way, so `terraform destroy` fails until
approval is off or the bypass role is widened. Enable triggers can't be created in an
approval-gated environment by any role.

`featureflip_environment` manages the settings through `require_approval`, `required_approvals`
(1 to 5), `min_approver_role` and `min_bypass_role`. Set `min_bypass_role = "nobody"` to let no
role skip approval. Leave a setting out and Terraform won't touch what is set in the dashboard.
Arming approval or tightening it needs the Admin or Owner role. Turning it off, requiring fewer
approvals, lowering the approver role or widening who can bypass needs the Owner role and the
provider's `change_reason`.

## Changes made in Featureflip after the plan

The provider won't silently overwrite a change made in Featureflip (in the dashboard, through the
API, or by another tool) after the refresh a plan was made from. Each refresh records the version
(ETag) of what it read, and the update sends it back. If the object changed in between, the API
refuses the update and the apply fails before anything is written to that object:

```text
Error: featureflip_segment "beta-users" changed in Featureflip since Terraform last read it
```

Run `terraform plan` again to see the change, then apply. This covers updates to
`featureflip_feature_flag`, `featureflip_flag_environment` (its configuration and, when `rules` is
set, its targeting rules), `featureflip_environment`, `featureflip_segment`, `featureflip_webhook`
and `featureflip_flag_trigger`. Updates to `featureflip_project` and `featureflip_sdk_key`, creates
and deletes are not checked.

Only a change the update would overwrite fails the apply, and the error lists the attributes
that changed. When the API refuses an update, the provider reads the object again and compares
every attribute, including ones the configuration leaves out but the plan carries over, with the
state the plan was made from and with the plan. An attribute is a conflict only when its new value
matches neither: one that already holds the planned value loses nothing when it is written again.
With no conflict, the update is sent once more against the new version, moving the object from
what was read to the plan: what already holds the planned value is not written again. That covers changes to
what Terraform doesn't keep in state (a webhook delivery failing, a flag trigger firing, a
webhook's signing secrets changing) and changes that already match the plan (an earlier attempt of
the same update that went through although the response was lost). One exception: a
`featureflip_feature_flag` archived in Featureflip, as the plan has it, is a conflict on `archived`
when the plan also changes something Featureflip refuses on an archived flag (its name, say), since
that change had to land before the archive. A refused update leaves the state as it was, and so
does an update whose first write fails. If the retry is refused too while still nothing Terraform
manages changed, the object kept changing on the server during the update: apply again.

A running `featureflip_rollout_ramp` advancing a rule whose `rollout_percentage` a
`featureflip_flag_environment` sets does count: the API doesn't say which rules a ramp owns, so
the provider can't tell that edit from one made by hand. So does destroying a running ramp whose
`abort_percent` moves the rule to a rollout other than the planned one: Terraform aborts the ramp
before it updates the `featureflip_flag_environment` in the same apply. `rules` is compared as a
whole, so an abort that lands on the planned rollout only passes when the update changes nothing
else in `rules`. If an apply fails on such a change, plan and apply again.

State written by an earlier provider version has no recorded version until its next refresh, so
an apply with `-refresh=false` straight after upgrading updates without the check.

If an update is applied but reading the object back afterwards fails, the apply succeeds with a
warning and records the planned values; the next refresh reads the actual ones.

An update that carries the check is not retried after a 502 or 504 response, or after the
connection drops once the request was sent: the first attempt may have been applied, and a retry
would then be refused. Run `terraform plan` to see whether it was.

## Upgrading to v0.4.0

v0.4.0 adds three lifecycle attributes: `owner_email` and `permanent` on `featureflip_feature_flag`,
and `default_flag_lifetime_days` on `featureflip_project`. All three are opt-in, so an existing
configuration plans with no changes after the upgrade:

- **Omitted means unmanaged.** Terraform leaves the value alone: an owner, permanent marker or
  default lifetime set in the dashboard is kept, and so is the owner the API assigns when a flag is
  created with a personal access token (the creating user). Flags created with a service token
  start unowned.
- **To clear a value, set it explicitly:** `owner_email = ""` leaves the flag unowned,
  `permanent = false` makes it temporary, and `default_flag_lifetime_days = 0` removes the project
  default. In state, an unowned flag reads as `""` and a project without a default as `0`.
- **Removing one of these attributes from config stops managing it**; it does not clear the value.
- **Archived flags are read-only**, apart from clearing the owner, the permanent marker or the
  expiry. A plan that would change anything else on a flag that stays archived fails at plan time;
  set `archived = false` in the same apply to restore it first. A value that isn't known until
  apply (one computed from another resource) can't be checked at plan time: the plan warns, and
  the apply fails if the value turns out to change the archived flag.

<!-- schema generated by tfplugindocs -->
## Schema

### Optional

- `base_url` (String) API base URL. Defaults to https://api.featureflip.io. May also be set via FEATUREFLIP_BASE_URL.
- `change_reason` (String) Why this run makes its changes. Sent with every write and recorded in the audit log. Required when a write reaches an environment with `require_change_reason` set (directly, or through a project-wide change such as a segment or a flag archive/delete); without it those writes fail with change_reason_required. Pass a new reason each run, e.g. `change_reason = var.change_reason`. At most 2048 characters (longer is truncated); no control characters other than tab and newline. May also be set via FEATUREFLIP_CHANGE_REASON.
- `organization` (String) Organization slug. May also be set via the FEATUREFLIP_ORGANIZATION environment variable.
- `token` (String, Sensitive) API token (ffs_… service token recommended, or ffp_… personal access token). May also be set via FEATUREFLIP_TOKEN. Tokens are created in the Featureflip dashboard.
