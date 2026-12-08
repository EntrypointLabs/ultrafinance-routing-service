-- =============================================================================
-- What each agent spent per UTC day, so the routing service can refuse an agent
-- key's order that would take the day past the agent's daily limit.
-- agent_spend_day holds the running total per agent and UTC day. An order adds
-- to it only while the total stays within the limit.
-- agent_spend_order holds what each order counted, keyed by its venue and
-- Idempotency-Key, so a retry never counts twice and an order that certainly
-- failed gives back exactly what it took.
-- =============================================================================

create table agent_spend_day (
  agent_id   uuid not null,
  day        date not null,
  spent_usd  numeric not null default 0 check (spent_usd >= 0),
  updated_at timestamptz not null default now(),
  primary key (agent_id, day)
);
comment on table agent_spend_day is
  'USD an agent''s orders counted per UTC day. Orders that certainly failed are taken off again.';

create table agent_spend_order (
  agent_id   uuid not null,
  order_key  text not null check (length(order_key) between 1 and 512),
  day        date not null,
  amount_usd numeric not null check (amount_usd > 0),
  created_at timestamptz not null default now(),
  primary key (agent_id, order_key)
);
create index agent_spend_order_day_idx on agent_spend_order (day);
comment on table agent_spend_order is
  'USD one agent order counted, keyed by its venue and Idempotency-Key. Rows older than the keep period are deleted by the service.';
