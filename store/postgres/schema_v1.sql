-- The bus for many organizations. Runs as ainterlinked_owner.
--
-- Every key starts with org_id: unique and foreign keys are checked without
-- row security, so one without it would tell an organization that a value
-- exists in another. org_id, the author and the person are filled in by
-- defaults from the transaction's settings, never by a statement.

CREATE FUNCTION bus.org() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT NULLIF(current_setting('il.org', true), '') $$;
CREATE FUNCTION bus.me() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT NULLIF(current_setting('il.me', true), '') $$;
CREATE FUNCTION bus.run() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT COALESCE(current_setting('il.run', true), '') $$;
CREATE FUNCTION bus.person() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT COALESCE(current_setting('il.person', true), '') $$;
CREATE FUNCTION bus.my_posts() RETURNS text[] LANGUAGE sql STABLE AS
  $$ SELECT ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(current_setting('il.posts', true), ''), '[]')::jsonb)) $$;
CREATE FUNCTION bus.my_spaces() RETURNS text[] LANGUAGE sql STABLE AS
  $$ SELECT ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(current_setting('il.spaces', true), ''), '[]')::jsonb)) $$;

-- One row per organization. Its lock is what makes writes one at a time.
CREATE TABLE bus.orgs(
  org_id text PRIMARY KEY CHECK (org_id <> ''),
  state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','suspended','deleting')),
  limits jsonb NOT NULL DEFAULT '{}',
  seq_messages bigint NOT NULL DEFAULT 0,
  seq_events bigint NOT NULL DEFAULT 0,
  seq_handovers bigint NOT NULL DEFAULT 0,
  -- Events up to this number are no longer kept.
  purged_events bigint NOT NULL DEFAULT 0,
  -- When background work has to look at it next (ms).
  next_due bigint NOT NULL DEFAULT 0,
  delete_at bigint NOT NULL DEFAULT 0,
  created_at bigint NOT NULL
);

-- A post is a mailbox: one person, or one agent working for one person, in
-- one space. It outlives the executions that fill it.
CREATE TABLE bus.posts(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  id text NOT NULL,
  space text NOT NULL,
  iss text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('persona','agente','cliente_externo')),
  person text NOT NULL DEFAULT bus.person(),
  agent text NOT NULL DEFAULT '',
  name text NOT NULL DEFAULT '',
  -- Group mail and the space's events count from here on.
  joined_event bigint NOT NULL,
  joined_at bigint NOT NULL,
  PRIMARY KEY (org_id, id),
  UNIQUE (org_id, id, space)
);
CREATE INDEX posts_space ON bus.posts(org_id, space, person, agent);
CREATE INDEX posts_person ON bus.posts(org_id, person);

-- An execution in a space: who is here now.
CREATE TABLE bus.presence(
  org_id text NOT NULL DEFAULT bus.org(),
  run_id text NOT NULL DEFAULT bus.run(),
  post text NOT NULL,
  space text NOT NULL,
  person text NOT NULL DEFAULT bus.person(),
  run text NOT NULL DEFAULT '',
  sid_hash text NOT NULL DEFAULT '',
  state text NOT NULL DEFAULT 'idle',
  activity text NOT NULL DEFAULT '',
  online integer NOT NULL DEFAULT 1,
  started_at bigint NOT NULL,
  last_seen bigint NOT NULL,
  PRIMARY KEY (org_id, run_id),
  FOREIGN KEY (org_id, post, space) REFERENCES bus.posts(org_id, id, space) ON DELETE CASCADE
);
CREATE INDEX presence_space ON bus.presence(org_id, space, online);
CREATE INDEX presence_seen ON bus.presence(org_id, online, last_seen);

CREATE TABLE bus.messages(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  id bigint NOT NULL,
  thread_id bigint NOT NULL,
  reply_to bigint NOT NULL DEFAULT 0,
  sender_id text NOT NULL,
  sender_name text NOT NULL,
  target text NOT NULL,
  subject text NOT NULL DEFAULT '',
  body text NOT NULL,
  urgent integer NOT NULL DEFAULT 0,
  created_at bigint NOT NULL,
  space text NOT NULL,
  author text NOT NULL DEFAULT bus.run(),
  person text NOT NULL DEFAULT bus.person(),
  PRIMARY KEY (org_id, id),
  UNIQUE (org_id, id, sender_id, space)
);
CREATE INDEX messages_thread ON bus.messages(org_id, thread_id, id);
CREATE INDEX messages_sender ON bus.messages(org_id, sender_id, id);
CREATE INDEX messages_person ON bus.messages(org_id, person);
CREATE INDEX messages_age ON bus.messages(org_id, created_at);

-- A message in a mailbox. The foreign keys say what the policies can't
-- without looping: its sender is the message's, and both are in one space.
CREATE TABLE bus.receipts(
  org_id text NOT NULL DEFAULT bus.org(),
  message_id bigint NOT NULL,
  agent_id text NOT NULL,
  sender_id text NOT NULL DEFAULT bus.me(),
  mode text NOT NULL DEFAULT 'full',
  direct integer NOT NULL DEFAULT 0,
  read_at bigint NOT NULL DEFAULT 0,
  space text NOT NULL,
  PRIMARY KEY (org_id, message_id, agent_id),
  FOREIGN KEY (org_id, message_id, sender_id, space) REFERENCES bus.messages(org_id, id, sender_id, space) ON DELETE CASCADE,
  FOREIGN KEY (org_id, agent_id, space) REFERENCES bus.posts(org_id, id, space) ON DELETE CASCADE
);
CREATE INDEX receipts_unread ON bus.receipts(org_id, agent_id, read_at, message_id);

CREATE TABLE bus.subscriptions(
  org_id text NOT NULL DEFAULT bus.org(),
  agent_id text NOT NULL,
  topic text NOT NULL,
  mode text NOT NULL DEFAULT 'full',
  space text NOT NULL,
  PRIMARY KEY (org_id, agent_id, topic),
  FOREIGN KEY (org_id, agent_id, space) REFERENCES bus.posts(org_id, id, space) ON DELETE CASCADE
);
CREATE INDEX subscriptions_topic ON bus.subscriptions(org_id, space, topic);

CREATE TABLE bus.prefs(
  org_id text NOT NULL DEFAULT bus.org(),
  agent_id text NOT NULL,
  broadcasts text NOT NULL DEFAULT '',
  inject text NOT NULL DEFAULT '',
  max_messages integer NOT NULL DEFAULT 0,
  max_chars integer NOT NULL DEFAULT 0,
  inline_chars integer NOT NULL DEFAULT 0,
  PRIMARY KEY (org_id, agent_id),
  FOREIGN KEY (org_id, agent_id) REFERENCES bus.posts(org_id, id) ON DELETE CASCADE
);

CREATE TABLE bus.handovers(
  org_id text NOT NULL DEFAULT bus.org(),
  id bigint NOT NULL,
  agent_id text NOT NULL,
  session_id text NOT NULL,
  name text NOT NULL,
  harness text NOT NULL DEFAULT '',
  source text NOT NULL,
  gist text NOT NULL DEFAULT '',
  body text NOT NULL DEFAULT '',
  created_at bigint NOT NULL,
  taken_by text NOT NULL DEFAULT '',
  space text NOT NULL,
  shared integer NOT NULL DEFAULT 0,
  person text NOT NULL DEFAULT bus.person(),
  PRIMARY KEY (org_id, id),
  UNIQUE (org_id, agent_id, session_id),
  FOREIGN KEY (org_id, agent_id, space) REFERENCES bus.posts(org_id, id, space) ON DELETE CASCADE
);
CREATE INDEX handovers_space ON bus.handovers(org_id, space, created_at);

-- What happened, without any text of anyone's.
CREATE TABLE bus.events(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  id bigint NOT NULL,
  ts bigint NOT NULL,
  agent_id text NOT NULL,
  author text NOT NULL DEFAULT bus.run(),
  person text NOT NULL DEFAULT bus.person(),
  kind text NOT NULL,
  space text NOT NULL,
  to_id text NOT NULL DEFAULT '',
  ref bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (org_id, id)
);
CREATE INDEX events_age ON bus.events(org_id, ts);
CREATE INDEX events_person ON bus.events(org_id, person);

-- A retried write gives back the number of the first one.
CREATE TABLE bus.retries(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  post text NOT NULL,
  method text NOT NULL,
  key text NOT NULL,
  hash text NOT NULL,
  ref bigint NOT NULL,
  person text NOT NULL DEFAULT bus.person(),
  created_at bigint NOT NULL,
  PRIMARY KEY (org_id, post, method, key)
);
CREATE INDEX retries_age ON bus.retries(org_id, created_at);

CREATE TABLE bus.usage(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  person text NOT NULL DEFAULT bus.person(),
  bytes bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (org_id, person)
);

CREATE TABLE bus.audit(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  id bigint GENERATED ALWAYS AS IDENTITY,
  ts bigint NOT NULL,
  iss text NOT NULL,
  kind text NOT NULL,
  person text NOT NULL,
  agent text NOT NULL DEFAULT '',
  run text NOT NULL DEFAULT '',
  sid_hash text NOT NULL DEFAULT '',
  method text NOT NULL,
  space text NOT NULL DEFAULT '',
  ref bigint NOT NULL DEFAULT 0,
  code text NOT NULL DEFAULT '',
  PRIMARY KEY (org_id, id)
);
CREATE INDEX audit_age ON bus.audit(org_id, ts);
CREATE INDEX audit_person ON bus.audit(org_id, person);

-- A pass signed before "before" (ms) is refused.
CREATE TABLE bus.revocations(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  kind text NOT NULL CHECK (kind IN ('persona','run','sesion')),
  value text NOT NULL,
  before bigint NOT NULL,
  PRIMARY KEY (org_id, kind, value)
);

-- Erased people stay out until someone readmits them on purpose.
CREATE TABLE bus.erased(
  org_id text NOT NULL DEFAULT bus.org() REFERENCES bus.orgs,
  person text NOT NULL,
  at bigint NOT NULL,
  PRIMARY KEY (org_id, person)
);

-- Administration passes already used.
CREATE TABLE bus.spent(
  org_id text NOT NULL DEFAULT bus.org(),
  jti text NOT NULL,
  exp bigint NOT NULL,
  PRIMARY KEY (org_id, jti)
);

-- Organizations that were erased: no row in orgs comes back by accident.
CREATE TABLE bus.tombstones(
  org_id text PRIMARY KEY DEFAULT bus.org(),
  at bigint NOT NULL
);

-- Outside any organization: no tenant's data, and granted by name.
CREATE TABLE bus.service(
  one integer PRIMARY KEY DEFAULT 1 CHECK (one = 1),
  base text NOT NULL,   -- which database this is
  epoch text NOT NULL,  -- changes when a copy is restored
  fingerprint text NOT NULL DEFAULT ''
);
CREATE TABLE bus.admin_log(
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  ts bigint NOT NULL,
  op text NOT NULL,
  org text NOT NULL,
  by_iss text NOT NULL,
  by_person text NOT NULL,
  detail text NOT NULL DEFAULT ''
);

-- Background work must know which organizations need it, and nothing more.
-- FORCE applies to the owner too: without its own policy on orgs (policies
-- in access.go) these would see none, and no erasure would ever finish.
CREATE FUNCTION bus.due(now_ms bigint) RETURNS TABLE(org text) LANGUAGE sql STABLE SECURITY DEFINER
  SET search_path = bus, pg_temp AS
  $$ SELECT org_id FROM bus.orgs WHERE next_due <= now_ms AND org_id <> '@canario' ORDER BY next_due LIMIT 500 $$;
CREATE FUNCTION bus.sequences() RETURNS TABLE(org text, seq bigint) LANGUAGE sql STABLE SECURITY DEFINER
  SET search_path = bus, pg_temp AS
  $$ SELECT org_id, seq_events FROM bus.orgs WHERE org_id <> '@canario' $$;
