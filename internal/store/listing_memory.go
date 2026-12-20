package store

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"
)

func (m *Memory) ListOrders(_ context.Context, q OrderQuery) ([]Order, string, error) {
	var before Order
	if q.Cursor != "" {
		at, id, err := parseOrderCursor(q.Cursor)
		if err != nil {
			return nil, "", err
		}
		before = Order{ID: id, CreatedAt: at}
	}
	newestFirst := func(a, b Order) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	orders := []Order{}
	for _, o := range m.orders {
		if (q.Status == "" || o.Status == q.Status) &&
			(q.CustomerID == "" || o.CustomerID == q.CustomerID) &&
			(q.Cursor == "" || newestFirst(o, before) > 0) {
			orders = append(orders, clone(o))
		}
	}
	slices.SortFunc(orders, newestFirst)
	if len(orders) > q.Limit {
		orders = orders[:q.Limit]
		return orders, orderCursor(orders[q.Limit-1]), nil
	}
	return orders, "", nil
}

func (e memEvent) log() EventLog {
	l := EventLog{ID: e.ID, Type: e.Type, OrderID: e.OrderID, Status: e.status, Attempts: e.Attempts,
		LastError: e.lastError, CreatedAt: e.createdAt, DeliveredAt: e.deliveredAt}
	if e.status == EventPending {
		at := e.nextAttemptAt
		l.NextAttemptAt = &at
	}
	return l
}

func (m *Memory) ListEvents(_ context.Context, q EventQuery) ([]EventLog, string, error) {
	var before int64
	if q.Cursor != "" {
		var err error
		if before, err = parseEventCursor(q.Cursor); err != nil {
			return nil, "", err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	events := []EventLog{}
	for _, e := range slices.Backward(m.events) {
		if (q.Status != "" && e.status != q.Status) || (q.OrderID != "" && e.OrderID != q.OrderID) ||
			(before != 0 && e.ID >= before) {
			continue
		}
		if len(events) == q.Limit {
			return events, strconv.FormatInt(events[q.Limit-1].ID, 10), nil
		}
		events = append(events, e.log())
	}
	return events, "", nil
}

func (m *Memory) RetryEvent(_ context.Context, id int64, at time.Time) (EventLog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.events {
		e := &m.events[i]
		if e.ID != id {
			continue
		}
		if e.status != EventDead {
			return EventLog{}, ErrNotDead
		}
		e.status, e.Attempts, e.nextAttemptAt = EventPending, 0, at
		return e.log(), nil
	}
	return EventLog{}, ErrNotFound
}

func (m *Memory) Summary(ctx context.Context, today time.Time) (Summary, error) {
	events, _ := m.CountEvents(ctx)
	s := Summary{Events: events, Totals: []CurrencyTotal{}}
	day := today.UTC().Truncate(24 * time.Hour)

	m.mu.Lock()
	defer m.mu.Unlock()
	totals := map[string]*CurrencyTotal{}
	for _, o := range m.orders {
		if o.Status == StatusCompleted {
			s.CompletedOrders++
		} else {
			s.ActiveOrders++
		}
		t := totals[o.Currency]
		if t == nil {
			t = &CurrencyTotal{Currency: o.Currency}
			totals[o.Currency] = t
		}
		for _, in := range o.Installments {
			t.OrderedCents += in.AmountCents
			switch {
			case in.Status == StatusPaid:
				t.CollectedCents += in.AmountCents
			case in.DueDate.Before(day):
				t.OverdueCents += in.AmountCents
				fallthrough
			default:
				t.OutstandingCents += in.AmountCents
			}
		}
	}
	for _, t := range totals {
		s.Totals = append(s.Totals, *t)
	}
	slices.SortFunc(s.Totals, func(a, b CurrencyTotal) int { return cmp.Compare(a.Currency, b.Currency) })
	return s, nil
}

func (m *Memory) CountEvents(context.Context) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := map[string]int{EventPending: 0, EventDelivered: 0, EventDead: 0}
	for _, e := range m.events {
		counts[e.status]++
	}
	return counts, nil
}
