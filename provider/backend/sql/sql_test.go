package sql

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// fakeDB is an in-memory api: just enough of PostgreSQL for the store,
// including the ON CONFLICT DO NOTHING semantics that Reserve depends on and
// the not-found reporting of load and remove.
type fakeDB struct {
	mu   sync.Mutex
	rows map[string][]byte

	ensures, reserves, saves, loads, removes, lists int

	// failSave makes save of this name fail with a generic error, to test that
	// a write error is surfaced rather than swallowed.
	failSave string
}

func newFakeDB() *fakeDB { return &fakeDB{rows: map[string][]byte{}} }

func (f *fakeDB) ensure(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures++
	return nil
}

func (f *fakeDB) reserve(_ context.Context, name string, record []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserves++
	if _, exists := f.rows[name]; exists {
		return false, nil
	}
	f.rows[name] = append([]byte(nil), record...)
	return true, nil
}

func (f *fakeDB) save(_ context.Context, name string, record []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	if name == f.failSave {
		return errors.New("boom")
	}
	f.rows[name] = append([]byte(nil), record...)
	return nil
}

func (f *fakeDB) load(_ context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	record, ok := f.rows[name]
	if !ok {
		return nil, errNoRow
	}
	return append([]byte(nil), record...), nil
}

func (f *fakeDB) remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes++
	if _, ok := f.rows[name]; !ok {
		return errNoRow
	}
	delete(f.rows, name)
	return nil
}

func (f *fakeDB) list(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	var names []string
	for k := range f.rows {
		names = append(names, k)
	}
	sort.Strings(names)
	return names, nil
}

func (f *fakeDB) Close() error { return nil }

// fakeSealer seals a reservation to deterministic opaque bytes. The store
// treats the result as opaque, so this never needs real encryption.
type fakeSealer struct{}

func (fakeSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

func newStore(t *testing.T, cfg Config) (*Store, *fakeDB) {
	t.Helper()
	fake := newFakeDB()
	cfg.DSN = "postgres://unused"
	s, err := New(context.Background(), cfg, fakeSealer{}, withAPI(fake))
	if err != nil {
		t.Fatal(err)
	}
	return s, fake
}

func TestReserveIsAtomic(t *testing.T) {
	s, fake := newStore(t, Config{})
	ctx := context.Background()

	ok, err := s.Reserve(ctx, "demo")
	if err != nil || !ok {
		t.Fatalf("first Reserve = %v, %v; want true, nil", ok, err)
	}
	if _, exists := fake.rows["demo"]; !exists {
		t.Fatalf("reservation row not written; rows = %v", keysOf(fake))
	}

	// A second Reserve of the same name loses: the ON CONFLICT DO NOTHING
	// insert affects no row.
	ok, err = s.Reserve(ctx, "demo")
	if err != nil {
		t.Fatalf("second Reserve error = %v; want nil", err)
	}
	if ok {
		t.Fatal("second Reserve = true; want false (name already taken)")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	s, _ := newStore(t, Config{})
	ctx := context.Background()
	record := []byte("AGE-ENCRYPTED-OPAQUE-RECORD\x00\x01\x02")

	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, "demo", record); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, record) {
		t.Errorf("Load = %q, want %q", got, record)
	}
}

func TestLoadMissingIsNotFound(t *testing.T) {
	s, _ := newStore(t, Config{})
	_, err := s.Load(context.Background(), "ghost")
	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Load of missing = %v; want backend.ErrNotFound", err)
	}
}

func TestDelete(t *testing.T) {
	s, fake := newStore(t, Config{})
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "demo"); err != nil {
		t.Fatalf("Delete = %v; want nil", err)
	}
	if len(fake.rows) != 0 {
		t.Errorf("rows after Delete = %v", keysOf(fake))
	}
	// Deleting again reports not found, matching the file, proxmox, s3 and gcs
	// backends.
	if err := s.Delete(ctx, "demo"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second Delete = %v; want backend.ErrNotFound", err)
	}
}

func TestList(t *testing.T) {
	s, fake := newStore(t, Config{})
	ctx := context.Background()
	for _, n := range []string{"beta", "alpha", "gamma"} {
		if _, err := s.Reserve(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// A row inserted by hand whose name is not a valid cluster name is ignored.
	fake.rows["not a cluster"] = []byte("x")

	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "beta", "gamma"}; strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestInvalidNamesRejectedWithoutQueries(t *testing.T) {
	s, fake := newStore(t, Config{})
	ctx := context.Background()
	for _, name := range []string{"", ".", "..", "a/b", "-a", strings.Repeat("a", 64)} {
		if _, err := s.Reserve(ctx, name); err == nil {
			t.Errorf("Reserve(%q) accepted", name)
		}
		if _, err := s.Load(ctx, name); err == nil {
			t.Errorf("Load(%q) accepted", name)
		}
		if err := s.Delete(ctx, name); err == nil {
			t.Errorf("Delete(%q) accepted", name)
		}
	}
	if fake.ensures+fake.reserves+fake.saves+fake.loads+fake.removes != 0 {
		t.Errorf("queries were sent for invalid names: %+v", fake)
	}
}

func TestSaveErrorSurfaces(t *testing.T) {
	s, fake := newStore(t, Config{})
	fake.failSave = "demo"
	err := s.Save(context.Background(), "demo", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Save error = %v; want it to carry the underlying failure", err)
	}
}

func TestNewValidation(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range map[string]Config{
		"no dsn":       {},
		"bad table":    {DSN: "postgres://x", Table: "bad table"},
		"bad schema":   {DSN: "postgres://x", Schema: "1bad"},
		"inject table": {DSN: "postgres://x", Table: "t; DROP TABLE x"},
	} {
		if _, err := New(ctx, cfg, fakeSealer{}, withAPI(newFakeDB())); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(ctx, Config{DSN: "postgres://x"}, nil, withAPI(newFakeDB())); err == nil {
		t.Error("nil sealer accepted")
	}
	s, err := New(ctx, Config{DSN: "postgres://x"}, fakeSealer{}, withAPI(newFakeDB()))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != "postgres" || s.Table() != DefaultTable || s.schema != "" {
		t.Errorf("defaults: %+v", s)
	}
}

func TestQualify(t *testing.T) {
	for _, tc := range []struct {
		schema, table, want string
	}{
		{"", "klotho_state", `"klotho_state"`},
		{"klotho", "state", `"klotho"."state"`},
	} {
		if got := qualify(tc.schema, tc.table); got != tc.want {
			t.Errorf("qualify(%q, %q) = %q, want %q", tc.schema, tc.table, got, tc.want)
		}
	}
}

func keysOf(f *fakeDB) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k := range f.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
