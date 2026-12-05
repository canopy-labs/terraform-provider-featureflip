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
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const apiPrefix = "/api/v1"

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

// ifMatch sends If-Match: the write applies only while the resource still has
// that ETag (412 precondition_failed otherwise). Empty sends no header.
func ifMatch(etag string) Option { return func(o *reqOpts) { o.ifMatch = etag } }

// captureETag stores a successful response's ETag header (empty when absent) in dst.
func captureETag(dst *string) Option { return func(o *reqOpts) { o.etag = dst } }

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

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if o.ifMatch != "" {
				// The write may have landed: a retry would carry a stale If-Match.
				return err
			}
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			if o.ifMatch != "" {
				return err
			}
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
		if !retryable(resp.StatusCode) || (o.ifMatch != "" && !retryableConditional(resp.StatusCode)) {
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

// retryableConditional is the subset of retryable statuses that prove a
// conditional (If-Match) write was not applied, so it is safe to resend:
// 429 and 503 are refusals, whereas a 502 may follow a write that landed,
// and a resent If-Match would then fail on the write's own new ETag.
func retryableConditional(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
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
