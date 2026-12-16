-- What the transaction says about itself. Created anew on every migration,
-- before the tables, whose defaults and policies use them.
CREATE OR REPLACE FUNCTION bus.org() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT NULLIF(current_setting('il.org', true), '') $$;
CREATE OR REPLACE FUNCTION bus.me() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT NULLIF(current_setting('il.me', true), '') $$;
CREATE OR REPLACE FUNCTION bus.run() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT COALESCE(current_setting('il.run', true), '') $$;
CREATE OR REPLACE FUNCTION bus.person() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT COALESCE(current_setting('il.person', true), '') $$;
CREATE OR REPLACE FUNCTION bus.my_posts() RETURNS text[] LANGUAGE sql STABLE AS
  $$ SELECT ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(current_setting('il.posts', true), ''), '[]')::jsonb)) $$;
CREATE OR REPLACE FUNCTION bus.my_spaces() RETURNS text[] LANGUAGE sql STABLE AS
  $$ SELECT ARRAY(SELECT jsonb_array_elements_text(COALESCE(NULLIF(current_setting('il.spaces', true), ''), '[]')::jsonb)) $$;
