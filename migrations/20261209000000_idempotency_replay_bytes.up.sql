-- =============================================================================
-- Keep each stored answer exactly as it was sent. jsonb re-orders the keys of a
-- JSON object, so a replayed response differed from the first one; json keeps
-- the text byte for byte.
-- =============================================================================

alter table idempotency_key alter column response_body type json using response_body::json;
