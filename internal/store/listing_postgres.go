package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/lib/pq"
)

func (p *Postgres) ListOrders(ctx context.Context, q OrderQuery) ([]Order, string, error) {
	var before sql.NullTime
	var beforeID string
	if q.Cursor != "" {
		at, id, err := parseOrderCursor(q.Cursor)
		if err != nil {
			return nil, "", err
		}
		before, beforeID = sql.NullTime{Time: at, Valid: true}, id
	}

	// One extra row tells us whether there is another page.
	rows, err := p.db.QueryContext(ctx, `
		SELECT id, customer_id, total_cents, currency, status, created_at
		FROM orders
		WHERE ($1 = '' OR status = $1)
		  AND ($2 = '' OR customer_id = $2)
		  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4))
		ORDER BY created_at DESC, id DESC
		LIMIT $5`,
		q.Status, q.CustomerID, before, beforeID, q.Limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	orders := []Order{}
	index := map[string]int{}
	var ids []string
	for rows.Next() {
		var o Order
		if err := rows.Scan(&o.ID, &o.CustomerID, &o.TotalCents, &o.Currency, &o.Status, &o.CreatedAt); err != nil {
			return nil, "", err
		}
		o.CreatedAt = o.CreatedAt.UTC()
		index[o.ID] = len(orders)
		ids = append(ids, o.ID)
		orders = append(orders, o)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	// All installments in one query. Asking once per order would mean 21
	// queries for a page of 20 (the "N+1" problem).
	items, err := p.db.QueryContext(ctx, `
		SELECT order_id, seq, amount_cents, due_date, status, paid_at
		FROM installments WHERE order_id = ANY($1) ORDER BY order_id, seq`, pq.Array(ids))
	if err != nil {
		return nil, "", err
	}
	defer items.Close()
	for items.Next() {
		var orderID string
		var in Installment
		if err := items.Scan(&orderID, &in.Seq, &in.AmountCents, &in.DueDate, &in.Status, &in.PaidAt); err != nil {
			return nil, "", err
		}
		in.DueDate = in.DueDate.UTC()
		in.PaidAt = utc(in.PaidAt)
		o := &orders[index[orderID]]
		o.Installments = append(o.Installments, in)
	}
	if err := items.Err(); err != nil {
		return nil, "", err
	}

	if len(orders) > q.Limit {
		orders = orders[:q.Limit]
		return orders, orderCursor(orders[q.Limit-1]), nil
	}
	return orders, "", nil
}

const eventColumns = `id, event_type, order_id, status, attempts, COALESCE(last_error, ''), created_at, next_attempt_at, delivered_at`

func scanEvent(scan func(...any) error) (EventLog, error) {
	var e EventLog
	err := scan(&e.ID, &e.Type, &e.OrderID, &e.Status, &e.Attempts, &e.LastError, &e.CreatedAt, &e.NextAttemptAt, &e.DeliveredAt)
	e.CreatedAt = e.CreatedAt.UTC()
	e.NextAttemptAt, e.DeliveredAt = utc(e.NextAttemptAt), utc(e.DeliveredAt)
	if e.Status != EventPending {
		e.NextAttemptAt = nil
	}
	return e, err
}

func (p *Postgres) ListEvents(ctx context.Context, q EventQuery) ([]EventLog, string, error) {
	var before int64
	if q.Cursor != "" {
		var err error
		if before, err = parseEventCursor(q.Cursor); err != nil {
			return nil, "", err
		}
	}
	rows, err := p.db.QueryContext(ctx, `
		SELECT `+eventColumns+` FROM outbox_events
		WHERE ($1 = '' OR status = $1)
		  AND ($2 = '' OR order_id = $2)
		  AND ($3 = 0 OR id < $3)
		ORDER BY id DESC
		LIMIT $4`, q.Status, q.OrderID, before, q.Limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	events := []EventLog{}
	for rows.Next() {
		e, err := scanEvent(rows.Scan)
		if err != nil {
			return nil, "", err
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(events) > q.Limit {
		events = events[:q.Limit]
		return events, strconv.FormatInt(events[q.Limit-1].ID, 10), nil
	}
	return events, "", nil
}

func (p *Postgres) RetryEvent(ctx context.Context, id int64, at time.Time) (EventLog, error) {
	// The status check is part of the UPDATE, so two clicks at the same
	// moment can't both succeed.
	e, err := scanEvent(p.db.QueryRowContext(ctx, `
		UPDATE outbox_events SET status = 'pending', attempts = 0, next_attempt_at = $2
		WHERE id = $1 AND status = 'dead'
		RETURNING `+eventColumns, id, at).Scan)
	if !errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	var exists bool
	if err := p.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM outbox_events WHERE id = $1)`, id).Scan(&exists); err != nil {
		return EventLog{}, err
	}
	if !exists {
		return EventLog{}, ErrNotFound
	}
	return EventLog{}, ErrNotDead
}

func (p *Postgres) Summary(ctx context.Context, today time.Time) (Summary, error) {
	s := Summary{Totals: []CurrencyTotal{}}
	err := p.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE status = 'active'), COUNT(*) FILTER (WHERE status = 'completed')
		FROM orders`).Scan(&s.ActiveOrders, &s.CompletedOrders)
	if err != nil {
		return Summary{}, err
	}
	if s.Events, err = p.CountEvents(ctx); err != nil {
		return Summary{}, err
	}

	rows, err := p.db.QueryContext(ctx, `
		SELECT o.currency,
		       SUM(i.amount_cents),
		       COALESCE(SUM(i.amount_cents) FILTER (WHERE i.status = 'paid'), 0),
		       COALESCE(SUM(i.amount_cents) FILTER (WHERE i.status = 'pending'), 0),
		       COALESCE(SUM(i.amount_cents) FILTER (WHERE i.status = 'pending' AND i.due_date < $1::date), 0)
		FROM installments i JOIN orders o ON o.id = i.order_id
		GROUP BY o.currency ORDER BY o.currency`, today)
	if err != nil {
		return Summary{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var t CurrencyTotal
		if err := rows.Scan(&t.Currency, &t.OrderedCents, &t.CollectedCents, &t.OutstandingCents, &t.OverdueCents); err != nil {
			return Summary{}, err
		}
		s.Totals = append(s.Totals, t)
	}
	return s, rows.Err()
}

func (p *Postgres) CountEvents(ctx context.Context) (map[string]int, error) {
	counts := map[string]int{EventPending: 0, EventDelivered: 0, EventDead: 0}
	rows, err := p.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM outbox_events GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
