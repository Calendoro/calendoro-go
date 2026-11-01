# Calendoro for Go

**Status: not yet published to the Go module proxy.** The install command below works after the first release. Until then, use this folder directly.

Every method is generated from the Calendoro OpenAPI document. Standard library only, Go 1.23+.

```
go get github.com/Calendoro/calendoro-go
```

```go
client := calendoro.New(calendoro.WithAPIKey("cdo_...")) // or WithOAuthToken("cdoa_...")

me, err := client.Account.GetApiIdentity(ctx)

for hook, err := range client.Webhooks.ListWebhooksIter(ctx, nil) { // follows nextCursor
	if err != nil {
		return err
	}
	fmt.Println(hook.Url)
}

booking, err := client.Bookings.CreateBooking(ctx, &calendoro.CreateBookingRequest{ /* ... */ },
	calendoro.WithIdempotencyKey("order-1234")) // generated for you if omitted
```

Optional fields are pointers: `calendoro.Ptr(10)`. Enum fields are strings so a new server value cannot break old clients; the comment lists the values.

**Sending null**: `omitempty` cannot express an explicit null on an optional field. To clear one, use `client.Do(ctx, calendoro.Request{Method: "PATCH", Path: ..., Body: map[string]any{"dailyLimit": nil}})`.

**Retries**: `WithMaxRetries` (default 2), exponential backoff with full jitter, honoring `Retry-After`. GET, PUT, DELETE and calls with an idempotency key retry on network errors, 408, 429 and 5xx. Other writes retry only on 429, since a failed one may have taken effect.

**Timeouts**: `WithTimeout` per attempt (default 30s), `WithRequestTimeout` per call, plus your `ctx`.

**Errors**: `errors.As(err, &apiErr)` for `*calendoro.APIError` with `Status`, `Code`, `Message`, `Details`, `RequestID`, and `IsNotFound`, `IsConflict`, `IsRateLimited`, `IsAuth`. Network failures are `*calendoro.ConnectionError`.

**Webhooks**: pass the raw request body.

```go
event, err := calendoro.ConstructEvent(rawBody, r.Header.Get("Calendoro-Signature"), "whsec_...")
```

Methods documented as needing a user session refuse API keys and OAuth tokens; use `WithSessionToken`.
