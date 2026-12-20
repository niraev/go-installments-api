// Package dashboard is the API behind the merchant web dashboard
// (github.com/niraev/merchant-dashboard): sign-in, order and webhook lists,
// and retrying webhooks that were given up on.
package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/niraev/go-installments-api/internal/store"
)

// Store is the part of the storage this package uses.
type Store interface {
	store.Reporting
	GetOrder(ctx context.Context, id string) (store.Order, error)
}

type Server struct {
	Store    Store
	Email    string
	Password string
	Key      []byte // signs session cookies
	Secure   bool   // send the cookie over HTTPS only; off for localhost
	Log      *slog.Logger
	Now      func() time.Time

	logins limiter
}

// Handler serves everything under /dashboard/.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /dashboard/login", s.login)
	mux.HandleFunc("POST /dashboard/logout", s.logout)
	mux.HandleFunc("GET /dashboard/me", s.private(s.me))
	mux.HandleFunc("GET /dashboard/summary", s.private(s.summary))
	mux.HandleFunc("GET /dashboard/orders", s.private(s.orders))
	mux.HandleFunc("GET /dashboard/orders/{id}", s.private(s.order))
	mux.HandleFunc("GET /dashboard/events", s.private(s.events))
	mux.HandleFunc("POST /dashboard/events/{id}/retry", s.private(s.retry))

	// Browsers add our cookie to requests that other sites start. This
	// rejects those (CSRF), on top of the cookie's SameSite setting.
	return http.NewCrossOriginProtection().Handler(mux)
}

// private lets a request through only with a valid session cookie.
func (s *Server) private(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil || !validSession(s.Key, c.Value, s.Now()) {
			writeError(w, http.StatusUnauthorized, "sign in first")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.logins.blocked(s.Now()) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "too many attempts, try again in a minute")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	// Both are always compared, and the answer never says which one was wrong.
	emailOK, passwordOK := equal(req.Email, s.Email), equal(req.Password, s.Password)
	if !emailOK || !passwordOK {
		s.logins.fail()
		s.Log.Warn("dashboard sign-in failed")
		writeError(w, http.StatusUnauthorized, "wrong email or password")
		return
	}
	s.setCookie(w, newSession(s.Key, s.Now()), int(sessionTTL.Seconds()))
	writeJSON(w, http.StatusOK, map[string]string{"email": s.Email})
}

func (s *Server) logout(w http.ResponseWriter, _ *http.Request) {
	s.setCookie(w, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/dashboard", MaxAge: maxAge,
		HttpOnly: true, // page scripts can't read it
		Secure:   s.Secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) me(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"email": s.Email})
}

func (s *Server) summary(w http.ResponseWriter, r *http.Request) {
	sum, err := s.Store.Summary(r.Context(), s.Now().UTC())
	s.respond(w, sum, err)
}

func (s *Server) orders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := pageSize(w, q.Get("limit"))
	if !ok {
		return
	}
	orders, next, err := s.Store.ListOrders(r.Context(), store.OrderQuery{
		Status: q.Get("status"), CustomerID: q.Get("customer_id"), Cursor: q.Get("cursor"), Limit: limit,
	})
	s.respond(w, map[string]any{"orders": orders, "next_cursor": next}, err)
}

func (s *Server) order(w http.ResponseWriter, r *http.Request) {
	o, err := s.Store.GetOrder(r.Context(), r.PathValue("id"))
	s.respond(w, o, err)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := pageSize(w, q.Get("limit"))
	if !ok {
		return
	}
	events, next, err := s.Store.ListEvents(r.Context(), store.EventQuery{
		Status: q.Get("status"), OrderID: q.Get("order_id"), Cursor: q.Get("cursor"), Limit: limit,
	})
	s.respond(w, map[string]any{"events": events, "next_cursor": next}, err)
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "event id must be a number")
		return
	}
	e, err := s.Store.RetryEvent(r.Context(), id, s.Now().UTC())
	if err == nil {
		s.Log.Info("webhook retry requested", "event_id", id)
	}
	s.respond(w, e, err)
}

func (s *Server) respond(w http.ResponseWriter, v any, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrBadCursor):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrNotDead):
		writeError(w, http.StatusConflict, err.Error())
	default:
		s.Log.Error("dashboard", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func pageSize(w http.ResponseWriter, v string) (int, bool) {
	if v == "" {
		return 20, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 100 {
		writeError(w, http.StatusBadRequest, "limit must be between 1 and 100")
		return 0, false
	}
	return n, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
