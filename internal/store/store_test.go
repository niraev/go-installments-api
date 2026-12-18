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

// claimAll claims every event due at `at`.
func claimAll(t *testing.T, s Outbox, at time.Time) []Event {
	t.Helper()
	events, err := s.ClaimEvents(context.Background(), at, at.Add(time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	return events
}
