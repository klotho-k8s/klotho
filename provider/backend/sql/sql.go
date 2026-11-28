// Package sql implements a backend.Store on a PostgreSQL database. Each
// cluster's state record is one row in a single table,
// klotho_state(name text primary key, record bytea, updated_at timestamptz),
// which the store creates on first use with CREATE TABLE IF NOT EXISTS.
//
// The store holds opaque, already-sealed bytes produced by the caller's state
// codec. It never sees plaintext state and does no encryption of its own.
//
// Reserve is atomic: it INSERTs the reservation row with ON CONFLICT (name) DO
// NOTHING, so the database itself rejects the write when the name already
// exists and exactly one of several concurrent callers wins. Save is an upsert
// inside a transaction that takes a SELECT ... FOR UPDATE row lock first, so
// concurrent Saves of the same cluster serialise on the row rather than racing.
// The backend.Store interface carries no version through Save, so the last
// committed writer wins; the row lock makes that ordering genuine rather than a
// read-modify-write race (see package README).
package sql

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/pkg/state"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// Defaults for the table layout.
const (
	// DefaultTable is the table every cluster record lives in when
	// Config.Table is empty.
	DefaultTable = "klotho_state"
)

var _ backend.Store = (*Store)(nil)

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	// identPattern is the shape a schema or table name must have. Identifiers
	// cannot be passed as query parameters, so they are interpolated into the
	// SQL; restricting them to this shape (and double-quoting them) keeps that
	// safe.
	identPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// errNoRow is the api's not-found sentinel at the boundary between the store
// and its database. Store maps it to backend.ErrNotFound.
var errNoRow = errors.New("sql backend: no such row")

// api is the slice of PostgreSQL the store uses. The real client (pgxDB) wraps
// a *pgxpool.Pool; tests fake it so no unit test needs a database.
type api interface {
	// ensure creates the table (and its schema) if they do not exist. It is
	// idempotent and safe to call on every operation.
	ensure(ctx context.Context) error
	// reserve inserts the reservation record for name, returning false without
	// error when a row for name already exists (ON CONFLICT DO NOTHING).
	reserve(ctx context.Context, name string, record []byte) (bool, error)
	// save upserts record for name within a row-locking transaction.
	save(ctx context.Context, name string, record []byte) error
	// load returns the record for name, or errNoRow.
	load(ctx context.Context, name string) ([]byte, error)
	// remove deletes the row for name, or returns errNoRow when it is absent.
	remove(ctx context.Context, name string) error
	// list returns every record name in the table.
	list(ctx context.Context) ([]string, error)
	// Close releases the underlying pool.
	Close() error
}

// Sealer turns a state into an opaque record. The store uses it only to write
// reservation records, so it never handles names itself.
type Sealer interface {
	Seal(*cluster.State) ([]byte, error)
}

// Config is the store's settings. DSN is required; everything else has a
// default.
type Config struct {
	// DSN is the PostgreSQL connection string, resolved from the environment
	// (never from the configuration file, because it may embed a password). It
	// is a libpq keyword/value string or a postgres:// URL, e.g.
	// "postgres://klotho@db:5432/klotho?sslmode=require".
	DSN string
	// Table is the table cluster records live in. Empty means DefaultTable. It
	// must be a plain SQL identifier.
	Table string
	// Schema qualifies the table, e.g. "klotho". Empty uses the connection's
	// default search path. It must be a plain SQL identifier.
	Schema string
}

// Option adjusts how New builds the store.
type Option func(*options)

type options struct {
	client api
}

// withAPI makes the store use client instead of a real database client. Tests
// use it; New still validates the configuration.
func withAPI(client api) Option {
	return func(o *options) { o.client = client }
}

// Store is a backend.Store on a PostgreSQL table.
type Store struct {
	client api
	sealer Sealer
	table  string
	schema string

	ensureMu sync.Mutex
	ensured  bool
}

// ensure creates the table once per store. It serialises concurrent callers so
// the CREATE ... IF NOT EXISTS statements do not race (PostgreSQL's own
// IF NOT EXISTS is not safe under concurrency and can raise a duplicate-key
// error from the catalog); the real client additionally tolerates that race
// across processes.
func (s *Store) ensure(ctx context.Context) error {
	s.ensureMu.Lock()
	defer s.ensureMu.Unlock()
	if s.ensured {
		return nil
	}
	if err := s.client.ensure(ctx); err != nil {
		return fmt.Errorf("sql backend: ensure table: %w", err)
	}
	s.ensured = true
	return nil
}

// New builds a store for cfg, sealing reservation records with sealer. It opens
// a connection pool (credentials are resolved lazily on first query) but does
// not create the table until the first operation.
func New(ctx context.Context, cfg Config, sealer Sealer, opts ...Option) (*Store, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if cfg.DSN == "" {
		return nil, errors.New("sql backend: DSN is required (set it in the environment; see config)")
	}
	if sealer == nil {
		return nil, errors.New("sql backend: sealer is required")
	}
	table := cfg.Table
	if table == "" {
		table = DefaultTable
	}
	if !identPattern.MatchString(table) {
		return nil, fmt.Errorf("sql backend: table %q must match %s", table, identPattern)
	}
	if cfg.Schema != "" && !identPattern.MatchString(cfg.Schema) {
		return nil, fmt.Errorf("sql backend: schema %q must match %s", cfg.Schema, identPattern)
	}

	client := o.client
	if client == nil {
		var err error
		if client, err = newClient(ctx, cfg, table); err != nil {
			return nil, err
		}
	}
	return &Store{
		client: client,
		sealer: sealer,
		table:  table,
		schema: cfg.Schema,
	}, nil
}

// newClient builds a real pgxpool-backed api for cfg.
func newClient(ctx context.Context, cfg Config, table string) (api, error) {
	pool, err := pgxpool.New(ctx, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("sql backend: connect: %w", err)
	}
	return &pgxDB{pool: pool, qualified: qualify(cfg.Schema, table), schema: cfg.Schema}, nil
}

// Name returns "postgres".
func (s *Store) Name() string { return "postgres" }

// Table returns the table holding the records.
func (s *Store) Table() string { return s.table }

// Reserve claims name by inserting a sealed reservation row with ON CONFLICT
// (name) DO NOTHING. The database rejects the write when a row already exists,
// so Reserve returns false without error in that case.
func (s *Store) Reserve(ctx context.Context, name string) (bool, error) {
	if err := ValidateName(name); err != nil {
		return false, err
	}
	if err := s.ensure(ctx); err != nil {
		return false, err
	}
	res := state.NewReservation()
	res.Spec.Name = name
	record, err := s.sealer.Seal(res)
	if err != nil {
		return false, fmt.Errorf("sql backend: seal reservation for %s: %w", name, err)
	}
	inserted, err := s.client.reserve(ctx, name, record)
	if err != nil {
		return false, fmt.Errorf("sql backend: reserve %s: %w", name, err)
	}
	return inserted, nil
}

// Load returns the record for name, or backend.ErrNotFound.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	b, err := s.client.load(ctx, name)
	if err != nil {
		if errors.Is(err, errNoRow) {
			return nil, fmt.Errorf("sql backend: %s: %w", name, backend.ErrNotFound)
		}
		return nil, fmt.Errorf("sql backend: load %s: %w", name, err)
	}
	return b, nil
}

// Save writes the record for name, replacing any reservation or previous
// record. It upserts inside a row-locking transaction; the last committed
// writer wins.
func (s *Store) Save(ctx context.Context, name string, record []byte) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if err := s.client.save(ctx, name, record); err != nil {
		return fmt.Errorf("sql backend: save %s: %w", name, err)
	}
	return nil
}

// Delete removes the record for name, or returns backend.ErrNotFound. DELETE
// reports the affected row count, so no prior read is needed to keep the
// not-found contract of the other backends.
func (s *Store) Delete(ctx context.Context, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if err := s.client.remove(ctx, name); err != nil {
		if errors.Is(err, errNoRow) {
			return fmt.Errorf("sql backend: %s: %w", name, backend.ErrNotFound)
		}
		return fmt.Errorf("sql backend: delete %s: %w", name, err)
	}
	return nil
}

// List returns the names of every record in the table, sorted. Rows whose name
// is not a valid cluster name are ignored, so a row inserted by hand is never
// mistaken for a cluster.
func (s *Store) List(ctx context.Context) ([]string, error) {
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := s.client.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("sql backend: list: %w", err)
	}
	names := make([]string, 0, len(rows))
	for _, name := range rows {
		if ValidateName(name) != nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Close releases the underlying connection pool.
func (s *Store) Close() error { return s.client.Close() }

// ValidateName reports whether name is usable as a cluster name: it must match
// ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$, the same shape the file, proxmox, s3 and
// gcs backends accept.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("sql backend: invalid cluster name %q: must match %s", name, namePattern)
	}
	return nil
}

// qualify returns the double-quoted, optionally schema-qualified table name.
// Both identifiers are validated by New before this is reached.
func qualify(schema, table string) string {
	if schema == "" {
		return `"` + table + `"`
	}
	return `"` + schema + `"."` + table + `"`
}

// pgxDB is the real api, backed by a *pgxpool.Pool.
type pgxDB struct {
	pool      *pgxpool.Pool
	qualified string // double-quoted schema.table
	schema    string
}

func (d *pgxDB) ensure(ctx context.Context) error {
	if d.schema != "" {
		if _, err := d.pool.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS "`+d.schema+`"`); err != nil && !isConcurrentCreate(err) {
			return err
		}
	}
	_, err := d.pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+d.qualified+` (
		name text PRIMARY KEY,
		record bytea NOT NULL,
		updated_at timestamptz NOT NULL DEFAULT now()
	)`)
	if err != nil && !isConcurrentCreate(err) {
		return err
	}
	return nil
}

// isConcurrentCreate reports whether err is the catalog race PostgreSQL can
// raise when two sessions run CREATE ... IF NOT EXISTS for the same schema or
// table at once: IF NOT EXISTS checks then creates, and the loser hits a
// duplicate in pg_namespace/pg_type/pg_class rather than seeing the object. The
// object exists afterwards either way, so it is safe to treat as success. See
// the PostgreSQL docs note on IF NOT EXISTS not being race-free.
func isConcurrentCreate(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "23505", // unique_violation (pg_namespace/pg_type catalog index)
		"42P06", // duplicate_schema
		"42P07": // duplicate_table
		return true
	}
	return false
}

func (d *pgxDB) reserve(ctx context.Context, name string, record []byte) (bool, error) {
	tag, err := d.pool.Exec(ctx,
		`INSERT INTO `+d.qualified+` (name, record, updated_at) VALUES ($1, $2, now())
		 ON CONFLICT (name) DO NOTHING`, name, record)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (d *pgxDB) save(ctx context.Context, name string, record []byte) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Take the row lock when the row already exists so concurrent Saves of the
	// same cluster serialise here instead of racing on the upsert.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM `+d.qualified+` WHERE name = $1 FOR UPDATE`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO `+d.qualified+` (name, record, updated_at) VALUES ($1, $2, now())
		 ON CONFLICT (name) DO UPDATE SET record = EXCLUDED.record, updated_at = now()`, name, record); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (d *pgxDB) load(ctx context.Context, name string) ([]byte, error) {
	var record []byte
	err := d.pool.QueryRow(ctx, `SELECT record FROM `+d.qualified+` WHERE name = $1`, name).Scan(&record)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoRow
	}
	if err != nil {
		return nil, err
	}
	return record, nil
}

func (d *pgxDB) remove(ctx context.Context, name string) error {
	tag, err := d.pool.Exec(ctx, `DELETE FROM `+d.qualified+` WHERE name = $1`, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNoRow
	}
	return nil
}

func (d *pgxDB) list(ctx context.Context) ([]string, error) {
	rows, err := d.pool.Query(ctx, `SELECT name FROM `+d.qualified+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (d *pgxDB) Close() error {
	d.pool.Close()
	return nil
}
