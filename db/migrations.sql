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


-- Durable association between a Telegram user and a WhatsApp device. This
-- lets the sidecar recover a registration if the Python callback or process
-- fails after WhatsApp has accepted the verification code.
CREATE TABLE IF NOT EXISTS wa_gateway_device_owners (
  telegram_id BIGINT PRIMARY KEY,
  device_id TEXT NOT NULL UNIQUE,
  phone TEXT NOT NULL,
  push_name TEXT NOT NULL DEFAULT 'User',
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
