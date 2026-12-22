-- +goose Up
-- Only the SHA-256 hash of a key is kept, never the key or any part of it.
CREATE TABLE api_keys (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id uuid NOT NULL REFERENCES customers (id),
    key_hash    bytea NOT NULL UNIQUE CHECK (length(key_hash) = 32),
    created_at  timestamptz NOT NULL DEFAULT now(),
    revoked_at  timestamptz
);

CREATE INDEX api_keys_customer_id ON api_keys (customer_id);

-- +goose Down
DROP TABLE api_keys;
