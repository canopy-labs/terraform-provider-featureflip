package provider

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

const (
	freezeID   = "0199a8c4-5b1e-7c2d-9f3a-4e6b8d0c1a2f"
	freezePath = "/change-freezes/" + freezeID
)

func freezeKeys(keys ...string) types.Set {
	elems := make([]attr.Value, len(keys))
	for i, k := range keys {
		elems[i] = types.StringValue(k)
	}
	return types.SetValueMust(types.StringType, elems)
}

// apiFreeze is a scheduled project window as the API answers: UTC, microseconds.
func apiFreeze(status string) map[string]any {
	m := map[string]any{
		"id": freezeID, "project": "web", "name": "Release weekend", "reason": "Shipping v2",
		"allEnvironments": false, "environmentKeys": []string{"production", "staging"},
		"environmentIds": []string{"e1", "e2"},
		"startsAt":       "2099-12-24T17:00:00.000000Z", "endsAt": "2099-12-27T08:00:00Z", "endedAt": nil,
		"scheduledChangePolicy": "Fail", "status": status, "enforcing": status == client.FreezeActive,
		"wontStartReason": nil, "approvals": []any{}, "createdByEmail": "ops@example.com",
	}
	if status == client.FreezeEnded {
		m["endedAt"] = "2099-12-25T09:30:00.123456Z"
	}
	return m
}

// planFreeze is the window apiFreeze describes, configured with an offset
// instead of Z, its computed fields unknown as a plan has them.
func planFreeze() changeFreezeModel {
	return changeFreezeModel{
		ID:                    types.StringUnknown(),
		Name:                  types.StringValue("Release weekend"),
		Reason:                types.StringValue("Shipping v2"),
		Project:               types.StringValue("web"),
		AllEnvironments:       types.BoolValue(false),
		EnvironmentKeys:       freezeKeys("staging", "production"),
		StartsAt:              types.StringValue("2099-12-24T18:00:00+01:00"),
		EndsAt:                types.StringValue("2099-12-27T08:00:00Z"),
		ScheduledChangePolicy: types.StringValue("Fail"),
		Status:                types.StringUnknown(),
		Enforcing:             types.BoolUnknown(),
		EndedAt:               types.StringUnknown(),
	}
}

func stateFreeze(status string) changeFreezeModel {
	m := planFreeze()
	m.ID = types.StringValue(freezeID)
	m.Status, m.Enforcing, m.EndedAt = types.StringValue(status), types.BoolValue(status == client.FreezeActive), types.StringNull()
	return m
}

func withETag(etag string, h func(w http.ResponseWriter)) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("ETag", etag)
		h(w)
	}
}

// sequence answers each call with the next handler, repeating the last.
func sequence(hs ...func(w http.ResponseWriter)) func(w http.ResponseWriter) {
	i := 0
	return func(w http.ResponseWriter) {
		h := hs[min(i, len(hs)-1)]
		i++
		h(w)
	}
}

// initPrivate gives a request or response its private state, which the
// framework would: the type lives in an internal package, so reflect builds it.
func initPrivate(field any) {
	v := reflect.ValueOf(field).Elem()
	v.Set(reflect.New(v.Type().Elem()))
}

func newFreezeResource(t *testing.T, routes map[string]func(w http.ResponseWriter)) (*fakeAPI, *changeFreezeResource) {
	t.Helper()
	f, c := newFakeAPI(t, routes)
	return f, &changeFreezeResource{resourceWithClient{client: c}}
}

func runFreezeCreate(t *testing.T, routes map[string]func(w http.ResponseWriter), plan changeFreezeModel) (*fakeAPI, changeFreezeModel, resource.CreateResponse) {
	t.Helper()
	f, r := newFreezeResource(t, routes)
	s := resourceSchema(t, r)
	resp := resource.CreateResponse{State: tfsdkStateNull(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: testPlan(t, s, plan), Config: testConfig(t, s, plan)}, &resp)
	var got changeFreezeModel
	if !resp.Diagnostics.HasError() {
		if d := resp.State.Get(context.Background(), &got); d.HasError() {
			t.Fatal(d)
		}
	}
	return f, got, resp
}

func runFreezeRead(t *testing.T, routes map[string]func(w http.ResponseWriter), state changeFreezeModel) (changeFreezeModel, resource.ReadResponse) {
	t.Helper()
	_, r := newFreezeResource(t, routes)
	s := resourceSchema(t, r)
	resp := resource.ReadResponse{State: testState(t, s, state)}
	initPrivate(&resp.Private)
	r.Read(context.Background(), resource.ReadRequest{State: testState(t, s, state)}, &resp)
	var got changeFreezeModel
	if !resp.Diagnostics.HasError() && !resp.State.Raw.IsNull() {
		if d := resp.State.Get(context.Background(), &got); d.HasError() {
			t.Fatal(d)
		}
	}
	return got, resp
}

func runFreezeUpdate(t *testing.T, routes map[string]func(w http.ResponseWriter), plan, state changeFreezeModel, etag string) (*fakeAPI, changeFreezeModel, resource.UpdateResponse) {
	t.Helper()
	f, r := newFreezeResource(t, routes)
	s := resourceSchema(t, r)
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), Config: testConfig(t, s, plan), State: testState(t, s, state)}
	initPrivate(&req.Private)
	if etag != "" {
		if d := req.Private.SetKey(context.Background(), freezeETagKey, encodeETag(etag)); d.HasError() {
			t.Fatal(d)
		}
	}
	resp := resource.UpdateResponse{State: testState(t, s, state)}
	initPrivate(&resp.Private)
	r.Update(context.Background(), req, &resp)
	var got changeFreezeModel
	if !resp.Diagnostics.HasError() {
		if d := resp.State.Get(context.Background(), &got); d.HasError() {
			t.Fatal(d)
		}
	}
	return f, got, resp
}

func runFreezeDelete(t *testing.T, routes map[string]func(w http.ResponseWriter)) (*fakeAPI, resource.DeleteResponse) {
	t.Helper()
	f, r := newFreezeResource(t, routes)
	s := resourceSchema(t, r)
	state := stateFreeze(client.FreezeActive)
	resp := resource.DeleteResponse{State: testState(t, s, state)}
	r.Delete(context.Background(), resource.DeleteRequest{State: testState(t, s, state)}, &resp)
	return f, resp
}

func TestChangeFreezeCreateSchedulesInUTC(t *testing.T) {
	route := "POST /change-freezes"
	f, got, resp := runFreezeCreate(t, map[string]func(w http.ResponseWriter){
		route: replyJSON(201, apiFreeze(client.FreezeUpcoming)),
	}, planFreeze())
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	body := jsonBody(t, f.bodies[route])
	keys, _ := body["environmentKeys"].([]any)
	if body["startsAt"] != "2099-12-24T17:00:00Z" || body["endsAt"] != "2099-12-27T08:00:00Z" || body["project"] != "web" ||
		body["allEnvironments"] != false || body["scheduledChangePolicy"] != "Fail" ||
		len(keys) != 2 || keys[0] != "production" || keys[1] != "staging" {
		t.Errorf("create body = %s", f.bodies[route])
	}
	if f.headers[route].Get("Idempotency-Key") == "" {
		t.Error("create sent no Idempotency-Key")
	}
	// The configured spellings survive; the API's equivalent ones would be a diff.
	if got.ID.ValueString() != freezeID || got.StartsAt.ValueString() != "2099-12-24T18:00:00+01:00" ||
		got.Status.ValueString() != client.FreezeUpcoming || got.Enforcing.ValueBool() || !got.EndedAt.IsNull() ||
		!got.EnvironmentKeys.Equal(freezeKeys("staging", "production")) {
		t.Errorf("state = %+v", got)
	}
}

func TestChangeFreezeCreateFreezeNowReadsTheStartBack(t *testing.T) {
	plan := planFreeze()
	plan.Project, plan.EnvironmentKeys, plan.AllEnvironments = types.StringNull(), types.SetNull(types.StringType), types.BoolValue(true)
	plan.StartsAt, plan.EndsAt, plan.ScheduledChangePolicy = types.StringUnknown(), types.StringNull(), types.StringValue("Hold")
	api := apiFreeze(client.FreezeActive)
	api["project"], api["allEnvironments"], api["environmentKeys"], api["environmentIds"] = nil, true, []string{}, []string{}
	api["startsAt"], api["endsAt"], api["scheduledChangePolicy"] = "2026-12-05T10:11:12.345678Z", nil, "Hold"
	route := "POST /change-freezes"
	f, got, resp := runFreezeCreate(t, map[string]func(w http.ResponseWriter){route: replyJSON(201, api)}, plan)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	body := jsonBody(t, f.bodies[route])
	if v, ok := body["startsAt"]; !ok || v != nil {
		t.Errorf("startsAt should be null to freeze now: %s", f.bodies[route])
	}
	if body["project"] != nil || body["endsAt"] != nil || body["allEnvironments"] != true || body["environmentKeys"] != nil {
		t.Errorf("create body = %s", f.bodies[route])
	}
	if got.StartsAt.ValueString() != "2026-12-05T10:11:12.345678Z" || !got.EndsAt.IsNull() || !got.Project.IsNull() ||
		!got.EnvironmentKeys.IsNull() || !got.Enforcing.ValueBool() {
		t.Errorf("state = %+v", got)
	}
}

func TestChangeFreezeCreatePlanRefusalSaysWhy(t *testing.T) {
	_, _, resp := runFreezeCreate(t, map[string]func(w http.ResponseWriter){
		"POST /change-freezes": replyJSON(400, map[string]any{
			"error": "bad_request", "message": "PLAN_FEATURE_UNAVAILABLE: Change freezes are available on the Business plan and above.",
		}),
	}, planFreeze())
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Detail(), "Business plan or above.") {
		t.Errorf("diags = %v", resp.Diagnostics)
	}
}

// A refresh must not turn the API's spelling of the same values into a diff,
// nor a window that ended by itself: status and ended_at are computed only.
func TestChangeFreezeReadKeepsConfiguredSpellings(t *testing.T) {
	state := stateFreeze(client.FreezeActive)
	state.Name = types.StringValue("Release weekend ")
	got, resp := runFreezeRead(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath: withETag(`"v7"`, replyJSON(200, apiFreeze(client.FreezeEnded))),
	}, state)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := state
	want.Status, want.Enforcing, want.EndedAt = types.StringValue(client.FreezeEnded), types.BoolValue(false), types.StringValue("2099-12-25T09:30:00.123456Z")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("state after refresh =\n%+v\nwant\n%+v", got, want)
	}
	raw, d := resp.Private.GetKey(context.Background(), freezeETagKey)
	if d.HasError() || decodeETag(raw) != `"v7"` {
		t.Errorf("stored ETag = %q (%v)", raw, d)
	}
}

func TestChangeFreezeReadRemovesADeletedWindow(t *testing.T) {
	_, resp := runFreezeRead(t, map[string]func(w http.ResponseWriter){"GET " + freezePath: replyStatus(404)}, stateFreeze(client.FreezeUpcoming))
	if resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Errorf("diags %v, state null %v", resp.Diagnostics, resp.State.Raw.IsNull())
	}
}

func TestChangeFreezeImportFillsEverything(t *testing.T) {
	state := changeFreezeModel{
		ID: types.StringValue(freezeID), Name: types.StringNull(), Reason: types.StringNull(), Project: types.StringNull(),
		AllEnvironments: types.BoolNull(), EnvironmentKeys: types.SetNull(types.StringType), StartsAt: types.StringNull(),
		EndsAt: types.StringNull(), ScheduledChangePolicy: types.StringNull(), Status: types.StringNull(),
		Enforcing: types.BoolNull(), EndedAt: types.StringNull(),
	}
	got, resp := runFreezeRead(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath: replyJSON(200, apiFreeze(client.FreezeUpcoming)),
	}, state)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got.Project.ValueString() != "web" || got.Name.ValueString() != "Release weekend" ||
		!got.EnvironmentKeys.Equal(freezeKeys("production", "staging")) || got.StartsAt.ValueString() != "2099-12-24T17:00:00.000000Z" ||
		got.ScheduledChangePolicy.ValueString() != "Fail" || got.AllEnvironments.ValueBool() {
		t.Errorf("imported state = %+v", got)
	}
}

func TestChangeFreezeReadKeepsAProjectGivenByID(t *testing.T) {
	state := stateFreeze(client.FreezeUpcoming)
	state.Project = types.StringValue("0199a8c4-0000-7000-8000-000000000001")
	got, _ := runFreezeRead(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath: replyJSON(200, apiFreeze(client.FreezeUpcoming)),
	}, state)
	if got.Project != state.Project {
		t.Errorf("project = %v", got.Project)
	}
}

func TestChangeFreezeDestroyDeletesAnUpcomingWindow(t *testing.T) {
	f, resp := runFreezeDelete(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath:    replyJSON(200, apiFreeze(client.FreezeUpcoming)),
		"DELETE " + freezePath: replyStatus(204),
	})
	if resp.Diagnostics.HasError() || !slices.Equal(f.calls, []string{"GET " + freezePath, "DELETE " + freezePath}) {
		t.Errorf("diags %v calls %v", resp.Diagnostics, f.calls)
	}
}

func TestChangeFreezeDestroyEndsAnActiveWindow(t *testing.T) {
	f, resp := runFreezeDelete(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath:           replyJSON(200, apiFreeze(client.FreezeActive)),
		"POST " + freezePath + "/end": replyJSON(200, apiFreeze(client.FreezeEnded)),
	})
	if resp.Diagnostics.HasError() || !slices.Equal(f.calls, []string{"GET " + freezePath, "POST " + freezePath + "/end"}) {
		t.Errorf("diags %v calls %v", resp.Diagnostics, f.calls)
	}
}

func TestChangeFreezeDestroyDropsAnEndedWindow(t *testing.T) {
	f, resp := runFreezeDelete(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath: replyJSON(200, apiFreeze(client.FreezeEnded)),
	})
	if resp.Diagnostics.HasError() || !slices.Equal(f.calls, []string{"GET " + freezePath}) {
		t.Errorf("diags %v calls %v", resp.Diagnostics, f.calls)
	}
}

func TestChangeFreezeDestroyToleratesAGoneWindow(t *testing.T) {
	_, resp := runFreezeDelete(t, map[string]func(w http.ResponseWriter){"GET " + freezePath: replyStatus(404)})
	if resp.Diagnostics.HasError() {
		t.Error(resp.Diagnostics)
	}
}

// The window starts between the read and the DELETE: the API refuses the
// delete, and destroy ends it instead.
func TestChangeFreezeDestroyFollowsAWindowThatJustStarted(t *testing.T) {
	refused := replyJSON(400, map[string]any{"error": "bad_request", "message": "Only a change freeze that has not started can be deleted."})
	f, resp := runFreezeDelete(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath:           sequence(replyJSON(200, apiFreeze(client.FreezeUpcoming)), replyJSON(200, apiFreeze(client.FreezeActive))),
		"DELETE " + freezePath:        refused,
		"POST " + freezePath + "/end": replyJSON(200, apiFreeze(client.FreezeEnded)),
	})
	want := []string{"GET " + freezePath, "DELETE " + freezePath, "GET " + freezePath, "POST " + freezePath + "/end"}
	if resp.Diagnostics.HasError() || !slices.Equal(f.calls, want) {
		t.Errorf("diags %v calls %v", resp.Diagnostics, f.calls)
	}
}

func TestChangeFreezeDestroyReportsOtherRefusals(t *testing.T) {
	_, resp := runFreezeDelete(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath:           replyJSON(200, apiFreeze(client.FreezeActive)),
		"POST " + freezePath + "/end": replyJSON(403, map[string]any{"error": "forbidden", "message": "Only an Admin or Owner can manage change freezes."}),
	})
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Detail(), "Admin token") {
		t.Errorf("diags = %v", resp.Diagnostics)
	}
}

func TestChangeFreezeUpdateSendsOnlyChangesWithIfMatch(t *testing.T) {
	state := stateFreeze(client.FreezeActive)
	plan := planFreeze()
	plan.Name = types.StringValue("Release weekend (extended)")
	plan.EndsAt = types.StringValue("2099-12-28T09:00:00+01:00")
	plan.StartsAt = types.StringValue("2099-12-24T17:00:00Z") // the same instant, spelled differently
	api := apiFreeze(client.FreezeActive)
	api["name"], api["endsAt"] = "Release weekend (extended)", "2099-12-28T08:00:00Z"
	route := "PATCH " + freezePath
	f, got, resp := runFreezeUpdate(t, map[string]func(w http.ResponseWriter){
		route: withETag(`"v8"`, replyJSON(200, api)),
	}, plan, state, `"v7"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	body := jsonBody(t, f.bodies[route])
	if body["name"] != "Release weekend (extended)" || body["endsAt"] != "2099-12-28T08:00:00Z" ||
		body["startsAt"] != nil || body["reason"] != nil || body["environmentKeys"] != nil || body["allEnvironments"] != nil ||
		body["scheduledChangePolicy"] != nil {
		t.Errorf("patch body = %s", f.bodies[route])
	}
	if h := f.headers[route].Get("If-Match"); h != `"v7"` {
		t.Errorf("If-Match = %q", h)
	}
	if got.EndsAt.ValueString() != "2099-12-28T09:00:00+01:00" || got.StartsAt.ValueString() != "2099-12-24T17:00:00Z" ||
		got.Status.ValueString() != client.FreezeActive {
		t.Errorf("state = %+v", got)
	}
	raw, _ := resp.Private.GetKey(context.Background(), freezeETagKey)
	if decodeETag(raw) != `"v8"` {
		t.Errorf("stored ETag = %s", raw)
	}
}

func TestChangeFreezeUpdateWithoutETagIsUnconditional(t *testing.T) {
	plan := planFreeze()
	plan.Reason = types.StringValue("Shipping v2.1")
	route := "PATCH " + freezePath
	f, _, resp := runFreezeUpdate(t, map[string]func(w http.ResponseWriter){
		route: replyJSON(200, func() map[string]any { a := apiFreeze(client.FreezeUpcoming); a["reason"] = "Shipping v2.1"; return a }()),
	}, plan, stateFreeze(client.FreezeUpcoming), "")
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if _, ok := f.headers[route]["If-Match"]; ok {
		t.Error("sent If-Match without an ETag")
	}
}

func TestChangeFreezeUpdateSpellingOnlyWritesNothing(t *testing.T) {
	plan := planFreeze()
	plan.StartsAt = types.StringValue("2099-12-24T17:00:00.000000Z")
	f, got, resp := runFreezeUpdate(t, map[string]func(w http.ResponseWriter){
		"GET " + freezePath: replyJSON(200, apiFreeze(client.FreezeUpcoming)),
	}, plan, stateFreeze(client.FreezeUpcoming), `"v7"`)
	if resp.Diagnostics.HasError() || !slices.Equal(f.calls, []string{"GET " + freezePath}) {
		t.Errorf("diags %v calls %v", resp.Diagnostics, f.calls)
	}
	if got.StartsAt.ValueString() != "2099-12-24T17:00:00.000000Z" {
		t.Errorf("starts_at = %v", got.StartsAt)
	}
}

func TestChangeFreezeUpdateSwitchesToAllEnvironments(t *testing.T) {
	plan := planFreeze()
	plan.AllEnvironments, plan.EnvironmentKeys = types.BoolValue(true), types.SetNull(types.StringType)
	api := apiFreeze(client.FreezeUpcoming)
	api["allEnvironments"], api["environmentKeys"], api["environmentIds"] = true, []string{}, []string{}
	route := "PATCH " + freezePath
	f, got, resp := runFreezeUpdate(t, map[string]func(w http.ResponseWriter){route: replyJSON(200, api)},
		plan, stateFreeze(client.FreezeUpcoming), "")
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	body := jsonBody(t, f.bodies[route])
	if body["allEnvironments"] != true || body["environmentKeys"] != nil {
		t.Errorf("patch body = %s", f.bodies[route])
	}
	if !got.EnvironmentKeys.IsNull() || !got.AllEnvironments.ValueBool() {
		t.Errorf("state = %+v", got)
	}
}

func TestChangeFreezeUpdateActiveStartReportsTheAPIRefusal(t *testing.T) {
	plan := planFreeze()
	plan.StartsAt = types.StringValue("2099-12-25T00:00:00Z")
	msg := "The start of an active change freeze cannot be moved (startsAt)"
	_, _, resp := runFreezeUpdate(t, map[string]func(w http.ResponseWriter){
		"PATCH " + freezePath: replyJSON(400, map[string]any{"error": "bad_request", "message": msg}),
	}, plan, stateFreeze(client.FreezeActive), `"v7"`)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected the API's refusal")
	}
	if d := resp.Diagnostics[0].Detail(); !strings.Contains(d, msg) || !strings.Contains(d, "-replace") {
		t.Errorf("detail = %s", d)
	}
}

func TestChangeFreezeUpdateStaleETagSaysSo(t *testing.T) {
	plan := planFreeze()
	plan.Name = types.StringValue("Renamed")
	_, _, resp := runFreezeUpdate(t, map[string]func(w http.ResponseWriter){
		"PATCH " + freezePath: replyJSON(412, map[string]any{"error": "precondition_failed", "message": "The resource has changed."}),
	}, plan, stateFreeze(client.FreezeUpcoming), `"v7"`)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Detail(), "edited outside Terraform") {
		t.Errorf("diags = %v", resp.Diagnostics)
	}
}

func runFreezeModifyPlan(t *testing.T, plan, state changeFreezeModel, now time.Time) resource.ModifyPlanResponse {
	t.Helper()
	prev := freezeClock
	freezeClock = func() time.Time { return now }
	t.Cleanup(func() { freezeClock = prev })
	r := &changeFreezeResource{}
	s := resourceSchema(t, r)
	p := testPlan(t, s, plan)
	resp := resource.ModifyPlanResponse{Plan: p}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Plan: p, State: testState(t, s, state), Config: testConfig(t, s, plan),
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	return resp
}

func TestChangeFreezeEditingAnEndedWindowReplacesIt(t *testing.T) {
	plan := planFreeze()
	plan.StartsAt, plan.EndsAt = types.StringValue("2100-01-07T17:00:00Z"), types.StringValue("2100-01-10T08:00:00Z")
	resp := runFreezeModifyPlan(t, plan, stateFreeze(client.FreezeEnded), time.Date(2099, 12, 30, 0, 0, 0, 0, time.UTC))
	want := path.Paths{path.Root("starts_at"), path.Root("ends_at")}
	if !reflect.DeepEqual(resp.RequiresReplace, want) {
		t.Errorf("RequiresReplace = %v", resp.RequiresReplace)
	}
}

// The last refresh said Active, but ends_at has passed since: it is ended.
func TestChangeFreezeWindowPastItsEndCountsAsEnded(t *testing.T) {
	plan := planFreeze()
	plan.Reason = types.StringValue("Next release")
	resp := runFreezeModifyPlan(t, plan, stateFreeze(client.FreezeActive), time.Date(2099, 12, 27, 8, 0, 0, 0, time.UTC))
	if !reflect.DeepEqual(resp.RequiresReplace, path.Paths{path.Root("reason")}) {
		t.Errorf("RequiresReplace = %v", resp.RequiresReplace)
	}
}

func TestChangeFreezeEditingAnActiveWindowUpdatesInPlace(t *testing.T) {
	plan := planFreeze()
	plan.Reason = types.StringValue("Next release")
	resp := runFreezeModifyPlan(t, plan, stateFreeze(client.FreezeActive), time.Date(2099, 12, 25, 0, 0, 0, 0, time.UTC))
	if len(resp.RequiresReplace) != 0 {
		t.Errorf("RequiresReplace = %v", resp.RequiresReplace)
	}
}

func TestChangeFreezeEndedWindowRespelledIsNoChange(t *testing.T) {
	plan := planFreeze()
	plan.StartsAt = types.StringValue("2099-12-24T17:00:00Z")
	plan.EnvironmentKeys = freezeKeys("production", "staging")
	resp := runFreezeModifyPlan(t, plan, stateFreeze(client.FreezeEnded), time.Date(2099, 12, 30, 0, 0, 0, 0, time.UTC))
	if len(resp.RequiresReplace) != 0 {
		t.Errorf("RequiresReplace = %v", resp.RequiresReplace)
	}
}

func TestChangeFreezeRemovingEndsAtReplaces(t *testing.T) {
	cases := []struct {
		name          string
		state, config types.String
		want          bool
	}{
		{"removed", types.StringValue("2099-12-27T08:00:00Z"), types.StringNull(), true},
		{"moved", types.StringValue("2099-12-27T08:00:00Z"), types.StringValue("2099-12-28T08:00:00Z"), false},
		{"added", types.StringNull(), types.StringValue("2099-12-28T08:00:00Z"), false},
		{"still open-ended", types.StringNull(), types.StringNull(), false},
	}
	s := resourceSchema(t, &changeFreezeResource{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp planmodifier.StringResponse
			resp.PlanValue = tc.config
			openEndedReplace().PlanModifyString(context.Background(), planmodifier.StringRequest{
				Path: path.Root("ends_at"), StateValue: tc.state, ConfigValue: tc.config, PlanValue: tc.config,
				State: testState(t, s, stateFreeze(client.FreezeActive)), Plan: testPlan(t, s, planFreeze()),
			}, &resp)
			if resp.RequiresReplace != tc.want {
				t.Errorf("RequiresReplace = %v", resp.RequiresReplace)
			}
		})
	}
}

func TestChangeFreezeValidateConfig(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(m *changeFreezeModel)
		want   string
	}{
		{"valid scheduled", func(*changeFreezeModel) {}, ""},
		{"valid freeze now, open-ended", func(m *changeFreezeModel) { m.StartsAt, m.EndsAt = types.StringNull(), types.StringNull() }, ""},
		{"valid all environments", func(m *changeFreezeModel) {
			m.AllEnvironments, m.EnvironmentKeys = types.BoolValue(true), types.SetNull(types.StringType)
		}, ""},
		{"both environment settings", func(m *changeFreezeModel) { m.AllEnvironments = types.BoolValue(true) }, "not both"},
		{"no environments", func(m *changeFreezeModel) { m.EnvironmentKeys = types.SetNull(types.StringType) }, "Choose the environments"},
		{"scheduled without end", func(m *changeFreezeModel) { m.EndsAt = types.StringNull() }, "needs ends_at"},
		{"ends before it starts", func(m *changeFreezeModel) { m.EndsAt = types.StringValue("2099-12-24T17:00:00Z") }, "after starts_at"},
		{"unknown keys are not judged", func(m *changeFreezeModel) { m.EnvironmentKeys = types.SetUnknown(types.StringType) }, ""},
	}
	r := &changeFreezeResource{}
	s := resourceSchema(t, r)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := planFreeze()
			m.ID, m.Status, m.Enforcing, m.EndedAt = types.StringNull(), types.StringNull(), types.BoolNull(), types.StringNull()
			tc.mutate(&m)
			var resp resource.ValidateConfigResponse
			r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: testConfig(t, s, m)}, &resp)
			if tc.want == "" {
				if resp.Diagnostics.HasError() {
					t.Errorf("unexpected: %v", resp.Diagnostics)
				}
				return
			}
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Summary(), tc.want) {
				t.Errorf("diags = %v, want %q", resp.Diagnostics, tc.want)
			}
		})
	}
}
