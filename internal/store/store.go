// Package store defines the order model and its storage backends.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// Order and installment statuses.
const (
	StatusActive    = "active"
	StatusCompleted = "completed"
	StatusPending   = "pending"
	StatusPaid      = "paid"
)

// Webhook event types and outbox statuses.
const (
	EventOrderCreated    = "order.created"
	EventInstallmentPaid = "installment.paid"
	EventOrderCompleted  = "order.completed"

	EventPending   = "pending"
	EventDelivered = "delivered"
	EventDead      = "dead" // gave up after too many failed attempts
)

var (
	ErrNotFound    = errors.New("not found")
	ErrAlreadyPaid = errors.New("installment already paid")
	ErrOutOfOrder  = errors.New("earlier installments must be paid first")
)

type Installment struct {
	Seq         int        `json:"seq"`
	AmountCents int64      `json:"amount_cents"`
	DueDate     time.Time  `json:"due_date"`
	Status      string     `json:"status"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
}

type Order struct {
	ID           string        `json:"id"`
	CustomerID   string        `json:"customer_id"`
	TotalCents   int64         `json:"total_cents"`
	Currency     string        `json:"currency"`
	Status       string        `json:"status"`
	CreatedAt    time.Time     `json:"created_at"`
	Installments []Installment `json:"installments"`
}

// Store persists orders. Implementations must be safe for concurrent use.
type Store interface {
	// CreateOrder saves a new order. If idempotencyKey is not empty and an
	// order was already created with the same key, that order is returned
	// with created=false and nothing new is saved.
	CreateOrder(ctx context.Context, o Order, idempotencyKey string) (saved Order, created bool, err error)
	GetOrder(ctx context.Context, id string) (Order, error)
	// PayInstallment marks installment seq of an order as paid. Installments
	// must be paid in order. When the last one is paid the order completes.
	PayInstallment(ctx context.Context, orderID string, seq int, at time.Time) (Order, error)
}

// Event is a webhook waiting in the outbox. It is saved in the same
// transaction as the order change that caused it, so an event is never lost
// and never sent for a change that was rolled back.
type Event struct {
	ID       int64           `json:"-"`
	Type     string          `json:"type"`
	OrderID  string          `json:"order_id"`
	Payload  json.RawMessage `json:"-"` // the exact bytes sent to the merchant
	Attempts int             `json:"-"`
}

// Outbox is the worker's view of the stored events.
type Outbox interface {
	// ClaimEvents returns up to limit pending events that are due at now and
	// hides them from other workers until leaseUntil, so two workers never
	// send the same event at the same time.
	ClaimEvents(ctx context.Context, now, leaseUntil time.Time, limit int) ([]Event, error)
	MarkDelivered(ctx context.Context, id int64, at time.Time) error
	// MarkFailed records a failed attempt. The event is tried again at
	// retryAt, or never again if giveUp is true.
	MarkFailed(ctx context.Context, id int64, errMsg string, retryAt time.Time, giveUp bool) error
}

// newEvent builds the webhook body for an order change. Both backends use
// it, so the payload is identical whichever store is running.
func newEvent(typ string, o Order) Event {
	body, _ := json.Marshal(struct {
		Type  string `json:"type"`
		Order Order  `json:"order"`
	}{typ, o}) // marshalling plain structs cannot fail
	return Event{Type: typ, OrderID: o.ID, Payload: body}
}

// eventsForPayment returns the events a successful payment creates.
func eventsForPayment(o Order) []Event {
	events := []Event{newEvent(EventInstallmentPaid, o)}
	if o.Status == StatusCompleted {
		events = append(events, newEvent(EventOrderCompleted, o))
	}
	return events
}

// NewID returns a random 16-byte hex id.
func NewID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// applyPayment checks the payment rules and updates o in place.
// Both backends use it so they behave the same way.
func applyPayment(o *Order, seq int, at time.Time) error {
	idx := -1
	for i, in := range o.Installments {
		if in.Seq == seq {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrNotFound
	}
	if o.Installments[idx].Status == StatusPaid {
		return ErrAlreadyPaid
	}
	for _, in := range o.Installments[:idx] {
		if in.Status != StatusPaid {
			return ErrOutOfOrder
		}
	}

	paidAt := at.UTC().Truncate(time.Microsecond)
	o.Installments[idx].Status = StatusPaid
	o.Installments[idx].PaidAt = &paidAt
	if idx == len(o.Installments)-1 {
		o.Status = StatusCompleted
	}
	return nil
}
