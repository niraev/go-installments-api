// Command webhook-receiver plays the merchant in the Docker Compose demo.
// It checks the signature of every webhook and logs the event, ignoring
// duplicates by Webhook-Id the way a real merchant should.
package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/niraev/go-installments-api/internal/webhook"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	secret := []byte(os.Getenv("WEBHOOK_SECRET"))
	if len(secret) == 0 {
		log.Error("WEBHOOK_SECRET is required")
		os.Exit(1)
	}

	var mu sync.Mutex
	seen := map[string]bool{} // in memory is enough for a demo

	http.HandleFunc("POST /webhooks", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := webhook.Verify(secret, r.Header, body, time.Now(), 5*time.Minute); err != nil {
			log.Warn("rejected webhook", "err", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		id := r.Header.Get(webhook.HeaderID)
		mu.Lock()
		dup := seen[id]
		seen[id] = true
		mu.Unlock()
		if dup {
			log.Info("duplicate webhook ignored", "id", id)
			w.WriteHeader(http.StatusOK) // still 200, so the sender stops retrying
			return
		}

		var e struct {
			Type  string `json:"type"`
			Order struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"order"`
		}
		json.Unmarshal(body, &e)
		log.Info("webhook received", "id", id, "type", e.Type, "order_id", e.Order.ID, "order_status", e.Order.Status)
		w.WriteHeader(http.StatusOK)
	})

	addr := ":9090"
	log.Info("webhook receiver listening", "addr", addr)
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("server error", "err", err)
		os.Exit(1)
	}
}
