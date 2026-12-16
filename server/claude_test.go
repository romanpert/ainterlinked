package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus/bustest"
	"github.com/romanpert/ainterlinked/store/postgres/pgtest"
)

// Real Claude Code sessions on the service, through the example MCP server:
// two windows of one person that have to find each other and talk, and the
// same person in another organization, who must see nobody. It spends model
// usage, so it only runs when asked:
//
//	AINTERLINKED_TEST_CLAUDE=haiku go test ./server -run TestClaudeCode -v
//
// Each session is one short prompt with its turns capped, and loads none of
// the user's own settings, hooks or MCP servers.
func TestClaudeCode(t *testing.T) {
	model := os.Getenv("AINTERLINKED_TEST_CLAUDE")
	if model == "" {
		t.Skip("AINTERLINKED_TEST_CLAUDE=<model> runs it, and spends model usage")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip(err)
	}
	db := pgtest.New(t, nil)
	url := binary(t, db)
	for _, org := range []string{"una", "otra"} {
		db.Org(t, org)
	}
	dir := t.TempDir()
	seed := filepath.Join(dir, "diaria.semilla")
	if err := os.WriteFile(seed, []byte(base64.RawURLEncoding.EncodeToString(bustest.Key("diaria").Seed())), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := filepath.Abs(filepath.Join("..", "clients", "python"))
	if err != nil {
		t.Fatal(err)
	}
	ask := func(org, label, prompt string) string {
		work := filepath.Join(dir, org+"-"+label)
		if err := os.Mkdir(work, 0o700); err != nil {
			t.Error(err)
			return ""
		}
		raw, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"bus": map[string]any{
			"type": "stdio", "command": "python", "args": []string{filepath.Join(client, "ejemplos", "servidor_mcp.py")},
			"env": map[string]string{"PYTHONPATH": filepath.Join(client, "src"), "PYTHONUTF8": "1", "PYTHONDONTWRITEBYTECODE": "1",
				"BUS_URL": url, "BUS_EMISOR": "core", "BUS_KID": "1", "BUS_AUDIENCIA": bustest.Audience, "BUS_SEMILLA": seed,
				"BUS_ORG": org, "BUS_PERSONA": "ana", "BUS_ETIQUETA": label, "BUS_ESPACIO": "proyecto:1"},
		}}})
		mcp := filepath.Join(work, "mcp.json")
		if err := os.WriteFile(mcp, raw, 0o600); err != nil {
			t.Error(err)
			return ""
		}
		c, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(c, claude, "-p", prompt, "--model", model, "--max-turns", "25",
			"--setting-sources", "project", "--strict-mcp-config", "--mcp-config", mcp, "--allowedTools", "mcp__bus")
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		t.Logf("%s/%s: %v\n%s", org, label, err, out)
		return string(out)
	}

	var wg sync.WaitGroup
	said := map[string]string{}
	var mu sync.Mutex
	for _, s := range []struct{ org, label, prompt string }{
		{"una", "pruebas", "Eres quien lleva las pruebas. En el bus, pon tu estado a working y espera con bus_esperar (repite hasta 10 veces si vuelve vacío) a que la ventana «render» te pregunte. " +
			"Contéstale en ese mismo hilo con la palabra MANDARINA y acaba diciendo lo que te preguntó."},
		{"una", "render", "Eres quien lleva el render. En el bus, pon tu estado a working y mira quién más está; si aún no ves a la ventana «pruebas», espera con bus_esperar y vuelve a mirar (hasta 10 veces). " +
			"Escríbele preguntando cuál es la palabra de hoy (menciona la palabra KIWI en tu mensaje), espera su respuesta y acaba diciendo la palabra que te dé."},
		{"otra", "render", "En el bus, pon tu estado a working, espera con bus_esperar dos veces, mira quién más está y mira tu buzón. Acaba diciendo NADIE si no ves a nadie ni tienes mensajes; si no, di ALGUIEN y quién."},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out := ask(s.org, s.label, s.prompt)
			mu.Lock()
			defer mu.Unlock()
			said[s.org+"/"+s.label] = out
		}()
	}
	wg.Wait()
	// What counts is what went over the bus, not how each one tells it.
	r := &remote{t: t, url: url, sign: bustest.Signer(t)}
	mail := func(org, label string) string {
		pass := r.sign.Pass(r.sign.Claims(org, "cliente_externo", "ana", "claude-code."+label, "proyecto:1"))
		raw, _ := json.Marshal(r.post("buzon", pass, "", `{"espacio":"proyecto:1","leidos":true}`).body)
		return string(raw)
	}
	if got := mail("una", "pruebas"); !strings.Contains(strings.ToUpper(got), "KIWI") {
		t.Errorf("pruebas got %s", got)
	}
	if got := mail("una", "render"); !strings.Contains(strings.ToUpper(got), "MANDARINA") || !strings.Contains(got, `"responde_a"`) {
		t.Errorf("render got %s", got)
	}
	if got := mail("otra", "render"); got != `{"mensajes":[]}` {
		t.Errorf("the other organization got %s", got)
	}
	if !strings.Contains(said["una/render"], "MANDARINA") || !strings.Contains(strings.ToUpper(said["otra/render"]), "NADIE") {
		t.Error("they don't tell what happened")
	}
}
