-- +goose Up
CREATE TABLE plans (
    id         text PRIMARY KEY,
    per_minute integer NOT NULL CHECK (per_minute > 0),
    per_month  bigint  NOT NULL CHECK (per_month > 0)
);

INSERT INTO plans (id, per_minute, per_month) VALUES
    ('free',       10,    1000),
    ('pro',        100,   100000),
    ('enterprise', 1000,  5000000);

-- +goose Down
DROP TABLE plans;
