// Command ainterlinked-server is the bus for many organizations: HTTP in
// front, Postgres behind. The local bus is command ainterlinked and needs
// none of this.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/romanpert/ainterlinked/server"
	"github.com/romanpert/ainterlinked/store/postgres"
)

const usage = `ainterlinked-server: the bus for many organizations

  roles        print the SQL that creates the roles and the database
  migrar       bring the database to this version, as its owner
  servir       serve
  restaurado   take a database that came out of a copy (-sin-estado if the state file is lost)
  clave FILE   make a signing key: the secret half goes to FILE, the public one is printed

Configuration: the file ` + server.EnvConfig + ` points at, and the connection
strings ` + server.EnvApp + ` and ` + server.EnvAdmin + ` (servir, restaurado) and
` + server.EnvOwner + ` (migrar, restaurado), each also as …_FILE.
`

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:], log); err != nil {
		log.Error(os.Args[1], "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, what string, args []string, log *slog.Logger) error {
	switch what {
	case "roles":
		fmt.Print(postgres.RolesSQL)
		return nil
	case "migrar":
		owner, err := server.Secret(server.EnvOwner)
		if err != nil {
			return err
		}
		return postgres.Migrate(ctx, owner)
	case "servir":
		return serve(ctx, log)
	case "restaurado":
		f := flag.NewFlagSet(what, flag.ContinueOnError)
		noState := f.Bool("sin-estado", false, "the state file is lost: what was erased after the copy comes back")
		if err := f.Parse(args); err != nil {
			return err
		}
		cfg, d, err := settings()
		if err != nil {
			return err
		}
		owner, err := server.Secret(server.EnvOwner)
		if err != nil {
			return err
		}
		return server.Restored(ctx, cfg, d, owner, *noState, log)
	case "clave":
		if len(args) != 1 {
			return errors.New("clave FILE")
		}
		return makeKey(args[0])
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("%q isn't a command", what)
}

func settings() (cfg server.Config, d server.Database, err error) {
	path := os.Getenv(server.EnvConfig)
	if path == "" {
		return cfg, d, errors.New(server.EnvConfig + " is needed")
	}
	if cfg, err = server.ReadConfig(path); err != nil {
		return
	}
	if d.App, err = server.Secret(server.EnvApp); err != nil {
		return
	}
	d.Admin, err = server.Secret(server.EnvAdmin)
	return
}

func serve(ctx context.Context, log *slog.Logger) error {
	for _, v := range []string{server.EnvOwner, server.EnvOwner + "_FILE"} {
		if os.Getenv(v) != "" {
			return errors.New(v + " is set: the service must not be able to become the owner of the tables")
		}
	}
	cfg, d, err := settings()
	if err != nil {
		return err
	}
	s, err := server.New(ctx, cfg, d, log)
	if err != nil {
		return err
	}
	defer s.Close()
	l, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	log.Info("serving", "en", l.Addr().String(), "audiencia", cfg.Audience)
	return s.Run(ctx, l)
}

func makeKey(path string) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(base64.RawURLEncoding.EncodeToString(priv.Seed()) + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	fmt.Println(base64.RawURLEncoding.EncodeToString(pub))
	return nil
}
