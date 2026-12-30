-- +goose Up
-- Proxy users (source proxy) are signed in by a trusted proxy's token, keyed by its subject. They have
-- no password and never count as a human user or admin: Nexora has no sign-in for them without the proxy.
alter table users drop constraint users_source_check;
alter table users add constraint users_source_check check (source in ('local', 'oidc', 'system', 'proxy'));
alter table users add column proxy_subject text unique;

-- +goose Down
delete from users where source = 'proxy';
alter table users drop column proxy_subject;
alter table users drop constraint users_source_check;
alter table users add constraint users_source_check check (source in ('local', 'oidc', 'system'));
