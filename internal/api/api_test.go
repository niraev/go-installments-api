package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/niraev/go-installments-api/internal/store"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := New(store.NewMemory(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func do(t *testing.T, ts *httptest.Server, method, path, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, bytes.NewBufferString(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestOrderLifecycle(t *testing.T) {
	ts := newTestServer(t)

	code, order := do(t, ts, "POST", "/orders",
		`{"customer_id":"cust_42","total_cents":10003,"currency":"usd"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create: status %d, body %v", code, order)
	}
	id := order["id"].(string)
	inst := order["installments"].([]any)
	if len(inst) != 4 {
		t.Fatalf("want 4 installments, got %d", len(inst))
	}
	if first := inst[0].(map[string]any)["amount_cents"].(float64); first != 2503 {
		t.Fatalf("first installment %v, want 2503", first)
	}
	if order["currency"] != "USD" {
		t.Fatalf("currency not normalised: %v", order["currency"])
	}

	if code, _ := do(t, ts, "POST", "/orders/"+id+"/installments/3/pay", "", nil); code != http.StatusConflict {
		t.Fatalf("out-of-order payment: status %d, want 409", code)
	}
	for _, seq := range []string{"1", "2", "3", "4"} {
		if code, body := do(t, ts, "POST", "/orders/"+id+"/installments/"+seq+"/pay", "", nil); code != http.StatusOK {
			t.Fatalf("pay %s: status %d, body %v", seq, code, body)
		}
	}

	code, got := do(t, ts, "GET", "/orders/"+id, "", nil)
	if code != http.StatusOK || got["status"] != store.StatusCompleted {
		t.Fatalf("after all payments: status %d, order status %v", code, got["status"])
	}
}

func TestIdempotencyKey(t *testing.T) {
	ts := newTestServer(t)
	body := `{"customer_id":"cust_1","total_cents":5000,"currency":"USD"}`
	h := map[string]string{"Idempotency-Key": "abc-123"}

	code1, first := do(t, ts, "POST", "/orders", body, h)
	code2, second := do(t, ts, "POST", "/orders", body, h)
	if code1 != http.StatusCreated || code2 != http.StatusOK {
		t.Fatalf("statuses %d, %d; want 201, 200", code1, code2)
	}
	if first["id"] != second["id"] {
		t.Fatal("retry with the same key created a second order")
	}
}

func TestValidation(t *testing.T) {
	ts := newTestServer(t)
	cases := map[string]struct {
		body string
		want int
	}{
		"bad json":         {`{`, http.StatusBadRequest},
		"unknown field":    {`{"customer_id":"c","total_cents":100,"currency":"USD","x":1}`, http.StatusBadRequest},
		"missing customer": {`{"total_cents":100,"currency":"USD"}`, http.StatusUnprocessableEntity},
		"bad currency":     {`{"customer_id":"c","total_cents":100,"currency":"US"}`, http.StatusUnprocessableEntity},
		"amount too small": {`{"customer_id":"c","total_cents":3,"currency":"USD"}`, http.StatusUnprocessableEntity},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if code, body := do(t, ts, "POST", "/orders", tc.body, nil); code != tc.want {
				t.Fatalf("status %d, want %d (%v)", code, tc.want, body)
			}
		})
	}

	if code, _ := do(t, ts, "GET", "/orders/nope", "", nil); code != http.StatusNotFound {
		t.Fatalf("unknown order: status %d, want 404", code)
	}
}
