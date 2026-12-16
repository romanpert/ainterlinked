// Package server is the bus for many organizations as a service: HTTP in
// front of package bus. Only whoever hosts it should reach it, over a
// private network; people and agents go through the host, which signs who
// they are.
package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/romanpert/ainterlinked/bus"
)

// Config is the configuration file: no secrets in it, only public keys.
type Config struct {
	// Audience names this service and its environment ("ainterlinked:dev").
	// A pass for another one isn't good here.
	Audience string `json:"audiencia"`
	// Listen is where it answers. It has no TLS of its own.
	Listen string `json:"escucha"`
	Keys   []Key  `json:"claves"`
	// State is a file outside the database, on a volume of its own and with
	// its own copy: what was erased, and how far each organization had got.
	State string `json:"estado"`
	// CopiesDays is how long copies of the database are kept, to say in the
	// receipt of an erasure until when they hold what was erased.
	CopiesDays int `json:"copias_dias"`
	// Conns are the everyday connections to Postgres (0 = 17).
	Conns int `json:"conexiones"`
}

// Key is a public key and the most its passes may say.
type Key struct {
	Issuer string   `json:"iss"`
	ID     string   `json:"kid"`
	Public string   `json:"publica"` // 32 bytes, base64url
	Orgs   []string `json:"organizaciones"`
	Caps   []string `json:"permisos"`
	Admin  bool     `json:"administracion"`
}

// Environment variables with the connection strings. Each can be given as
// <name>_FILE instead, the path of a file that holds it.
const (
	EnvConfig = "AINTERLINKED_CONFIG"
	EnvApp    = "AINTERLINKED_PG_APP"
	EnvAdmin  = "AINTERLINKED_PG_ADMIN"
	// EnvOwner is for migrar and restaurado. servir refuses to start with it.
	EnvOwner = "AINTERLINKED_PG_OWNER"
)

// ReadConfig reads and checks a configuration file.
func ReadConfig(path string) (Config, error) {
	c := Config{Listen: "127.0.0.1:7718"}
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields() // a misspelled setting must not pass for a default
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	var missing []string
	if c.Audience == "" {
		missing = append(missing, "audiencia")
	}
	if c.State == "" {
		missing = append(missing, "estado")
	}
	if len(c.Keys) == 0 {
		missing = append(missing, "claves")
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("%s: missing %s", path, strings.Join(missing, ", "))
	}
	if c.CopiesDays < 0 || c.Conns < 0 {
		return c, fmt.Errorf("%s: copias_dias and conexiones can't be negative", path)
	}
	return c, nil
}

func (c Config) keyring(now func() time.Time) (*bus.Keyring, error) {
	keys := make([]bus.Key, 0, len(c.Keys))
	for _, k := range c.Keys {
		pub, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.Public, "="))
		if err != nil {
			return nil, fmt.Errorf("key %q of %q: %w", k.ID, k.Issuer, err)
		}
		keys = append(keys, bus.Key{Issuer: k.Issuer, ID: k.ID, Public: ed25519.PublicKey(pub), Orgs: k.Orgs, Caps: k.Caps, Admin: k.Admin})
	}
	return bus.NewKeyring(c.Audience, keys, now)
}

// Secret reads a connection string from its variable or from the file the
// variable <name>_FILE points at.
func Secret(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	if path := os.Getenv(name + "_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if v := strings.TrimSpace(string(raw)); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("%s is empty", path)
	}
	return "", errors.New(name + " (or " + name + "_FILE) is needed")
}
