-- Background work must know which organizations need it, and nothing more.
-- FORCE applies to the owner too: without its own policy on orgs (policies
-- in access.go) these would see none, and no erasure would ever finish.
CREATE OR REPLACE FUNCTION bus.due(now_ms bigint) RETURNS TABLE(org text) LANGUAGE sql STABLE SECURITY DEFINER
  SET search_path = bus, pg_temp AS
  $$ SELECT org_id FROM bus.orgs WHERE next_due <= now_ms AND org_id <> '@canario' ORDER BY next_due LIMIT 500 $$;
CREATE OR REPLACE FUNCTION bus.sequences() RETURNS TABLE(org text, seq bigint) LANGUAGE sql STABLE SECURITY DEFINER
  SET search_path = bus, pg_temp AS
  $$ SELECT org_id, seq_events FROM bus.orgs WHERE org_id <> '@canario' $$;
