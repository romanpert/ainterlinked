package bus

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Who calls is said by whoever hosts the service, in a short signed pass on
// each request. The service holds public keys only: it can check a pass and
// not make one. Nothing in the body of a request says who anyone is.

// Kinds of caller.
const (
	Person         = "persona"
	Agent          = "agente"
	ExternalClient = "cliente_externo"
)

// Permissions of an everyday pass. An administration pass has the name of
// the one operation it is for.
const (
	CapRead = "leer"
	CapAct  = "actuar"
)

// How long a pass may live, and how far clocks may disagree.
const (
	MaxPassLife      = 5 * time.Minute
	MaxAdminPassLife = time.Minute
	clockSkew        = 5 * time.Second
	maxPassBytes     = 8 << 10
	maxPassSpaces    = 50
)

// Actor is a verified caller. Only Keyring.Verify makes one out of a pass;
// a Go program that embeds the bus fills it in from its own sign-in.
type Actor struct {
	Issuer, Org, Kind string
	// Person is whose account it is: for an agent, the person it works for.
	// An agent acting for someone is not that someone.
	Person string
	// Agent is the agent's slug ("director", "claude-code").
	Agent string
	// Run and Session tell two executions of one agent apart.
	Run, Session string
	Spaces, Caps []string
	IssuedAt     time.Time
	Expires      time.Time
	ID           string
	// Digest, on an administration pass, is the SHA-256 of the only body it
	// is good for.
	Digest string
	Admin  bool
}

// claims is a pass on the wire.
type claims struct {
	Iss    string   `json:"iss"`
	Aud    string   `json:"aud"`
	Org    string   `json:"org"`
	Kind   string   `json:"kind"`
	Sub    string   `json:"sub"`
	Agent  string   `json:"agent,omitempty"`
	Run    string   `json:"run,omitempty"`
	Sid    string   `json:"sid,omitempty"`
	Spaces []string `json:"spaces,omitempty"`
	Caps   []string `json:"caps"`
	Iat    int64    `json:"iat"`
	Exp    int64    `json:"exp"`
	Jti    string   `json:"jti"`
	Digest string   `json:"digest,omitempty"`
}

// Key is one public key of an issuer and the most its passes may say.
type Key struct {
	Issuer string
	ID     string // kid
	Public ed25519.PublicKey
	// Orgs it may speak for; "*" is any.
	Orgs []string
	// Caps it may give out. An administration key names operations and
	// signs nothing else.
	Caps  []string
	Admin bool
}

// Keyring checks passes.
type Keyring struct {
	audience string
	keys     map[[2]string]Key
	now      func() time.Time
}

// NewKeyring accepts passes for audience (the service and its environment)
// signed with one of keys.
func NewKeyring(audience string, keys []Key, now func() time.Time) (*Keyring, error) {
	if audience == "" {
		return nil, fmt.Errorf("an audience is needed: a pass for one environment must not work in another")
	}
	if now == nil {
		now = time.Now
	}
	k := &Keyring{audience: audience, keys: map[[2]string]Key{}, now: now}
	for _, key := range keys {
		id := [2]string{key.Issuer, key.ID}
		if key.Issuer == "" || key.ID == "" || len(key.Public) != ed25519.PublicKeySize || len(key.Orgs) == 0 || len(key.Caps) == 0 {
			return nil, fmt.Errorf("key %q of %q: issuer, id, an Ed25519 public key, orgs and caps are needed", key.ID, key.Issuer)
		}
		if _, dup := k.keys[id]; dup {
			return nil, fmt.Errorf("key %q of %q is there twice", key.ID, key.Issuer)
		}
		for _, c := range key.Caps {
			if key.Admin != isAdminMethod(c) || !key.Admin && c != CapRead && c != CapAct {
				return nil, fmt.Errorf("key %q of %q can't give out %q", key.ID, key.Issuer, c)
			}
		}
		for _, other := range k.keys {
			if other.Admin != key.Admin && other.Public.Equal(key.Public) {
				return nil, fmt.Errorf("key %q of %q is also used for everyday passes or for administration: they must be two keys", key.ID, key.Issuer)
			}
			// Limits, revocations, erasures and addresses go by person. Two
			// issuers could call two people the same.
			if !other.Admin && !key.Admin && other.Issuer != key.Issuer && overlap(other.Orgs, key.Orgs) {
				return nil, fmt.Errorf("%q and %q speak for the same organization: only one may say who its people are", other.Issuer, key.Issuer)
			}
		}
		k.keys[id] = key
	}
	return k, nil
}

func overlap(a, b []string) bool {
	return slices.Contains(a, "*") || slices.Contains(b, "*") || slices.ContainsFunc(a, func(o string) bool { return slices.Contains(b, o) })
}

// "@" is for the service's own organizations.
var validRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/+-]{0,127}$`)

func badPass(format string, a ...any) error {
	return &Error{Code: CodeBadPass, why: fmt.Sprintf(format, a...)}
}

// Verify returns the caller a pass describes. What is wrong with a pass is
// for the service's log; the caller only hears that it isn't valid.
func (k *Keyring) Verify(pass string) (Actor, error) {
	if len(pass) > maxPassBytes {
		return Actor{}, badPass("too long")
	}
	parts := strings.Split(pass, ".")
	if len(parts) != 3 {
		return Actor{}, badPass("not a signed pass")
	}
	var raw [3][]byte
	for i, p := range parts {
		b, err := base64.RawURLEncoding.Strict().DecodeString(p)
		if err != nil {
			return Actor{}, badPass("part %d: %v", i+1, err)
		}
		raw[i] = b
	}
	// The header only picks the key. What it says about the algorithm is
	// ignored: it is always Ed25519.
	var head struct {
		Kid string `json:"kid"`
	}
	var c claims
	if err := json.Unmarshal(raw[0], &head); err != nil {
		return Actor{}, badPass("header: %v", err)
	}
	if err := strictJSON(raw[1], &c); err != nil {
		return Actor{}, badPass("claims: %v", err)
	}
	key, ok := k.keys[[2]string{c.Iss, head.Kid}]
	if !ok {
		return Actor{}, badPass("unknown key %q of %q", head.Kid, c.Iss)
	}
	if !ed25519.Verify(key.Public, []byte(parts[0]+"."+parts[1]), raw[2]) {
		return Actor{}, badPass("wrong signature")
	}

	// From here on the issuer said it; whether it may is the key's.
	if c.Aud != k.audience {
		return Actor{}, badPass("for %q, not for %q", c.Aud, k.audience)
	}
	now, iat, exp := k.now(), time.Unix(c.Iat, 0), time.Unix(c.Exp, 0)
	life := MaxPassLife
	if key.Admin {
		life = MaxAdminPassLife
	}
	switch {
	case iat.After(now.Add(clockSkew)):
		return Actor{}, badPass("signed in the future")
	case exp.Sub(iat) > life || !exp.After(iat):
		return Actor{}, badPass("lives %v, at most %v", exp.Sub(iat), life)
	case !now.Before(exp):
		return Actor{}, &Error{Code: CodeExpired}
	}
	if !slices.Contains(key.Orgs, "*") && !slices.Contains(key.Orgs, c.Org) {
		return Actor{}, badPass("%q can't speak for %q", c.Iss, c.Org)
	}
	// Which field, and not what it says: a person badly translated by the
	// issuer may be an e-mail address, and this goes to the log.
	for _, f := range [][2]string{{"org", c.Org}, {"sub", c.Sub}, {"jti", c.Jti}} {
		if !validRef.MatchString(f[1]) {
			return Actor{}, badPass("%s isn't a valid identifier", f[0])
		}
	}
	if len(c.Caps) == 0 {
		return Actor{}, badPass("no permissions")
	}
	for _, p := range c.Caps {
		if !slices.Contains(key.Caps, p) {
			return Actor{}, badPass("%q can't give out %q", c.Iss, p)
		}
	}
	a := Actor{Issuer: c.Iss, Org: c.Org, Kind: c.Kind, Person: c.Sub, Agent: c.Agent, Run: c.Run, Session: c.Sid,
		Spaces: c.Spaces, Caps: c.Caps, IssuedAt: iat, Expires: exp, ID: c.Jti, Digest: c.Digest, Admin: key.Admin}
	if err := a.check(); err != nil {
		return Actor{}, err
	}
	return a, nil
}

// check holds for every actor, from a pass or from a program.
func (a Actor) check() error {
	if a.Issuer == "" || !validRef.MatchString(a.Org) || !validRef.MatchString(a.Person) {
		return badPass("issuer, organization and person are needed")
	}
	if a.Agent != "" && (!validRef.MatchString(a.Agent) || strings.ContainsAny(a.Agent, "/+")) {
		return badPass("agent isn't a valid identifier")
	}
	if len(a.Run) > 200 || len(a.Session) > 500 {
		return badPass("run or session too long")
	}
	switch a.Kind {
	case Agent:
		if a.Agent == "" || a.Run == "" || a.Session == "" {
			return badPass("an agent needs agent, run and sid")
		}
	case ExternalClient:
		if a.Agent == "" || a.Session == "" {
			return badPass("an external client needs agent and sid")
		}
	case Person:
		if a.Agent != "" || a.Run != "" {
			return badPass("a person is not an agent")
		}
	default:
		return badPass("unknown kind")
	}
	if a.Admin {
		if len(a.Spaces) > 0 || len(a.Caps) != 1 || len(a.Digest) != sha256.Size*2 {
			return badPass("an administration pass is for one operation and one body")
		}
		return nil
	}
	if len(a.Spaces) == 0 || len(a.Spaces) > maxPassSpaces || a.Digest != "" {
		return badPass("1 to %d spaces", maxPassSpaces)
	}
	for _, s := range a.Spaces {
		if !validRef.MatchString(s) {
			return badPass("a space isn't a valid identifier")
		}
	}
	return nil
}

func (a Actor) may(c string) bool { return slices.Contains(a.Caps, c) }

// fingerprint is 128 bits over the canonical JSON of its parts, so no two
// lists of parts run together into the same text.
func fingerprint(parts ...string) string {
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// PostIn is the caller's mailbox in a space: who it is, not which execution.
// The kind counts: without it, Ana's Claude Code would open Ana's mailbox.
func (a Actor) PostIn(space string) string {
	return fingerprint("post", a.Issuer, a.Org, space, a.Kind, a.Person, a.Agent)
}

// RunIn is this execution in a space: presence and authorship.
func (a Actor) RunIn(space string) string {
	return fingerprint("run", a.Issuer, a.Org, space, a.Kind, a.Person, a.Agent, a.Run, a.Session)
}

// sessionHash is what is kept of a session's name, which may hold an e-mail
// address.
func (a Actor) sessionHash() string {
	if a.Session == "" {
		return ""
	}
	return SessionHash(a.Org, a.Session)
}

// SessionHash is how a session is named in revocations and in the audit
// trail.
func SessionHash(org, session string) string { return fingerprint("sid", org, session) }

// strictJSON refuses fields nobody reads and anything after the value.
func strictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("something after the JSON")
	}
	return nil
}
