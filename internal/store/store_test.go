package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/niraev/go-installments-api/migrations"
)

// backend is what the shared suite needs: orders and the outbox.
type backend interface {
	Store
	Outbox
	Reporting
}

// The same tests run against every backend.

func TestMemory(t *testing.T) { runSuite(t, func(t *testing.T) backend { return NewMemory() }) }

// TestPostgres needs DATABASE_URL. It creates its own schema so it never
// touches the tables a running API is using, and drops it at the end.
func TestPostgres(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	schema := fmt.Sprintf("test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })

	// lib/pq sends unknown URL parameters to the server, so every pooled
	// connection starts with this schema first in its search_path.
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrations.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(context.Background(), db); err != nil {
		t.Fatalf("second Apply should be a no-op: %v", err)
	}

	runSuite(t, func(t *testing.T) backend {
		// Each subtest starts from empty tables.
		if _, err := db.Exec(`TRUNCATE orders, installments, outbox_events`); err != nil {
			t.Fatal(err)
		}
		return NewPostgres(db)
	})
}

func newOrder() Order {
	due := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	o := Order{
		ID: NewID(), CustomerID: "cust_1", TotalCents: 10000, Currency: "USD",
		Status: StatusActive, CreatedAt: due,
	}
	for i := 1; i <= 4; i++ {
		o.Installments = append(o.Installments, Installment{
			Seq: i, AmountCents: 2500, DueDate: due.AddDate(0, 0, 14*(i-1)), Status: StatusPending,
		})
	}
	return o
}

func runSuite(t *testing.T, newStore func(*testing.T) backend) {
	runReportingSuite(t, newStore)

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	later := now.Add(time.Hour)

	t.Run("create and get", func(t *testing.T) {
		s := newStore(t)
		o := newOrder()
		if _, created, err := s.CreateOrder(ctx, o, ""); err != nil || !created {
			t.Fatalf("create: created=%v err=%v", created, err)
		}
		got, err := s.GetOrder(ctx, o.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.TotalCents != 10000 || len(got.Installments) != 4 {
			t.Fatalf("unexpected order: %+v", got)
		}
	})

	t.Run("unknown order", func(t *testing.T) {
		if _, err := newStore(t).GetOrder(ctx, "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})

	t.Run("idempotent create", func(t *testing.T) {
		s := newStore(t)
		key := "key-" + NewID()
		first, _, err := s.CreateOrder(ctx, newOrder(), key)
		if err != nil {
			t.Fatal(err)
		}
		second, created, err := s.CreateOrder(ctx, newOrder(), key)
		if err != nil {
			t.Fatal(err)
		}
		if created || second.ID != first.ID {
			t.Fatalf("retry created a new order: %s vs %s", second.ID, first.ID)
		}
		// The replay must not queue a second order.created webhook.
		if events := claimAll(t, s, later); len(events) != 1 {
			t.Fatalf("got %d events, want 1", len(events))
		}
	})

	t.Run("pay in order until completed", func(t *testing.T) {
		s := newStore(t)
		o, _, _ := s.CreateOrder(ctx, newOrder(), "")

		if _, err := s.PayInstallment(ctx, o.ID, 2, now); !errors.Is(err, ErrOutOfOrder) {
			t.Fatalf("paying #2 first: got %v, want ErrOutOfOrder", err)
		}
		for seq := 1; seq <= 4; seq++ {
			got, err := s.PayInstallment(ctx, o.ID, seq, now)
			if err != nil {
				t.Fatalf("pay %d: %v", seq, err)
			}
			wantStatus := StatusActive
			if seq == 4 {
				wantStatus = StatusCompleted
			}
			if got.Status != wantStatus {
				t.Fatalf("after paying %d: status %s, want %s", seq, got.Status, wantStatus)
			}
		}
		if _, err := s.PayInstallment(ctx, o.ID, 1, now); !errors.Is(err, ErrAlreadyPaid) {
			t.Fatalf("paying twice: got %v, want ErrAlreadyPaid", err)
		}

		var types []string
		for _, e := range claimAll(t, s, later) {
			types = append(types, e.Type)
		}
		want := []string{EventOrderCreated, EventInstallmentPaid, EventInstallmentPaid,
			EventInstallmentPaid, EventInstallmentPaid, EventOrderCompleted}
		if fmt.Sprint(types) != fmt.Sprint(want) {
			t.Fatalf("events %v, want %v", types, want)
		}
	})

	t.Run("concurrent payments succeed once", func(t *testing.T) {
		s := newStore(t)
		o, _, _ := s.CreateOrder(ctx, newOrder(), "")

		var wg sync.WaitGroup
		var mu sync.Mutex
		ok := 0
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.PayInstallment(ctx, o.ID, 1, now); err == nil {
					mu.Lock()
					ok++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if ok != 1 {
			t.Fatalf("%d concurrent payments succeeded, want exactly 1", ok)
		}
	})

	t.Run("claimed events are leased", func(t *testing.T) {
		s := newStore(t)
		s.CreateOrder(ctx, newOrder(), "")

		first, err := s.ClaimEvents(ctx, now, now.Add(time.Minute), 10)
		if err != nil || len(first) != 1 {
			t.Fatalf("first claim: %d events, err %v", len(first), err)
		}
		if again, _ := s.ClaimEvents(ctx, now, now.Add(time.Minute), 10); len(again) != 0 {
			t.Fatalf("event was claimed twice during its lease")
		}
		// A worker that crashed never marks the event; after the lease it is due again.
		if after, _ := s.ClaimEvents(ctx, now.Add(2*time.Minute), later, 10); len(after) != 1 {
			t.Fatalf("event not reclaimed after lease expired")
		}
	})

	t.Run("retry, deliver and give up", func(t *testing.T) {
		s := newStore(t)
		s.CreateOrder(ctx, newOrder(), "")
		s.CreateOrder(ctx, newOrder(), "")
		events := claimAll(t, s, now)

		retryAt := now.Add(10 * time.Second)
		if err := s.MarkFailed(ctx, events[0].ID, "HTTP 500", retryAt, false); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkFailed(ctx, events[1].ID, "HTTP 500", retryAt, true); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.ClaimEvents(ctx, now.Add(5*time.Second), later, 10); len(got) != 0 {
			t.Fatalf("event retried before its backoff ended")
		}
		got, _ := s.ClaimEvents(ctx, retryAt, later, 10)
		if len(got) != 1 || got[0].ID != events[0].ID || got[0].Attempts != 1 {
			t.Fatalf("want only the retryable event with 1 attempt, got %+v", got)
		}
		if err := s.MarkDelivered(ctx, got[0].ID, retryAt); err != nil {
			t.Fatal(err)
		}
		if rest, _ := s.ClaimEvents(ctx, later.Add(time.Hour), later.Add(2*time.Hour), 10); len(rest) != 0 {
			t.Fatalf("delivered or dead events came back: %+v", rest)
		}
	})

	t.Run("parallel workers never share an event", func(t *testing.T) {
		s := newStore(t)
		for i := 0; i < 20; i++ {
			s.CreateOrder(ctx, newOrder(), "")
		}

		var mu sync.Mutex
		seen := map[int64]int{}
		var wg sync.WaitGroup
		for w := 0; w < 5; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					batch, err := s.ClaimEvents(ctx, later, later.Add(time.Minute), 3)
					if err != nil {
						t.Error(err)
						return
					}
					if len(batch) == 0 {
						return
					}
					mu.Lock()
					for _, e := range batch {
						seen[e.ID]++
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if len(seen) != 20 {
			t.Fatalf("claimed %d distinct events, want 20", len(seen))
		}
		for id, n := range seen {
			if n != 1 {
				t.Fatalf("event %d claimed %d times", id, n)
			}
		}
	})
}

func runReportingSuite(t *testing.T, newStore func(*testing.T) backend) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)

	t.Run("order pages have no gaps or repeats", func(t *testing.T) {
		s := newStore(t)
		want := map[string]bool{}
		for i := range 7 {
			o := newOrder()
			o.CreatedAt = base.Add(time.Duration(i/2) * time.Minute) // pairs share a time, so the id decides
			want[o.ID] = true
			s.CreateOrder(ctx, o, "")
		}
		q := OrderQuery{Limit: 3}
		pages := 0
		for {
			orders, next, err := s.ListOrders(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range orders {
				if !want[o.ID] {
					t.Fatalf("order %s came back twice", o.ID)
				}
				if len(o.Installments) != 4 || o.Installments[3].Seq != 4 {
					t.Fatalf("installments missing or out of order: %+v", o.Installments)
				}
				delete(want, o.ID)
			}
			// A new order in the middle of paging must not move the pages.
			o := newOrder()
			o.CreatedAt = base.Add(time.Hour)
			s.CreateOrder(ctx, o, "")
			pages++
			if next == "" {
				break
			}
			q.Cursor = next
		}
		if len(want) != 0 || pages != 3 {
			t.Fatalf("%d orders missing after %d pages", len(want), pages)
		}
	})

	t.Run("order filters", func(t *testing.T) {
		s := newStore(t)
		o := newOrder()
		o.CustomerID = "ada"
		s.CreateOrder(ctx, o, "")
		s.CreateOrder(ctx, newOrder(), "")
		for seq := 1; seq <= 4; seq++ {
			s.PayInstallment(ctx, o.ID, seq, base)
		}
		for _, q := range []OrderQuery{{CustomerID: "ada", Limit: 9}, {Status: StatusCompleted, Limit: 9}} {
			got, _, err := s.ListOrders(ctx, q)
			if err != nil || len(got) != 1 || got[0].ID != o.ID {
				t.Fatalf("%+v: got %d orders, err %v", q, len(got), err)
			}
		}
		if _, _, err := s.ListOrders(ctx, OrderQuery{Cursor: "nope", Limit: 1}); !errors.Is(err, ErrBadCursor) {
			t.Fatalf("bad cursor: %v", err)
		}
	})

	t.Run("event log and retry", func(t *testing.T) {
		s := newStore(t)
		s.CreateOrder(ctx, newOrder(), "")
		s.CreateOrder(ctx, newOrder(), "")
		events := claimAll(t, s, base.AddDate(1, 0, 0))
		ok, dead := events[0].ID, events[1].ID
		s.MarkDelivered(ctx, ok, base)
		s.MarkFailed(ctx, dead, "HTTP 500", base, true)

		page, next, err := s.ListEvents(ctx, EventQuery{Limit: 1})
		if err != nil || len(page) != 1 || page[0].ID != dead || page[0].LastError != "HTTP 500" || next == "" {
			t.Fatalf("first page: %+v next %q err %v", page, next, err)
		}
		page, next, _ = s.ListEvents(ctx, EventQuery{Limit: 1, Cursor: next})
		if len(page) != 1 || page[0].ID != ok || page[0].DeliveredAt == nil || next != "" {
			t.Fatalf("second page: %+v next %q", page, next)
		}

		if _, err := s.RetryEvent(ctx, ok, base); !errors.Is(err, ErrNotDead) {
			t.Fatalf("retry a delivered event: %v", err)
		}
		if _, err := s.RetryEvent(ctx, 1<<40, base); !errors.Is(err, ErrNotFound) {
			t.Fatalf("retry an unknown event: %v", err)
		}
		e, err := s.RetryEvent(ctx, dead, base)
		if err != nil || e.Status != EventPending || e.Attempts != 0 {
			t.Fatalf("retry: %+v err %v", e, err)
		}
		if due := claimAll(t, s, base); len(due) != 1 || due[0].ID != dead {
			t.Fatalf("retried event is not due: %+v", due)
		}
	})

	t.Run("summary", func(t *testing.T) {
		s := newStore(t)
		usd, cad := newOrder(), newOrder() // due Jan 1, 15, 29 and Feb 12
		cad.Currency = "CAD"
		s.CreateOrder(ctx, usd, "")
		s.CreateOrder(ctx, cad, "")
		s.PayInstallment(ctx, usd.ID, 1, base)

		got, err := s.Summary(ctx, time.Date(2026, 1, 29, 8, 0, 0, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		want := Summary{ActiveOrders: 2, Events: map[string]int{"pending": 3, "delivered": 0, "dead": 0},
			Totals: []CurrencyTotal{
				{"CAD", 10000, 0, 10000, 5000},
				{"USD", 10000, 2500, 7500, 2500}, // due today is not overdue
			}}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	})
}

// claimAll claims every event due at `at`.
func claimAll(t *testing.T, s Outbox, at time.Time) []Event {
	t.Helper()
	events, err := s.ClaimEvents(context.Background(), at, at.Add(time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	return events
}
