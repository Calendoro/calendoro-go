package calendoro

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type stub struct {
	mu       sync.Mutex
	seen     []*http.Request
	failures int
	status   int
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.seen = append(s.seen, r)
	fail := s.failures > 0
	if fail {
		s.failures--
	}
	s.mu.Unlock()
	w.Header().Set("X-Request-Id", "req_stub")
	write := func(status int, body string) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
	switch {
	case fail:
		w.Header().Set("Retry-After", "0")
		write(s.status, `{"error":{"code":"stub_failure","message":"try again"}}`)
	case strings.HasPrefix(r.URL.Path, "/slow"):
		time.Sleep(time.Second)
	case r.URL.Path == "/v1/webhooks" && r.URL.Query().Get("cursor") == "p2":
		write(200, `{"data":[{"id":"whk_2"}],"nextCursor":null}`)
	case r.URL.Path == "/v1/webhooks":
		write(200, `{"data":[{"id":"whk_1"}],"nextCursor":"p2"}`)
	case r.URL.Path == "/v1/me":
		write(200, `{"organizationId":"org_1"}`)
	case r.URL.Path == "/v1/bookings" && r.Method == "POST":
		write(201, `{"id":"bkg_1","status":"confirmed","futureField":1}`)
	case (r.URL.Path == "/v1/event-types" || r.URL.Path == "/v1/auth/login") && r.Method == "POST":
		write(500, `{"error":{"code":"internal","message":"boom"}}`)
	default:
		write(404, `{"error":{"code":"not_found","message":"nope"}}`)
	}
}

func setup(t *testing.T, opts ...Option) (*Calendoro, *stub) {
	t.Helper()
	s := &stub{status: 503}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return New(append([]Option{WithAPIKey("cdo_key"), WithBaseURL(srv.URL)}, opts...)...), s
}

func TestAuth(t *testing.T) {
	c, s := setup(t)
	me, err := c.Account.GetApiIdentity(context.Background())
	if err != nil || me.OrganizationId != "org_1" {
		t.Fatal(me, err)
	}
	if got := s.seen[0].Header.Get("Authorization"); got != "Bearer cdo_key" {
		t.Fatal(got)
	}
	c, s = setup(t, WithOAuthToken("cdoa_t"))
	if _, err := c.Account.GetApiIdentity(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.seen[0].Header.Get("Authorization"); got != "Bearer cdoa_t" {
		t.Fatal(got)
	}
}

func TestRetries(t *testing.T) {
	c, s := setup(t)
	s.failures = 1
	if _, err := c.Account.GetApiIdentity(context.Background()); err != nil || len(s.seen) != 2 {
		t.Fatal(err, len(s.seen))
	}
	c, s = setup(t)
	s.failures = 3
	var apiErr *APIError
	if _, err := c.Account.GetApiIdentity(context.Background()); !errors.As(err, &apiErr) || len(s.seen) != 3 {
		t.Fatal(err, len(s.seen))
	}
}

func TestIdempotencyKeyStableAcrossRetries(t *testing.T) {
	c, s := setup(t)
	s.failures = 1
	b, err := c.Bookings.CreateBooking(context.Background(), &CreateBookingRequest{})
	if err != nil || b.Id != "bkg_1" {
		t.Fatal(b, err)
	}
	k0, k1 := s.seen[0].Header.Get("Idempotency-Key"), s.seen[1].Header.Get("Idempotency-Key")
	if k0 == "" || k0 != k1 {
		t.Fatal(k0, k1)
	}
	if _, err := c.Bookings.CreateBooking(context.Background(), &CreateBookingRequest{}, WithIdempotencyKey("mine")); err != nil {
		t.Fatal(err)
	}
	if got := s.seen[2].Header.Get("Idempotency-Key"); got != "mine" {
		t.Fatal(got)
	}
}

func TestWriteWithoutKeyNotRetriedOn500(t *testing.T) {
	c, s := setup(t)
	if _, err := c.Authentication.Login(context.Background(), &LoginRequest{}); err == nil || len(s.seen) != 1 {
		t.Fatal(err, len(s.seen))
	}
}

func TestIterator(t *testing.T) {
	c, _ := setup(t)
	var ids []string
	for w, err := range c.Webhooks.ListWebhooksIter(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, w.Id)
	}
	if strings.Join(ids, ",") != "whk_1,whk_2" {
		t.Fatal(ids)
	}
}

func TestTypedError(t *testing.T) {
	c, s := setup(t)
	_, err := c.EventTypes.GetEventType(context.Background(), "a/b")
	var e *APIError
	if !errors.As(err, &e) || !e.IsNotFound() || e.Code != "not_found" || e.RequestID != "req_stub" {
		t.Fatal(err)
	}
	if got := s.seen[0].URL.EscapedPath(); got != "/v1/event-types/a%2Fb" {
		t.Fatal(got)
	}
}

func TestTimeout(t *testing.T) {
	c, _ := setup(t, WithTimeout(50*time.Millisecond), WithMaxRetries(0))
	_, err := c.Do(context.Background(), Request{Method: "GET", Path: "/slow"})
	var e *ConnectionError
	if !errors.As(err, &e) || !e.Timeout {
		t.Fatal(err)
	}
}

func TestWebhookVectorsMatchPackagesWebhooks(t *testing.T) {
	raw, err := os.ReadFile("fixtures/webhook-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name      string  `json:"name"`
		Header    *string `json:"header"`
		Secret    string  `json:"secret"`
		Body      string  `json:"body"`
		Now       int64   `json:"now"`
		Tolerance *int64  `json:"tolerance"`
		Valid     bool    `json:"valid"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			tolerance := DefaultWebhookTolerance
			if v.Tolerance != nil {
				tolerance = time.Duration(*v.Tolerance) * time.Second
			}
			header := ""
			if v.Header != nil {
				header = *v.Header
			}
			if got := VerifySignature(header, v.Secret, []byte(v.Body), time.Unix(v.Now, 0), tolerance); got != v.Valid {
				t.Fatalf("got %v", got)
			}
		})
	}
	if _, err := ConstructEvent([]byte("{}"), "", "s"); !errors.Is(err, ErrWebhookSignature) {
		t.Fatal(err)
	}
}
