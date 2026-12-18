package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/niraev/go-installments-api/internal/store"
)

var secret = []byte("test-secret")

func TestSignAndVerify(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	payload := []byte(`{"type":"order.created"}`)
	h := http.Header{}
	h.Set(HeaderTimestamp, "1700000000")
	h.Set(HeaderSignature, Sign(secret, now.Unix(), payload))

	if err := Verify(secret, h, payload, now, 5*time.Minute); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := Verify(secret, h, []byte(`{"type":"order.completed"}`), now, 5*time.Minute); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("changed body: got %v, want ErrBadSignature", err)
	}
	if err := Verify([]byte("other"), h, payload, now, 5*time.Minute); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("wrong secret: got %v, want ErrBadSignature", err)
	}
	if err := Verify(secret, h, payload, now.Add(time.Hour), 5*time.Minute); !errors.Is(err, ErrTooOld) {
		t.Fatalf("replayed later: got %v, want ErrTooOld", err)
	}
}

func TestBackoff(t *testing.T) {
	cases := map[int]time.Duration{
		0: BaseBackoff, 1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second,
		9: 512 * time.Second, 10: MaxBackoff, 100: MaxBackoff,
	}
	for attempts, want := range cases {
		if got := Backoff(attempts); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", attempts, got, want)
		}
	}
}

// receiver is a fake merchant endpoint. It fails the first `failures`
// requests, then accepts and records the rest after checking the signature.
type receiver struct {
	mu       sync.Mutex
	failures int
	got      []string // event types received
	badSig   int
	requests int
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests++
	// The dispatcher's clock is fake, so allow a wide window here.
	if err := Verify(secret, req.Header, body, time.Now(), 24*time.Hour); err != nil {
		r.badSig++
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.failures > 0 {
		r.failures--
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var e struct{ Type string }
	json.Unmarshal(body, &e)
	r.got = append(r.got, e.Type)
}

func setup(t *testing.T, failures int) (*Dispatcher, *store.Memory, *receiver, *time.Time) {
	t.Helper()
	rcv := &receiver{failures: failures}
	srv := httptest.NewServer(rcv)
	t.Cleanup(srv.Close)

	clock := time.Now()
	mem := store.NewMemory()
	d := &Dispatcher{
		Outbox: mem, URL: srv.URL, Secret: secret, Client: srv.Client(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return clock },
	}
	return d, mem, rcv, &clock
}

func newOrder(t *testing.T, mem *store.Memory, at time.Time) store.Order {
	t.Helper()
	o := store.Order{ID: store.NewID(), CustomerID: "c", TotalCents: 400, Currency: "USD",
		Status: store.StatusActive, CreatedAt: at}
	for i := 1; i <= 4; i++ {
		o.Installments = append(o.Installments, store.Installment{Seq: i, AmountCents: 100, Status: store.StatusPending})
	}
	if _, _, err := mem.CreateOrder(context.Background(), o, ""); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestDeliversSignedEvents(t *testing.T) {
	d, mem, rcv, clock := setup(t, 0)
	ctx := context.Background()
	o := newOrder(t, mem, *clock)
	for seq := 1; seq <= 4; seq++ {
		if _, err := mem.PayInstallment(ctx, o.ID, seq, *clock); err != nil {
			t.Fatal(err)
		}
	}

	n, err := d.DeliverBatch(ctx)
	if err != nil || n != 6 {
		t.Fatalf("delivered %d, err %v; want 6", n, err)
	}
	if rcv.badSig != 0 {
		t.Fatalf("%d requests had a bad signature", rcv.badSig)
	}
	if rcv.got[0] != store.EventOrderCreated || rcv.got[5] != store.EventOrderCompleted {
		t.Fatalf("unexpected order of events: %v", rcv.got)
	}
	if n, _ := d.DeliverBatch(ctx); n != 0 {
		t.Fatalf("delivered events were sent again")
	}
}

func TestRetriesWithBackoff(t *testing.T) {
	d, mem, rcv, clock := setup(t, 2) // merchant is down for two attempts
	ctx := context.Background()
	newOrder(t, mem, *clock)

	if n, _ := d.DeliverBatch(ctx); n != 0 {
		t.Fatal("first attempt should fail")
	}
	if n, _ := d.DeliverBatch(ctx); n != 0 {
		t.Fatal("event retried before its backoff ended")
	}

	*clock = clock.Add(Backoff(1)) // second attempt: fails again
	if n, _ := d.DeliverBatch(ctx); n != 0 {
		t.Fatal("second attempt should fail")
	}
	*clock = clock.Add(Backoff(2)) // third attempt: merchant is back
	if n, _ := d.DeliverBatch(ctx); n != 1 {
		t.Fatal("third attempt should succeed")
	}
	if len(rcv.got) != 1 {
		t.Fatalf("receiver accepted %d events, want 1", len(rcv.got))
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	d, mem, rcv, clock := setup(t, 1_000) // merchant never recovers
	ctx := context.Background()
	newOrder(t, mem, *clock)

	for i := 1; i <= MaxAttempts; i++ {
		d.DeliverBatch(ctx)
		*clock = clock.Add(MaxBackoff)
	}
	if rcv.requests != MaxAttempts {
		t.Fatalf("made %d attempts, want %d", rcv.requests, MaxAttempts)
	}
	d.DeliverBatch(ctx)
	if rcv.requests != MaxAttempts {
		t.Fatal("dead event was tried again")
	}
}
