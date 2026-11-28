package consul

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

// fakeKV is an in-memory kv: just enough of the Consul KV store for the store,
// including the check-and-set semantics of ModifyIndex that Reserve and Save
// depend on. Each entry keeps a monotonically rising ModifyIndex so a CAS can
// detect a racing writer.
type fakeKV struct {
	mu      sync.Mutex
	entries map[string]*fakeEntry
	counter uint64

	gets, swaps, removes, lists int

	// failGet, failSwap and failRemove make the matching operation on this key
	// fail with a generic error, to test that an error is surfaced rather than
	// swallowed.
	failGet, failSwap, failRemove string

	// beforeSwap runs inside swap, before the precondition is evaluated, so a
	// test can inject a racing write and exercise the CAS-conflict retry.
	beforeSwap func(key string)
}

type fakeEntry struct {
	value []byte
	index uint64
}

func newFakeKV() *fakeKV { return &fakeKV{entries: map[string]*fakeEntry{}} }

func (f *fakeKV) swap(_ context.Context, key string, value []byte, index uint64) (bool, error) {
	if f.beforeSwap != nil {
		f.beforeSwap(key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.swaps++
	if key == f.failSwap {
		return false, errors.New("boom")
	}
	cur, exists := f.entries[key]
	var curIndex uint64
	if exists {
		curIndex = cur.index
	}
	// index 0 means create-only; otherwise it must equal the current index.
	if index != curIndex {
		return false, nil
	}
	f.counter++
	f.entries[key] = &fakeEntry{value: append([]byte(nil), value...), index: f.counter}
	return true, nil
}

func (f *fakeKV) get(_ context.Context, key string) ([]byte, uint64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if key == f.failGet {
		return nil, 0, false, errors.New("boom")
	}
	e, ok := f.entries[key]
	if !ok {
		return nil, 0, false, nil
	}
	return append([]byte(nil), e.value...), e.index, true, nil
}

func (f *fakeKV) remove(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes++
	if key == f.failRemove {
		return errors.New("boom")
	}
	delete(f.entries, key)
	return nil
}

func (f *fakeKV) list(_ context.Context, prefix string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	var keys []string
	for k := range f.entries {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// fakeSealer seals a reservation to deterministic opaque bytes. The store
// treats the result as opaque, so this never needs real encryption.
type fakeSealer struct{}

func (fakeSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

func newStore(t *testing.T, cfg Config) (*Store, *fakeKV) {
	t.Helper()
	fake := newFakeKV()
	s, err := New(context.Background(), cfg, fakeSealer{}, withKV(fake))
	if err != nil {
		t.Fatal(err)
	}
	return s, fake
}

func TestReserveIsAtomic(t *testing.T) {
	s, fake := newStore(t, Config{Prefix: "clusters"})
	ctx := context.Background()

	ok, err := s.Reserve(ctx, "demo")
	if err != nil || !ok {
		t.Fatalf("first Reserve = %v, %v; want true, nil", ok, err)
	}
	// The reservation is stored under the prefixed key with a body.
	if _, exists := fake.entries["clusters/demo.record"]; !exists {
		t.Fatalf("reservation key not written; keys = %v", keysOf(fake))
	}

	// A second Reserve of the same name loses: the create-only CAS is rejected.
	ok, err = s.Reserve(ctx, "demo")
	if err != nil {
		t.Fatalf("second Reserve error = %v; want nil", err)
	}
	if ok {
		t.Fatal("second Reserve = true; want false (name already taken)")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	s, _ := newStore(t, Config{Prefix: "clusters"})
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

func TestSaveCreatesWhenAbsent(t *testing.T) {
	// Save without a prior Reserve writes with a create-only CAS and succeeds.
	s, _ := newStore(t, Config{})
	ctx := context.Background()
	if err := s.Save(ctx, "solo", []byte("x")); err != nil {
		t.Fatalf("Save of absent key = %v; want nil", err)
	}
	got, err := s.Load(ctx, "solo")
	if err != nil || string(got) != "x" {
		t.Fatalf("Load after Save = %q, %v", got, err)
	}
}

func TestSaveRetriesOnConflict(t *testing.T) {
	s, fake := newStore(t, Config{Prefix: "p"})
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}

	// Inject one racing write the first time Save swaps: Save reads an index,
	// the racer bumps it, Save's CAS fails and it must retry against the new
	// index. The hook disarms itself so the retry can win.
	var once sync.Once
	fake.beforeSwap = func(key string) {
		if key != "p/demo.record" {
			return
		}
		once.Do(func() {
			// A direct store that moves the ModifyIndex out from under Save.
			fake.mu.Lock()
			fake.counter++
			fake.entries[key] = &fakeEntry{value: []byte("racer"), index: fake.counter}
			fake.mu.Unlock()
		})
	}

	if err := s.Save(ctx, "demo", []byte("mine")); err != nil {
		t.Fatalf("Save with one conflict = %v; want nil after retry", err)
	}
	got, err := s.Load(ctx, "demo")
	if err != nil || string(got) != "mine" {
		t.Fatalf("Load after retried Save = %q, %v; want \"mine\"", got, err)
	}
	// The first CAS failed and a second succeeded, so swap ran at least twice
	// beyond the reservation.
	if fake.swaps < 3 {
		t.Errorf("swaps = %d; want the conflict to have forced a retry", fake.swaps)
	}
}

func TestSaveGivesUpAfterPersistentConflict(t *testing.T) {
	s, fake := newStore(t, Config{})
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	// Every swap attempt is preceded by a racing write, so the CAS never wins.
	fake.beforeSwap = func(key string) {
		if key != "demo.record" {
			return
		}
		fake.mu.Lock()
		fake.counter++
		fake.entries[key] = &fakeEntry{value: []byte("racer"), index: fake.counter}
		fake.mu.Unlock()
	}
	err := s.Save(ctx, "demo", []byte("mine"))
	if err == nil || !strings.Contains(err.Error(), "conflicting writes") {
		t.Fatalf("Save under persistent conflict = %v; want a give-up error", err)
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
	s, fake := newStore(t, Config{Prefix: "clusters"})
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "demo"); err != nil {
		t.Fatalf("Delete = %v; want nil", err)
	}
	if len(fake.entries) != 0 {
		t.Errorf("entries after Delete = %v", keysOf(fake))
	}
	// Deleting again reports not found, matching the file, proxmox, s3 and gcs
	// backends.
	if err := s.Delete(ctx, "demo"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second Delete = %v; want backend.ErrNotFound", err)
	}
}

func TestList(t *testing.T) {
	s, fake := newStore(t, Config{Prefix: "clusters"})
	ctx := context.Background()
	for _, n := range []string{"beta", "alpha", "gamma"} {
		if _, err := s.Reserve(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// Noise the store should ignore: a key outside the prefix, a key under the
	// prefix without the suffix, and a nested key.
	fake.entries["other/x.record"] = &fakeEntry{value: []byte("x")}
	fake.entries["clusters/not-a-record.txt"] = &fakeEntry{value: []byte("x")}
	fake.entries["clusters/sub/dir.record"] = &fakeEntry{value: []byte("x")}

	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "beta", "gamma"}; strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestListNoPrefix(t *testing.T) {
	s, _ := newStore(t, Config{})
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "solo"); err != nil {
		t.Fatal(err)
	}
	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "solo" {
		t.Errorf("List = %v, want [solo]", names)
	}
}

func TestKeyLayout(t *testing.T) {
	for _, tc := range []struct {
		prefix, name, want string
	}{
		{"", "demo", "demo.record"},
		{"clusters", "demo", "clusters/demo.record"},
		{"/a/b/", "demo", "a/b/demo.record"},
	} {
		s := &Store{prefix: strings.Trim(tc.prefix, "/")}
		got, err := s.key(tc.name)
		if err != nil || got != tc.want {
			t.Errorf("key(prefix=%q, %q) = %q, %v; want %q", tc.prefix, tc.name, got, err, tc.want)
		}
	}
}

func TestInvalidNamesRejectedWithoutRequests(t *testing.T) {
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
	if fake.gets+fake.swaps+fake.removes != 0 {
		t.Errorf("requests were sent for invalid names: %+v", fake)
	}
}

func TestSaveErrorSurfaces(t *testing.T) {
	s, fake := newStore(t, Config{Prefix: "p"})
	fake.failSwap = "p/demo.record"
	err := s.Save(context.Background(), "demo", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Save error = %v; want it to carry the underlying failure", err)
	}
}

func TestNewValidation(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range map[string]Config{
		"bad scheme endpoint": {Address: "ftp://consul:8500"},
		"schemeless url":      {Address: "http://"},
	} {
		if _, err := New(ctx, cfg, fakeSealer{}, withKV(newFakeKV())); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(ctx, Config{}, nil, withKV(newFakeKV())); err == nil {
		t.Error("nil sealer accepted")
	}
	// A bare host:port and an http(s) URL are both fine.
	for _, addr := range []string{"", "consul.example:8500", "https://consul.example:8501"} {
		if _, err := New(ctx, Config{Address: addr}, fakeSealer{}, withKV(newFakeKV())); err != nil {
			t.Errorf("New(address=%q) = %v; want nil", addr, err)
		}
	}
	s, err := New(ctx, Config{Prefix: "/x/"}, fakeSealer{}, withKV(newFakeKV()))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != "consul" || s.prefix != "x" {
		t.Errorf("defaults: %+v", s)
	}
}

func keysOf(f *fakeKV) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k := range f.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
