package postgres

import (
	"fmt"
	"strings"
)

// Roles. None is a superuser, has BYPASSRLS or may TRUNCATE (which skips row
// security). Owner runs migrations and nothing else; the service never logs
// in as it.
const (
	RoleOwner = "ainterlinked_owner"
	RoleApp   = "ainterlinked_app"
	RoleAdmin = "ainterlinked_admin"
)

// Conditions policies are made of. In (SELECT …) so they are worked out once
// per statement and not once per row.
const (
	inOrg    = `org_id = (SELECT bus.org())`
	inSpace  = `space = ANY ((SELECT bus.my_spaces())::text[])`
	isMe     = `%s = (SELECT bus.me())`
	isOneOf  = `%s = ANY ((SELECT bus.my_posts())::text[])`
	byAuthor = `person = (SELECT bus.person()) AND author = (SELECT bus.run())`
)

func me(col string) string   { return fmt.Sprintf(isMe, col) }
func mine(col string) string { return fmt.Sprintf(isOneOf, col) }

// rule is a restrictive policy on the service's everyday role: it narrows
// what the organization's policy lets through.
type rule struct{ name, cmd, using, check string }

// table is what each role may do with one table and which rows it sees.
// Every table with an org_id also gets the organization's policy.
type table struct {
	name string
	// app are the everyday role's privileges; admin has all four on tables
	// of an organization.
	app   string
	rules []rule
	// global marks a table outside any organization, with admin's grants.
	global string
}

var spaceRule = rule{name: "space", cmd: "ALL", using: inSpace}

// tables is the whole catalogue: a table in the schema that isn't here stops
// the service from starting.
var tables = []table{
	{name: "orgs", app: `SELECT, UPDATE (seq_messages, seq_events, seq_handovers, next_due)`},
	{name: "posts", app: `SELECT, INSERT, UPDATE (name)`, rules: []rule{
		spaceRule,
		{name: "join_me", cmd: "INSERT", check: me("id") + ` AND person = (SELECT bus.person())
			AND joined_event >= (SELECT seq_events FROM bus.orgs)`}, // nobody dates themselves back into what was said before
		{name: "rename_me", cmd: "UPDATE", using: me("id")},
	}},
	{name: "presence", app: `SELECT, INSERT, UPDATE (state, activity, online, last_seen)`, rules: []rule{
		spaceRule,
		{name: "enter_me", cmd: "INSERT", check: me("post") + ` AND person = (SELECT bus.person()) AND run_id = (SELECT bus.run())`},
		{name: "update_me", cmd: "UPDATE", using: me("post") + ` AND run_id = (SELECT bus.run())`},
	}},
	{name: "messages", app: `SELECT, INSERT`, rules: []rule{
		spaceRule,
		{name: "mine", cmd: "SELECT", using: mine("sender_id") + ` OR EXISTS (SELECT 1 FROM bus.receipts r
			WHERE r.org_id = messages.org_id AND r.message_id = messages.id AND ` + mine("r.agent_id") + `)`},
		{name: "send_me", cmd: "INSERT", check: me("sender_id") + ` AND ` + byAuthor},
	}},
	{name: "receipts", app: `SELECT, INSERT, UPDATE (read_at)`, rules: []rule{
		spaceRule,
		{name: "mine", cmd: "SELECT", using: mine("agent_id") + ` OR ` + mine("sender_id")},
		{name: "deliver_me", cmd: "INSERT", check: me("sender_id")},
		{name: "read_me", cmd: "UPDATE", using: me("agent_id")},
	}},
	{name: "subscriptions", app: `SELECT, INSERT, UPDATE (mode), DELETE`, rules: []rule{
		spaceRule, // senders see who follows a topic in their space
		{name: "follow_me", cmd: "INSERT", check: me("agent_id")},
		{name: "change_me", cmd: "UPDATE", using: me("agent_id")},
		{name: "unfollow_me", cmd: "DELETE", using: me("agent_id")},
	}},
	{name: "prefs", app: `SELECT, INSERT, UPDATE (broadcasts, inject, max_messages, max_chars, inline_chars)`, rules: []rule{
		{name: "space", cmd: "SELECT", using: `EXISTS (SELECT 1 FROM bus.posts p WHERE p.org_id = prefs.org_id AND p.id = prefs.agent_id)`},
		{name: "set_me", cmd: "INSERT", check: me("agent_id")},
		{name: "change_me", cmd: "UPDATE", using: me("agent_id")},
	}},
	{name: "handovers", app: `SELECT, INSERT, UPDATE (name, source, gist, body, created_at, taken_by, shared)`, rules: []rule{
		spaceRule,
		{name: "mine", cmd: "SELECT", using: mine("agent_id") + ` OR shared = 1`},
		{name: "leave_me", cmd: "INSERT", check: me("agent_id") + ` AND person = (SELECT bus.person())`},
		{name: "change_me", cmd: "UPDATE", using: me("agent_id")},
	}},
	{name: "events", app: `SELECT, INSERT`, rules: []rule{
		spaceRule,
		// Addressed to you, done by you, or for the whole space since you joined it.
		{name: "mine", cmd: "SELECT", using: mine("to_id") + ` OR ` + mine("agent_id") + ` OR (to_id = '' AND EXISTS (SELECT 1 FROM bus.posts p
			WHERE p.org_id = events.org_id AND p.space = events.space AND events.id > p.joined_event AND ` + mine("p.id") + `))`},
		{name: "emit_me", cmd: "INSERT", check: me("agent_id") + ` AND ` + byAuthor},
	}},
	{name: "retries", app: `SELECT, INSERT`, rules: []rule{
		{name: "mine", cmd: "ALL", using: me("post") + ` AND person = (SELECT bus.person())`},
	}},
	{name: "usage", app: `SELECT, INSERT, UPDATE (bytes)`, rules: []rule{
		{name: "count_me", cmd: "INSERT", check: `person = (SELECT bus.person())`},
		{name: "add_me", cmd: "UPDATE", using: `person = (SELECT bus.person())`},
	}},
	{name: "audit", app: `INSERT`, rules: []rule{{name: "sign_me", cmd: "INSERT", check: `person = (SELECT bus.person())`}}},
	{name: "revocations", app: `SELECT`},
	{name: "erased", app: `SELECT`},
	{name: "spent"},
	{name: "tombstones"},
	{name: "service", app: `SELECT`, global: `SELECT, UPDATE (base, epoch)`},
	{name: "admin_log", global: `SELECT, INSERT`},
	{name: "migrations", app: `SELECT`, global: `SELECT`},
}

var (
	// settings read what the transaction says about itself.
	settings = []string{"org()", "me()", "run()", "person()", "my_posts()", "my_spaces()"}
	// definers are the only functions that run with the owner's rights.
	definers = []string{"due(bigint)", "sequences()"}
)

// accessSQL drops every policy and every grant of the schema, whoever has
// it, and sets those of the catalogue. It runs whole on each migration, so
// one added by hand doesn't survive it.
func accessSQL() string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+";\n", a...) }
	b.WriteString(`DO $$ DECLARE r record; BEGIN
  FOR r IN SELECT tablename, policyname FROM pg_policies WHERE schemaname = 'bus' LOOP
    EXECUTE format('DROP POLICY %I ON bus.%I', r.policyname, r.tablename);
  END LOOP;
  FOR r IN SELECT DISTINCT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE a.grantee::regrole::text END AS who FROM (
      SELECT (aclexplode(nspacl)).grantee FROM pg_namespace WHERE nspname = 'bus'
      UNION SELECT (aclexplode(relacl)).grantee FROM pg_class WHERE relnamespace = 'bus'::regnamespace
      UNION SELECT (aclexplode(t.attacl)).grantee FROM pg_attribute t JOIN pg_class c ON c.oid = t.attrelid WHERE c.relnamespace = 'bus'::regnamespace
      UNION SELECT (aclexplode(coalesce(proacl, acldefault('f', proowner)))).grantee FROM pg_proc WHERE pronamespace = 'bus'::regnamespace
    ) a WHERE a.grantee <> (SELECT oid FROM pg_roles WHERE rolname = current_user) LOOP
    EXECUTE format('REVOKE ALL ON SCHEMA bus FROM %s', r.who);
    EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA bus FROM %s', r.who); -- and their columns
    EXECUTE format('REVOKE ALL ON ALL SEQUENCES IN SCHEMA bus FROM %s', r.who);
    EXECUTE format('REVOKE ALL ON ALL FUNCTIONS IN SCHEMA bus FROM %s', r.who);
  END LOOP;
END $$;
`)
	p(`GRANT USAGE ON SCHEMA bus TO %s, %s`, RoleApp, RoleAdmin)
	for _, f := range settings {
		p(`GRANT EXECUTE ON FUNCTION bus.%s TO %s, %s`, f, RoleApp, RoleAdmin)
	}
	for _, f := range definers {
		p(`GRANT EXECUTE ON FUNCTION bus.%s TO %s`, f, RoleAdmin)
	}
	for _, t := range tables {
		if t.app != "" {
			p(`GRANT %s ON bus.%s TO %s`, t.app, t.name, RoleApp)
		}
		if t.global != "" {
			p(`GRANT %s ON bus.%s TO %s`, t.global, t.name, RoleAdmin)
			continue
		}
		p(`GRANT SELECT, INSERT, UPDATE, DELETE ON bus.%s TO %s`, t.name, RoleAdmin)
		p(`ALTER TABLE bus.%s ENABLE ROW LEVEL SECURITY`, t.name)
		p(`ALTER TABLE bus.%s FORCE ROW LEVEL SECURITY`, t.name)
		// To these three by name: any other role matches no policy and sees none.
		p(`CREATE POLICY org ON bus.%s TO %s, %s, %s USING (%s) WITH CHECK (%s)`, t.name, RoleApp, RoleAdmin, RoleOwner, inOrg, inOrg)
		for _, r := range t.rules {
			sql := fmt.Sprintf(`CREATE POLICY %s ON bus.%s AS RESTRICTIVE FOR %s TO %s`, r.name, t.name, r.cmd, RoleApp)
			if r.using != "" {
				sql += ` USING (` + r.using + `)`
			}
			if r.check != "" {
				sql += ` WITH CHECK (` + r.check + `)`
			}
			p("%s", sql)
		}
	}
	// Only the two functions above run as the owner, and they only read orgs.
	p(`CREATE POLICY due ON bus.orgs FOR SELECT TO %s USING (true)`, RoleOwner)
	return b.String()
}
