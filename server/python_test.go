package server

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus/bustest"
	"github.com/romanpert/ainterlinked/store/postgres/pgtest"
)

// binary builds the service and runs it as whoever hosts it would: migrate
// as the owner, then serve without the owner's credentials.
func binary(t *testing.T, db *pgtest.Database) (url string) {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "ainterlinked-server")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", exe, "../cmd/ainterlinked-server").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cfg := config(t)
	cfg.Listen = "127.0.0.1:0"
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	owner := filepath.Join(dir, "owner")
	if err := os.WriteFile(owner, []byte(db.OwnerDSN+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), EnvConfig+"="+path, EnvApp+"="+db.AppDSN, EnvAdmin+"="+db.AdminDSN)

	migrate := exec.Command(exe, "migrar")
	migrate.Env = append(env, EnvOwner+"_FILE="+owner)
	if out, err := migrate.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	asOwner := exec.Command(exe, "servir")
	asOwner.Env = migrate.Env
	if out, err := asOwner.CombinedOutput(); err == nil || !strings.Contains(string(out), EnvOwner) {
		t.Fatalf("it serves with the owner's credentials at hand: %v %s", err, out)
	}

	serve := exec.Command(exe, "servir")
	serve.Env = env
	log, err := serve.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serve.Process.Kill(); _ = serve.Wait() })
	lines := bufio.NewReader(log)
	ready := make(chan string, 1)
	go func() {
		for {
			line, err := lines.ReadBytes('\n')
			var l struct {
				Msg string `json:"msg"`
				At  string `json:"en"`
			}
			if json.Unmarshal(line, &l) == nil && l.Msg == "serving" {
				ready <- l.At
				_, _ = io.Copy(os.Stderr, lines) // what it complains about is worth seeing
				return
			}
			if err != nil {
				ready <- ""
				return
			}
			_, _ = os.Stderr.Write(line)
		}
	}()
	select {
	case at := <-ready:
		if at == "" {
			t.Fatal("the service didn't start")
		}
		return "http://" + at
	case <-time.After(60 * time.Second):
		t.Fatal("the service isn't ready")
	}
	return ""
}

// The whole way: the real binary, the Python client, two organizations with
// the same names.
func TestPython(t *testing.T) {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	if err := exec.Command(python, "-c", "import httpx, cryptography, pytest").Run(); err != nil {
		t.Skipf("%s with httpx, cryptography and pytest is needed: %v", python, err)
	}
	seed := func(name string) string { return base64.RawURLEncoding.EncodeToString(bustest.Key(name).Seed()) }
	cmd := exec.Command(python, "-m", "pytest", "-q", "-p", "no:cacheprovider", ".")
	cmd.Dir = filepath.Join("..", "clients", "python")
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONDONTWRITEBYTECODE=1", "PYTEST_DISABLE_PLUGIN_AUTOLOAD=1", "AINTERLINKED_TEST_URL="+binary(t, pgtest.New(t, nil)),
		"AINTERLINKED_TEST_SEED_1="+seed("diaria"), "AINTERLINKED_TEST_SEED_A="+seed("administracion"))
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil || strings.Contains(string(out), "skipped") {
		t.Fatalf("pytest: %v", err)
	}
}
