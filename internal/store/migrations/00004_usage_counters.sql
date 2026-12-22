-- +goose Up
-- One row per gateway session, customer and month. Each gateway writes its
-- cumulative total, and an upsert keeps the larger value, so a repeated or
-- out-of-order write changes nothing. A customer's usage is SUM(used).
CREATE TABLE usage_counters (
    source_id   text   NOT NULL,
    customer_id uuid   NOT NULL REFERENCES customers (id),
    period      text   NOT NULL CHECK (period ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
    used        bigint NOT NULL CHECK (used >= 0),
    PRIMARY KEY (source_id, customer_id, period)
);

-- The primary key starts with source_id, so summing one customer's month needs
-- its own index.
CREATE INDEX usage_counters_customer_period ON usage_counters (customer_id, period);

-- +goose Down
DROP TABLE usage_counters;
