package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	ErrBadCursor = errors.New("invalid cursor")
	ErrNotDead   = errors.New("only a dead event can be retried")
)

// OrderQuery selects one page of orders, newest first. Empty fields mean "any".
type OrderQuery struct {
	Status     string
	CustomerID string
	Cursor     string // from the previous page
	Limit      int
}

// EventQuery selects one page of webhook events, newest first.
type EventQuery struct {
	Status  string
	OrderID string
	Cursor  string
	Limit   int
}

// EventLog is an outbox event with its delivery history.
type EventLog struct {
	ID            int64      `json:"id"`
	Type          string     `json:"type"`
	OrderID       string     `json:"order_id"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"last_error,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"` // only while pending
	DeliveredAt   *time.Time `json:"delivered_at,omitempty"`
}

// CurrencyTotal sums orders of one currency. Currencies are never added up.
type CurrencyTotal struct {
	Currency         string `json:"currency"`
	OrderedCents     int64  `json:"ordered_cents"`
	CollectedCents   int64  `json:"collected_cents"`
	OutstandingCents int64  `json:"outstanding_cents"`
	OverdueCents     int64  `json:"overdue_cents"`
}

type Summary struct {
	ActiveOrders    int             `json:"active_orders"`
	CompletedOrders int             `json:"completed_orders"`
	Events          map[string]int  `json:"events"` // status -> count
	Totals          []CurrencyTotal `json:"totals"`
}

// Reporting is what the merchant dashboard needs on top of Store.
type Reporting interface {
	// ListOrders returns a page and the cursor of the next one ("" at the end).
	ListOrders(ctx context.Context, q OrderQuery) (orders []Order, next string, err error)
	ListEvents(ctx context.Context, q EventQuery) (events []EventLog, next string, err error)
	// RetryEvent makes a dead event due again, with a fresh set of attempts.
	RetryEvent(ctx context.Context, id int64, at time.Time) (EventLog, error)
	Summary(ctx context.Context, today time.Time) (Summary, error)
	// CountEvents returns how many outbox events have each status.
	CountEvents(ctx context.Context) (map[string]int, error)
}

// Pages are cut with a cursor (the last row seen) and not with OFFSET. New
// orders arriving between two requests would shift an OFFSET page, so the
// reader would see a row twice. A cursor also stays fast on page 1000.

func orderCursor(o Order) string {
	return fmt.Sprintf("%d_%s", o.CreatedAt.UnixMicro(), o.ID)
}

func parseOrderCursor(s string) (time.Time, string, error) {
	us, id, ok := strings.Cut(s, "_")
	n, err := strconv.ParseInt(us, 10, 64)
	if !ok || err != nil || id == "" {
		return time.Time{}, "", ErrBadCursor
	}
	return time.UnixMicro(n).UTC(), id, nil
}

func parseEventCursor(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 {
		return 0, ErrBadCursor
	}
	return n, nil
}
