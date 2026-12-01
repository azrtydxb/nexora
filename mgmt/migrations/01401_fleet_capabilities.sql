-- +goose Up
-- Split DNS rolling upgrade: engines and management instances advertise the capabilities they
-- support ("split_dns.v1"). Unknown rows count as lacking every capability.
ALTER TABLE engines ADD COLUMN capabilities text[] NOT NULL DEFAULT '{}';
ALTER TABLE instances ADD COLUMN capabilities text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE instances DROP COLUMN capabilities;
ALTER TABLE engines DROP COLUMN capabilities;
