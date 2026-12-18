-- Transactional outbox: events are written in the same transaction as the
-- order change, then a background worker delivers them as webhooks.
CREATE TABLE IF NOT EXISTS outbox_events (
    id              BIGSERIAL   PRIMARY KEY,
    event_type      TEXT        NOT NULL,
    order_id        TEXT        NOT NULL REFERENCES orders (id) ON DELETE CASCADE,
    payload         JSON        NOT NULL, -- JSON keeps the exact bytes; JSONB would reorder keys
    status          TEXT        NOT NULL DEFAULT 'pending', -- pending | delivered | dead
    attempts        INT         NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    last_error      TEXT,
    created_at      TIMESTAMPTZ NOT NULL,
    delivered_at    TIMESTAMPTZ
);

-- The worker only ever looks for pending events that are due.
CREATE INDEX IF NOT EXISTS idx_outbox_due
    ON outbox_events (next_attempt_at)
    WHERE status = 'pending';
