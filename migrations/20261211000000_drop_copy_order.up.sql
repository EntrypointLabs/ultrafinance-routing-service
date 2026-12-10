-- =============================================================================
-- Orders no longer carry copyOf: the vendoring copy trading engine counts copied
-- volume from its own copied orders, and routing stopped writing copy_order.
-- Drop the table. "if exists" makes a repeated run change nothing.
-- =============================================================================

drop table if exists copy_order;
