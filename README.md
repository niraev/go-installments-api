# go-installments-api

[![CI](https://github.com/niraev/go-installments-api/actions/workflows/ci.yml/badge.svg)](https://github.com/niraev/go-installments-api/actions/workflows/ci.yml)

A "pay in 4" installment API written in Go with PostgreSQL, plus signed webhooks to the merchant.

A customer places an order. The API splits the total into four payments, one due today and one every two weeks after that, and tracks each payment until the order is complete. Every change is sent to the merchant as a webhook.

I built this while learning Go. I wanted it to handle the problems that come up in real payment code, not just basic create/read/update/delete.

## What it handles

- **Money as integer cents.** No floats. When the total doesn't divide by four, the extra cents go to the first payment, so the schedule always adds up to the total exactly.
- **Idempotent order creation.** Send an `Idempotency-Key` header with the request. If the client retries after a timeout, it gets the same order back instead of a second one. In Postgres, a `UNIQUE` index on the key decides, so this holds even when two retries arrive at the same moment.
- **Safe concurrent payments.** `SELECT … FOR UPDATE` locks the order row, so the same installment can't be paid twice by parallel requests. A test fires 10 payments at once and checks that exactly one succeeds.
- **Business rules.** Installments must be paid in order, paying one twice returns `409 Conflict`, and the order is marked `completed` when the last payment is made.
- **Webhooks that can't get lost (transactional outbox).** The event row is written in the same database transaction as the order change. If the transaction rolls back, there is no event. If the merchant is down, the event stays in the table and is retried.
- **Signed webhooks.** Each request carries an HMAC-SHA256 signature over the timestamp and body. The merchant can check that it came from this API, wasn't changed and isn't an old request replayed. `webhook.Verify` is the merchant-side check, and it compares in constant time.
- **Retries with exponential backoff.** The wait after each failure is 2s, 4s, 8s and so on, up to 10 minutes. After 8 failed attempts the event is marked `dead` instead of being retried forever.
- **Several workers, no double sends.** Workers claim events with `FOR UPDATE SKIP LOCKED` and a 30-second lease. A test runs 5 workers against 20 events and checks each event is claimed once. If a worker crashes, its events become due again when the lease runs out.
- **Two storage backends behind one interface.** The in-memory backend is for quick runs, Postgres is for real use. The same test suite runs against both.
- **Production basics.** Migrations are embedded in the binary and applied on startup under an advisory lock. The API writes structured JSON logs (`log/slog`), shuts down gracefully and validates requests. The Docker image is a multi-stage, non-root distroless build. CI runs the tests with the race detector against a real Postgres.

- **A back office for the dashboard.** Staff can list orders and webhook events, and send a dead webhook again. Lists use cursors instead of page numbers, so a new order arriving while you scroll can't shift the pages. The web page for it is [merchant-dashboard](https://github.com/niraev/merchant-dashboard).
- **Metrics.** Prometheus can read request times and the number of pending and dead webhooks on a separate port. [payments-platform](https://github.com/niraev/payments-platform) runs this service on Kubernetes with alerts.

There is no web framework and no ORM: routing uses Go 1.22+ `net/http` patterns. The only direct dependencies are the Postgres driver and the Prometheus client.

## How a payment flows

```mermaid
sequenceDiagram
    participant C as Client
    participant A as API
    participant DB as PostgreSQL
    participant W as Webhook worker
    participant M as Merchant

    C->>A: POST /orders/{id}/installments/2/pay
    A->>DB: BEGIN
    A->>DB: SELECT order FOR UPDATE (row lock)
    A->>A: check rules (in order, not paid twice)
    A->>DB: UPDATE installment, order status
    A->>DB: INSERT outbox_events (installment.paid)
    A->>DB: COMMIT
    A-->>C: 200 OK + updated order

    loop every second
        W->>DB: claim due events (FOR UPDATE SKIP LOCKED, 30s lease)
        W->>M: POST /webhooks + Webhook-Signature
        alt 2xx
            W->>DB: status = delivered
        else error or timeout
            W->>DB: attempts + 1, retry after backoff (dead after 8)
        end
    end
```

## API

| Method | Path | Description |
|---|---|---|
| `POST` | `/orders` | Create an order and its 4-payment schedule |
| `GET` | `/orders/{id}` | Get an order with its installments |
| `POST` | `/orders/{id}/installments/{seq}/pay` | Pay installment `seq` (1–4) |
| `GET` | `/healthz` | Health check |

The dashboard endpoints need a sign-in. They exist only when `DASHBOARD_PASSWORD` is set.

| Method | Path | Description |
|---|---|---|
| `POST` | `/dashboard/login`, `/dashboard/logout` | Start or end a session (signed `HttpOnly` cookie, 8 hours) |
| `GET` | `/dashboard/me` | Who is signed in |
| `GET` | `/dashboard/summary` | Totals per currency, and webhooks by status |
| `GET` | `/dashboard/orders`, `/dashboard/orders/{id}` | Orders, filtered by status or customer, with a cursor |
| `GET` | `/dashboard/events` | Webhook log |
| `POST` | `/dashboard/events/{id}/retry` | Send a dead webhook again |

```bash
curl -X POST localhost:8080/orders \
  -H 'Idempotency-Key: 7f9c2e' \
  -d '{"customer_id":"cust_42","total_cents":12999,"currency":"USD"}'
```

```json
{
  "id": "ae79a28d65a685fdc246a37f6e64da10",
  "customer_id": "cust_42",
  "total_cents": 12999,
  "currency": "USD",
  "status": "active",
  "installments": [
    { "seq": 1, "amount_cents": 3252, "due_date": "2026-12-18T00:00:00Z", "status": "pending" },
    { "seq": 2, "amount_cents": 3249, "due_date": "2027-01-01T00:00:00Z", "status": "pending" },
    { "seq": 3, "amount_cents": 3249, "due_date": "2027-01-15T00:00:00Z", "status": "pending" },
    { "seq": 4, "amount_cents": 3249, "due_date": "2027-01-29T00:00:00Z", "status": "pending" }
  ]
}
```

### Webhooks

Events: `order.created`, `installment.paid`, `order.completed`. The body is `{"type": "...", "order": {...}}` and the headers are:

| Header | Value |
|---|---|
| `Webhook-Id` | Event id. Delivery is at-least-once, so ignore ids you have already seen. |
| `Webhook-Timestamp` | Unix seconds when it was sent |
| `Webhook-Signature` | `v1=` + hex HMAC-SHA256 of `"{timestamp}.{body}"` with the shared secret |

### Settings

| Variable | |
|---|---|
| `DATABASE_URL` | Postgres. Without it, data is kept in memory |
| `WEBHOOK_URL`, `WEBHOOK_SECRET` | Turn webhook delivery on. Without them, events wait in the outbox |
| `WEBHOOK_MAX_ATTEMPTS` | Tries before an event is marked dead (default 8) |
| `DASHBOARD_EMAIL`, `DASHBOARD_PASSWORD`, `DASHBOARD_SESSION_KEY` | Turn the dashboard endpoints on. The key needs at least 32 characters |
| `DASHBOARD_INSECURE_COOKIE` | `true` allows the cookie without HTTPS, for localhost only |
| `METRICS_ADDR` | Serve `/metrics` there, for example `:9100` |

## Run it

```bash
make up      # Postgres + API + a demo merchant that verifies signatures
make demo    # create an order, retry it, pay it off, list the webhooks received
make test    # unit, HTTP and webhook tests
make test-db # same tests plus the Postgres store (after make up)
make down
```

`make demo` output:

```
1) Create an order for $129.99 (sent twice with the same Idempotency-Key)
   retry returned HTTP 200 (same order, nothing new created)
   order ad00e54737b61143a87e3a44fafb28a3: 3252 3249 3249 3249 cents
2) Try to pay installment 3 first
{"error":"earlier installments must be paid first"}
3) Pay installments 1-4
   #1 -> HTTP 200
   ...
4) Webhooks the merchant received (signature checked):
   "type":"order.created"
   "type":"installment.paid"
   ...
   "type":"order.completed"
```

To see retries, stop the merchant with `docker compose stop merchant`, create an order, and watch `make logs`. The API logs a failed attempt after 2s and again after 4s, then delivers once you run `docker compose start merchant`.

## Layout

```
cmd/api/               entry point: config, migrations, webhook worker, graceful shutdown
cmd/webhook-receiver/  demo merchant that verifies signatures and drops duplicates
internal/plan/         splits a total into the installment schedule
internal/store/        order model, outbox, in-memory and Postgres stores, shared test suite
internal/webhook/      signing, verification, backoff and the delivery worker
internal/api/          HTTP handlers, validation, request logging
internal/dashboard/    sign-in and the endpoints for the merchant dashboard
internal/metrics/      Prometheus metrics
migrations/            SQL schema, embedded in the binary
```

## Not included yet

This is a learning project, not a payment processor. It has no real card charges, late fees or refunds. Only the dashboard has a sign-in, with one account. The order endpoints are open, so they must stay on a private network. Webhooks are sent in order within a batch, but a retried event can arrive after a newer one, so a merchant should use the order status in the body rather than arrival order. Those would be the next things to work on.
