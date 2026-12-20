// Package webhook delivers outbox events to a merchant's URL.
//
// Each request is signed with HMAC-SHA256 so the merchant can check that it
// came from us and was not changed or replayed. Failed deliveries are retried
// with exponential backoff.
package webhook

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/niraev/go-installments-api/internal/store"
)

// Header names sent with every webhook.
const (
	HeaderID        = "Webhook-Id"        // event id: receivers use it to ignore duplicates
	HeaderTimestamp = "Webhook-Timestamp" // unix seconds, part of the signed message
	HeaderSignature = "Webhook-Signature" // "v1=" + hex HMAC-SHA256
)

// Delivery settings.
const (
	MaxAttempts = 8                // then the event is marked dead (Dispatcher.MaxAttempts overrides it)
	BaseBackoff = 2 * time.Second  // 2s, 4s, 8s, ... between attempts
	MaxBackoff  = 10 * time.Minute // backoff never grows past this
	Lease       = 30 * time.Second // how long a claimed event is hidden from other workers
	BatchSize   = 20
)

// Sign returns the signature for a payload sent at timestamp.
// The timestamp is signed too, so an old request cannot be replayed later
// with a new timestamp.
func Sign(secret []byte, timestamp int64, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%d.", timestamp)
	mac.Write(payload)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

var (
	ErrBadSignature = errors.New("webhook signature does not match")
	ErrTooOld       = errors.New("webhook timestamp is outside the allowed window")
)

// Verify is what a merchant runs on their side. It rejects requests whose
// signature is wrong or whose timestamp is more than tolerance away from now.
func Verify(secret []byte, header http.Header, payload []byte, now time.Time, tolerance time.Duration) error {
	ts, err := strconv.ParseInt(header.Get(HeaderTimestamp), 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return ErrTooOld
	}
	want := Sign(secret, ts, payload)
	// hmac.Equal compares in constant time, so the check does not leak how
	// many leading characters of a forged signature were right.
	if !hmac.Equal([]byte(want), []byte(header.Get(HeaderSignature))) {
		return ErrBadSignature
	}
	return nil
}

// Backoff returns how long to wait after the given number of failed attempts.
func Backoff(attempts int) time.Duration {
	if attempts < 1 {
		return BaseBackoff
	}
	if attempts > 20 { // 2s << 20 is already far past MaxBackoff; also avoids overflow
		return MaxBackoff
	}
	d := BaseBackoff << (attempts - 1) // doubles each time
	return min(d, MaxBackoff)
}

// Dispatcher sends pending outbox events to one URL.
type Dispatcher struct {
	Outbox store.Outbox
	URL    string
	Secret []byte
	Client *http.Client
	Log    *slog.Logger
	Now    func() time.Time

	MaxAttempts int // 0 means the MaxAttempts constant
}

// Run delivers events every interval until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := d.DeliverBatch(ctx); err != nil && ctx.Err() == nil {
			d.Log.Error("deliver webhooks", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// DeliverBatch claims one batch of due events and tries to send each one.
// It returns how many were delivered.
func (d *Dispatcher) DeliverBatch(ctx context.Context) (int, error) {
	now := d.Now()
	events, err := d.Outbox.ClaimEvents(ctx, now, now.Add(Lease), BatchSize)
	if err != nil {
		return 0, err
	}

	delivered := 0
	for _, e := range events {
		sendErr := d.send(ctx, e)
		if sendErr == nil {
			delivered++
			if err := d.Outbox.MarkDelivered(ctx, e.ID, d.Now()); err != nil {
				return delivered, err
			}
			d.Log.Info("webhook delivered", "event_id", e.ID, "type", e.Type)
			continue
		}

		attempts := e.Attempts + 1
		giveUp := attempts >= cmp.Or(d.MaxAttempts, MaxAttempts)
		retryAt := d.Now().Add(Backoff(attempts))
		if err := d.Outbox.MarkFailed(ctx, e.ID, sendErr.Error(), retryAt, giveUp); err != nil {
			return delivered, err
		}
		d.Log.Warn("webhook failed", "event_id", e.ID, "attempt", attempts,
			"give_up", giveUp, "retry_at", retryAt, "err", sendErr)
	}
	return delivered, nil
}

func (d *Dispatcher) send(ctx context.Context, e store.Event) error {
	ts := d.Now().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(e.Payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderID, strconv.FormatInt(e.ID, 10))
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderSignature, Sign(d.Secret, ts, e.Payload))

	res, err := d.Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16)) // drain so the connection can be reused

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("merchant returned HTTP %d", res.StatusCode)
	}
	return nil
}
