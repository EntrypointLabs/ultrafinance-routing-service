-- =============================================================================
-- The routing service's own state that must survive the business Redis going
-- down, in the routing service's own database. Same schema as the vendoring
-- service's 20261206200000_shared_limits_and_keys, which creates the business
-- database's copies for the wallet and vendoring services.
-- limit_counter holds rate limit counts while Redis is unavailable; Postgres
-- then answers every limit check.
-- idempotency_key holds the Idempotency-Keys of the routing service's callers.
-- =============================================================================

create table limit_counter (
  key        text not null primary key check (length(key) between 1 and 255),
  hits       int not null check (hits >= 1),
  expires_at timestamptz not null
);
create index limit_counter_expires_idx on limit_counter (expires_at);
comment on table limit_counter is
  'Hits per key inside a window that starts at the first hit. Rate limits count here when the business Redis is down. Expired rows are deleted by the service.';

create table idempotency_key (
  key           text not null primary key check (length(key) between 1 and 255),
  caller        text not null default '',
  request_hash  bytea not null,
  status        text not null default 'in_progress' check (status in ('in_progress','done')),
  locked_until  timestamptz not null,
  response_code int,
  response_body jsonb,
  created_at    timestamptz not null default now(),
  expires_at    timestamptz not null,
  constraint idempotency_key_done_has_response check ((status = 'done') = (response_code is not null))
);
create index idempotency_key_expires_idx on idempotency_key (expires_at);
create index idempotency_key_caller_idx on idempotency_key (caller, expires_at) where caller <> '';
comment on table idempotency_key is
  'Safe retries for the routing service''s writes. caller names who sent the key so the service can cap how many live keys one caller holds.';

alter table limit_counter   set (fillfactor = 70);
alter table idempotency_key set (fillfactor = 70);
