// Package api exposes the installment store over HTTP.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/niraev/go-installments-api/internal/plan"
	"github.com/niraev/go-installments-api/internal/store"
)

var currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

type Server struct {
	store store.Store
	now   func() time.Time
	log   *slog.Logger
}

func New(s store.Store, log *slog.Logger) *Server {
	return &Server{store: s, now: time.Now, log: log}
}

// Handler returns the routes, using Go 1.22+ method and path patterns.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /orders", s.createOrder)
	mux.HandleFunc("GET /orders/{id}", s.getOrder)
	mux.HandleFunc("POST /orders/{id}/installments/{seq}/pay", s.payInstallment)
	return s.logRequests(mux)
}

type createOrderRequest struct {
	CustomerID string `json:"customer_id"`
	TotalCents int64  `json:"total_cents"`
	Currency   string `json:"currency"`
}

func (s *Server) createOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	req.CustomerID = strings.TrimSpace(req.CustomerID)
	req.Currency = strings.ToUpper(strings.TrimSpace(req.Currency))
	switch {
	case req.CustomerID == "":
		writeError(w, http.StatusUnprocessableEntity, "customer_id is required")
		return
	case !currencyRe.MatchString(req.Currency):
		writeError(w, http.StatusUnprocessableEntity, "currency must be a 3-letter ISO code")
		return
	}

	now := s.now().UTC().Truncate(time.Microsecond) // Postgres stores microseconds
	items, err := plan.Split(req.TotalCents, plan.DefaultCount, now, plan.DefaultInterval)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	order := store.Order{
		ID:         store.NewID(),
		CustomerID: req.CustomerID,
		TotalCents: req.TotalCents,
		Currency:   req.Currency,
		Status:     store.StatusActive,
		CreatedAt:  now,
	}
	for _, it := range items {
		order.Installments = append(order.Installments, store.Installment{
			Seq: it.Seq, AmountCents: it.AmountCents, DueDate: it.DueDate, Status: store.StatusPending,
		})
	}

	saved, created, err := s.store.CreateOrder(r.Context(), order, r.Header.Get("Idempotency-Key"))
	if err != nil {
		s.internalError(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK // replayed request: same order, no new charge plan
	}
	writeJSON(w, status, saved)
}

func (s *Server) getOrder(w http.ResponseWriter, r *http.Request) {
	o, err := s.store.GetOrder(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) payInstallment(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.Atoi(r.PathValue("seq"))
	if err != nil || seq < 1 {
		writeError(w, http.StatusBadRequest, "seq must be a positive integer")
		return
	}

	o, err := s.store.PayInstallment(r.Context(), r.PathValue("id"), seq, s.now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "order or installment not found")
	case errors.Is(err, store.ErrAlreadyPaid), errors.Is(err, store.ErrOutOfOrder):
		writeError(w, http.StatusConflict, err.Error())
	case err != nil:
		s.internalError(w, err)
	default:
		writeJSON(w, http.StatusOK, o)
	}
}

func (s *Server) internalError(w http.ResponseWriter, err error) {
	s.log.Error("internal error", "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
