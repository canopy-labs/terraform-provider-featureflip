package client

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCaptureETagAndIfMatch(t *testing.T) {
	var gotIfMatch []string
	c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIfMatch = append(gotIfMatch, r.Header.Get("If-Match"))
		if r.Method == http.MethodGet {
			w.Header().Set("ETag", `"abc123"`)
			w.Write([]byte(`{"id":"s1","key":"beta","name":"Beta"}`))
			return
		}
		w.Header().Set("ETag", `"def456"`)
		w.WriteHeader(http.StatusNoContent)
	}))
	ctx := context.Background()

	var etag string
	if _, err := c.GetSegment(ctx, "p", "beta", CaptureETag(&etag)); err != nil {
		t.Fatal(err)
	}
	if etag != `"abc123"` {
		t.Fatalf("captured ETag = %q, want the header as sent, quotes included", etag)
	}

	var written string
	if err := c.UpdateSegment(ctx, "p", "beta", UpdateSegmentRequest{Name: "Beta"}, IfMatch(etag), CaptureETag(&written)); err != nil {
		t.Fatal(err)
	}
	if written != `"def456"` {
		t.Errorf("ETag of the write response = %q", written)
	}
	if err := c.UpdateSegment(ctx, "p", "beta", UpdateSegmentRequest{Name: "Beta"}, IfMatch("")); err != nil {
		t.Fatal(err)
	}
	if want := []string{"", `"abc123"`, ""}; strings.Join(gotIfMatch, ",") != strings.Join(want, ",") {
		t.Errorf("If-Match per request = %q, want %q (an empty ETag sends no header)", gotIfMatch, want)
	}
}

func TestCaptureETagIsEmptyWithoutHeader(t *testing.T) {
	c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	}))
	etag := "stale"
	if _, err := c.GetFlagEnvConfig(context.Background(), "p", "f", "e", CaptureETag(&etag)); err != nil {
		t.Fatal(err)
	}
	if etag != "" {
		t.Errorf("ETag = %q, want empty: a configuration never created has no ETag", etag)
	}
}

func TestPreconditionFailed(t *testing.T) {
	c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPreconditionFailed)
		w.Write([]byte(`{"error":"precondition_failed","message":"The resource changed since the ETag you sent."}`))
	}))
	err := c.UpdateEnvironment(context.Background(), "p", "production", UpdateEnvironmentRequest{Name: "Production"}, IfMatch(`"old"`))
	if !IsPreconditionFailed(err) {
		t.Fatalf("want a precondition failure, got %v", err)
	}
	if IsPreconditionFailed(&APIError{StatusCode: http.StatusConflict, Code: "conflict"}) {
		t.Error("a 409 is not a precondition failure")
	}
}

// statusThenOK answers status for the first n requests, then 204.
func statusThenOK(status, n int, attempts *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if int(attempts.Add(1)) <= n {
			w.WriteHeader(status)
			w.Write([]byte(`{"error":"upstream","message":"gateway"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// A write carrying If-Match is not retried after a 502 or 504: the gateway may
// have passed the first attempt on, and if it was applied, the retry would be
// refused with 412 on the provider's own write.
func TestConditionalWriteIsNotRetriedAfterGatewayErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusGatewayTimeout} {
		var attempts atomic.Int32
		c := testClient(t, statusThenOK(status, 1, &attempts))
		err := c.UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}, IfMatch(`"e1"`))
		if attempts.Load() != 1 {
			t.Errorf("%d: %d attempts, want 1", status, attempts.Load())
		}
		var ae *APIError
		if !errors.As(err, &ae) || ae.StatusCode != status {
			t.Fatalf("%d: want the APIError, got %v", status, err)
		}
		if !strings.Contains(err.Error(), "was not retried") {
			t.Errorf("%d: the error should say why there was no retry: %q", status, err.Error())
		}
	}
}

// Without If-Match the retry policy is unchanged: 502 is retried, 504 is not.
func TestUnconditionalWriteRetriesAreUnchanged(t *testing.T) {
	var attempts atomic.Int32
	c := testClient(t, statusThenOK(http.StatusBadGateway, 2, &attempts))
	if err := c.UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}); err != nil {
		t.Fatalf("a 502 on an unconditional write should be retried to success, got %v", err)
	}
	if attempts.Load() != 3 {
		t.Errorf("%d attempts, want 3", attempts.Load())
	}

	var gw atomic.Int32
	c = testClient(t, statusThenOK(http.StatusGatewayTimeout, 1, &gw))
	if err := c.UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}); err == nil || gw.Load() != 1 {
		t.Errorf("504 is not retried: err %v after %d attempts", err, gw.Load())
	}
}

// 429 and 503 refuse a request before it is handled, so a conditional write is
// still retried after them.
func TestConditionalWriteIsRetriedAfterRefusals(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		var attempts atomic.Int32
		c := testClient(t, statusThenOK(status, 2, &attempts))
		if err := c.UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}, IfMatch(`"e1"`)); err != nil {
			t.Fatalf("%d: %v", status, err)
		}
		if attempts.Load() != 3 {
			t.Errorf("%d: %d attempts, want 3", status, attempts.Load())
		}
	}
}

// A conditional GET changes nothing, so it keeps the normal retries.
func TestConditionalGetIsRetried(t *testing.T) {
	var attempts atomic.Int32
	c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Write([]byte(`{"isEnabled":true,"rules":[]}`))
	}))
	if _, err := c.GetTargeting(context.Background(), "p", "f", "e", IfMatch(`"t1"`)); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Errorf("%d attempts, want 2", attempts.Load())
	}
}

// The connection drops after the request went out: it may have been applied.
func TestConditionalWriteIsNotRetriedAfterTheRequestWasSent(t *testing.T) {
	newClient := func(attempts *atomic.Int32) *Client {
		return testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		}))
	}

	var conditional atomic.Int32
	if err := newClient(&conditional).UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}, IfMatch(`"e1"`)); err == nil {
		t.Fatal("want an error")
	}
	if conditional.Load() != 1 {
		t.Errorf("conditional write: %d attempts, want 1", conditional.Load())
	}

	var plain atomic.Int32
	c := newClient(&plain)
	if err := c.UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}); err == nil {
		t.Fatal("want an error")
	}
	if want := int32(c.maxRetries + 1); plain.Load() != want {
		t.Errorf("unconditional write: %d attempts, want %d", plain.Load(), want)
	}
}

// A failure before the request is sent (here, every dial fails) can't have
// reached the API, so a conditional write is retried like any other.
func TestConditionalWriteIsRetriedWhenNeverSent(t *testing.T) {
	c := testClient(t, http.NotFoundHandler())
	var dials atomic.Int32
	c.httpClient.Transport = &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("connection refused")
		},
	}
	if err := c.UpdateFlag(context.Background(), "p", "f", UpdateFlagRequest{Name: "F"}, IfMatch(`"e1"`)); err == nil {
		t.Fatal("want an error")
	}
	if want := int32(c.maxRetries + 1); dials.Load() != want {
		t.Errorf("%d dials, want %d", dials.Load(), want)
	}
}
