package client

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
)

// A conditional PATCH that may have landed must not be resent: its If-Match
// would then be stale against the write's own new ETag.
func TestConditionalPatchIsNotRetriedAfterAnAmbiguousFailure(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusGatewayTimeout} {
		var calls atomic.Int32
		c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
		}))
		if _, err := c.UpdateChangeFreeze(context.Background(), "f1", UpdateChangeFreezeRequest{}, IfMatch(`"v1"`)); err == nil {
			t.Fatalf("%d: want an error", status)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("%d: PATCH sent %d times, want 1", status, n)
		}
	}
}

func TestConditionalPatchIsNotRetriedAfterATransportError(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		// Drop the connection once the request arrived: the write may have landed.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	if _, err := c.UpdateChangeFreeze(context.Background(), "f1", UpdateChangeFreezeRequest{}, IfMatch(`"v1"`)); err == nil {
		t.Fatal("want an error")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("PATCH sent %d times, want 1", n)
	}
}

// 429 and 503 refuse the request outright, so resending it is safe.
func TestConditionalPatchRetriesARefusal(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		var calls atomic.Int32
		c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(status)
				return
			}
			if r.Header.Get("If-Match") != `"v1"` {
				t.Errorf("retry If-Match = %q", r.Header.Get("If-Match"))
			}
			w.Header().Set("ETag", `"v2"`)
			_, _ = w.Write([]byte(`{"id":"f1"}`))
		}))
		var etag string
		_, err := c.UpdateChangeFreeze(context.Background(), "f1", UpdateChangeFreezeRequest{}, IfMatch(`"v1"`), CaptureETag(&etag))
		if err != nil || etag != `"v2"` || calls.Load() != 2 {
			t.Errorf("%d: err %v etag %q calls %d", status, err, etag, calls.Load())
		}
	}
}

// Without If-Match nothing changes: a 502 is still retried.
func TestUnconditionalPatchStillRetries502(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"id":"f1"}`))
	}))
	if _, err := c.UpdateChangeFreeze(context.Background(), "f1", UpdateChangeFreezeRequest{}); err != nil || calls.Load() != 2 {
		t.Errorf("err %v calls %d", err, calls.Load())
	}
}
