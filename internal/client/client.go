// Package client is a minimal hand-written client for the Featureflip
// public Management API (/api/v1).
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const apiPrefix = "/api/v1"

// preconditionFailed is the error code of a 412: the If-Match ETag is no
// longer the resource's current one.
const preconditionFailed = "precondition_failed"

// changeReasonRequired is the error code a write gets (422) when it reaches an
// environment that requires a change reason and none was sent.
const changeReasonRequired = "change_reason_required"

type Client struct {
	baseURL *url.URL
	token   string
	Org     string
	// ChangeReason, when set, is sent as X-Intent-Reason on every write, and
	// recorded in the audit log. Environments that require a change reason
	// refuse writes without one.
	ChangeReason string
	httpClient   *http.Client
	userAgent    string
	maxRetries   int
	backoffBase  time.Duration
}

func New(baseURL, token, org, version string) (*Client, error) {
	u, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid base_url %q", baseURL)
	}
	return &Client{
		baseURL:     u,
		token:       token,
		Org:         org,
		httpClient:  &http.Client{Timeout: 60 * time.Second},
		userAgent:   "terraform-provider-featureflip/" + version,
		maxRetries:  4,
		backoffBase: 500 * time.Millisecond,
	}, nil
}

// APIError is the public API's snake_case error envelope plus HTTP status.
type APIError struct {
	StatusCode int                 `json:"-"`
	Code       string              `json:"error"`
	Message    string              `json:"message"`
	DocsURL    string              `json:"docs_url"`
	Fields     map[string][]string `json:"fields"`
	RetryAfter *int                `json:"retry_after"`
	DidYouMean []string            `json:"did_you_mean"`
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("Featureflip API error %d (%s): %s", e.StatusCode, e.Code, e.Message)
	if len(e.DidYouMean) > 0 {
		msg += fmt.Sprintf(" — did you mean: %s?", strings.Join(e.DidYouMean, ", "))
	}
	if len(e.Fields) > 0 {
		keys := make([]string, 0, len(e.Fields))
		for k := range e.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s: %s", k, strings.Join(e.Fields[k], "; ")))
		}
		msg += " — " + strings.Join(parts, " | ")
	}
	if e.Code == changeReasonRequired {
		msg += "\n\nThis change reaches an environment that requires a change reason. Set change_reason in the provider block " +
			"(or the FEATUREFLIP_CHANGE_REASON environment variable) to why you are making it, for example " +
			"change_reason = var.change_reason with terraform apply -var 'change_reason=...'."
	}
	return msg
}

// encodeChangeReason percent-encodes a reason for the X-Intent-Reason header,
// which carries it as percent-encoded UTF-8. QueryEscape encodes a superset of
// what encodeURIComponent does, apart from writing a space as "+", which the
// API would keep as a literal plus.
func encodeChangeReason(reason string) string {
	return strings.ReplaceAll(url.QueryEscape(reason), "+", "%20")
}

func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound
}

// IsPreconditionFailed reports whether err is the API's 412: the resource no
// longer has the ETag a request sent in If-Match, so it changed since that read.
func IsPreconditionFailed(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.StatusCode == http.StatusPreconditionFailed || ae.Code == preconditionFailed)
}

// HasCode reports whether err is an APIError whose error code, message, or
// any field-validation message contains the given upstream guard code
// (e.g. "LAST_ENVIRONMENT"). Guard codes are embedded in validation-failed
// field messages, not in the top-level message.
func HasCode(err error, code string) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	if strings.Contains(ae.Code, code) || strings.Contains(ae.Message, code) {
		return true
	}
	for _, msgs := range ae.Fields {
		for _, m := range msgs {
			if strings.Contains(m, code) {
				return true
			}
		}
	}
	return false
}

type reqOpts struct {
	idempotent bool
	ifMatch    string
	etag       *string
}

type Option func(*reqOpts)

// Idempotent marks a request as a create POST: a stable Idempotency-Key
// header is generated once and reused across retries.
func Idempotent() Option { return func(o *reqOpts) { o.idempotent = true } }

// IfMatch sends etag as If-Match. On a write, the API applies it only if the
// resource still has that ETag and answers 412 otherwise; on a GET, it answers
// 412 unless that is still the current ETag. An empty etag sends no header.
//
// Only GETs, the PUTs of resources that return an ETag and the change-freeze
// PATCH accept the header: the API refuses it with 400 on any other write. A write carrying it is not
// retried after a failure that may have reached the API (see do).
func IfMatch(etag string) Option { return func(o *reqOpts) { o.ifMatch = etag } }

// CaptureETag stores the ETag header of a successful response in *dst, or ""
// when the response has none.
func CaptureETag(dst *string) Option { return func(o *reqOpts) { o.etag = dst } }

func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any, opts ...Option) error {
	var o reqOpts
	for _, fn := range opts {
		fn(&o)
	}

	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}

	reqURL := c.baseURL.String() + apiPrefix + path
	if query != nil {
		reqURL += "?" + query.Encode()
	}

	idemKey := ""
	if o.idempotent {
		idemKey = uuid.NewString()
	}
	// A conditional write (If-Match on anything but a GET) must not be retried
	// once an attempt may have reached the API: if that attempt was applied,
	// the resource's ETag has moved, and the retry would fail with 412 on the
	// provider's own write. So it is retried only after 429 and 503, which
	// refuse a request before handling it, and after a transport error that
	// struck before the request headers were sent. A 502 or 504, a transport
	// error after sending, or a failure reading the response ends it at once.
	// Every other request keeps the usual retries.
	conditionalWrite := o.ifMatch != "" && method != http.MethodGet

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			if err := sleepCtx(ctx, c.backoff(attempt, lastErr)); err != nil {
				return err
			}
		}

		req, err := http.NewRequestWithContext(ctx, method, reqURL, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("User-Agent", c.userAgent)
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		if o.ifMatch != "" {
			req.Header.Set("If-Match", o.ifMatch)
		}
		if c.ChangeReason != "" && method != http.MethodGet {
			req.Header.Set("X-Intent-Reason", encodeChangeReason(c.ChangeReason))
		}
		// sent records whether this attempt's headers went out. Until they
		// have, the API cannot have seen the request, so even a conditional
		// write is safe to retry.
		var sent atomic.Bool
		if conditionalWrite {
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
				WroteHeaders: func() { sent.Store(true) },
			}))
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if conditionalWrite && sent.Load() {
				return notRetried(err)
			}
			lastErr = err
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			if conditionalWrite {
				return notRetried(err)
			}
			lastErr = err
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if o.etag != nil {
				*o.etag = resp.Header.Get("ETag")
			}
			if out != nil && len(body) > 0 {
				return json.Unmarshal(body, out)
			}
			return nil
		}

		apiErr := &APIError{StatusCode: resp.StatusCode, Code: "unknown", Message: strings.TrimSpace(string(body))}
		_ = json.Unmarshal(body, apiErr) // best-effort: non-JSON bodies keep the raw-text fallback
		if apiErr.Message == "" {
			apiErr.Message = http.StatusText(resp.StatusCode)
		}
		lastErr = apiErr
		if conditionalWrite && gatewayFailure(resp.StatusCode) {
			return notRetried(apiErr)
		}
		if !retryable(resp.StatusCode) {
			return apiErr
		}
	}
	return lastErr
}

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable:
		return true
	}
	return false
}

// gatewayFailure reports a 502 or 504: a gateway answered, and it may already
// have passed the request on, so a write may have been applied. A write
// carrying If-Match is never retried after one. 429 and 503 refuse a request
// before it is handled, so those are retried as usual.
func gatewayFailure(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusGatewayTimeout
}

// notRetried explains why a conditional write failed without a retry. It wraps
// err, so errors.As still finds an *APIError.
func notRetried(err error) error {
	return fmt.Errorf("%w\n\nThis conditional write (If-Match) was not retried: the failed attempt may have reached "+
		"Featureflip and been applied, and a retry would then be refused as a conflicting change. Run terraform plan "+
		"to see whether it was applied.", err)
}

const maxBackoff = 60 * time.Second

func (c *Client) backoff(attempt int, lastErr error) time.Duration {
	var ae *APIError
	if errors.As(lastErr, &ae) && ae.RetryAfter != nil {
		d := time.Duration(*ae.RetryAfter) * time.Second
		if d > maxBackoff {
			d = maxBackoff
		}
		return d
	}
	d := c.backoffBase * time.Duration(1<<(attempt-1))
	d += time.Duration(rand.Int64N(int64(d/2) + 1))
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

func listAll[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	var all []T
	cursor := ""
	for {
		q := url.Values{"limit": {"100"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var p page[T]
		if err := c.do(ctx, http.MethodGet, path, q, nil, &p); err != nil {
			return nil, err
		}
		all = append(all, p.Items...)
		if p.NextCursor == nil || *p.NextCursor == "" {
			return all, nil
		}
		cursor = *p.NextCursor
	}
}

// orgPath builds /orgs/{org}/<parts…> with each part path-escaped.
func (c *Client) orgPath(parts ...string) string {
	segs := []string{"", "orgs", url.PathEscape(c.Org)}
	for _, p := range parts {
		segs = append(segs, url.PathEscape(p))
	}
	return strings.Join(segs, "/")
}

func pathEscape(s string) string { return url.PathEscape(s) }
