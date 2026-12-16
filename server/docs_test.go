package server

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/romanpert/ainterlinked/bus"
	"github.com/romanpert/ainterlinked/bus/bustest"
)

// The configuration in docs/servicio.md is the one people copy: with the two
// public keys in it, it has to start the service, and to offer every
// operation there is.
func TestTheGuidesConfigurationIsGood(t *testing.T) {
	guide, err := os.ReadFile(filepath.Join("..", "docs", "servicio.md"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```json\r?\n(.*?)```").FindSubmatch(guide)
	if m == nil {
		t.Fatal("no configuration in the guide")
	}
	text := string(m[1])
	for hole, key := range map[string]string{"PEGA_AQUI_LA_PUBLICA_DIARIA": "diaria", "PEGA_AQUI_LA_PUBLICA_DE_ADMINISTRACION": "administracion"} {
		if strings.Count(text, hole) != 1 {
			t.Fatalf("%s isn't there once", hole)
		}
		text = strings.Replace(text, hole, base64.RawURLEncoding.EncodeToString(bustest.Public(bustest.Key(key))), 1)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.keyring(nil); err != nil {
		t.Fatal(err)
	}
	has, want := slices.Sorted(slices.Values(cfg.Keys[1].Caps)), slices.Sorted(slices.Values(bus.AdminMethods()))
	if !slices.Equal(has, want) {
		t.Errorf("the administration key offers\n%v, and there are\n%v", has, want)
	}
}
