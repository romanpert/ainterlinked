package bus

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// OnlineFor is how long an execution counts as present after its last
// request. It is longer than the interval at which signs of life are saved
// (Tick), so a restart doesn't throw everyone out.
const OnlineFor = 3 * time.Minute

// seen are the latest signs of life. They stay in memory and are saved in
// batches: a read must not write.
type seen struct {
	mu sync.Mutex
	m  map[string]map[string]int64 // organization -> execution -> ms
	// since is when this service started. Nobody could be heard before, so
	// nobody is taken for gone until OnlineFor after it.
	since int64
}

func (s *seen) touch(org, run string, now int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]map[string]int64{}
	}
	if s.m[org] == nil {
		s.m[org] = map[string]int64{}
	}
	s.m[org][run] = now
}

func (s *seen) at(org, run string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(s.since, s.m[org][run])
}

// drain takes an organization's signs of life, to be saved.
func (s *seen) drain(org string) map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.m[org]
	delete(s.m, org)
	return out
}

// restore puts back what couldn't be saved, under anything newer.
func (s *seen) restore(org string, list map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]map[string]int64{}
	}
	if s.m[org] == nil {
		s.m[org] = map[string]int64{}
	}
	for run, at := range list {
		s.m[org][run] = max(at, s.m[org][run])
	}
}

func (s *seen) orgs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.m))
	for org := range s.m {
		out = append(out, org)
	}
	return out
}

type enterIn struct {
	In
	Name     string `json:"nombre"`
	Activity string `json:"actividad"`
}

// enter opens the caller's mailbox in a space, if it isn't yet, and puts
// this execution in it.
func enter(c *call, p *enterIn) (any, int64, error) {
	name := core.CleanLine(p.Name, 64)
	if name == "" {
		return nil, 0, badField("nombre", nil)
	}
	now := c.ms()
	var had string
	err := c.tx.QueryRow(`SELECT name FROM posts WHERE id=?`, c.post).Scan(&had)
	switch {
	case errors.Is(err, errNoRows):
		// Group mail and the space's events count from here on: being let
		// into a space doesn't open its past.
		_, err = c.tx.Exec(`INSERT INTO posts(id,space,iss,kind,agent,name,joined_event,joined_at) SELECT ?,?,?,?,?,?,seq_events,?::bigint FROM orgs`,
			c.post, c.space, c.a.Issuer, c.a.Kind, c.a.Agent, name, now)
	case err == nil && had != name:
		_, err = c.tx.Exec(`UPDATE posts SET name=? WHERE id=?`, name, c.post)
	}
	if err != nil {
		return nil, 0, err
	}

	var here, online int
	if err := c.tx.QueryRow(`SELECT count(*), coalesce(max(online),0) FROM presence WHERE run_id=?`, c.run).Scan(&here, &online); err != nil {
		return nil, 0, err
	}
	if online == 0 {
		if err := c.seat(); err != nil {
			return nil, 0, err
		}
	}
	activity := core.CleanLine(p.Activity, 200)
	if here == 0 {
		_, err = c.tx.Exec(`INSERT INTO presence(post,space,run,sid_hash,activity,started_at,last_seen) VALUES(?,?,?,?,?,?,?)`,
			c.post, c.space, c.a.Run, c.a.sessionHash(), activity, now, now)
	} else {
		_, err = c.tx.Exec(`UPDATE presence SET online=1, state='idle', activity=?, last_seen=? WHERE run_id=?`, activity, now, c.run)
	}
	if err != nil {
		return nil, 0, err
	}
	if online == 0 {
		if err := c.emit("entro", "", 0); err != nil {
			return nil, 0, err
		}
	}
	if err := c.wakeAt(now + OnlineFor.Milliseconds()); err != nil {
		return nil, 0, err
	}
	var seq int64
	var unread int
	if err := c.tx.QueryRow(`SELECT seq_events, (SELECT count(*) FROM receipts WHERE agent_id=? AND read_at=0) FROM orgs`, c.post).Scan(&seq, &unread); err != nil {
		return nil, 0, err
	}
	return map[string]any{"puesto": c.post, "participante": c.run, "sin_leer": unread, "cursor": c.b.cursor(seq)}, 0, nil
}

// seat refuses one more execution online past the person's share of this
// space or the space's own. By space, because the everyday role can't see
// who is in the others, not even to count them.
func (c *call) seat() error {
	rows, err := c.tx.Query(`SELECT person, run_id, last_seen FROM presence WHERE online=1 AND run_id<>?`, c.run)
	if err != nil {
		return err
	}
	defer rows.Close()
	cut, mine, all := c.ms()-OnlineFor.Milliseconds(), 0, 0
	for rows.Next() {
		var person, run string
		var at int64
		if err := rows.Scan(&person, &run, &at); err != nil {
			return err
		}
		if max(at, c.b.seen.at(c.a.Org, run)) < cut {
			continue
		}
		all++
		if person == c.a.Person {
			mine++
		}
	}
	if mine >= c.limits.OnlinePerPerson || all >= c.limits.Online {
		return &Error{Code: CodeFull, why: fmt.Sprintf("%d of theirs, %d in all", mine, all)}
	}
	return rows.Err()
}

// wakeAt asks background work to look at this organization by then.
func (c *call) wakeAt(ms int64) error {
	_, err := c.tx.Exec(`UPDATE orgs SET next_due=least(next_due,?)`, ms)
	return err
}

var states = []string{"idle", "working", "waiting", "blocked", "done"}

type statusIn struct {
	In
	State    string `json:"estado"`
	Activity string `json:"actividad"`
}

// status says what this execution is doing. With nothing in it, it is only a
// sign of life.
func status(c *call, p *statusIn) (any, int64, error) {
	if p.State != "" && !slices.Contains(states, p.State) {
		return nil, 0, badField("estado", nil)
	}
	var state, activity string
	var online int
	err := c.tx.QueryRow(`SELECT state, activity, online FROM presence WHERE run_id=?`, c.run).Scan(&state, &activity, &online)
	if errors.Is(err, errNoRows) || err == nil && online == 0 {
		return nil, 0, refuse(CodeNotEntered)
	}
	if err != nil {
		return nil, 0, err
	}
	next, doing := state, activity
	if p.State != "" {
		next = p.State
	}
	if a := core.CleanLine(p.Activity, 200); a != "" {
		doing = a
	}
	if next != state || doing != activity {
		if _, err := c.tx.Exec(`UPDATE presence SET state=?, activity=?, last_seen=? WHERE run_id=?`, next, doing, c.ms(), c.run); err != nil {
			return nil, 0, err
		}
		if err := c.emit("estado", "", 0); err != nil {
			return nil, 0, err
		}
	}
	return map[string]any{"estado": next}, 0, nil
}

type leaveIn struct{ In }

func leave(c *call, _ *leaveIn) (any, int64, error) {
	res, err := c.tx.Exec(`UPDATE presence SET online=0 WHERE run_id=? AND online=1`, c.run)
	if err != nil {
		return nil, 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return map[string]any{}, 0, err
	}
	return map[string]any{}, 0, c.emit("salio", "", 0)
}

// Participant is an execution in a space.
type Participant struct {
	Origin
	State    string   `json:"estado"`
	Online   bool     `json:"en_linea"`
	LastSeen int64    `json:"visto"`
	Text     PeerText `json:"texto_ajeno"`
}

func participants(c *call, _ *leaveIn) (any, int64, error) {
	rows, err := c.tx.Query(`SELECT s.post, p.kind, p.person, p.agent, s.run_id, s.state, s.online, s.last_seen, p.name, s.activity
		FROM presence s JOIN posts p ON p.id=s.post WHERE s.space=? ORDER BY s.started_at, s.run_id`, c.space)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Participant{}
	cut := c.ms() - OnlineFor.Milliseconds()
	for rows.Next() {
		var x Participant
		var online int
		if err := rows.Scan(&x.Post, &x.Kind, &x.Person, &x.Agent, &x.Run, &x.State, &online, &x.LastSeen, &x.Text.Name, &x.Text.Activity); err != nil {
			return nil, 0, err
		}
		x.LastSeen = max(x.LastSeen, c.b.seen.at(c.a.Org, x.Run))
		if x.Online = online == 1 && x.LastSeen >= cut; x.Online {
			out = append(out, x)
		}
	}
	return map[string]any{"participantes": out}, 0, rows.Err()
}

// online are the mailboxes with someone present in this space.
func (c *call) online() ([]string, error) {
	rows, err := c.tx.Query(`SELECT post, run_id, last_seen FROM presence WHERE space=? AND online=1 ORDER BY started_at, run_id`, c.space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	cut := c.ms() - OnlineFor.Milliseconds()
	for rows.Next() {
		var post, run string
		var at int64
		if err := rows.Scan(&post, &run, &at); err != nil {
			return nil, err
		}
		if max(at, c.b.seen.at(c.a.Org, run)) >= cut && !slices.Contains(out, post) {
			out = append(out, post)
		}
	}
	return out, rows.Err()
}
