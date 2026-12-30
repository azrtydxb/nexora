-- +goose Up
-- DNS rebinding protection: off for existing installations, whose upstreams may answer local names.
alter table resolver_settings
  add column rebind_protection boolean not null default false,
  add column rebind_allow_domains text[] not null default '{}';

-- +goose Down
alter table resolver_settings
  drop column rebind_protection,
  drop column rebind_allow_domains;
