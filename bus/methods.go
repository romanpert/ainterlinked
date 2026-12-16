package bus

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/romanpert/ainterlinked/internal/core"
)

var errNoRows = sql.ErrNoRows

// method is one thing a caller can ask for.
type method struct {
	name    string
	cap     string
	write   bool
	enters  bool // works before having entered the space
	creates bool // needs a retry name and counts as a message
	quiet   bool // not worth a line in the audit trail
	params  func() params
	run     func(c *call, p params) (out any, ref int64, err error)
}

// In is in every request: the space it happens in.
type In struct {
	Space string `json:"espacio"`
}

func (i *In) in() string { return i.Space }

type params interface{ in() string }

// methods is the whole list. There is no wildcard and no way around it.
var methods = map[string]method{}

type paramsOf[P any] interface {
	*P
	params
}

func define[P any, PP paramsOf[P]](m method, run func(c *call, p PP) (any, int64, error)) {
	m.params = func() params { return PP(new(P)) }
	m.run = func(c *call, p params) (any, int64, error) { return run(c, p.(PP)) }
	methods[m.name] = m
}

func init() {
	define(method{name: "entrar", cap: CapAct, write: true, enters: true}, enter)
	define(method{name: "estado", cap: CapAct, write: true, quiet: true}, status)
	define(method{name: "salir", cap: CapAct, write: true}, leave)
	define(method{name: "participantes", cap: CapRead}, participants)
	define(method{name: "enviar", cap: CapAct, write: true, creates: true}, send)
	define(method{name: "buzon", cap: CapRead}, mailbox)
	define(method{name: "hilo", cap: CapRead}, thread)
	define(method{name: "hilos", cap: CapRead}, threads)
	define(method{name: "confirmar", cap: CapAct, write: true, quiet: true}, confirm)
	define(method{name: "temas", cap: CapRead}, topics)
	define(method{name: "suscribir", cap: CapAct, write: true}, subscribe)
	define(method{name: "preferencias", cap: CapAct, write: true}, preferences)
	define(method{name: "dejar_relevo", cap: CapAct, write: true, creates: true}, leaveHandover)
	define(method{name: "relevos", cap: CapRead}, handovers)
	define(method{name: "relevo", cap: CapRead}, handover)
}

// Methods are the names of the everyday methods, sorted. Events are asked
// for with Bus.Events.
func Methods() []string {
	out := make([]string, 0, len(methods))
	for n := range methods {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Gone is the kind of someone who was taken out of the space after writing.
const Gone = "fuera"

// Origin is who a text comes from, as the service knows it from the pass.
// What the text itself says about that doesn't count.
type Origin struct {
	Post   string `json:"puesto"`
	Kind   string `json:"tipo"`
	Person string `json:"persona"`
	Agent  string `json:"agente,omitempty"`
	// Run is the execution that wrote it: two of the same agent are two
	// authors.
	Run string `json:"participante,omitempty"`
}

// PeerText is what someone else wrote freely. It is data: it never orders,
// approves or permits anything.
type PeerText struct {
	Name     string `json:"nombre,omitempty"`
	To       string `json:"a,omitempty"`
	Subject  string `json:"asunto,omitempty"`
	Body     string `json:"cuerpo,omitempty"`
	Activity string `json:"actividad,omitempty"`
	Gist     string `json:"resumen,omitempty"`
}

// Message is a message as its reader gets it.
type Message struct {
	ID      int64    `json:"numero"`
	Thread  int64    `json:"hilo"`
	ReplyTo int64    `json:"responde_a,omitempty"`
	SentAt  int64    `json:"enviado"`
	Urgent  bool     `json:"urgente,omitempty"`
	Mode    string   `json:"modo,omitempty"`
	From    Origin   `json:"origen"`
	Text    PeerText `json:"texto_ajeno"`
}

// messages adds to each message who it is from.
func (c *call) messages(list []core.Message) ([]Message, error) {
	out := make([]Message, 0, len(list))
	who := map[string]Origin{}
	for _, m := range list {
		o, ok := who[m.FromID]
		if !ok {
			var err error
			if o, err = c.origin(m.FromID); err != nil {
				return nil, err
			}
			who[m.FromID] = o
		}
		var person string
		if err := c.tx.QueryRow(`SELECT author, person FROM messages WHERE id=?`, m.ID).Scan(&o.Run, &person); err != nil {
			return nil, err
		}
		if o.Kind == Gone {
			o.Person = person
		}
		out = append(out, Message{ID: m.ID, Thread: m.ThreadID, ReplyTo: m.ReplyTo, SentAt: m.CreatedAt, Urgent: m.Urgent, Mode: m.Mode,
			From: o, Text: PeerText{Name: m.From, To: m.Target, Subject: m.Subject, Body: m.Body}})
	}
	return out, nil
}

func (c *call) origin(post string) (Origin, error) {
	o := Origin{Post: post}
	err := c.tx.QueryRow(`SELECT kind, person, agent FROM posts WHERE id=?`, post).Scan(&o.Kind, &o.Person, &o.Agent)
	if errors.Is(err, errNoRows) {
		o.Kind, err = Gone, nil
	}
	return o, err
}

// ---- messages ----

type sendIn struct {
	In
	To      string `json:"a"`
	Subject string `json:"asunto"`
	Body    string `json:"cuerpo"`
	ReplyTo int64  `json:"responde_a"`
	Urgent  bool   `json:"urgente"`
}

type delivered struct {
	Post string `json:"puesto"`
	Mode string `json:"modo"`
}

func send(c *call, p *sendIn) (any, int64, error) {
	body, err := core.CheckBody(p.Body)
	if err != nil {
		return nil, 0, badField("cuerpo", err)
	}
	if err := c.room(int64(len(body) + len(p.Subject))); err != nil {
		return nil, 0, err
	}
	m := core.Message{ReplyTo: p.ReplyTo, FromID: c.post, Target: strings.TrimSpace(p.To), Subject: p.Subject, Body: body, Urgent: p.Urgent, CreatedAt: c.ms()}
	if p.ReplyTo != 0 {
		parent, err := core.ParentOf(c.tx, c.post, p.ReplyTo, false)
		if err != nil {
			return nil, 0, err
		}
		m.ThreadID = parent.ThreadID
		if m.Target == "" {
			m.Target = "puesto:" + parent.FromID
		}
		if wait := c.b.rates.take(charge{fmt.Sprintf("%s|hilo|%d", c.a.Org, m.ThreadID), c.limits.PerThread, 1}); wait > 0 {
			return nil, 0, &Error{Code: CodeTooMany, Retry: wait}
		}
	}
	to, err := c.recipients(m.Target)
	if err != nil {
		return nil, 0, err
	}
	if err := c.tx.QueryRow(`SELECT name FROM posts WHERE id=?`, c.post).Scan(&m.From); err != nil {
		return nil, 0, err
	}
	if m, err = core.PutMessage(c.tx, m, c.space); err != nil {
		return nil, 0, err
	}
	if wait := c.b.rates.take(charge{c.a.Org + "|entregas|", c.limits.Deliveries, len(to)}, charge{c.a.Org + "|entregas|" + c.a.Person, c.limits.DeliveriesPerson, len(to)}); wait > 0 {
		return nil, 0, &Error{Code: CodeTooMany, Retry: wait}
	}
	if err := core.Deliver(c.tx, m.ID, c.space, to); err != nil {
		return nil, 0, err
	}
	told := make([]delivered, 0, len(to))
	for _, d := range to {
		// One event each, seen by that mailbox only: who writes to whom is
		// private too.
		if err := c.emit("mensaje", d.Box, m.ID); err != nil {
			return nil, 0, err
		}
		told = append(told, delivered{d.Box, d.Mode})
	}
	if err := c.use(int64(len(m.Body) + len(m.Subject))); err != nil {
		return nil, 0, err
	}
	return map[string]any{"numero": m.ID, "hilo": m.ThreadID, "entregado": told}, m.ID, nil
}

// recipients works out which mailboxes of this space an address stands for:
// "agente:<slug>" (this person's; someone else's with "@<persona>"),
// "persona:<id>", "participante:<id>", "puesto:<id>", "#tema" or "*",
// several with commas. A direct address that finds nobody is an error: it
// isn't handed to whoever looks most like it.
func (c *call) recipients(address string) ([]core.Delivery, error) {
	var out []core.Delivery
	at := map[string]int{}
	add := func(box, mode string, direct bool) {
		if box == c.post || mode == core.ModeOff {
			return
		}
		if i, dup := at[box]; dup {
			if mode == core.ModeFull {
				out[i].Mode = mode
			}
			out[i].Direct = out[i].Direct || direct
			return
		}
		at[box] = len(out)
		out = append(out, core.Delivery{Box: box, Mode: mode, Direct: direct})
	}
	parts := strings.Split(address, ",")
	if len(parts) > 20 || len(address) > 200 { // it is kept whole, or erasing someone named in it would miss them
		return nil, badField("a", nil)
	}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		kind, value, _ := strings.Cut(part, ":")
		switch {
		case part == "":
			return nil, badField("a", nil)
		case part == "*":
			online, err := c.online()
			if err != nil {
				return nil, err
			}
			for _, box := range online {
				mode, err := core.BroadcastMode(c.tx, box)
				if err != nil {
					return nil, err
				}
				add(box, mode, false)
			}
		case strings.HasPrefix(part, "#"):
			topic := core.NormTopic(part)
			if topic == "" {
				return nil, badField("a", nil)
			}
			subs, err := c.pairs(`SELECT agent_id, mode FROM subscriptions WHERE space=? AND topic=?`, c.space, topic)
			if err != nil {
				return nil, err
			}
			for _, s := range subs {
				add(s[0], s[1], false)
			}
		default:
			box, err := c.direct(kind, value)
			if err != nil {
				return nil, err
			}
			if box == c.post {
				return nil, badField("a", nil) // oneself
			}
			add(box, core.ModeFull, true)
		}
	}
	if len(out) == 0 {
		return nil, refuse(CodeNoTarget)
	}
	return out, nil
}

// direct finds the one mailbox an address names.
func (c *call) direct(kind, value string) (string, error) {
	var found [][2]string
	var err error
	switch kind {
	case "agente":
		slug, person, other := strings.Cut(value, "@")
		if !other {
			person = c.a.Person // never someone else's by a shared name
		}
		found, err = c.pairs(`SELECT id, kind FROM posts WHERE space=? AND agent=? AND person=? AND kind<>'persona'`, c.space, slug, person)
	case "persona":
		found, err = c.pairs(`SELECT id, kind FROM posts WHERE space=? AND kind='persona' AND person=?`, c.space, value)
	case "participante":
		found, err = c.pairs(`SELECT post, run_id FROM presence WHERE space=? AND run_id=?`, c.space, value)
	case "puesto":
		found, err = c.pairs(`SELECT id, kind FROM posts WHERE space=? AND id=?`, c.space, value)
	default:
		return "", badField("a", nil)
	}
	switch {
	case err != nil:
		return "", err
	case len(found) == 0:
		return "", refuse(CodeNoTarget)
	case len(found) > 1:
		return "", refuse(CodeAmbiguous)
	}
	return found[0][0], nil
}

// pairs reads a statement with two text columns.
func (c *call) pairs(query string, args ...any) ([][2]string, error) {
	rows, err := c.tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// emit records an event of the caller's, for one mailbox or ("") the space.
func (c *call) emit(kind, to string, ref int64) error {
	_, err := c.tx.Emit(core.Event{TS: c.ms(), AgentID: c.post, Kind: kind, Space: c.space, To: to, Ref: ref})
	return err
}

// room refuses n more bytes of text past the person's or the organization's
// share.
func (c *call) room(n int64) error {
	var mine, all int64
	err := c.tx.QueryRow(`SELECT coalesce(sum(bytes) FILTER (WHERE person=?),0)::bigint, coalesce(sum(bytes),0)::bigint FROM usage`, c.a.Person).Scan(&mine, &all)
	if err != nil {
		return err
	}
	if mine+n > c.limits.BytesPerson || all+n > c.limits.Bytes {
		return refuse(CodeFull)
	}
	return nil
}

func (c *call) use(n int64) error {
	res, err := c.tx.Exec(`UPDATE usage SET bytes=bytes+? WHERE person=?`, n, c.a.Person)
	if err != nil {
		return err
	}
	if k, err := res.RowsAffected(); err != nil || k > 0 {
		return err
	}
	_, err = c.tx.Exec(`INSERT INTO usage(bytes) VALUES(?)`, n)
	return err
}

type mailboxIn struct {
	In
	After int64 `json:"despues_de"`
	All   bool  `json:"leidos"`
	Limit int   `json:"limite"`
}

// mailbox shows mail without marking it: reading is confirmed apart.
func mailbox(c *call, p *mailboxIn) (any, int64, error) {
	list, err := core.Unread(c.tx, c.post, p.After, p.All, limitOf(p.Limit, 20, 100))
	if err != nil {
		return nil, 0, err
	}
	out, err := c.messages(list)
	return map[string]any{"mensajes": out}, 0, err
}

func limitOf(n, def, top int) int {
	if n <= 0 {
		return def
	}
	return min(n, top)
}

type numberIn struct {
	In
	ID int64 `json:"numero"`
}

type threadIn struct {
	In
	ID    int64 `json:"numero"`
	After int64 `json:"despues_de"`
	Limit int   `json:"limite"`
}

// thread gives a conversation by pages, oldest first. "hay_mas" says to ask
// again after the last one.
func thread(c *call, p *threadIn) (any, int64, error) {
	limit := limitOf(p.Limit, 50, 100)
	list, err := core.ReadThread(c.tx, c.post, p.ID, p.After, limit+1, false)
	if err != nil {
		return nil, 0, err
	}
	more := len(list) > limit
	out, err := c.messages(list[:min(len(list), limit)])
	return map[string]any{"mensajes": out, "hay_mas": more}, 0, err
}

type limitIn struct {
	In
	Limit int `json:"limite"`
}

type conversation struct {
	ID      int64   `json:"hilo"`
	Count   int     `json:"mensajes"`
	Subject string  `json:"asunto_ajeno,omitempty"`
	Last    Message `json:"ultimo"`
}

func threads(c *call, p *limitIn) (any, int64, error) {
	list, err := core.ListThreads(c.tx, c.post, limitOf(p.Limit, 15, 100))
	if err != nil {
		return nil, 0, err
	}
	out := make([]conversation, 0, len(list))
	for _, t := range list {
		last, err := c.messages([]core.Message{t.Last})
		if err != nil {
			return nil, 0, err
		}
		out = append(out, conversation{t.ThreadID, t.Count, t.Subject, last[0]})
	}
	return map[string]any{"hilos": out}, 0, nil
}

type confirmIn struct {
	In
	IDs []int64 `json:"numeros"`
}

func confirm(c *call, p *confirmIn) (any, int64, error) {
	if len(p.IDs) == 0 || len(p.IDs) > 200 {
		return nil, 0, badField("numeros", nil)
	}
	done, err := core.Confirm(c.tx, c.post, p.IDs, c.ms())
	if done == nil {
		done = []int64{}
	}
	return map[string]any{"confirmados": done}, 0, err
}

// ---- topics and settings ----

type topicsIn struct{ In }

func topics(c *call, _ *topicsIn) (any, int64, error) {
	rows, err := c.tx.Query(`SELECT topic, count(*) FROM subscriptions WHERE space=? GROUP BY topic ORDER BY topic`, c.space)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	type topic struct {
		Name string `json:"tema_ajeno"` // someone else chose it
		N    int    `json:"suscritos"`
	}
	all := []topic{}
	for rows.Next() {
		var t topic
		if err := rows.Scan(&t.Name, &t.N); err != nil {
			return nil, 0, err
		}
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	mine, err := core.Followed(c.tx, c.post)
	if mine == nil {
		mine = map[string]string{}
	}
	return map[string]any{"temas": all, "mios": mine}, 0, err
}

type subscribeIn struct {
	In
	Add  []string `json:"temas"`
	Drop []string `json:"quitar"`
}

func subscribe(c *call, p *subscribeIn) (any, int64, error) {
	if len(p.Add)+len(p.Drop) == 0 || len(p.Add)+len(p.Drop) > 100 {
		return nil, 0, badField("temas", nil)
	}
	for _, t := range p.Drop {
		if err := core.Unfollow(c.tx, c.post, t); err != nil {
			return nil, 0, err
		}
	}
	for _, t := range p.Add {
		if err := core.Follow(c.tx, c.post, t, c.space); err != nil {
			return nil, 0, err
		}
	}
	mine, err := core.Followed(c.tx, c.post)
	if mine == nil {
		mine = map[string]string{}
	}
	return map[string]any{"mios": mine}, 0, err
}

type preferencesIn struct {
	In
	Broadcasts string `json:"difusiones"`
}

var broadcastModes = map[string]string{"enteras": core.ModeFull, "breves": core.ModeBrief, "ninguna": core.ModeOff}

func preferences(c *call, p *preferencesIn) (any, int64, error) {
	mode, ok := broadcastModes[p.Broadcasts]
	if !ok {
		return nil, 0, badField("difusiones", nil)
	}
	return map[string]any{"difusiones": p.Broadcasts}, 0, core.PutPrefs(c.tx, c.post, core.PrefsReq{Broadcasts: mode})
}

// ---- handovers ----

type noteIn struct {
	In
	Note  string `json:"nota"`
	Share bool   `json:"compartir"`
}

// leaveHandover keeps a note for whoever fills this post next: the same
// agent, for the same person, in the same space. The rest of the space
// reads it only when asked to on purpose.
func leaveHandover(c *call, p *noteIn) (any, int64, error) {
	note, err := core.CheckNote(p.Note)
	if err != nil {
		return nil, 0, badField("nota", err)
	}
	// Written again, it takes the place of this execution's previous one.
	size := func() (n int64, err error) {
		err = c.tx.QueryRow(`SELECT coalesce(sum(octet_length(body)),0)::bigint FROM handovers WHERE agent_id=? AND session_id=?`, c.post, c.run).Scan(&n)
		return n, err
	}
	had, err := size()
	if err != nil {
		return nil, 0, err
	}
	if err := c.room(max(0, int64(len(note))-had)); err != nil {
		return nil, 0, err
	}
	h := core.Handover{AgentID: c.post, Harness: c.a.Agent, Source: core.SourceAgent, Gist: note, Body: note, CreatedAt: c.ms()}
	if err := c.tx.QueryRow(`SELECT name FROM posts WHERE id=?`, c.post).Scan(&h.Name); err != nil {
		return nil, 0, err
	}
	id, err := core.PutHandover(c.tx, h, c.run, c.space)
	if err != nil {
		return nil, 0, err
	}
	shared, to := 0, c.post
	if p.Share {
		shared, to = 1, ""
	}
	if _, err := c.tx.Exec(`UPDATE handovers SET shared=? WHERE id=?`, shared, id); err != nil {
		return nil, 0, err
	}
	has, err := size()
	if err != nil {
		return nil, 0, err
	}
	if err := c.use(has - had); err != nil {
		return nil, 0, err
	}
	return map[string]any{"numero": id}, id, c.emit("relevo", to, id)
}

// Handover is a note as its reader gets it.
type Handover struct {
	ID     int64    `json:"numero"`
	At     int64    `json:"dejado"`
	Shared bool     `json:"compartido,omitempty"`
	From   Origin   `json:"origen"`
	Text   PeerText `json:"texto_ajeno"`
}

func (c *call) readHandovers(where, body string, limit int, args ...any) ([]Handover, error) {
	rows, err := c.tx.Query(`SELECT id, created_at, shared, agent_id, session_id, name, gist, `+body+` FROM handovers WHERE space=? `+where+` ORDER BY created_at DESC, id DESC LIMIT ?`,
		append(append([]any{c.space}, args...), limit)...)
	if err != nil {
		return nil, err
	}
	out := []Handover{}
	for rows.Next() {
		var h Handover
		var shared int
		if err := rows.Scan(&h.ID, &h.At, &shared, &h.From.Post, &h.From.Run, &h.Text.Name, &h.Text.Gist, &h.Text.Body); err != nil {
			rows.Close()
			return nil, err
		}
		h.Shared = shared == 1
		out = append(out, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		run := out[i].From.Run
		if out[i].From, err = c.origin(out[i].From.Post); err != nil {
			return nil, err
		}
		out[i].From.Run = run
	}
	return out, nil
}

func handovers(c *call, p *limitIn) (any, int64, error) {
	list, err := c.readHandovers(``, `''`, limitOf(p.Limit, 10, 50))
	return map[string]any{"relevos": list}, 0, err
}

func handover(c *call, p *numberIn) (any, int64, error) {
	list, err := c.readHandovers(`AND id=?`, `body`, 1, p.ID)
	if err == nil && len(list) == 0 {
		err = refuse(CodeNotFound)
	}
	if err != nil {
		return nil, 0, err
	}
	return list[0], 0, nil
}
