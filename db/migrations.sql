CREATE TABLE IF NOT EXISTS users (
  telegram_id BIGINT PRIMARY KEY,
  phone TEXT NOT NULL,
  jid TEXT,
  push_name TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS pair_requests (
  telegram_id BIGINT PRIMARY KEY,
  phone TEXT NOT NULL,
  attempts INT NOT NULL DEFAULT 0,
  issued_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE users ADD COLUMN IF NOT EXISTS device_id TEXT;
CREATE INDEX IF NOT EXISTS users_device_id_idx ON users(device_id);
CREATE INDEX IF NOT EXISTS pair_requests_expires_at_idx ON pair_requests(expires_at);
