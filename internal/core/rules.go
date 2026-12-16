package core

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/romanpert/ainterlinked/internal/redact"
)

// The rules both backends share: keeping a message, delivering it to a list
// of mailboxes someone else worked out, reading a thread, confirming,
// topics and handovers. Who a name stands for, who is online and when mail
// counts as read differ on purpose and stay out (messages.go for one
// machine, package bus for organizations).
//
// SQL here runs on SQLite and on Postgres: no ON CONFLICT (the keys differ),
// no booleans added up, every number asked for with NextID. A mailbox is an
// agent id on a machine and a post in a service; the column is agent_id.

// ErrNoMessage answers for a message that doesn't exist and for one that
// isn't yours alike.
var ErrNoMessage = errors.New("no such message of yours")

// visible selects the messages m an agent wrote or received (bind its id
// twice). Being in a thread isn't enough: a private reply to a broadcast is
// in the thread of everyone who got the broadcast.
const visible = `(m.sender_id=? OR EXISTS (SELECT 1 FROM receipts v WHERE v.message_id=m.id AND v.agent_id=?))`

const msgCols = `m.id,m.thread_id,m.reply_to,m.sender_id,m.sender_name,m.target,m.subject,m.body,m.urgent,m.created_at`

func scanMsg(r scanner, extra ...any) (Message, error) {
	var m Message
	var urgent int
	err := r.Scan(append([]any{&m.ID, &m.ThreadID, &m.ReplyTo, &m.FromID, &m.From, &m.Target, &m.Subject, &m.Body, &urgent, &m.CreatedAt}, extra...)...)
	m.Urgent = urgent == 1
	return m, err
}

func scanMsgs(rows *sql.Rows, err error) ([]Message, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CheckBody cleans a message's text and refuses an empty or oversized one.
func CheckBody(body string) (string, error) {
	body = cleanBody(body)
	if strings.TrimSpace(body) == "" {
		return "", errors.New("body is required")
	}
	if len(body) > MaxBody {
		return "", fmt.Errorf("body too long (%d > %d bytes); put big content in a file and send its path", len(body), MaxBody)
	}
	return body, nil
}

// ParentOf returns the message a reply answers: one that box wrote or got,
// any of them when all is set. A reply joins its thread.
func ParentOf(q Querier, box string, id int64, all bool) (Message, error) {
	m, err := scanMsg(q.QueryRow(`SELECT `+msgCols+` FROM messages m WHERE m.id=? AND (?=1 OR `+visible+`)`, id, b2i(all), box, box))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNoMessage
	}
	return m, err
}

// PutMessage numbers and stores a message. ThreadID is the parent's, or 0 to
// start a thread. Subject and target are cleaned here; the body by CheckBody.
func PutMessage(tx Tx, m Message, space string) (Message, error) {
	id, err := tx.NextID(KindMessage)
	if err != nil {
		return m, err
	}
	m.ID = id
	if m.ThreadID == 0 {
		m.ThreadID = id
	}
	m.Subject, m.Target = oneLine(m.Subject, 200), oneLine(m.Target, 200)
	_, err = tx.Exec(`INSERT INTO messages(id,thread_id,reply_to,sender_id,sender_name,target,subject,body,urgent,created_at,space) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.ThreadID, m.ReplyTo, m.FromID, m.From, m.Target, m.Subject, m.Body, b2i(m.Urgent), m.CreatedAt, space)
	return m, err
}

// Delivery is one mailbox a message goes to, and how. Direct mail was
// addressed to it by name: only that may hold a turn open.
type Delivery struct {
	Box    string
	Mode   string // ModeFull or ModeBrief
	Direct bool
}

// Deliver puts a message in mailboxes. A mailbox listed twice gets it once,
// in the richer mode.
func Deliver(tx Tx, id int64, space string, to []Delivery) error {
	at := map[string]int{}
	var list []Delivery
	for _, d := range to {
		i, dup := at[d.Box]
		if !dup {
			at[d.Box] = len(list)
			list = append(list, d)
			continue
		}
		list[i].Mode = stronger(list[i].Mode, d.Mode)
		list[i].Direct = list[i].Direct || d.Direct
	}
	for _, d := range list {
		if _, err := tx.Exec(`INSERT INTO receipts(message_id,agent_id,mode,direct,space) VALUES(?,?,?,?,?)`, id, d.Box, d.Mode, b2i(d.Direct), space); err != nil {
			return err
		}
	}
	return nil
}

// ReadThread returns the messages of a thread that box wrote or got, oldest
// first, or all of them when all is set. id is one of those messages, or
// the thread's own number, which is good even if the message that began it
// isn't box's, or isn't kept any more; after and limit (0 = no limit) give it by pages.
func ReadThread(q Querier, box string, id, after int64, limit int, all bool) ([]Message, error) {
	n := b2i(all)
	if limit <= 0 {
		limit = math.MaxInt32
	}
	out, err := scanMsgs(q.Query(`SELECT `+msgCols+` FROM messages m
		WHERE m.thread_id=coalesce((SELECT m.thread_id FROM messages m WHERE m.id=? AND (?=1 OR `+visible+`)), ?)
		  AND (?=1 OR `+visible+`) AND m.id>? ORDER BY m.id LIMIT ?`,
		id, n, box, box, id, n, box, box, after, limit))
	if err == nil && len(out) == 0 && after == 0 {
		err = ErrNoMessage
	}
	return out, err
}

// ListThreads lists box's latest conversations, newest first: threads where
// it wrote or got something in full. Everything in a summary is of its own.
func ListThreads(q Querier, box string, limit int) ([]ThreadSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 15
	}
	rows, err := q.Query(`SELECT m.thread_id, count(*), min(m.id), max(m.id) FROM messages m
		WHERE m.thread_id IN (
		  SELECT thread_id FROM messages WHERE sender_id=?
		  UNION SELECT m2.thread_id FROM receipts r JOIN messages m2 ON m2.id=r.message_id WHERE r.agent_id=? AND r.mode='full')
		  AND `+visible+`
		GROUP BY m.thread_id ORDER BY max(m.id) DESC LIMIT ?`, box, box, box, box, limit)
	if err != nil {
		return nil, err
	}
	type row struct {
		sum         ThreadSummary
		first, last int64
	}
	var list []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.sum.ThreadID, &x.sum.Count, &x.first, &x.last); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ThreadSummary, 0, len(list))
	for _, x := range list {
		if x.sum.Last, err = scanMsg(q.QueryRow(`SELECT `+msgCols+` FROM messages m WHERE m.id=?`, x.last)); err != nil {
			return nil, err
		}
		if err := q.QueryRow(`SELECT subject FROM messages WHERE id=?`, x.first).Scan(&x.sum.Subject); err != nil {
			return nil, err
		}
		out = append(out, x.sum)
	}
	return out, nil
}

// Unread lists a mailbox's messages, oldest first, without marking them:
// those after number after, only the unread ones unless all is set.
func Unread(q Querier, box string, after int64, all bool, limit int) ([]Message, error) {
	rows, err := q.Query(`SELECT `+msgCols+`,r.mode FROM receipts r JOIN messages m ON m.id=r.message_id
		WHERE r.agent_id=? AND m.id>? AND (?=1 OR r.read_at=0) ORDER BY m.id LIMIT ?`, box, after, b2i(all), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var mode string
		m, err := scanMsg(rows, &mode)
		if err != nil {
			return nil, err
		}
		m.Mode = mode
		out = append(out, m)
	}
	return out, rows.Err()
}

// CleanLine makes a short text someone else wrote a single line of at most n
// characters, without anything invisible in it.
func CleanLine(s string, n int) string { return oneLine(s, n) }

// NormTopic is a topic's name as it is stored ("" when it has none).
func NormTopic(t string) string { return normTopic(t) }

// Confirm marks messages of a mailbox as read and returns the ones this call
// marked. Numbers that aren't in the mailbox, or already read, are skipped.
func Confirm(tx Tx, box string, ids []int64, now int64) ([]int64, error) {
	var done []int64
	for _, id := range ids {
		res, err := tx.Exec(`UPDATE receipts SET read_at=? WHERE message_id=? AND agent_id=? AND read_at=0`, now, id, box)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 1 {
			done = append(done, id)
		}
	}
	return done, nil
}

// ErrBadTopic means a topic has no usable name, or a mode that isn't full or
// brief.
var ErrBadTopic = errors.New("a topic is letters, digits, - _ . and @, with mode full or brief")

// ErrTooManyTopics means a mailbox follows as many topics as it may.
var ErrTooManyTopics = fmt.Errorf("at most %d topics", maxTopics)

// Follow subscribes a mailbox to a topic ("#reload", "reload:brief").
func Follow(tx Tx, box, raw, space string) error {
	topic, mode := raw, ModeFull
	if i := strings.LastIndex(raw, ":"); i > 0 {
		topic, mode = raw[:i], strings.ToLower(strings.TrimSpace(raw[i+1:]))
	}
	t := normTopic(topic)
	if t == "" || !validMode(mode, false) {
		return ErrBadTopic
	}
	res, err := tx.Exec(`UPDATE subscriptions SET mode=? WHERE agent_id=? AND topic=?`, mode, box, t)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM subscriptions WHERE agent_id=?`, box).Scan(&n); err != nil {
		return err
	}
	if n >= maxTopics {
		return ErrTooManyTopics
	}
	_, err = tx.Exec(`INSERT INTO subscriptions(agent_id,topic,mode,space) VALUES(?,?,?,?)`, box, t, mode, space)
	return err
}

// Unfollow drops a topic from a mailbox.
func Unfollow(tx Tx, box, raw string) error {
	_, err := tx.Exec(`DELETE FROM subscriptions WHERE agent_id=? AND topic=?`, box, normTopic(raw))
	return err
}

// Followed are a mailbox's topics and the mode of each.
func Followed(q Querier, box string) (map[string]string, error) {
	rows, err := q.Query(`SELECT topic,mode FROM subscriptions WHERE agent_id=? ORDER BY topic`, box)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[string]string
	for rows.Next() {
		var t, m string
		if err := rows.Scan(&t, &m); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]string{}
		}
		out[t] = m
	}
	return out, rows.Err()
}

// PutPrefs changes a mailbox's delivery settings: empty fields stay as they
// are, Reset starts from the defaults. Topics are Follow's.
func PutPrefs(tx Tx, box string, r PrefsReq) error {
	if err := checkPrefs(r); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM prefs WHERE agent_id=?`, box).Scan(&n); err != nil {
		return err
	}
	p, err := ReadPrefs(tx, box)
	if err != nil {
		return err
	}
	if r.Reset {
		p = Prefs{}
	}
	if r.Broadcasts != "" {
		p.Broadcasts = r.Broadcasts
	}
	if r.Inject != "" {
		p.Inject = r.Inject
	}
	if r.MaxMessages > 0 {
		p.MaxMessages = r.MaxMessages
	}
	if r.MaxChars > 0 {
		p.MaxChars = r.MaxChars
	}
	if r.InlineChars > 0 {
		p.InlineChars = r.InlineChars
	}
	q := `UPDATE prefs SET broadcasts=?,inject=?,max_messages=?,max_chars=?,inline_chars=? WHERE agent_id=?`
	if n == 0 {
		q = `INSERT INTO prefs(broadcasts,inject,max_messages,max_chars,inline_chars,agent_id) VALUES(?,?,?,?,?,?)`
	}
	_, err = tx.Exec(q, p.Broadcasts, p.Inject, p.MaxMessages, p.MaxChars, p.InlineChars, box)
	return err
}

// BroadcastMode is how group mail reaches a mailbox.
func BroadcastMode(q Querier, box string) (string, error) {
	var m string
	err := q.QueryRow(`SELECT broadcasts FROM prefs WHERE agent_id=?`, box).Scan(&m)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if validMode(m, true) {
		return m, nil
	}
	return DefaultBroadcasts, nil
}

// CheckNote cleans a handover an agent writes itself: credentials hidden, not
// empty, not a whole transcript.
func CheckNote(note string) (string, error) {
	note = redact.Secrets(strings.TrimSpace(cleanBody(note)))
	if note == "" {
		return "", errors.New("an empty note hands nothing over")
	}
	if len(note) > maxNote {
		return "", fmt.Errorf("a note is at most %d characters; point to files for the rest", maxNote)
	}
	return note, nil
}

// PutHandover stores h as the handover of that session, replacing the
// previous one, except that an automatic one never replaces an agent's own
// (it returns 0 then). Credential-looking text is hidden first: a handover
// is read by other sessions, possibly of other providers.
func PutHandover(tx Tx, h Handover, session, space string) (int64, error) {
	h.Body = redact.Secrets(h.Body)
	h.Gist = oneLine(redact.Secrets(h.Gist), 160)
	var had string
	err := tx.QueryRow(`SELECT id,source FROM handovers WHERE agent_id=? AND session_id=?`, h.AgentID, session).Scan(&h.ID, &had)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if h.ID, err = tx.NextID(KindHandover); err != nil {
			return 0, err
		}
		_, err = tx.Exec(`INSERT INTO handovers(id,agent_id,session_id,name,harness,source,gist,body,created_at,space) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			h.ID, h.AgentID, session, h.Name, h.Harness, h.Source, h.Gist, h.Body, h.CreatedAt, space)
	case err != nil:
		return 0, err
	case had == SourceAgent && h.Source != SourceAgent:
		return 0, nil
	default:
		_, err = tx.Exec(`UPDATE handovers SET name=?, source=?, gist=?, body=?, created_at=?, taken_by='' WHERE id=?`,
			h.Name, h.Source, h.Gist, h.Body, h.CreatedAt, h.ID)
	}
	return h.ID, err
}
