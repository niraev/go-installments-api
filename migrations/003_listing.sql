-- The dashboard reads orders and events page by page, newest first.
CREATE INDEX IF NOT EXISTS idx_orders_newest ON orders (created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_outbox_order ON outbox_events (order_id);
