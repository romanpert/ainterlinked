package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Delivery modes of a message for one recipient.
const (
	ModeFull  = "full"  // the whole body reaches the model
	ModeBrief = "brief" // one line (subject or the start of the body) + get_thread id
	ModeOff   = "off"   // not delivered at all (the human's urgent mail still is)
)

// Injection cadences: when hooks put unread mail into the model's context.
const (
	InjectEveryTool = "every_tool" // after tool calls, at prompts and at stop
	InjectTurn      = "turn"       // only when the user prompts and when the turn ends
	InjectManual    = "manual"     // never: the agent calls read_inbox itself
)

// DefaultBroadcasts is how group messages (project, branch, *, harness) reach
// an agent that hasn't chosen: one line each, so twenty-odd sessions in one
// repo don't fill each other's context with announcements.
const DefaultBroadcasts = ModeBrief

// BriefTTL is how long an unread brief stays worth showing, unless the user
// set Limits.BriefHours. An agent that
// comes back after hours isn't shown stale announcements; read_inbox all=true
// still has them.
const BriefTTL = 6 * time.Hour

// Prefs are an agent's own delivery settings. Zero values mean "hub/config
// default", so an agent only stores what it changed.
type Prefs struct {
	Broadcasts  string            `json:"broadcasts,omitempty"`   // full | brief | off
	Inject      string            `json:"inject,omitempty"`       // every_tool | turn | manual
	MaxMessages int               `json:"max_messages,omitempty"` // per injection
	MaxChars    int               `json:"max_chars,omitempty"`    // per injection
	InlineChars int               `json:"inline_chars,omitempty"` // longer bodies arrive as a gist and a pointer
	Topics      map[string]string `json:"topics,omitempty"`       // topic -> full | brief
}

// PrefsReq changes an agent's prefs. Empty fields are left unchanged.
type PrefsReq struct {
	Agent       string   `json:"agent"`
	Broadcasts  string   `json:"broadcasts,omitempty"`
	Inject      string   `json:"inject,omitempty"`
	MaxMessages int      `json:"max_messages,omitempty"`
	MaxChars    int      `json:"max_chars,omitempty"`
	InlineChars int      `json:"inline_chars,omitempty"`
	Subscribe   []string `json:"subscribe,omitempty"`   // topics; "name:brief" for one-line delivery
	Unsubscribe []string `json:"unsubscribe,omitempty"` // topics
	Reset       bool     `json:"reset,omitempty"`       // back to defaults (topics kept)
}

// Limits on what an agent may ask for, so a bad value can't flood a context
// or starve an agent of its mail.
const (
	maxPrefMessages = 50
	maxPrefChars    = 40000
	minInlineChars  = 200
	maxTopics       = 50
)

func validMode(m string, allowOff bool) bool {
	return m == ModeFull || m == ModeBrief || (allowOff && m == ModeOff)
}

func validInject(m string) bool {
	return m == InjectEveryTool || m == InjectTurn || m == InjectManual
}

// normTopic turns "#Reload", "reload" or " reload " into "reload".
func normTopic(t string) string {
	t = strings.TrimPrefix(strings.TrimSpace(t), "#")
	return sanitizeName(t)
}

// GetPrefs returns an agent's prefs (defaults left as zero values).
func (s *Store) GetPrefs(ctx context.Context, agent string) (Prefs, error) {
	return ReadPrefs(s.reading(ctx), agent)
}

// ReadPrefs returns a mailbox's settings and topics.
func ReadPrefs(q Querier, agent string) (Prefs, error) {
	var p Prefs
	err := q.QueryRow(`SELECT broadcasts,inject,max_messages,max_chars,inline_chars FROM prefs WHERE agent_id=?`, agent).
		Scan(&p.Broadcasts, &p.Inject, &p.MaxMessages, &p.MaxChars, &p.InlineChars)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	p.Topics, err = Followed(q, agent)
	return p, err
}

func checkPrefs(r PrefsReq) error {
	if r.Broadcasts != "" && !validMode(r.Broadcasts, true) {
		return errors.New("broadcasts must be full, brief or off")
	}
	if r.Inject != "" && !validInject(r.Inject) {
		return errors.New("inject must be every_tool, turn or manual")
	}
	if r.MaxMessages < 0 || r.MaxMessages > maxPrefMessages {
		return fmt.Errorf("max_messages must be 1-%d", maxPrefMessages)
	}
	if r.MaxChars < 0 || (r.MaxChars > 0 && r.MaxChars < 500) || r.MaxChars > maxPrefChars {
		return fmt.Errorf("max_chars must be 500-%d", maxPrefChars)
	}
	if r.InlineChars < 0 || (r.InlineChars > 0 && r.InlineChars < minInlineChars) || r.InlineChars > maxPrefChars {
		return fmt.Errorf("inline_chars must be %d-%d", minInlineChars, maxPrefChars)
	}
	return nil
}

// SetPrefs applies an agent's own delivery settings and returns the result.
func (s *Store) SetPrefs(ctx context.Context, r PrefsReq) (Prefs, error) {
	if err := checkPrefs(r); err != nil {
		return Prefs{}, err
	}
	me, err := s.Get(ctx, r.Agent)
	if err != nil {
		return Prefs{}, err
	}
	err = s.tx(ctx, func(tx Tx) error {
		if err := PutPrefs(tx, me.ID, r); err != nil {
			return err
		}
		for _, raw := range r.Unsubscribe {
			if err := Unfollow(tx, me.ID, raw); err != nil {
				return err
			}
		}
		for _, raw := range r.Subscribe {
			if err := Follow(tx, me.ID, raw, me.ProjectPath); err != nil {
				return fmt.Errorf("topic %q: %w", raw, err)
			}
		}
		return nil
	})
	if err != nil {
		return Prefs{}, err
	}
	return s.GetPrefs(ctx, me.ID)
}

// Topics lists the topics with subscribers in a project, with their counts,
// so an agent can see which channels exist before posting.
func (s *Store) Topics(ctx context.Context, projectPath string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.topic, count(*) FROM subscriptions s JOIN agents a ON a.id=s.agent_id
		WHERE a.online=1 AND a.project_path=? GROUP BY s.topic`, projectPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var t string
		var n int
		if err := rows.Scan(&t, &n); err != nil {
			return nil, err
		}
		out[t] = n
	}
	return out, rows.Err()
}

// SortedTopics renders a topic map deterministically ("a(2), b(1)").
func SortedTopics(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("#%s(%d)", k, m[k])
	}
	return strings.Join(parts, ", ")
}

// broadcastMode is how group mail reaches an agent.
func (s *Store) broadcastMode(ctx context.Context, agent string) string {
	m, err := BroadcastMode(s.reading(ctx), agent)
	if err != nil {
		return DefaultBroadcasts
	}
	return m
}

// stronger keeps the richer of two delivery modes.
func stronger(a, b string) string {
	rank := map[string]int{"": 0, ModeOff: 1, ModeBrief: 2, ModeFull: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}
