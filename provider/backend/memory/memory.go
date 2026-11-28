// Package memory implements a backend.Store entirely in process memory: a
// map of cluster name to sealed record, guarded by a mutex. Nothing touches
// the disk or the network, and the records live only as long as the Store
// does.
//
// It is built for embedding klotho as a Go library inside a long-lived
// process - for example an ephemeral-environment daemon - that creates a
// throwaway cluster and later deletes it within that same process. State lives
// in RAM for exactly the cluster's lifetime: there is nothing to clean up and
// nothing written anywhere.
//
// It deliberately does NOT persist across separate klotho CLI invocations.
// Each process starts with an empty store, so a standalone "klotho create"
// followed by a later "klotho delete" in a new process will not find the state.
// For that CLI pattern use the file backend on a tmpfs/RAM-backed path. See the
// package README.
//
// The store holds opaque, already-sealed bytes produced by the caller's state
// codec. It never sees plaintext state and does no encryption of its own.
//
// Reserve is atomic within the process: the claim and the existence check
// happen under one lock, so exactly one of several concurrent callers wins a
// name and the rest get false without error. Save is last-writer-wins.
package memory

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/pkg/state"
	"github.com/klotho-k8s/klotho/provider/backend"
)

var _ backend.Store = (*Store)(nil)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// Sealer turns a state into an opaque record. The store uses it only to write
// reservation records, so it never handles keys itself.
type Sealer interface {
	Seal(*cluster.State) ([]byte, error)
}

// Option adjusts how New builds the store. None are defined yet; the seam
// exists so the constructor signature stays stable as options are added.
type Option func(*Store)

// Store is a backend.Store kept entirely in process memory.
type Store struct {
	mu      sync.Mutex
	records map[string][]byte
	sealer  Sealer
}

// New returns an empty in-memory store, sealing reservation records with
// sealer.
func New(sealer Sealer, opts ...Option) (*Store, error) {
	if sealer == nil {
		return nil, errors.New("memory backend: sealer is required")
	}
	s := &Store{
		records: map[string][]byte{},
		sealer:  sealer,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

// Name returns "memory".
func (s *Store) Name() string { return "memory" }

// Reserve claims name by inserting a sealed reservation record, atomically
// within the process: the check and the insert happen under one lock. It
// returns false without error when the name is already taken.
func (s *Store) Reserve(ctx context.Context, name string) (bool, error) {
	if err := ValidateName(name); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	res := state.NewReservation()
	res.Spec.Name = name
	record, err := s.sealer.Seal(res)
	if err != nil {
		return false, fmt.Errorf("memory backend: seal reservation for %s: %w", name, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[name]; exists {
		return false, nil
	}
	s.records[name] = clone(record)
	return true, nil
}

// Load returns a copy of the record for name, or backend.ErrNotFound.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[name]
	if !ok {
		return nil, fmt.Errorf("memory backend: %s: %w", name, backend.ErrNotFound)
	}
	return clone(record), nil
}

// Save writes name's record, replacing any reservation or previous record. It
// stores a copy, so a later mutation of the caller's slice never reaches the
// store.
func (s *Store) Save(ctx context.Context, name string, record []byte) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[name] = clone(record)
	return nil
}

// Delete removes name's record, or returns backend.ErrNotFound.
func (s *Store) Delete(ctx context.Context, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[name]; !ok {
		return fmt.Errorf("memory backend: %s: %w", name, backend.ErrNotFound)
	}
	delete(s.records, name)
	return nil
}

// List returns the names of every record, sorted.
func (s *Store) List(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.records))
	for name := range s.records {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// ValidateName reports whether name is usable as a cluster name: it must match
// ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$, the same shape the file, s3, gcs and vault
// backends accept.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("memory backend: invalid cluster name %q: must match %s", name, namePattern)
	}
	return nil
}

// clone returns an independent copy of b so the store never aliases a caller's
// slice: callers cannot mutate stored records, and Load's result cannot mutate
// the store.
func clone(b []byte) []byte {
	c := make([]byte, len(b))
	copy(c, b)
	return c
}
