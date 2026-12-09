-- =============================================================================
-- Orders placed as a copy of a followed trader's order, so the volume a
-- business's customers copied can be counted.
-- copy_order holds one row per copied order, keyed by its app and by its venue
-- and Idempotency-Key, so a retry never counts twice. A row starts as pending,
-- becomes placed once the venue took the order, and skipped when the order was
-- refused or certainly failed. notional_usd is what the order was priced at.
-- =============================================================================

create table copy_order (
  app_id          int not null,
  order_key       text not null check (length(order_key) between 1 and 512),
  copy_trader_id  uuid not null,
  leader_order_id text not null check (length(leader_order_id) between 1 and 128),
  account         text not null,
  venue           text not null,
  symbol          text not null,
  notional_usd    numeric not null check (notional_usd >= 0),
  status          text not null check (status in ('pending', 'placed', 'skipped')),
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  primary key (app_id, order_key)
);
create index copy_order_app_created_idx on copy_order (app_id, created_at);
comment on table copy_order is
  'One order placed as a copy of a followed trader''s order, keyed by its venue and Idempotency-Key: pending, then placed or skipped.';
