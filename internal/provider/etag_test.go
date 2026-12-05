package provider

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

// newPrivate gives a request or response the private state the framework
// would: its type is internal to the framework, so it can only be inferred.
func newPrivate[T any](p **T) { *p = new(T) }

// seedPrivate allocates *p and keeps the given ETags in it (key, value pairs).
func seedPrivate[T any, P interface {
	*T
	providerData[T]
}](t *testing.T, p *P, kv ...string) {
	t.Helper()
	*p = P(new(T))
	var diags diag.Diagnostics
	for i := 0; i < len(kv); i += 2 {
		storeETag(context.Background(), *p, kv[i], kv[i+1], &diags)
	}
	if diags.HasError() {
		t.Fatal(diags)
	}
}

// etagSequence answers each call with the next ETag in turn (the last one
// repeats), so a test can tell which read an ETag came from.
func etagSequence(body any, etags ...string) func(w http.ResponseWriter) {
	n := 0
	return func(w http.ResponseWriter) {
		etag := etags[min(n, len(etags)-1)]
		n++
		withETag(etag, replyJSON(http.StatusOK, body))(w)
	}
}

func replyPreconditionFailed(w http.ResponseWriter) {
	replyJSON(http.StatusPreconditionFailed, map[string]any{
		"error": "precondition_failed", "message": "The resource changed since the ETag you sent. GET it again, then retry with the new ETag.",
	})(w)
}

// requireConcurrencyError checks for the conflict diagnostic; changed, when
// given, is the list of attributes it must name.
func requireConcurrencyError(t *testing.T, diags diag.Diagnostics, want, changed string) {
	t.Helper()
	if !diags.HasError() {
		t.Fatal("want an error diagnostic")
	}
	e := diags.Errors()[0]
	if e.Summary() != want+" changed in Featureflip since Terraform last read it" {
		t.Errorf("summary = %q", e.Summary())
	}
	if !strings.Contains(e.Detail(), "Run terraform plan again") {
		t.Errorf("detail should tell the user to re-plan: %q", e.Detail())
	}
	if changed != "" && !strings.Contains(e.Detail(), "Changed: "+changed+".") {
		t.Errorf("detail should name the changed attributes %q: %q", changed, e.Detail())
	}
}

const envRoute = "/projects/p/environments/production"

func apiEnvironment() map[string]any {
	return map[string]any{
		"id": "env-id", "key": "production", "name": "Production", "color": nil, "sortOrder": 0,
		"requireChangeReason": false, "requireConfirmation": false,
	}
}

func environmentState() environmentModel {
	m := baseEnvironment()
	m.ID = types.StringValue("production")
	return m
}

// Read keeps the ETag it read; Update sends it as If-Match and keeps the one
// of its re-read.
func TestEnvironmentReadKeepsETagAndUpdateSendsIt(t *testing.T) {
	ctx := context.Background()
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"GET " + envRoute: etagSequence(apiEnvironment(), `"e1"`, `"e2"`),
		"PUT " + envRoute: replyStatus(http.StatusNoContent),
	})
	r := &environmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)

	readResp := resource.ReadResponse{State: testState(t, s, environmentState())}
	newPrivate(&readResp.Private)
	r.Read(ctx, resource.ReadRequest{State: testState(t, s, environmentState())}, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatal(readResp.Diagnostics)
	}
	if got := storedETag(ctx, readResp.Private, privateETag); got != `"e1"` {
		t.Fatalf("Read kept ETag %q, want \"e1\"", got)
	}

	plan := environmentState()
	plan.Name = types.StringValue("Prod")
	// The framework hands Update the private state the plan carried from Read.
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, environmentState()), Config: testConfig(t, s, plan), Private: readResp.Private}
	resp := resource.UpdateResponse{State: testState(t, s, environmentState()), Private: readResp.Private}
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`}) {
		t.Errorf("PUT If-Match = %q, want the ETag Read kept", got)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"e2"` {
		t.Errorf("Update kept ETag %q, want the re-read's \"e2\"", got)
	}
}

// State written by an older provider version, or imported and not yet
// refreshed, has no ETag: the PUT goes out unconditionally, with no error.
func TestUpdateWithoutStoredETagSendsNoIfMatch(t *testing.T) {
	for name, withPrivate := range map[string]bool{"empty private state": true, "no private state": false} {
		t.Run(name, func(t *testing.T) {
			api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
				"GET " + envRoute: etagSequence(apiEnvironment(), `"e2"`),
				"PUT " + envRoute: replyStatus(http.StatusNoContent),
			})
			r := &environmentResource{resourceWithClient{client: c}}
			s := resourceSchema(t, r)
			plan := environmentState()
			plan.Name = types.StringValue("Prod")
			req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, environmentState()), Config: testConfig(t, s, plan)}
			resp := resource.UpdateResponse{State: testState(t, s, environmentState())}
			if withPrivate {
				newPrivate(&req.Private)
				resp.Private = req.Private
			}
			r.Update(context.Background(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{""}) {
				t.Errorf("PUT If-Match = %q, want none", got)
			}
		})
	}
}

// runEnvironmentConflict updates the environment's name with ETag "e1" kept,
// against a PUT that answers put in turn and a GET that answers get in turn.
func runEnvironmentConflict(t *testing.T, put, get []func(http.ResponseWriter)) (*fakeAPI, resource.UpdateRequest, resource.UpdateResponse) {
	t.Helper()
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + envRoute: sequence(put...),
		"GET " + envRoute: sequence(get...),
	})
	r := &environmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	// The state the plan was made from, as Read left it.
	state := environmentState()
	state.ID = types.StringValue("env-id")
	state.RequireChangeReason, state.RequireConfirmation = types.BoolValue(false), types.BoolValue(false)
	plan := state
	plan.Name = types.StringValue("Prod")
	config := plan
	// The config leaves the critical settings out; the plan carries them from
	// state.
	config.RequireChangeReason, config.RequireConfirmation = types.BoolNull(), types.BoolNull()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, config)}
	seedPrivate(t, &req.Private, privateETag, `"e1"`)
	// The framework starts the response from the plan.
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: req.Plan.Raw.Copy()}, Private: req.Private}
	r.Update(context.Background(), req, &resp)
	return api, req, resp
}

func getEnvironment(body map[string]any, etag string) func(http.ResponseWriter) {
	return withETag(etag, replyJSON(http.StatusOK, body))
}

// requirePriorState checks a refused update records the state it started
// from, not the plan.
func requirePriorState(t *testing.T, req resource.UpdateRequest, resp resource.UpdateResponse) {
	t.Helper()
	if !resp.State.Raw.Equal(req.State.Raw) {
		t.Errorf("state after a refused update is not the prior state:\n got %v\nwant %v", resp.State.Raw, req.State.Raw)
	}
}

// The 412 came from a change to nothing Terraform keeps in state (a version
// bump with no visible change): the PUT is retried once with the ETag of the
// re-read, and succeeds.
func TestUpdateRetriesAfterAChangeTerraformDoesNotManage(t *testing.T) {
	api, _, resp := runEnvironmentConflict(t,
		[]func(http.ResponseWriter){replyPreconditionFailed, replyStatus(http.StatusNoContent)},
		[]func(http.ResponseWriter){getEnvironment(apiEnvironment(), `"e2"`), getEnvironment(apiEnvironment(), `"e3"`)})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`, `"e2"`}) {
		t.Errorf("PUT If-Match = %q, want the kept ETag, then the re-read's", got)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"e3"` {
		t.Errorf("kept ETag %q, want the final re-read's", got)
	}
}

// A managed attribute changed: the conflict is reported, naming it, nothing is
// written, and the prior state is kept. Every attribute counts, not only the
// ones this update writes (sort_order isn't changing here).
func TestUpdateReportsAManagedChange(t *testing.T) {
	changed := apiEnvironment()
	changed["name"] = "Production (EU)"
	changed["sortOrder"] = 3
	api, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(changed, `"e2"`)})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`, "name, sort_order")
	requirePriorState(t, req, resp)
	if got := api.ifMatchOf("PUT " + envRoute); len(got) != 1 {
		t.Errorf("PUT sent %d times, want once", len(got))
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"e1"` {
		t.Errorf("kept ETag %q, want \"e1\" unchanged", got)
	}
}

// A setting the config leaves out still counts: the plan carries it from
// state, so a retry would end in an inconsistent result.
func TestUpdateReportsAChangeToAnOmittedSetting(t *testing.T) {
	changed := apiEnvironment()
	changed["requireChangeReason"] = true
	_, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(changed, `"e2"`)})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`, "require_change_reason")
	requirePriorState(t, req, resp)
}

// The retry is refused too: reported, not retried again.
func TestUpdateRetriesOnlyOnce(t *testing.T) {
	api, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(apiEnvironment(), `"e2"`)})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`, "")
	requirePriorState(t, req, resp)
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`, `"e2"`}) {
		t.Errorf("PUT If-Match = %q, want exactly one retry", got)
	}
}

// The PUT went through but reading the environment back failed: the update
// stands, so the apply records the plan and warns rather than failing, and
// the stale ETag is dropped.
func TestUpdateKeepsThePlanWhenTheReadBackFails(t *testing.T) {
	_, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyStatus(http.StatusNoContent)},
		[]func(http.ResponseWriter){replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"})})
	if resp.Diagnostics.HasError() {
		t.Fatalf("a failed read-back must not fail the apply: %v", resp.Diagnostics)
	}
	if resp.Diagnostics.WarningsCount() != 1 {
		t.Errorf("want one warning, got %v", resp.Diagnostics)
	}
	if !resp.State.Raw.Equal(req.Plan.Raw) {
		t.Errorf("state = %v, want the plan", resp.State.Raw)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != "" {
		t.Errorf("kept ETag %q after a failed read-back, want none", got)
	}
}

// Values only known after the apply are recorded as null, never unknown.
func TestKeepPlanAfterWriteNullsUnknowns(t *testing.T) {
	r := &webhookResource{}
	s := resourceSchema(t, r)
	plan := webhookState()
	plan.Name = types.StringValue("ops-2")
	plan.AutoDisabledAt = types.StringUnknown()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, webhookState())}
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: req.Plan.Raw.Copy()}}
	keepPlanAfterWrite(context.Background(), req, &resp, "read-back failed", errors.New("boom"))
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var got webhookModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	if !got.AutoDisabledAt.IsNull() || got.Name.ValueString() != "ops-2" {
		t.Errorf("auto_disabled_at = %v, name = %v: want null and the planned name", got.AutoDisabledAt, got.Name)
	}
}

func TestSegmentUpdateSendsIfMatch(t *testing.T) {
	ctx := context.Background()
	const route = "/projects/p/segments/beta"
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: replyStatus(http.StatusNoContent),
		"GET " + route: etagSequence(map[string]any{"id": "s1", "key": "beta", "name": "Beta 2", "description": nil, "conditions": []any{}}, `"s2"`),
	})
	r := &segmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := segmentModel{
		ID: types.StringValue("beta"), Project: types.StringValue("p"), Key: types.StringValue("beta"),
		Name: types.StringValue("Beta"), Description: types.StringNull(),
		Conditions: types.ListNull(types.ObjectType{AttrTypes: conditionAttrTypes()}),
	}
	plan := state
	plan.Name = types.StringValue("Beta 2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"s1"`)
	resp := resource.UpdateResponse{State: testState(t, s, state), Private: req.Private}
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"s1"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"s2"` {
		t.Errorf("kept ETag %q", got)
	}
}

// The segment API reorders conditions and turns a null description into "".
// Neither is a change: the re-check maps the re-read the way Read does.
func TestSegmentConflictRecheckIgnoresServerNormalisation(t *testing.T) {
	const route = "/projects/p/segments/beta"
	cond := func(attr string) map[string]any {
		return map[string]any{"attribute": attr, "operator": "Equals", "values": []string{"x"}, "negate": false}
	}
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: sequence(replyPreconditionFailed, replyStatus(http.StatusNoContent)),
		"GET " + route: etagSequence(map[string]any{
			"id": "s1", "key": "beta", "name": "Beta", "description": "",
			"conditions": []any{cond("plan"), cond("country")}, // reversed
		}, `"s2"`),
	})
	r := &segmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	conds := conditionsToList(context.Background(), conditionsOf("country", "plan"), &diag.Diagnostics{})
	state := segmentModel{
		ID: types.StringValue("s1"), Project: types.StringValue("p"), Key: types.StringValue("beta"),
		Name: types.StringValue("Beta"), Description: types.StringNull(), Conditions: conds,
	}
	plan := state
	plan.Name = types.StringValue("Beta 2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"s1"`)
	resp := resource.UpdateResponse{State: testState(t, s, state), Private: req.Private}
	r.Update(context.Background(), req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"s1"`, `"s2"`}) {
		t.Errorf("PUT If-Match = %q, want a retry", got)
	}
}

func webhookState() webhookModel {
	empty := types.SetValueMust(types.StringType, []attr.Value{})
	return webhookModel{
		ID: types.StringValue("w1"), Name: types.StringValue("ops"), URL: types.StringValue("https://example.com/hook"),
		Type: types.StringValue("GenericHttp"), Enabled: types.BoolValue(true), EventTypes: empty, ProjectIDs: empty,
		EnvironmentIDs: empty, Secret: types.StringValue("whsec_x"), SecretID: types.StringValue("sec1"), AutoDisabledAt: types.StringNull(),
	}
}

func apiWebhook(failures int, secrets ...map[string]any) map[string]any {
	return map[string]any{
		"id": "w1", "name": "ops", "url": "https://example.com/hook", "provider": "GenericHttp", "isEnabled": true,
		"eventTypes": []string{}, "projectIds": []string{}, "environmentIds": []string{},
		"consecutiveFailureCount": failures, "autoDisabledAt": nil, "createdAt": "2026-12-01T00:00:00Z",
		"updatedAt": "2026-12-01T00:00:00Z", "secrets": secrets,
	}
}

// A webhook's ETag moves with its delivery failure count and with its signing
// secrets (a featureflip_webhook_secret added or retired, even earlier in the
// same apply). Terraform manages neither, so the PUT is retried.
func TestWebhookUpdateRetriesAfterFailureCountAndSecretChanges(t *testing.T) {
	ctx := context.Background()
	const route = "/webhooks/w1"
	retired := "2026-12-05T00:00:00Z"
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: sequence(replyPreconditionFailed, replyStatus(http.StatusNoContent)),
		"GET " + route: etagSequence(apiWebhook(3,
			map[string]any{"id": "sec1", "createdAt": "2026-12-01T00:00:00Z", "retiredAt": nil},
			map[string]any{"id": "sec2", "createdAt": "2026-12-02T00:00:00Z", "retiredAt": retired},
		), `"w2"`, `"w3"`),
	})
	r := &webhookResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := webhookState()
	plan.Name = types.StringValue("ops-2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, webhookState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"w1"`)
	resp := resource.UpdateResponse{State: testState(t, s, webhookState()), Private: req.Private}
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"w1"`, `"w2"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
}

func TestWebhookUpdateReportsAManagedChange(t *testing.T) {
	const route = "/webhooks/w1"
	disabled := apiWebhook(0)
	disabled["isEnabled"] = false
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: replyPreconditionFailed,
		"GET " + route: etagSequence(disabled, `"w2"`),
	})
	r := &webhookResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := webhookState()
	plan.Name = types.StringValue("ops-2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, webhookState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"w1"`)
	resp := resource.UpdateResponse{State: testState(t, s, webhookState()), Private: req.Private}
	r.Update(context.Background(), req, &resp)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_webhook "ops-2"`, "enabled")
	if got := api.ifMatchOf("PUT " + route); len(got) != 1 {
		t.Errorf("PUT sent %d times, want once", len(got))
	}
}

// The trigger PUT answers with the trigger and its new ETag, which is kept. A
// rotation changes the trigger without one, so the kept ETag is dropped.
func TestFlagTriggerUpdateSendsIfMatch(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, plan flagTriggerModel, routes map[string]func(http.ResponseWriter)) (*fakeAPI, resource.UpdateResponse) {
		f, c := newFakeAPI(t, routes)
		r := &flagTriggerResource{resourceWithClient{client: c}}
		s := resourceSchema(t, r)
		req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, baseTrigger("1")), Config: testConfig(t, s, plan)}
		seedPrivate(t, &req.Private, privateETag, `"t1"`)
		resp := resource.UpdateResponse{State: testState(t, s, baseTrigger("1")), Private: req.Private}
		r.Update(ctx, req, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatal(resp.Diagnostics)
		}
		return f, resp
	}

	t.Run("rename", func(t *testing.T) {
		plan := baseTrigger("1")
		plan.Name = types.StringValue("Datadog")
		renamed := apiTrigger(true, "old1")
		renamed["name"] = "Datadog"
		f, resp := run(t, plan, map[string]func(http.ResponseWriter){
			"PUT " + triggersPath + "/t1": withETag(`"t2"`, replyJSON(http.StatusOK, renamed)),
		})
		if got := f.ifMatchOf("PUT " + triggersPath + "/t1"); !slices.Equal(got, []string{`"t1"`}) {
			t.Errorf("PUT If-Match = %q", got)
		}
		if got := storedETag(ctx, resp.Private, privateETag); got != `"t2"` {
			t.Errorf("kept ETag %q, want the PUT response's", got)
		}
	})
	t.Run("fired since the plan", func(t *testing.T) {
		// Firing sets lastFiredAt, which Terraform doesn't manage.
		plan := baseTrigger("1")
		plan.Name = types.StringValue("Datadog")
		fired := apiTrigger(true, "old1")
		fired["lastFiredAt"] = "2026-12-05T00:00:00Z"
		renamed := apiTrigger(true, "old1")
		renamed["name"] = "Datadog"
		f, _ := run(t, plan, map[string]func(http.ResponseWriter){
			"PUT " + triggersPath + "/t1": sequence(replyPreconditionFailed, withETag(`"t3"`, replyJSON(http.StatusOK, renamed))),
			"GET " + triggersPath + "/t1": etagSequence(fired, `"t2"`),
		})
		if got := f.ifMatchOf("PUT " + triggersPath + "/t1"); !slices.Equal(got, []string{`"t1"`, `"t2"`}) {
			t.Errorf("PUT If-Match = %q", got)
		}
	})
	t.Run("rotate", func(t *testing.T) {
		plan := baseTrigger("2")
		plan.URL, plan.Secret, plan.SecretLastFour = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()
		f, resp := run(t, plan, map[string]func(http.ResponseWriter){
			"POST " + triggersPath + "/t1/rotate": replyJSON(http.StatusOK, apiTriggerWithURL("fft_new2")),
		})
		if got := f.ifMatchOf("POST " + triggersPath + "/t1/rotate"); !slices.Equal(got, []string{""}) {
			t.Errorf("rotate If-Match = %q: the endpoint refuses the header", got)
		}
		if got := storedETag(ctx, resp.Private, privateETag); got != "" {
			t.Errorf("kept ETag %q after a rotation, want none", got)
		}
	})
}

const flagRoute = "/projects/web/flags/k"

// flagAsRead is baseFlag as Read leaves it against apiFlag: with its variations.
func flagAsRead(t *testing.T) featureFlagModel {
	m := baseFlag()
	m.Variations = variationsList(t,
		variationModel{ID: types.StringValue("v1"), Key: types.StringValue("true"), Name: types.StringValue("True"), Value: types.StringValue("true"), Description: types.StringNull()},
		variationModel{ID: types.StringValue("v2"), Key: types.StringValue("false"), Name: types.StringValue("False"), Value: types.StringValue("false"), Description: types.StringNull()},
	)
	return m
}

func runFlagUpdate(t *testing.T, state, plan featureFlagModel, routes map[string]func(http.ResponseWriter)) (*fakeAPI, resource.UpdateResponse) {
	t.Helper()
	f, c := newFakeAPI(t, routes)
	r := &featureFlagResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	config := plan
	config.ID, config.OwnerEmail, config.Permanent, config.ExpiresAt = types.StringNull(), types.StringNull(), types.BoolNull(), types.StringNull()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, config)}
	seedPrivate(t, &req.Private, privateETag, `"f1"`)
	resp := resource.UpdateResponse{State: testState(t, s, state), Private: req.Private}
	r.Update(context.Background(), req, &resp)
	return f, resp
}

// When the PUT is the first write, it carries the ETag itself.
func TestFlagUpdatePutCarriesIfMatch(t *testing.T) {
	plan := baseFlag()
	plan.Name = types.StringValue("Renamed")
	f, resp := runFlagUpdate(t, baseFlag(), plan, map[string]func(http.ResponseWriter){
		"PUT " + flagRoute: replyStatus(http.StatusNoContent),
		"GET " + flagRoute: etagSequence(apiFlag("", false, false), `"f2"`),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if !slices.Equal(f.calls, []string{"PUT " + flagRoute, "GET " + flagRoute}) {
		t.Errorf("calls = %v", f.calls)
	}
	if got := f.ifMatchOf("PUT " + flagRoute); !slices.Equal(got, []string{`"f1"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"f2"` {
		t.Errorf("kept ETag %q", got)
	}
}

// A restore comes before the PUT and changes the flag, so the ETag is checked
// with a conditional GET before the restore, and the PUT goes out without it:
// it would otherwise fail on the restore's own change.
func TestFlagUpdateChecksETagBeforeARestore(t *testing.T) {
	plan := baseFlag()
	plan.Name = types.StringValue("Renamed")
	f, resp := runFlagUpdate(t, archivedFlag(), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute:               etagSequence(apiFlag("", false, false), `"f1"`, `"f3"`),
		"POST " + flagRoute + "/restore": replyStatus(http.StatusNoContent),
		"PUT " + flagRoute:               replyStatus(http.StatusNoContent),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := []string{"GET " + flagRoute, "POST " + flagRoute + "/restore", "PUT " + flagRoute, "GET " + flagRoute}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if !slices.Equal(f.ifMatch, []string{`"f1"`, "", "", ""}) {
		t.Errorf("If-Match per call = %q", f.ifMatch)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"f3"` {
		t.Errorf("kept ETag %q", got)
	}
}

// The conditional GET fails on a change that leaves every attribute as it
// was: the check runs again with the new ETag, then the archive.
func TestFlagUpdateRetriesAfterAnInvisibleChange(t *testing.T) {
	plan := flagAsRead(t)
	plan.Archived = types.BoolValue(true)
	precondition := 0
	f, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: func(w http.ResponseWriter) {
			precondition++
			if precondition == 1 {
				replyPreconditionFailed(w)
				return
			}
			etagSequence(apiFlag("", false, false), `"f2"`)(w)
		},
		"POST " + flagRoute + "/archive": replyStatus(http.StatusNoContent),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := []string{"GET " + flagRoute, "GET " + flagRoute, "GET " + flagRoute, "POST " + flagRoute + "/archive", "GET " + flagRoute}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if !slices.Equal(f.ifMatch, []string{`"f1"`, "", `"f2"`, "", ""}) {
		t.Errorf("If-Match per call = %q: check, re-read, check again with the new ETag", f.ifMatch)
	}
}

// The owner is unmanaged when the config omits it, but the plan carries it
// from state, so its change is a conflict too: nothing is written.
func TestFlagUpdateStopsBeforeWritingWhenTheFlagChanged(t *testing.T) {
	plan := flagAsRead(t)
	plan.Archived = types.BoolValue(true)
	renamed := apiFlag("someone@example.com", false, false)
	renamed["name"] = "Renamed in the dashboard"
	precondition := 0
	f, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: func(w http.ResponseWriter) {
			precondition++
			if precondition == 1 {
				replyPreconditionFailed(w)
				return
			}
			etagSequence(renamed, `"f2"`)(w)
		},
	})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_feature_flag "k"`, "name, owner_email")
	for _, call := range f.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("wrote %s: nothing may be written", call)
		}
	}
}

const flagEnvRoute = "/projects/p/flags/f/environments/production"

func flagEnvPlan(rules ...attr.Value) flagEnvModel {
	m := flagEnvModel{
		ID: types.StringValue("p/f/production"), Project: types.StringValue("p"), Flag: types.StringValue("f"),
		Environment: types.StringValue("production"), Enabled: types.BoolValue(true),
		DefaultVariation: types.StringValue("false"), Strategy: types.StringValue("SingleVariation"),
		Prerequisites: types.ListNull(types.ObjectType{AttrTypes: prereqAttrTypes()}),
		Rules:         types.ListNull(types.ObjectType{AttrTypes: ruleAttrTypes()}),
	}
	if len(rules) > 0 {
		m.Rules = types.ListValueMust(types.ObjectType{AttrTypes: ruleAttrTypes()}, rules)
	}
	return m
}

func flagEnvRule(id, desc string, rollout int64) attr.Value {
	return types.ObjectValueMust(ruleAttrTypes(), map[string]attr.Value{
		"id": types.StringValue(id), "description": types.StringValue(desc), "variation": types.StringValue("true"),
		"rollout_percentage": types.Int64Value(rollout), "segment": types.StringNull(), "bucket_by": types.StringValue("user_id"),
		"condition_groups": types.ListNull(types.ObjectType{AttrTypes: conditionGroupAttrTypes()}),
	})
}

func apiTargeting(desc string, rollout int) map[string]any {
	return map[string]any{"isEnabled": true, "rules": []map[string]any{
		{"id": "r1", "priority": 0, "description": desc, "variationId": "v1", "rolloutPercentage": rollout, "bucketBy": "user_id", "conditionGroups": []any{}},
	}}
}

func flagEnvRoutes(targeting func(http.ResponseWriter)) map[string]func(http.ResponseWriter) {
	return map[string]func(http.ResponseWriter){
		"GET /projects/p/flags/f": replyJSON(http.StatusOK, apiFlag("", false, false)),
		"GET " + flagEnvRoute: etagSequence(map[string]any{
			"isEnabled": true, "defaultVariationId": "v2", "strategy": "SingleVariation",
		}, `"c1"`, `"c2"`),
		"PUT " + flagEnvRoute:                  replyStatus(http.StatusNoContent),
		"GET " + flagEnvRoute + "/targeting":   targeting,
		"PUT " + flagEnvRoute + "/rules/r1":    replyStatus(http.StatusNoContent),
		"DELETE " + flagEnvRoute + "/rules/r1": replyStatus(http.StatusNoContent),
	}
}

func runFlagEnvUpdate(t *testing.T, routes map[string]func(http.ResponseWriter), state, plan flagEnvModel, kv ...string) (*fakeAPI, resource.UpdateResponse) {
	t.Helper()
	api, c := newFakeAPI(t, routes)
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, kv...)
	// The framework starts the response from the plan.
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: req.Plan.Raw.Copy()}, Private: req.Private}
	r.Update(context.Background(), req, &resp)
	return api, resp
}

// flag_environment's state comes from two reads, each with its own ETag. The
// configuration ETag goes on the configuration PUT. The rule writes take no
// targeting ETag, so the targeting ETag is checked with a conditional GET
// before the first write (the PUT and toggle change it too). Both are re-read
// after the writes.
func TestFlagEnvironmentUpdateMapsBothETags(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	api, resp := runFlagEnvUpdate(t, flagEnvRoutes(etagSequence(apiTargeting("old", 10), `"t1"`, `"t2"`)), state, plan,
		privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("GET " + flagEnvRoute + "/targeting"); !slices.Equal(got, []string{`"t1"`, ""}) {
		t.Errorf("targeting GET If-Match = %q, want the kept ETag, then none on the re-read", got)
	}
	if got := api.ifMatchOf("PUT " + flagEnvRoute); !slices.Equal(got, []string{`"c1"`}) {
		t.Errorf("configuration PUT If-Match = %q", got)
	}
	if got := api.ifMatchOf("PUT " + flagEnvRoute + "/rules/r1"); !slices.Equal(got, []string{""}) {
		t.Errorf("rule PUT If-Match = %q: it would need the rule's own ETag", got)
	}
	check := slices.Index(api.calls, "GET "+flagEnvRoute+"/targeting")
	put := slices.Index(api.calls, "PUT "+flagEnvRoute)
	if check < 0 || put < 0 || check > put {
		t.Errorf("calls = %v: the targeting check must come before the first write", api.calls)
	}
	ctx := context.Background()
	if got := storedETag(ctx, resp.Private, privateETag); got != `"c2"` {
		t.Errorf("kept configuration ETag %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateTargetingETag); got != `"t2"` {
		t.Errorf("kept targeting ETag %q", got)
	}
}

// The targeting check fails, but the re-read targeting maps to the same rules
// (a rule version bumped without a visible change): the whole update runs
// again with the re-read's ETags.
func TestFlagEnvironmentUpdateRetriesWhenRulesAreUnchanged(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	targeting := sequence(replyPreconditionFailed, etagSequence(apiTargeting("old", 10), `"t2"`, `"t2"`, `"t3"`))
	api, resp := runFlagEnvUpdate(t, flagEnvRoutes(targeting), state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	// Check (412), re-read, check again with the re-read's ETag, final read.
	if got := api.ifMatchOf("GET " + flagEnvRoute + "/targeting"); !slices.Equal(got, []string{`"t1"`, "", `"t2"`, ""}) {
		t.Errorf("targeting GET If-Match = %q", got)
	}
	// The configuration PUT carries the re-read's ETag: the 412 came before it.
	if got := api.ifMatchOf("PUT " + flagEnvRoute); !slices.Equal(got, []string{`"c2"`}) {
		t.Errorf("configuration PUT If-Match = %q", got)
	}
}

// A managed rule attribute changed (here the rollout, as a running ramp moves
// it): the conflict names rules and nothing is written. The API doesn't say
// which rules a ramp owns, so that change can't be told apart from a hand
// edit.
func TestFlagEnvironmentUpdateReportsARuleChange(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	targeting := sequence(replyPreconditionFailed, etagSequence(apiTargeting("old", 50), `"t2"`))
	api, resp := runFlagEnvUpdate(t, flagEnvRoutes(targeting), state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_environment "p/f/production"`, "rules")
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("wrote %s after the targeting check failed", call)
		}
	}
}

func TestFlagEnvironmentUpdateReportsAConfigurationChange(t *testing.T) {
	routes := flagEnvRoutes(nil)
	routes["PUT "+flagEnvRoute] = replyPreconditionFailed
	routes["GET "+flagEnvRoute] = etagSequence(map[string]any{
		"isEnabled": false, "defaultVariationId": "v2", "strategy": "SingleVariation",
	}, `"c1"`, `"c2"`)
	_, resp := runFlagEnvUpdate(t, routes, flagEnvPlan(), flagEnvPlan(), privateETag, `"c1"`)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_environment "p/f/production"`, "enabled")
}

func TestFlagEnvironmentUpdateKeepsPriorStateWhenNothingWasWritten(t *testing.T) {
	routes := flagEnvRoutes(replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"}))
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	api, resp := runFlagEnvUpdate(t, routes, state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want the failed targeting check reported")
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("wrote %s", call)
		}
	}
	var got flagEnvModel
	resp.State.Get(context.Background(), &got)
	if got.Rules.Equal(plan.Rules) || !got.Rules.Equal(state.Rules) {
		t.Errorf("rules in state = %v, want the prior state's", got.Rules)
	}
}

func TestFlagEnvironmentUpdateKeepsThePlanWhenTheReadBackFails(t *testing.T) {
	routes := flagEnvRoutes(etagSequence(apiTargeting("old", 10), `"t1"`))
	routes["GET "+flagEnvRoute] = sequence(
		withETag(`"c1"`, replyJSON(http.StatusOK, map[string]any{"isEnabled": true, "defaultVariationId": "v2", "strategy": "SingleVariation"})),
		replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"}),
	)
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	_, resp := runFlagEnvUpdate(t, routes, state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatalf("a failed read-back must not fail the apply: %v", resp.Diagnostics)
	}
	if resp.Diagnostics.WarningsCount() != 1 {
		t.Errorf("want one warning, got %v", resp.Diagnostics)
	}
	var got flagEnvModel
	resp.State.Get(context.Background(), &got)
	if !got.Rules.Equal(plan.Rules) {
		t.Errorf("rules in state = %v, want the plan's", got.Rules)
	}
	ctx := context.Background()
	if storedETag(ctx, resp.Private, privateETag) != "" || storedETag(ctx, resp.Private, privateTargetingETag) != "" {
		t.Error("ETags kept after a failed read-back")
	}
}

// Read keeps the configuration ETag, and a targeting ETag only while rules are
// managed: one kept from before would be stale by the time rules are managed
// again.
func TestFlagEnvironmentReadKeepsETags(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeAPI(t, flagEnvRoutes(nil))
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := flagEnvPlan()
	resp := resource.ReadResponse{State: testState(t, s, state)}
	seedPrivate(t, &resp.Private, privateTargetingETag, `"t0"`)
	r.Read(ctx, resource.ReadRequest{State: testState(t, s, state), Private: resp.Private}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"c1"` {
		t.Errorf("configuration ETag %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateTargetingETag); got != "" {
		t.Errorf("targeting ETag %q kept while rules are unmanaged", got)
	}
}

func conditionsOf(attrs ...string) []client.Condition {
	out := make([]client.Condition, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, client.Condition{Attribute: a, Operator: "Equals", Values: []string{"x"}})
	}
	return out
}
