// Package calendoro is the Go client for the Calendoro scheduling API.
// The runtime here handles auth, retries, timeouts, idempotency keys, paging and errors; *_gen.go is generated from OpenAPI.
package calendoro

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Version is the SDK version sent in the User-Agent.
const Version = "0.1.0"

// Client is the low-level client. Use New, which adds a field per API area.
type Client struct {
	token      string
	baseURL    string
	timeout    time.Duration
	maxRetries int
	http       *http.Client
}

// Option configures New.
type Option func(*Client)

// WithAPIKey authenticates with an API key (cdo_...).
func WithAPIKey(key string) Option { return func(c *Client) { c.token = key } }

// WithOAuthToken authenticates with an OAuth access token (cdoa_...).
func WithOAuthToken(token string) Option { return func(c *Client) { c.token = token } }

// WithSessionToken authenticates as a signed-in user (cds_...), which session-only operations need.
func WithSessionToken(token string) Option { return func(c *Client) { c.token = token } }

// WithBaseURL overrides https://api.calendoro.com.
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

// WithTimeout sets the timeout of each attempt. The default is 30 seconds.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

// WithMaxRetries sets the retries after the first attempt. The default is 2.
func WithMaxRetries(n int) Option { return func(c *Client) { c.maxRetries = n } }

// WithHTTPClient supplies the http.Client.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

func newClient(opts []Option) *Client {
	c := &Client{baseURL: "https://api.calendoro.com", timeout: 30 * time.Second, maxRetries: 2, http: http.DefaultClient}
	for _, o := range opts {
		o(c)
	}
	return c
}

// RequestOption overrides settings for one call.
type RequestOption func(*callSettings)

type callSettings struct {
	idempotencyKey string
	timeout        time.Duration
}

// WithIdempotencyKey sets the Idempotency-Key of an idempotent operation. One is generated if omitted.
func WithIdempotencyKey(key string) RequestOption {
	return func(s *callSettings) { s.idempotencyKey = key }
}

// WithRequestTimeout sets the timeout of each attempt of this call.
func WithRequestTimeout(d time.Duration) RequestOption {
	return func(s *callSettings) { s.timeout = d }
}

// Request describes one API call. Use it with Do for anything the typed methods cannot express, such as sending an explicit null.
type Request struct {
	Method     string
	Path       string
	PathParams map[string]string
	Query      map[string]any
	Body       any
	Idempotent bool
}

// APIError is an error response. Quote RequestID to support. Use errors.As, then branch on Code or the Is* helpers.
type APIError struct {
	Status     int
	Code       string
	Message    string
	Details    any
	RequestID  string
	RetryAfter *time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("calendoro: %d %s: %s (request %s)", e.Status, e.Code, e.Message, e.RequestID)
}

// IsNotFound reports a 404.
func (e *APIError) IsNotFound() bool { return e.Status == 404 }

// IsConflict reports a 409, such as an idempotency key reused with a different body.
func (e *APIError) IsConflict() bool { return e.Status == 409 }

// IsRateLimited reports a 429.
func (e *APIError) IsRateLimited() bool { return e.Status == 429 }

// IsAuth reports a 401 or 403.
func (e *APIError) IsAuth() bool { return e.Status == 401 || e.Status == 403 }

// ConnectionError means no response arrived. Timeout tells a timeout from other failures.
type ConnectionError struct {
	Err     error
	Timeout bool
}

func (e *ConnectionError) Error() string { return "calendoro: request failed: " + e.Err.Error() }

// Unwrap returns the transport error.
func (e *ConnectionError) Unwrap() error { return e.Err }

// Ptr returns a pointer to v, for optional fields.
func Ptr[T any](v T) *T { return &v }

func encodeQuery(q map[string]any) string {
	vals := url.Values{}
	for k, v := range q {
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Slice {
			for i := 0; i < rv.Len(); i++ {
				vals.Add(k, fmt.Sprint(rv.Index(i).Interface()))
			}
		} else if v != nil {
			vals.Set(k, fmt.Sprint(v))
		}
	}
	return vals.Encode()
}

func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func retryable(status int) bool {
	return status == 408 || status == 429 || status >= 500 && status <= 504
}

// Do runs a request and returns the raw response body. The typed methods go through here.
func (c *Client) Do(ctx context.Context, r Request, opts ...RequestOption) ([]byte, error) {
	s := callSettings{timeout: c.timeout}
	for _, o := range opts {
		o(&s)
	}
	path := r.Path
	for k, v := range r.PathParams {
		path = strings.ReplaceAll(path, "{"+k+"}", url.PathEscape(v))
	}
	target := c.baseURL + path
	if qs := encodeQuery(r.Query); qs != "" {
		target += "?" + qs
	}
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = json.Marshal(r.Body); err != nil {
			return nil, fmt.Errorf("calendoro: encoding body: %w", err)
		}
	}
	key := s.idempotencyKey
	if r.Idempotent && key == "" {
		key = newKey() // one key for every retry of this call
	}
	// A POST or PATCH without a key may already have taken effect, so only a 429, which the server refused up front, is safe to repeat.
	safe := r.Idempotent || r.Method == "GET" || r.Method == "PUT" || r.Method == "DELETE"
	for attempt := 0; ; attempt++ {
		out, err := c.once(ctx, r, target, body, key, s.timeout)
		if err == nil {
			return out, nil
		}
		if attempt >= c.maxRetries || ctx.Err() != nil {
			return nil, err
		}
		var wait time.Duration
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if !retryable(apiErr.Status) || (!safe && apiErr.Status != 429) {
				return nil, err
			}
			if apiErr.RetryAfter != nil {
				wait = min(*apiErr.RetryAfter, time.Minute)
			} else {
				wait = backoff(attempt)
			}
		} else {
			if !safe {
				return nil, err
			}
			wait = backoff(attempt)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Exponential backoff with full jitter.
func backoff(attempt int) time.Duration {
	ceiling := math.Min(8, 0.5*math.Pow(2, float64(attempt)))
	return time.Duration(mrand.Float64() * ceiling * float64(time.Second))
}

func (c *Client) once(ctx context.Context, r Request, target string, body []byte, key string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("calendoro: building request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "calendoro-go/"+Version)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, &ConnectionError{Err: err, Timeout: errors.Is(err, context.DeadlineExceeded)}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, &ConnectionError{Err: err, Timeout: errors.Is(err, context.DeadlineExceeded)}
	}
	if res.StatusCode < 400 {
		return raw, nil
	}
	return nil, apiError(res, raw)
}

func apiError(res *http.Response, raw []byte) *APIError {
	var parsed struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Details   any    `json:"details"`
			RequestID string `json:"requestId"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed) // a proxy's HTML error page still becomes an APIError below
	e := &APIError{Status: res.StatusCode, Code: parsed.Error.Code, Message: parsed.Error.Message, Details: parsed.Error.Details, RequestID: res.Header.Get("X-Request-Id")}
	if e.RequestID == "" {
		e.RequestID = parsed.Error.RequestID
	}
	if e.Code == "" {
		e.Code = "http_error"
		e.Message = res.Status
	}
	if secs, err := strconv.ParseFloat(res.Header.Get("Retry-After"), 64); err == nil && secs >= 0 {
		d := time.Duration(secs * float64(time.Second))
		e.RetryAfter = &d
	}
	return e
}

func send[T any](ctx context.Context, c *Client, r Request, opts []RequestOption) (*T, error) {
	raw, err := c.Do(ctx, r, opts...)
	if err != nil {
		return nil, err
	}
	out := new(T)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("calendoro: decoding response: %w", err)
		}
	}
	return out, nil
}

func paginate[T any](ctx context.Context, c *Client, r Request, opts []RequestOption) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		q := map[string]any{}
		for k, v := range r.Query {
			q[k] = v
		}
		r.Query = q
		for {
			page, err := send[struct {
				Data       []T     `json:"data"`
				NextCursor *string `json:"nextCursor"`
			}](ctx, c, r, opts)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, item := range page.Data {
				if !yield(item, nil) {
					return
				}
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				return
			}
			q["cursor"] = *page.NextCursor
		}
	}
}
