// Package consul implements a backend.Store on the Consul KV store. Each
// cluster's state record is one key at <prefix>/<name>.record.
//
// The store holds opaque, already-sealed bytes produced by the caller's state
// codec. It never sees plaintext state and does no encryption of its own.
//
// Reserve is atomic: it writes the key with a check-and-set of ModifyIndex 0,
// which Consul accepts only when the key does not yet exist, so exactly one of
// several concurrent callers wins the name and the rest get false without
// error. Save is also a check-and-set, on the ModifyIndex the store observed,
// and retries on a conflict; it is therefore not a blind last-writer-wins. A
// Consul session lock is the alternative to CAS, but CAS needs no session to
// create, renew or reap and is sufficient here (see package README).
package consul

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	consulapi "github.com/hashicorp/consul/api"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/pkg/state"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// Constants shaping the key layout and the write-conflict retry.
const (
	// Suffix is the key extension of a cluster record. It matches the file, s3
	// and gcs backends so a KV store and a directory of records read alike.
	Suffix = ".record"
	// createIndex is the ModifyIndex a check-and-set uses to mean "only when the
	// key does not exist": Consul's create-only precondition.
	createIndex uint64 = 0
	// saveAttempts bounds the Save check-and-set retry loop. A record is written
	// by one operator at a time, so a conflict is rare; a few attempts absorb a
	// racing writer without spinning forever.
	saveAttempts = 5
)

var _ backend.Store = (*Store)(nil)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// kv is the slice of the Consul KV store the store uses. The real client
// (consulKV) wraps *consulapi.KV; tests fake it so no test dials Consul.
type kv interface {
	// swap writes value at key only when the key's current ModifyIndex equals
	// index (index 0 means the key must not exist). It returns true on success,
	// and false without error when the precondition failed.
	swap(ctx context.Context, key string, value []byte, index uint64) (bool, error)
	// get returns the value and ModifyIndex at key. ok is false when the key is
	// absent.
	get(ctx context.Context, key string) (value []byte, index uint64, ok bool, err error)
	// remove deletes key. It is idempotent and reports nothing about prior
	// existence, matching Consul's own Delete.
	remove(ctx context.Context, key string) error
	// list returns every key under prefix.
	list(ctx context.Context, prefix string) ([]string, error)
}

// Sealer turns a state into an opaque record. The store uses it only to write
// reservation records, so it never handles keys itself.
type Sealer interface {
	Seal(*cluster.State) ([]byte, error)
}

// Config is the store's settings. Everything has a default: an empty Address
// uses the standard Consul environment (CONSUL_HTTP_ADDR, else the local
// agent).
type Config struct {
	// Address is the Consul HTTP API address, a host:port or an http(s):// URL
	// (for example "consul.example:8500" or "https://consul.example:8501").
	// Empty uses the standard Consul environment: CONSUL_HTTP_ADDR, then the
	// local agent at 127.0.0.1:8500.
	Address string
	// Prefix is a key prefix below which every record is stored. Leading and
	// trailing slashes are ignored.
	Prefix string
	// Datacenter targets a specific Consul datacenter; empty uses the agent's
	// own.
	Datacenter string
	// Token is the ACL token. It comes only from the environment
	// (CONSUL_HTTP_TOKEN), is never accepted from or written to the config file,
	// and authenticates every request.
	Token string
}

// Option adjusts how New builds the store.
type Option func(*options)

type options struct {
	client kv
}

// withKV makes the store use client instead of a real Consul KV client. Tests
// use it; New still validates the configuration.
func withKV(client kv) Option {
	return func(o *options) { o.client = client }
}

// Store is a backend.Store on the Consul KV store.
type Store struct {
	client kv
	sealer Sealer
	prefix string
}

// New builds a store for cfg, sealing reservation records with sealer. It
// builds the Consul client but does not touch the network: the connection is
// made on first use.
func New(_ context.Context, cfg Config, sealer Sealer, opts ...Option) (*Store, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if sealer == nil {
		return nil, errors.New("consul backend: sealer is required")
	}
	if cfg.Address != "" {
		if err := validateAddress(cfg.Address); err != nil {
			return nil, err
		}
	}

	client := o.client
	if client == nil {
		var err error
		if client, err = newClient(cfg); err != nil {
			return nil, err
		}
	}
	return &Store{
		client: client,
		sealer: sealer,
		prefix: strings.Trim(cfg.Prefix, "/"),
	}, nil
}

// validateAddress reports whether addr is usable as a Consul address: a bare
// host:port, or an http(s):// URL. It is the same check Validate applies to the
// config file.
func validateAddress(addr string) error {
	if !strings.Contains(addr, "://") {
		return nil
	}
	u, err := url.Parse(addr)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("consul backend: address %q must be a host:port or an http(s) URL", addr)
	}
	return nil
}

// newClient builds a real Consul-backed kv for cfg. It starts from the SDK's
// default configuration, so the standard Consul environment (CONSUL_HTTP_ADDR,
// CONSUL_HTTP_TOKEN, CONSUL_CACERT and the rest) is honoured, then overlays the
// configured address, datacenter and token.
func newClient(cfg Config) (kv, error) {
	apiCfg := consulapi.DefaultConfig()
	if cfg.Address != "" {
		if u, err := url.Parse(cfg.Address); err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") {
			apiCfg.Address = u.Host
			apiCfg.Scheme = u.Scheme
		} else {
			apiCfg.Address = cfg.Address
		}
	}
	if cfg.Datacenter != "" {
		apiCfg.Datacenter = cfg.Datacenter
	}
	if cfg.Token != "" {
		apiCfg.Token = cfg.Token
	}
	client, err := consulapi.NewClient(apiCfg)
	if err != nil {
		return nil, fmt.Errorf("consul backend: build client: %w", err)
	}
	return &consulKV{kv: client.KV()}, nil
}

// Name returns "consul".
func (s *Store) Name() string { return "consul" }

// Reserve claims name with a check-and-set of ModifyIndex 0: Consul writes the
// sealed reservation record only when the key does not already exist, so
// Reserve returns false without error when the name is taken.
func (s *Store) Reserve(ctx context.Context, name string) (bool, error) {
	key, err := s.key(name)
	if err != nil {
		return false, err
	}
	res := state.NewReservation()
	res.Spec.Name = name
	record, err := s.sealer.Seal(res)
	if err != nil {
		return false, fmt.Errorf("consul backend: seal reservation for %s: %w", name, err)
	}
	ok, err := s.client.swap(ctx, key, record, createIndex)
	if err != nil {
		return false, fmt.Errorf("consul backend: reserve %s: %w", name, err)
	}
	return ok, nil
}

// Load returns the record for name, or backend.ErrNotFound.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	key, err := s.key(name)
	if err != nil {
		return nil, err
	}
	value, _, ok, err := s.client.get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("consul backend: load %s: %w", name, err)
	}
	if !ok {
		return nil, fmt.Errorf("consul backend: %s: %w", name, backend.ErrNotFound)
	}
	return value, nil
}

// Save writes the record for name, replacing any reservation or previous
// record. It reads the current ModifyIndex and writes with a check-and-set on
// it, retrying when a racing writer moved the index in between, so a concurrent
// Save never silently clobbers another.
func (s *Store) Save(ctx context.Context, name string, record []byte) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < saveAttempts; attempt++ {
		_, index, _, err := s.client.get(ctx, key)
		if err != nil {
			return fmt.Errorf("consul backend: save %s: %w", name, err)
		}
		ok, err := s.client.swap(ctx, key, record, index)
		if err != nil {
			return fmt.Errorf("consul backend: save %s: %w", name, err)
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("consul backend: save %s: gave up after %d conflicting writes", name, saveAttempts)
}

// Delete removes the record for name, or returns backend.ErrNotFound. Consul's
// Delete is idempotent and reports nothing about whether the key existed, so
// Delete first confirms the key is there to keep the same not-found contract as
// the other backends.
func (s *Store) Delete(ctx context.Context, name string) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	_, _, ok, err := s.client.get(ctx, key)
	if err != nil {
		return fmt.Errorf("consul backend: delete %s: %w", name, err)
	}
	if !ok {
		return fmt.Errorf("consul backend: %s: %w", name, backend.ErrNotFound)
	}
	if err := s.client.remove(ctx, key); err != nil {
		return fmt.Errorf("consul backend: delete %s: %w", name, err)
	}
	return nil
}

// List returns the names of every record under the prefix, sorted. Keys that
// are not <prefix>/<valid-name>.record are ignored, so a key a person put in
// the store by hand is never mistaken for a cluster.
func (s *Store) List(ctx context.Context) ([]string, error) {
	listPrefix := s.prefix
	if listPrefix != "" {
		listPrefix += "/"
	}
	keys, err := s.client.list(ctx, listPrefix)
	if err != nil {
		return nil, fmt.Errorf("consul backend: list %s: %w", listPrefix, err)
	}
	var names []string
	for _, key := range keys {
		name, ok := strings.CutPrefix(key, listPrefix)
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, Suffix)
		if !ok || strings.Contains(name, "/") || ValidateName(name) != nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// ValidateName reports whether name is usable as a cluster name: it must match
// ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$, the same shape the file, proxmox, s3 and
// gcs backends accept.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("consul backend: invalid cluster name %q: must match %s", name, namePattern)
	}
	return nil
}

// key is the KV key of the named cluster's record.
func (s *Store) key(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if s.prefix == "" {
		return name + Suffix, nil
	}
	return s.prefix + "/" + name + Suffix, nil
}

// consulKV is the real kv, backed by a *consulapi.KV.
type consulKV struct {
	kv *consulapi.KV
}

func (c *consulKV) swap(ctx context.Context, key string, value []byte, index uint64) (bool, error) {
	pair := &consulapi.KVPair{Key: key, Value: value, ModifyIndex: index}
	ok, _, err := c.kv.CAS(pair, (&consulapi.WriteOptions{}).WithContext(ctx))
	return ok, err
}

func (c *consulKV) get(ctx context.Context, key string) ([]byte, uint64, bool, error) {
	pair, _, err := c.kv.Get(key, (&consulapi.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return nil, 0, false, err
	}
	if pair == nil {
		return nil, 0, false, nil
	}
	return pair.Value, pair.ModifyIndex, true, nil
}

func (c *consulKV) remove(ctx context.Context, key string) error {
	_, err := c.kv.Delete(key, (&consulapi.WriteOptions{}).WithContext(ctx))
	return err
}

func (c *consulKV) list(ctx context.Context, prefix string) ([]string, error) {
	pairs, _, err := c.kv.List(prefix, (&consulapi.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		keys = append(keys, pair.Key)
	}
	return keys, nil
}
