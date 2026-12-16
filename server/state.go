package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// State is what must not go back when the database does. It lives in a file
// outside it: what was erased, which database this is, and the last event
// number of each organization. A restored copy gives itself away by having
// smaller ones.
type State struct {
	path string
	mu   sync.Mutex
	d    stateData
}

type stateData struct {
	Base   string           `json:"base"`
	Epoch  string           `json:"epoca"`
	Orgs   map[string]int64 `json:"numeros"`
	Erased struct {
		Orgs   map[string]int64            `json:"organizaciones"`
		People map[string]map[string]int64 `json:"personas"`
	} `json:"borradas"`
}

func (d stateData) clone() stateData {
	d.Orgs, d.Erased.Orgs = maps.Clone(d.Orgs), maps.Clone(d.Erased.Orgs)
	people := make(map[string]map[string]int64, len(d.Erased.People))
	for org, m := range d.Erased.People {
		people[org] = maps.Clone(m)
	}
	d.Erased.People = people
	if d.Orgs == nil {
		d.Orgs = map[string]int64{}
	}
	if d.Erased.Orgs == nil {
		d.Erased.Orgs = map[string]int64{}
	}
	return d
}

// ErrRestored means the database isn't the one this service left: it must
// not serve until "restaurado" has run.
var ErrRestored = errors.New("the database isn't as this service left it: it looks like a restored copy. Nothing is served until you run: ainterlinked-server restaurado")

// LoadState reads the file. One that isn't there is empty, and so is
// everything it would say: Check decides if that is believable.
func LoadState(path string) (*State, error) {
	s := &State{path: path}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &s.d); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	s.d = s.d.clone()
	return s, nil
}

// Check compares the file with the database.
func (s *State) Check(base, epoch string, seqs map[string]int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.d.Base == "" {
		if len(seqs) > 0 {
			return fmt.Errorf("%w (the state file %s is missing and the database has %d organizations)", ErrRestored, s.path, len(seqs))
		}
		return nil // a new service
	}
	if s.d.Base != base || s.d.Epoch != epoch {
		return fmt.Errorf("%w (it is another database or another epoch)", ErrRestored)
	}
	for org, last := range s.d.Orgs {
		if _, erased := s.d.Erased.Orgs[org]; erased {
			continue
		}
		if now, ok := seqs[org]; !ok || now < last {
			return fmt.Errorf("%w (an organization was at event %d and is at %d)", ErrRestored, last, now)
		}
	}
	return nil
}

// Save notes which database this is and how far each organization has got.
func (s *State) Save(base, epoch string, seqs map[string]int64) error {
	return s.change(func(d *stateData) { d.Base, d.Epoch, d.Orgs = base, epoch, maps.Clone(seqs) })
}

// Erased are the organizations and people erased.
func (s *State) Erased() (orgs []string, people map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for org := range s.d.Erased.Orgs {
		orgs = append(orgs, org)
	}
	people = map[string][]string{}
	for org, m := range s.d.Erased.People {
		for p := range m {
			people[org] = append(people[org], p)
		}
	}
	return orgs, people
}

// OrgErased implements bus.Ledger. The people erased in it go with it.
func (s *State) OrgErased(org string, at time.Time) error {
	return s.change(func(d *stateData) {
		d.Erased.Orgs[org] = at.UnixMilli()
		delete(d.Erased.People, org)
		delete(d.Orgs, org)
	})
}

// PersonErased implements bus.Ledger.
func (s *State) PersonErased(org, person string, at time.Time) error {
	return s.change(func(d *stateData) {
		if d.Erased.People[org] == nil {
			d.Erased.People[org] = map[string]int64{}
		}
		d.Erased.People[org][person] = at.UnixMilli()
	})
}

// PersonReadmitted implements bus.Ledger.
func (s *State) PersonReadmitted(org, person string) error {
	return s.change(func(d *stateData) { delete(d.Erased.People[org], person) })
}

// change writes the new state whole to another file and puts it in place,
// so a cut leaves the old one. In memory it changes only once written.
func (s *State) change(fn func(*stateData)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.d.clone()
	fn(&next)
	raw, err := json.MarshalIndent(next, "", " ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".estado-*")
	if err != nil {
		return fmt.Errorf("the state file can't be written: %w", err)
	}
	defer os.Remove(f.Name()) // gone already when all went well
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	// The rename itself must last. Windows can't sync a directory.
	if dir, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	s.d = next
	return nil
}
