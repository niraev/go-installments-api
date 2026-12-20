package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/niraev/go-installments-api/internal/store"
)

const goodLogin = `{"email":"m@example.com","password":"correct horse"}`

type client struct {
	t      *testing.T
	s      *Server
	h      http.Handler
	now    time.Time
	cookie *http.Cookie
}

func newClient(t *testing.T) (*client, *store.Memory) {
	mem := store.NewMemory()
	c := &client{t: t, now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	c.s = &Server{Store: mem, Email: "m@example.com", Password: "correct horse", Key: []byte("test-key"),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return c.now }}
	c.h = c.s.Handler()
	return c, mem
}

func (c *client) do(method, path, body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, r)
	return rec
}

func (c *client) login() {
	c.t.Helper()
	rec := c.do("POST", "/dashboard/login", goodLogin)
	if rec.Code != 200 || len(rec.Result().Cookies()) != 1 {
		c.t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	c.cookie = rec.Result().Cookies()[0]
}

func TestEverythingPrivateNeedsASession(t *testing.T) {
	c, _ := newClient(t)
	for _, r := range []string{"GET /dashboard/me", "GET /dashboard/summary", "GET /dashboard/orders",
		"GET /dashboard/orders/x", "GET /dashboard/events", "POST /dashboard/events/1/retry"} {
		method, path, _ := strings.Cut(r, " ")
		if rec := c.do(method, path, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", r, rec.Code)
		}
	}
}

func TestSession(t *testing.T) {
	c, _ := newClient(t)
	c.login()
	if !c.cookie.HttpOnly || c.cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("cookie is missing protections: %+v", c.cookie)
	}
	if rec := c.do("GET", "/dashboard/me", ""); rec.Code != 200 {
		t.Fatalf("with a session: %d", rec.Code)
	}

	good := *c.cookie
	_, sig, _ := strings.Cut(good.Value, ".")
	for name, v := range map[string]string{
		"later expiry": fmt.Sprintf("%d.%s", c.now.AddDate(1, 0, 0).Unix(), sig),
		"other key":    newSession([]byte("other"), c.now),
		"no signature": "9999999999",
		"empty":        "",
	} {
		c.cookie = &http.Cookie{Name: cookieName, Value: v}
		if rec := c.do("GET", "/dashboard/me", ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: accepted", name)
		}
	}

	c.cookie = &good
	c.now = c.now.Add(sessionTTL)
	if rec := c.do("GET", "/dashboard/me", ""); rec.Code != http.StatusUnauthorized {
		t.Error("expired session accepted")
	}
}

func TestLoginLimit(t *testing.T) {
	c, _ := newClient(t)
	for range maxFailures {
		if rec := c.do("POST", "/dashboard/login", `{"email":"m@example.com","password":"no"}`); rec.Code != 401 {
			t.Fatalf("wrong password: %d", rec.Code)
		}
	}
	if rec := c.do("POST", "/dashboard/login", goodLogin); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after %d failures: %d, want 429", maxFailures, rec.Code)
	}
	c.now = c.now.Add(time.Minute)
	c.login()
}

func TestOtherSitesCannotAct(t *testing.T) {
	c, _ := newClient(t)
	c.login()
	if rec := c.do("POST", "/dashboard/events/1/retry", "", "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST: %d, want 403", rec.Code)
	}
}

func TestOrdersAndRetry(t *testing.T) {
	c, mem := newClient(t)
	c.login()
	ctx := context.Background()
	for i := range 3 {
		mem.CreateOrder(ctx, store.Order{ID: fmt.Sprint("o", i), CustomerID: "c", Currency: "USD",
			Status: store.StatusActive, CreatedAt: c.now.Add(time.Duration(i) * time.Minute)}, "")
	}

	var page struct {
		Orders []store.Order `json:"orders"`
		Next   string        `json:"next_cursor"`
	}
	json.Unmarshal(c.do("GET", "/dashboard/orders?limit=2", "").Body.Bytes(), &page)
	if len(page.Orders) != 2 || page.Orders[0].ID != "o2" || page.Next == "" {
		t.Fatalf("first page: %+v", page)
	}

	if rec := c.do("POST", "/dashboard/events/1/retry", ""); rec.Code != http.StatusConflict {
		t.Errorf("retry a pending event: %d, want 409", rec.Code)
	}
	mem.MarkFailed(ctx, 1, "HTTP 500", c.now, true)
	if rec := c.do("POST", "/dashboard/events/1/retry", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"pending"`) {
		t.Errorf("retry a dead event: %d %s", rec.Code, rec.Body)
	}
	for path, want := range map[string]int{
		"/dashboard/orders?limit=0":     400,
		"/dashboard/orders?cursor=xx":   400,
		"/dashboard/events?cursor=-1":   400,
		"/dashboard/orders/unknown":     404,
		"/dashboard/events?order_id=o1": 200,
		"/dashboard/summary":            200,
	} {
		if rec := c.do("GET", path, ""); rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
	}
}
