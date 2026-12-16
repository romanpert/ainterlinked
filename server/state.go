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

	"github.com/romanpert/ainterlinked/bus"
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
	States map[string]told  `json:"estados"`
	Erased struct {
		Orgs   map[string]erasure            `json:"organizaciones"`
		People map[string]map[string]erasure `json:"personas"`
	} `json:"borradas"`
}

// told is what an organization was last told to be.
type told struct {
	State    string `json:"estado"`
	DeleteAt int64  `json:"se_borra,omitempty"`
}

// erasure was asked for at At. Once Done it is repeated only on a restored
// copy. Back is when the person was let in again.
type erasure struct {
	At   int64 `json:"en"`
	Done bool  `json:"hecho"`
	Back int64 `json:"readmitida,omitempty"`
}

func (d stateData) clone() stateData {
	d.Orgs, d.States, d.Erased.Orgs = copyOfMap(d.Orgs), copyOfMap(d.States), copyOfMap(d.Erased.Orgs)
	people := make(map[string]map[string]erasure, len(d.Erased.People))
	for org, m := range d.Erased.People {
		people[org] = copyOfMap(m)
	}
	d.Erased.People = people
	return d
}

// copyOfMap is never nil.
func copyOfMap[V any](m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	maps.Copy(out, m)
	return out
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
	return s.change(func(d *stateData) { d.Base, d.Epoch, d.Orgs = base, epoch, copyOfMap(seqs) })
}

// Past is all that has to be done again on a restored copy.
func (s *State) Past() bus.Past { return s.past(true) }

// Pending implements bus.Ledger: what was asked for and isn't done.
func (s *State) Pending() bus.Past { return s.past(false) }

func (s *State) past(all bool) bus.Past {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := bus.Past{States: map[string]bus.PastState{}}
	for org, e := range s.d.Erased.Orgs {
		if all || !e.Done {
			p.Orgs = append(p.Orgs, org)
		}
	}
	for org, m := range s.d.Erased.People {
		for person, e := range m {
			if all || !e.Done && e.Back == 0 {
				p.People = append(p.People, bus.PastPerson{Org: org, Person: person, At: e.At, Back: e.Back})
			}
		}
	}
	for org, t := range s.d.States {
		p.States[org] = bus.PastState{State: t.State, DeleteAt: t.DeleteAt}
	}
	return p
}

// OrgState implements bus.Ledger.
func (s *State) OrgState(org, state string, deleteAt int64) error {
	return s.change(func(d *stateData) { d.States[org] = told{state, deleteAt} })
}

// OrgErased implements bus.Ledger. The people erased in it go with it.
func (s *State) OrgErased(org string, at time.Time) error {
	return s.change(func(d *stateData) {
		d.Erased.Orgs[org] = erasure{At: at.UnixMilli()}
		delete(d.Erased.People, org)
		delete(d.Orgs, org)
		delete(d.States, org)
	})
}

// OrgDone implements bus.Ledger.
func (s *State) OrgDone(org string) error {
	return s.change(func(d *stateData) {
		if e, ok := d.Erased.Orgs[org]; ok {
			e.Done = true
			d.Erased.Orgs[org] = e
		}
	})
}

// PersonErased implements bus.Ledger.
func (s *State) PersonErased(org, person string, at time.Time) error {
	return s.change(func(d *stateData) {
		if d.Erased.People[org] == nil {
			d.Erased.People[org] = map[string]erasure{}
		}
		d.Erased.People[org][person] = erasure{At: at.UnixMilli()}
	})
}

// PersonDone implements bus.Ledger.
func (s *State) PersonDone(org, person string) error {
	return s.change(func(d *stateData) {
		if e, ok := d.Erased.People[org][person]; ok {
			e.Done = true
			d.Erased.People[org][person] = e
		}
	})
}

// PersonReadmitted implements bus.Ledger. The erasure is still remembered: a
// copy from before it has to lose what was theirs then.
func (s *State) PersonReadmitted(org, person string, at time.Time) error {
	return s.change(func(d *stateData) {
		if e, ok := d.Erased.People[org][person]; ok {
			e.Back = at.UnixMilli()
			d.Erased.People[org][person] = e
		}
	})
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
