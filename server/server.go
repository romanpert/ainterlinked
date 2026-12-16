package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/store/postgres"
)

// How often background work runs. Canary: how long it may go without an
// answer before the service stops.
const (
	lookEvery   = time.Second
	workEvery   = time.Minute
	canaryEvery = time.Minute
	canaryBlind = 10 * time.Minute
	closeWait   = 20 * time.Second
)

// Database is how to reach Postgres, one connection string per role.
type Database struct{ App, Admin string }

// Service is the service running.
type Service struct {
	cfg   Config
	db    *postgres.DB
	bus   *bus.Bus
	ring  *bus.Keyring
	state *State
	log   *slog.Logger

	base, epoch string
	canaryAt    atomic.Int64 // last time row security was seen to hold
	stateBad    atomic.Bool
	lookBad     atomic.Bool
}

// New checks everything there is to check before serving: the role, row
// security, the canary, and that the database is the one it left.
func New(ctx context.Context, cfg Config, d Database, log *slog.Logger) (*Service, error) {
	s := &Service{cfg: cfg, log: log}
	var err error
	if s.ring, err = cfg.keyring(time.Now); err != nil {
		return nil, err
	}
	if s.state, err = LoadState(cfg.State); err != nil {
		return nil, err
	}
	s.db, err = postgres.Open(postgres.Config{App: d.App, Admin: d.Admin, MaxConns: cfg.Conns, Emitted: func(org string, events []core.Event) {
		if s.bus != nil {
			s.bus.Announce(org, events)
		}
	}})
	if err != nil {
		return nil, err
	}
	if err := s.check(ctx); err != nil {
		s.db.Close()
		return nil, err
	}
	s.bus, err = bus.New(ctx, s.db, bus.Options{Conns: cfg.Conns, Log: log, Ledger: s.state, Copies: time.Duration(cfg.CopiesDays) * 24 * time.Hour})
	if err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Service) check(ctx context.Context) error {
	if err := s.db.Verify(ctx); err != nil {
		return err
	}
	if err := s.db.Canary(ctx); err != nil {
		return err
	}
	s.canaryAt.Store(time.Now().UnixMilli())
	var err error
	if s.base, s.epoch, err = s.db.Identity(ctx); err != nil {
		return err
	}
	seqs, err := s.db.Sequences(ctx)
	if err != nil {
		return err
	}
	if err := s.state.Check(s.base, s.epoch, seqs); err != nil {
		return err
	}
	return s.state.Save(s.base, s.epoch, seqs) // and proves it can be written
}

// Close closes the database.
func (s *Service) Close() error {
	s.bus.Settle()
	return s.db.Close()
}

// Run serves until ctx ends or row security stops holding.
func (s *Service) Run(ctx context.Context, l net.Listener) error {
	closing, closeStreams := context.WithCancel(context.Background())
	defer closeStreams()
	api := &API{Bus: s.bus, Ring: s.ring, Log: s.log, Closing: closing, Health: s.health}
	srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
		ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelWarn)}

	work, stopWork := context.WithCancel(context.Background())
	fatal := make(chan error, 2)
	var wg sync.WaitGroup
	every := func(d time.Duration, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(work) // now too: an erasure may have been cut halfway
			t := time.NewTicker(d)
			defer t.Stop()
			for {
				select {
				case <-work.Done():
					return
				case <-t.C:
					fn(work)
				}
			}
		}()
	}
	every(canaryEvery, func(ctx context.Context) {
		if err := s.watch(ctx); err != nil {
			select {
			case fatal <- err:
			default:
			}
		}
	})
	every(lookEvery, func(ctx context.Context) {
		err := s.bus.Look(ctx)
		if bad := err != nil && ctx.Err() == nil; s.lookBad.Swap(bad) != bad && bad {
			s.log.Error("events can't be looked at", "error", err) // once, not every second
		}
	})
	every(workEvery, s.work)
	go func() { fatal <- srv.Serve(l) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-fatal:
		s.log.Error("the service stops", "error", err)
	}
	// Streams first: they would keep the rest waiting. Then what is being
	// served finishes, and background work saves the last signs of life.
	closeStreams()
	var leak postgres.ErrLeak
	if errors.As(err, &leak) {
		srv.Close() // not one answer more
	} else {
		c, cancel := context.WithTimeout(context.Background(), closeWait)
		err = errors.Join(err, srv.Shutdown(c))
		cancel()
	}
	stopWork()
	wg.Wait()
	if leak.What == "" {
		c, cancel := context.WithTimeout(context.Background(), closeWait)
		s.work(c)
		cancel()
	}
	return err
}

// watch runs the canary. It fails when a row was seen by who mustn't, or
// when nobody has been able to look for too long.
func (s *Service) watch(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, canaryEvery)
	defer cancel()
	err := s.db.Canary(ctx)
	if err == nil {
		s.canaryAt.Store(time.Now().UnixMilli())
		return nil
	}
	var leak postgres.ErrLeak
	if errors.As(err, &leak) {
		return leak
	}
	s.log.Error("the canary got no answer", "error", err)
	if blind := time.Since(time.UnixMilli(s.canaryAt.Load())); blind > canaryBlind {
		return fmt.Errorf("row security hasn't been seen to hold for %v: %w", blind.Round(time.Second), err)
	}
	return nil
}

func (s *Service) work(ctx context.Context) {
	if err := s.bus.Work(ctx); err != nil && ctx.Err() == nil {
		s.log.Error("background work", "error", err)
	}
	seqs, err := s.db.Sequences(ctx)
	if err == nil {
		err = s.state.Save(s.base, s.epoch, seqs)
	}
	s.stateBad.Store(err != nil)
	if err != nil && ctx.Err() == nil {
		s.log.Error("the state file wasn't saved", "error", err)
	}
}

// health names nobody: anyone who reaches the service can read it.
func (s *Service) health() (any, bool) {
	ago := time.Since(time.UnixMilli(s.canaryAt.Load()))
	late, failed, last := s.bus.Pending()
	h := map[string]any{"canario_hace_s": int(ago.Seconds()), "base": !s.lookBad.Load(), "estado": !s.stateBad.Load(), "trabajo": last == nil,
		"atrasadas": late, "con_fallos": failed}
	// What goes wrong for some organizations is to be looked at. It isn't a
	// reason to restart the service of all of them.
	return h, ago < 3*canaryEvery && !s.lookBad.Load() && !s.stateBad.Load() && last == nil
}

// Restored takes a database that came out of a copy: it erases again what
// was erased after the copy was made, gives each organization the state it
// was told to have, and starts a new epoch, so whoever comes back with a
// cursor is told to ask for everything again. noState accepts that the
// state file is lost, and with it all that.
func Restored(ctx context.Context, cfg Config, d Database, ownerDSN string, noState bool, log *slog.Logger) error {
	state, err := LoadState(cfg.State)
	if err != nil {
		return err
	}
	if state.d.Base == "" && !noState {
		return fmt.Errorf("%s is missing: it says what was erased after the copy. Bring it back from its own copy, or accept that those erasures are lost with -sin-estado", cfg.State)
	}
	db, err := postgres.Open(postgres.Config{App: d.App, Admin: d.Admin})
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Verify(ctx); err != nil {
		return err
	}
	b, err := bus.New(ctx, db, bus.Options{Log: log, Ledger: state, Copies: time.Duration(cfg.CopiesDays) * 24 * time.Hour})
	if err != nil {
		return err
	}
	past := state.Past()
	stopped, err := b.Restore(ctx, past)
	if err != nil {
		return err
	}
	epoch, err := postgres.NewEpoch(ctx, ownerDSN)
	if err != nil {
		return err
	}
	base, _, err := db.Identity(ctx)
	if err != nil {
		return err
	}
	seqs, err := db.Sequences(ctx)
	if err != nil {
		return err
	}
	if len(stopped) > 0 {
		log.Warn("the copy had these waiting to be erased and nobody remembers why: they are suspended, look at them", "organizaciones", stopped)
	}
	log.Info("the copy is ready", "organizaciones_borradas", len(past.Orgs), "personas_borradas", len(past.People))
	return state.Save(base, epoch, seqs)
}
