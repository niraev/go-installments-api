CREATE TABLE IF NOT EXISTS orders (
    id              TEXT PRIMARY KEY,
    customer_id     TEXT        NOT NULL,
    total_cents     BIGINT      NOT NULL CHECK (total_cents > 0),
    currency        CHAR(3)     NOT NULL,
    status          TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL,
    idempotency_key TEXT UNIQUE
);

CREATE TABLE IF NOT EXISTS installments (
    order_id     TEXT        NOT NULL REFERENCES orders (id) ON DELETE CASCADE,
    seq          INT         NOT NULL,
    amount_cents BIGINT      NOT NULL CHECK (amount_cents > 0),
    due_date     DATE        NOT NULL,
    status       TEXT        NOT NULL,
    paid_at      TIMESTAMPTZ,
    PRIMARY KEY (order_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_orders_customer ON orders (customer_id);
