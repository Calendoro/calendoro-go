package calendoro

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// DefaultWebhookTolerance is how far a delivery's timestamp may be from now.
const DefaultWebhookTolerance = 300 * time.Second

// ErrWebhookSignature means a delivery's signature is missing, wrong or too old.
var ErrWebhookSignature = errors.New("calendoro: invalid webhook signature")

// WebhookEvent is the JSON body of every delivery. Deduplicate on ID: delivery is at least once.
type WebhookEvent struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	CreatedAt   string          `json:"createdAt"`
	Data        json.RawMessage `json:"data"`
	Version     string          `json:"version,omitempty"`
	BookingID   *string         `json:"bookingId,omitempty"`
	EventTypeID *string         `json:"eventTypeId,omitempty"`
}

// VerifySignature reports whether the Calendoro-Signature header signs the raw body with secret, within tolerance of now.
// Pass every header value joined with commas, or the single value; an empty header is simply false.
func VerifySignature(header, secret string, body []byte, now time.Time, tolerance time.Duration) bool {
	var timestamp int64
	found := false
	var signatures []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "t" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 && v[0] != '+' && v[0] != '-' {
				timestamp, found = n, true
			}
		} else if k == "v1" {
			signatures = append(signatures, v)
		}
	}
	if !found {
		return false
	}
	age := now.Unix() - timestamp
	if age < 0 {
		age = -age
	}
	if age > int64(tolerance/time.Second) {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10) + "."))
	mac.Write(body)
	expected := mac.Sum(nil)
	for _, s := range signatures {
		if got, err := hex.DecodeString(s); err == nil && hmac.Equal(got, expected) {
			return true
		}
	}
	return false
}

// ConstructEvent verifies a delivery with the default tolerance and parses it. Pass the raw request body.
func ConstructEvent(body []byte, header, secret string) (*WebhookEvent, error) {
	if !VerifySignature(header, secret, body, time.Now(), DefaultWebhookTolerance) {
		return nil, ErrWebhookSignature
	}
	event := new(WebhookEvent)
	if err := json.Unmarshal(body, event); err != nil {
		return nil, err
	}
	return event, nil
}
