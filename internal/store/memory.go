package store

import (
	"context"
	"sync"
	"time"
)

// Memory is an in-memory Store and Outbox, used for tests and local runs
// without a database.
type Memory struct {
	mu     sync.Mutex
	orders map[string]Order
	byKey  map[string]string // idempotency key -> order id
	events []memEvent
	nextID int64
}

// memEvent is an Event plus the bookkeeping Postgres keeps in its columns.
type memEvent struct {
	Event
	status        string
	nextAttemptAt time.Time
	lastError     string
	createdAt     time.Time
	deliveredAt   *time.Time
}

func NewMemory() *Memory {
	return &Memory{orders: map[string]Order{}, byKey: map[string]string{}}
}

func (m *Memory) CreateOrder(_ context.Context, o Order, key string) (Order, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if key != "" {
		if id, ok := m.byKey[key]; ok {
			return clone(m.orders[id]), false, nil
		}
		m.byKey[key] = o.ID
	}
	m.orders[o.ID] = clone(o)
	m.addEvent(newEvent(EventOrderCreated, o), o.CreatedAt)
	return clone(o), true, nil
}

func (m *Memory) GetOrder(_ context.Context, id string) (Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	o, ok := m.orders[id]
	if !ok {
		return Order{}, ErrNotFound
	}
	return clone(o), nil
}

func (m *Memory) PayInstallment(_ context.Context, orderID string, seq int, at time.Time) (Order, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	o, ok := m.orders[orderID]
	if !ok {
		return Order{}, ErrNotFound
	}
	o = clone(o)
	if err := applyPayment(&o, seq, at); err != nil {
		return Order{}, err
	}
	m.orders[orderID] = o
	for _, e := range eventsForPayment(o) {
		m.addEvent(e, at)
	}
	return clone(o), nil
}

// addEvent must be called with m.mu held.
func (m *Memory) addEvent(e Event, at time.Time) {
	m.nextID++
	e.ID = m.nextID
	m.events = append(m.events, memEvent{Event: e, status: EventPending, nextAttemptAt: at, createdAt: at.UTC()})
}

func (m *Memory) ClaimEvents(_ context.Context, now, leaseUntil time.Time, limit int) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []Event
	for i := range m.events {
		if len(out) == limit {
			break
		}
		e := &m.events[i]
		if e.status == EventPending && !e.nextAttemptAt.After(now) {
			e.nextAttemptAt = leaseUntil
			out = append(out, e.Event)
		}
	}
	return out, nil
}

func (m *Memory) MarkDelivered(_ context.Context, id int64, at time.Time) error {
	return m.update(id, func(e *memEvent) {
		e.status = EventDelivered
		e.lastError = ""
		e.deliveredAt = &at
		e.Attempts++
	})
}

func (m *Memory) MarkFailed(_ context.Context, id int64, errMsg string, retryAt time.Time, giveUp bool) error {
	return m.update(id, func(e *memEvent) {
		e.Attempts++
		e.lastError = errMsg
		e.nextAttemptAt = retryAt
		if giveUp {
			e.status = EventDead
		}
	})
}

func (m *Memory) update(id int64, fn func(*memEvent)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.events {
		if m.events[i].ID == id {
			fn(&m.events[i])
			return nil
		}
	}
	return ErrNotFound
}

// clone copies the installment slice so callers can't change stored data.
func clone(o Order) Order {
	o.Installments = append([]Installment(nil), o.Installments...)
	return o
}
