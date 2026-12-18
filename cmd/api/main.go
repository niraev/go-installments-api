package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq"

	"github.com/niraev/go-installments-api/internal/api"
	"github.com/niraev/go-installments-api/internal/store"
	"github.com/niraev/go-installments-api/internal/webhook"
	"github.com/niraev/go-installments-api/migrations"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// Shut down cleanly on Ctrl+C or a container stop signal.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Use Postgres when DATABASE_URL is set, otherwise keep data in memory.
	// Both types are a Store (orders) and an Outbox (webhook events).
	var st interface {
		store.Store
		store.Outbox
	} = store.NewMemory()
	if url := os.Getenv("DATABASE_URL"); url != "" {
		db, err := sql.Open("postgres", url)
		if err != nil {
			log.Error("open database", "err", err)
			os.Exit(1)
		}
		defer db.Close()
		if err := db.PingContext(ctx); err != nil {
			log.Error("connect to database", "err", err)
			os.Exit(1)
		}
		if err := migrations.Apply(ctx, db); err != nil {
			log.Error("apply migrations", "err", err)
			os.Exit(1)
		}
		st = store.NewPostgres(db)
		log.Info("using postgres store")
	} else {
		log.Info("DATABASE_URL not set, using in-memory store")
	}

	// Deliver webhooks in the background when a merchant URL is configured.
	// Without one, events simply wait in the outbox.
	if url := os.Getenv("WEBHOOK_URL"); url != "" {
		secret := os.Getenv("WEBHOOK_SECRET")
		if secret == "" {
			log.Error("WEBHOOK_SECRET is required when WEBHOOK_URL is set")
			os.Exit(1)
		}
		d := &webhook.Dispatcher{
			Outbox: st,
			URL:    url,
			Secret: []byte(secret),
			Client: &http.Client{Timeout: 5 * time.Second},
			Log:    log,
			Now:    time.Now,
		}
		go d.Run(ctx, time.Second)
		log.Info("webhook delivery enabled", "url", url)
	}

	addr := ":" + envOr("PORT", "8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           api.New(st, log).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Info("listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	log.Info("stopped")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
