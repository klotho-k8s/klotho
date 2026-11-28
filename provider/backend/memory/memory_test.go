package memory

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// fakeSealer seals a reservation to deterministic opaque bytes, including a null
// byte so non-text records are exercised.
type fakeSealer struct{}

func (fakeSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name + "\x00"), nil
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(fakeSealer{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewValidation(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Error("nil sealer accepted")
	}
	s := newStore(t)
	if s.Name() != "memory" {
		t.Errorf("Name = %q, want memory", s.Name())
	}
}

func TestReserveIsAtomic(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	ok, err := s.Reserve(ctx, "demo")
	if err != nil || !ok {
		t.Fatalf("first Reserve = %v, %v; want true, nil", ok, err)
	}
	// A second Reserve of the same name loses, without error.
	ok, err = s.Reserve(ctx, "demo")
	if err != nil {
		t.Fatalf("second Reserve error = %v; want nil", err)
	}
	if ok {
		t.Fatal("second Reserve = true; want false (name already taken)")
	}
}

// TestConcurrentReserve proves exactly one of many concurrent callers wins the
// same name.
func TestConcurrentReserve(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	const n = 50
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			ok, err := s.Reserve(ctx, "race")
			if err != nil {
				t.Errorf("Reserve error = %v", err)
				return
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("winners = %d; want exactly 1", wins)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	s := newStore(t)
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

func TestSaveWithoutReserve(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	record := []byte("first-write")
	if err := s.Save(ctx, "solo", record); err != nil {
		t.Fatalf("Save of new key = %v; want nil", err)
	}
	got, err := s.Load(ctx, "solo")
	if err != nil || !bytes.Equal(got, record) {
		t.Fatalf("Load = %q, %v; want %q", got, err, record)
	}
}

// TestCopyOnStore proves mutating the caller's slice after Save never corrupts
// the stored record.
func TestCopyOnStore(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	record := []byte("original")
	if err := s.Save(ctx, "demo", record); err != nil {
		t.Fatal(err)
	}
	for i := range record {
		record[i] = 'X'
	}
	got, err := s.Load(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("original")) {
		t.Errorf("stored record was mutated through the caller's slice: %q", got)
	}
}

// TestCopyOnLoad proves mutating the slice returned by Load never corrupts the
// store.
func TestCopyOnLoad(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.Save(ctx, "demo", []byte("original")); err != nil {
		t.Fatal(err)
	}
	first, err := s.Load(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	for i := range first {
		first[i] = 'X'
	}
	second, err := s.Load(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(second, []byte("original")) {
		t.Errorf("stored record was mutated through a Load result: %q", second)
	}
}

func TestLoadMissingIsNotFound(t *testing.T) {
	s := newStore(t)
	_, err := s.Load(context.Background(), "ghost")
	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Load of missing = %v; want backend.ErrNotFound", err)
	}
}

func TestDelete(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "demo"); err != nil {
		t.Fatalf("Delete = %v; want nil", err)
	}
	// Deleting again reports not found, matching the other backends.
	if err := s.Delete(ctx, "demo"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second Delete = %v; want backend.ErrNotFound", err)
	}
}

func TestList(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	for _, n := range []string{"beta", "alpha", "gamma"} {
		if _, err := s.Reserve(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "beta", "gamma"}; strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestListEmpty(t *testing.T) {
	s := newStore(t)
	names, err := s.List(context.Background())
	if err != nil {
		t.Fatalf("List = %v", err)
	}
	if len(names) != 0 {
		t.Errorf("List of empty store = %v, want []", names)
	}
}

func TestInvalidNamesRejected(t *testing.T) {
	s := newStore(t)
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
}
