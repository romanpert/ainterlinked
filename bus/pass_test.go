package bus_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	"github.com/romanpert/ainterlinked/bus/bustest"
)

func keyring(t *testing.T, now func() time.Time) *bus.Keyring {
	t.Helper()
	k, err := bus.NewKeyring(bustest.Audience, []bus.Key{
		{Issuer: "core", ID: "1", Public: bustest.Public(bustest.Key("diaria")), Orgs: []string{"una"}, Caps: []string{bus.CapRead, bus.CapAct}},
		{Issuer: "lector", ID: "1", Public: bustest.Public(bustest.Key("lector")), Orgs: []string{"tercera", "@canario"}, Caps: []string{bus.CapRead}},
		{Issuer: "core", ID: "a", Public: bustest.Public(bustest.Key("administracion")), Orgs: []string{"*"}, Caps: []string{bus.OpErase}, Admin: true},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var fixed = time.Unix(1_800_000_000, 0)

func good() bustest.Claims {
	return bustest.Claims{"iss": "core", "aud": bustest.Audience, "org": "una", "kind": "agente", "sub": "ana", "agent": "director", "run": "r1", "sid": "s1",
		"spaces": []string{"asm:1"}, "caps": []string{"leer", "actuar"}, "iat": fixed.Unix(), "exp": fixed.Add(5 * time.Minute).Unix(), "jti": "j1"}
}

var head = bustest.Claims{"alg": "EdDSA", "kid": "1"}

func TestAGoodPassSaysWhoCalls(t *testing.T) {
	a, err := keyring(t, func() time.Time { return fixed }).Verify(bustest.Sign(bustest.Key("diaria"), head, good()))
	if err != nil {
		t.Fatal(err)
	}
	if a.Org != "una" || a.Person != "ana" || a.Agent != "director" || a.Kind != bus.Agent || a.Admin {
		t.Fatalf("got %+v", a)
	}
}

func TestPassesThatMustNotWork(t *testing.T) {
	everyday, admin := bustest.Key("diaria"), bustest.Key("administracion")
	with := func(changes bustest.Claims) bustest.Claims {
		c := good()
		for k, v := range changes {
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
		return c
	}
	sign := func(changes bustest.Claims) string { return bustest.Sign(everyday, head, with(changes)) }
	parts := strings.Split(sign(nil), ".")
	enc := base64.RawURLEncoding.EncodeToString

	// The classic ones: no algorithm, and the public key used as a password.
	none := enc([]byte(`{"alg":"none","kid":"1"}`)) + "." + parts[1] + "."
	hs := enc([]byte(`{"alg":"HS256","kid":"1"}`)) + "." + parts[1]
	mac := hmac.New(sha256.New, bustest.Public(everyday))
	mac.Write([]byte(hs))
	other, _ := json.Marshal(with(bustest.Claims{"org": "otra"}))

	at := func(d time.Duration) int64 { return fixed.Add(d).Unix() }
	for name, pass := range map[string]string{
		"empty": "", "not a pass": "a.b", "too long": strings.Repeat("a", 9000),
		"without algorithm":                  none,
		"signed with the public key":         hs + "." + enc(mac.Sum(nil)),
		"claims changed after signing":       parts[0] + "." + enc(other) + "." + parts[2],
		"signature with loose bits":          parts[0] + "." + parts[1] + "." + parts[2] + "=",
		"signed by someone else":             bustest.Sign(bustest.Key("intruso"), head, good()),
		"an unknown key":                     bustest.Sign(everyday, bustest.Claims{"kid": "2"}, good()),
		"another issuer's name":              sign(bustest.Claims{"iss": "lector"}),
		"for another environment":            sign(bustest.Claims{"aud": "ainterlinked:prod"}),
		"without audience":                   sign(bustest.Claims{"aud": nil}),
		"for an organization not its own":    sign(bustest.Claims{"org": "otra"}),
		"for the canary":                     bustest.Sign(bustest.Key("lector"), head, with(bustest.Claims{"iss": "lector", "org": "@canario", "caps": []string{"leer"}})),
		"more than its key may give":         bustest.Sign(bustest.Key("lector"), head, with(bustest.Claims{"iss": "lector", "org": "tercera"})),
		"a permission that doesn't exist":    sign(bustest.Claims{"caps": []string{"leer", "todo"}}),
		"an administration permission":       sign(bustest.Claims{"caps": []string{bus.OpErase}}),
		"without permissions":                sign(bustest.Claims{"caps": []string{}}),
		"expired":                            sign(bustest.Claims{"iat": at(-6 * time.Minute), "exp": at(-time.Minute)}),
		"expiring right now":                 sign(bustest.Claims{"iat": at(-5 * time.Minute), "exp": at(0)}),
		"too long a life":                    sign(bustest.Claims{"exp": at(6 * time.Minute)}),
		"signed in the future":               sign(bustest.Claims{"iat": at(time.Minute), "exp": at(2 * time.Minute)}),
		"ending before it starts":            sign(bustest.Claims{"iat": at(0), "exp": at(-time.Second)}),
		"an agent without its execution":     sign(bustest.Claims{"run": nil}),
		"an agent without its session":       sign(bustest.Claims{"sid": nil}),
		"an agent without a name":            sign(bustest.Claims{"agent": nil}),
		"a person who is an agent":           sign(bustest.Claims{"kind": "persona"}),
		"another kind":                       sign(bustest.Claims{"kind": "sistema"}),
		"without a person":                   sign(bustest.Claims{"sub": nil}),
		"without spaces":                     sign(bustest.Claims{"spaces": []string{}}),
		"a wildcard space":                   sign(bustest.Claims{"spaces": []string{"*"}}),
		"a claim nobody reads":               sign(bustest.Claims{"admin": true}),
		"an everyday key as administrator":   bustest.Sign(everyday, bustest.Claims{"kid": "a"}, good()),
		"an administration key for everyday": bustest.Sign(admin, bustest.Claims{"kid": "a"}, good()),
		"administration without a body": bustest.Sign(admin, bustest.Claims{"kid": "a"},
			bustest.Claims{"iss": "core", "aud": bustest.Audience, "org": "una", "kind": "persona", "sub": "admin", "caps": []string{bus.OpErase}, "iat": at(0), "exp": at(time.Minute), "jti": "x"}),
		"administration for five minutes": bustest.Sign(admin, bustest.Claims{"kid": "a"},
			bustest.Claims{"iss": "core", "aud": bustest.Audience, "org": "una", "kind": "persona", "sub": "admin", "caps": []string{bus.OpErase}, "iat": at(0), "exp": at(5 * time.Minute), "jti": "x", "digest": strings.Repeat("0", 64)}),
	} {
		a, err := keyring(t, func() time.Time { return fixed }).Verify(pass)
		var e *bus.Error
		if err == nil {
			t.Errorf("%s: it works as %+v", name, a)
		} else if !errors.As(err, &e) || e.Code != bus.CodeBadPass && e.Code != bus.CodeExpired {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// Why a pass was refused goes to the log, where no erasure reaches.
func TestARefusedPassDoesntTakeTheNameToTheLog(t *testing.T) {
	for field, v := range map[string]any{"sub": "ana@correo.es", "agent": "ana@correo.es", "kind": "ana@correo.es", "spaces": []string{"ana@correo.es"}, "jti": "ana@correo.es"} {
		c := good()
		c[field] = v
		_, err := keyring(t, func() time.Time { return fixed }).Verify(bustest.Sign(bustest.Key("diaria"), head, c))
		if err == nil || strings.Contains(err.Error(), "correo") {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestMailboxesOfDifferentPeopleAreDifferent(t *testing.T) {
	base := bus.Actor{Issuer: "core", Org: "una", Kind: bus.ExternalClient, Person: "ana", Agent: "claude-code", Run: "r", Session: "s"}
	with := func(f func(a *bus.Actor)) string { a := base; f(&a); return a.PostIn("asm:1") }
	post := base.PostIn("asm:1")
	for what, other := range map[string]string{
		"another issuer":       with(func(a *bus.Actor) { a.Issuer = "otro" }),
		"another organization": with(func(a *bus.Actor) { a.Org = "otra" }),
		"another person":       with(func(a *bus.Actor) { a.Person = "bea" }),
		"another agent":        with(func(a *bus.Actor) { a.Agent = "codex" }),
		"the person herself":   with(func(a *bus.Actor) { a.Kind, a.Agent = bus.Person, "" }),
		"another space":        base.PostIn("asm:2"),
		"names run together":   with(func(a *bus.Actor) { a.Person, a.Agent = "anacl", "aude-code" }),
	} {
		if other == post {
			t.Errorf("%s has the same mailbox", what)
		}
	}
	if with(func(a *bus.Actor) { a.Run, a.Session = "r2", "s2" }) != post {
		t.Error("the next execution of the same agent must find its mail")
	}
	again := base
	again.Run = "r2"
	if base.RunIn("asm:1") == again.RunIn("asm:1") {
		t.Error("two executions are two authors")
	}
}

func TestKeysThatMustNotBeAccepted(t *testing.T) {
	pub := bustest.Public(bustest.Key("x"))
	for name, k := range map[string]bus.Key{
		"everyday giving out erasures":   {Issuer: "a", ID: "1", Public: pub, Orgs: []string{"*"}, Caps: []string{bus.OpErase}},
		"administration of the everyday": {Issuer: "a", ID: "1", Public: pub, Orgs: []string{"*"}, Caps: []string{"leer"}, Admin: true},
		"without organizations":          {Issuer: "a", ID: "1", Public: pub, Caps: []string{"leer"}},
		"a short key":                    {Issuer: "a", ID: "1", Public: pub[:16], Orgs: []string{"*"}, Caps: []string{"leer"}},
	} {
		if _, err := bus.NewKeyring("x", []bus.Key{k}, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := bus.NewKeyring("x", []bus.Key{
		{Issuer: "a", ID: "1", Public: pub, Orgs: []string{"*"}, Caps: []string{"leer"}},
		{Issuer: "a", ID: "2", Public: pub, Orgs: []string{"*"}, Caps: []string{bus.OpErase}, Admin: true},
	}, nil); err == nil {
		t.Error("one key for everyday and for erasing: accepted")
	}
	two := func(a, b string) error {
		_, err := bus.NewKeyring("x", []bus.Key{
			{Issuer: "a", ID: "1", Public: pub, Orgs: []string{a}, Caps: []string{"leer"}},
			{Issuer: "b", ID: "1", Public: bustest.Public(bustest.Key("y")), Orgs: []string{b}, Caps: []string{"leer"}},
		}, nil)
		return err
	}
	if two("una", "una") == nil || two("*", "una") == nil {
		t.Error("two issuers say who the people of one organization are: accepted")
	}
	if err := two("una", "otra"); err != nil {
		t.Errorf("two issuers, each with its own: %v", err)
	}
	if _, err := bus.NewKeyring("", nil, nil); err == nil {
		t.Error("without audience: accepted")
	}
}
