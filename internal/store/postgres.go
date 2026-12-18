package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"
)

// Postgres is a Store and Outbox backed by PostgreSQL. Schema: migrations/.
type Postgres struct {
	db *sql.DB
}

func NewPostgres(db *sql.DB) *Postgres { return &Postgres{db: db} }

func (p *Postgres) CreateOrder(ctx context.Context, o Order, key string) (Order, bool, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return Order{}, false, err
	}
	defer tx.Rollback()

	var keyArg any
	if key != "" {
		keyArg = key
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO orders (id, customer_id, total_cents, currency, status, created_at, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		o.ID, o.CustomerID, o.TotalCents, o.Currency, o.Status, o.CreatedAt, keyArg)

	// A unique violation on the idempotency key means this request was
	// already handled: return the order that was created the first time.
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" && key != "" {
		tx.Rollback()
		existing, err := p.getByKey(ctx, key)
		return existing, false, err
	}
	if err != nil {
		return Order{}, false, fmt.Errorf("insert order: %w", err)
	}

	for _, in := range o.Installments {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO installments (order_id, seq, amount_cents, due_date, status)
			VALUES ($1, $2, $3, $4, $5)`,
			o.ID, in.Seq, in.AmountCents, in.DueDate, in.Status)
		if err != nil {
			return Order{}, false, fmt.Errorf("insert installment: %w", err)
		}
	}
	if err := insertEvent(ctx, tx, newEvent(EventOrderCreated, o), o.CreatedAt); err != nil {
		return Order{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return Order{}, false, err
	}
	return o, true, nil
}

func (p *Postgres) GetOrder(ctx context.Context, id string) (Order, error) {
	return load(ctx, p.db, id, false)
}

func (p *Postgres) PayInstallment(ctx context.Context, orderID string, seq int, at time.Time) (Order, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return Order{}, err
	}
	defer tx.Rollback()

	// FOR UPDATE locks the order row so two payments for the same order
	// can't run at the same time and both succeed.
	o, err := load(ctx, tx, orderID, true)
	if err != nil {
		return Order{}, err
	}
	if err := applyPayment(&o, seq, at); err != nil {
		return Order{}, err
	}

	paid := o.Installments[seq-1]
	if _, err := tx.ExecContext(ctx,
		`UPDATE installments SET status = $1, paid_at = $2 WHERE order_id = $3 AND seq = $4`,
		paid.Status, paid.PaidAt, orderID, seq); err != nil {
		return Order{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE orders SET status = $1 WHERE id = $2`, o.Status, orderID); err != nil {
		return Order{}, err
	}
	for _, e := range eventsForPayment(o) {
		if err := insertEvent(ctx, tx, e, at); err != nil {
			return Order{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return Order{}, err
	}
	return o, nil
}

func insertEvent(ctx context.Context, tx *sql.Tx, e Event, at time.Time) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_events (event_type, order_id, payload, next_attempt_at, created_at)
		VALUES ($1, $2, $3, $4, $4)`,
		e.Type, e.OrderID, []byte(e.Payload), at)
	if err != nil {
		return fmt.Errorf("insert event: %w", err)
	}
	return nil
}

func (p *Postgres) ClaimEvents(ctx context.Context, now, leaseUntil time.Time, limit int) ([]Event, error) {
	// FOR UPDATE SKIP LOCKED lets several workers run this at once: rows one
	// worker is claiming are skipped by the others instead of waiting.
	// Moving next_attempt_at into the future is the lease: if this worker
	// crashes, the event becomes due again once the lease runs out.
	rows, err := p.db.QueryContext(ctx, `
		UPDATE outbox_events SET next_attempt_at = $2
		WHERE id IN (
			SELECT id FROM outbox_events
			WHERE status = 'pending' AND next_attempt_at <= $1
			ORDER BY id
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, event_type, order_id, payload, attempts`,
		now, leaseUntil, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Event
	for rows.Next() {
		var e Event
		var payload []byte // database/sql copies into a *[]byte, so it is safe to keep
		if err := rows.Scan(&e.ID, &e.Type, &e.OrderID, &payload, &e.Attempts); err != nil {
			return nil, err
		}
		e.Payload = payload
		out = append(out, e)
	}
	// RETURNING does not keep the ORDER BY, so sort oldest first again.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, rows.Err()
}

func (p *Postgres) MarkDelivered(ctx context.Context, id int64, at time.Time) error {
	_, err := p.db.ExecContext(ctx, `
		UPDATE outbox_events
		SET status = 'delivered', delivered_at = $2, attempts = attempts + 1, last_error = NULL
		WHERE id = $1`, id, at)
	return err
}

func (p *Postgres) MarkFailed(ctx context.Context, id int64, errMsg string, retryAt time.Time, giveUp bool) error {
	status := EventPending
	if giveUp {
		status = EventDead
	}
	_, err := p.db.ExecContext(ctx, `
		UPDATE outbox_events
		SET status = $2, attempts = attempts + 1, last_error = $3, next_attempt_at = $4
		WHERE id = $1`, id, status, errMsg, retryAt)
	return err
}

func (p *Postgres) getByKey(ctx context.Context, key string) (Order, error) {
	var id string
	err := p.db.QueryRowContext(ctx, `SELECT id FROM orders WHERE idempotency_key = $1`, key).Scan(&id)
	if err != nil {
		return Order{}, err
	}
	return p.GetOrder(ctx, id)
}

// querier is satisfied by both *sql.DB and *sql.Tx.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func load(ctx context.Context, q querier, id string, forUpdate bool) (Order, error) {
	query := `SELECT id, customer_id, total_cents, currency, status, created_at FROM orders WHERE id = $1`
	if forUpdate {
		query += ` FOR UPDATE`
	}

	var o Order
	err := q.QueryRowContext(ctx, query, id).
		Scan(&o.ID, &o.CustomerID, &o.TotalCents, &o.Currency, &o.Status, &o.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, ErrNotFound
	}
	if err != nil {
		return Order{}, err
	}
	o.CreatedAt = o.CreatedAt.UTC()

	rows, err := q.QueryContext(ctx, `
		SELECT seq, amount_cents, due_date, status, paid_at
		FROM installments WHERE order_id = $1 ORDER BY seq`, id)
	if err != nil {
		return Order{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var in Installment
		var paidAt sql.NullTime
		if err := rows.Scan(&in.Seq, &in.AmountCents, &in.DueDate, &in.Status, &paidAt); err != nil {
			return Order{}, err
		}
		in.DueDate = in.DueDate.UTC()
		if paidAt.Valid {
			t := paidAt.Time.UTC()
			in.PaidAt = &t
		}
		o.Installments = append(o.Installments, in)
	}
	return o, rows.Err()
}
