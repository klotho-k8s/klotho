package secretmanager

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

// fakeDriver is an in-memory driver: just enough of a secret manager for the
// Store, including the create-only semantics Reserve depends on. It stands in
// for all three clouds so the shared Store logic is tested once.
type fakeDriver struct {
	mu      sync.Mutex
	secrets map[string][]byte

	creates, puts, gets, removes, lists int

	// prov is what provider() returns.
	prov string
	// nameErr, when set, is returned by validateSecretName for any name
	// containing it, so name-validation rejection can be exercised.
	nameErr string
	// failPut makes put of this secret fail, to test that a write error is
	// surfaced rather than swallowed.
	failPut string
}

func newFakeDriver() *fakeDriver { return &fakeDriver{secrets: map[string][]byte{}, prov: "fake"} }

func (f *fakeDriver) provider() string { return f.prov }

func (f *fakeDriver) validateSecretName(secret string) error {
	if f.nameErr != "" && strings.Contains(secret, f.nameErr) {
		return errors.New("bad secret name")
	}
	return nil
}

func (f *fakeDriver) create(_ context.Context, secret string, value []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if _, exists := f.secrets[secret]; exists {
		return false, nil
	}
	f.secrets[secret] = value
	return true, nil
}

func (f *fakeDriver) put(_ context.Context, secret string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	if secret == f.failPut {
		return errors.New("boom")
	}
	f.secrets[secret] = value
	return nil
}

func (f *fakeDriver) get(_ context.Context, secret string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	v, ok := f.secrets[secret]
	if !ok {
		return nil, errSecretNotFound
	}
	return v, nil
}

func (f *fakeDriver) remove(_ context.Context, secret string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes++
	if _, ok := f.secrets[secret]; !ok {
		return errSecretNotFound
	}
	delete(f.secrets, secret)
	return nil
}

func (f *fakeDriver) list(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	var names []string
	for k := range f.secrets {
		names = append(names, k)
	}
	return names, nil
}

func (f *fakeDriver) Close() error { return nil }

// fakeSealer seals a reservation to deterministic opaque bytes. The store
// treats the result as opaque, so this never needs real encryption.
type fakeSealer struct{}

func (fakeSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

func newStore(t *testing.T) (*Store, *fakeDriver) {
	t.Helper()
	fake := newFakeDriver()
	s, err := New(context.Background(), Config{Provider: "fake"}, fakeSealer{}, withDriver(fake))
	if err != nil {
		t.Fatal(err)
	}
	return s, fake
}

func TestReserveIsAtomic(t *testing.T) {
	s, fake := newStore(t)
	ctx := context.Background()

	ok, err := s.Reserve(ctx, "demo")
	if err != nil || !ok {
		t.Fatalf("first Reserve = %v, %v; want true, nil", ok, err)
	}
	// The reservation is stored under the prefixed secret name with a body.
	if _, exists := fake.secrets["klotho-state-demo"]; !exists {
		t.Fatalf("reservation secret not written; have %v", keysOf(fake))
	}

	// A second Reserve of the same name loses: the create is rejected.
	ok, err = s.Reserve(ctx, "demo")
	if err != nil {
		t.Fatalf("second Reserve error = %v; want nil", err)
	}
	if ok {
		t.Fatal("second Reserve = true; want false (name already taken)")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	s, _ := newStore(t)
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
	s, _ := newStore(t)
	_, err := s.Load(context.Background(), "ghost")
	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Load of missing = %v; want backend.ErrNotFound", err)
	}
}

func TestDelete(t *testing.T) {
	s, fake := newStore(t)
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "demo"); err != nil {
		t.Fatalf("Delete = %v; want nil", err)
	}
	if len(fake.secrets) != 0 {
		t.Errorf("secrets after Delete = %v", keysOf(fake))
	}
	// Deleting again reports not found, matching the other backends.
	if err := s.Delete(ctx, "demo"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second Delete = %v; want backend.ErrNotFound", err)
	}
}

func TestList(t *testing.T) {
	s, fake := newStore(t)
	ctx := context.Background()
	for _, n := range []string{"beta", "alpha", "gamma"} {
		if _, err := s.Reserve(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// Noise the store should ignore: a secret without the klotho prefix, and
	// one with the prefix but an invalid cluster name.
	fake.secrets["other-secret"] = []byte("x")
	fake.secrets["klotho-state-not/valid"] = []byte("x")
	fake.secrets["unrelated-klotho-state-demo"] = []byte("x")

	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "beta", "gamma"}; strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestInvalidNamesRejectedWithoutRequests(t *testing.T) {
	s, fake := newStore(t)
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
	if fake.creates+fake.gets+fake.removes != 0 {
		t.Errorf("requests were sent for invalid names: %+v", fake)
	}
}

func TestDriverNameValidationRejectsWithoutRequests(t *testing.T) {
	fake := newFakeDriver()
	// Reject any secret name carrying a dot, as GCP and Azure do.
	fake.nameErr = "."
	s, err := New(context.Background(), Config{Provider: "fake"}, fakeSealer{}, withDriver(fake))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// A cluster name the shared shape allows but the driver forbids.
	if _, err := s.Reserve(ctx, "has.dot"); err == nil {
		t.Error("Reserve of a driver-forbidden name accepted")
	}
	if fake.creates != 0 {
		t.Errorf("a request was sent for a driver-forbidden name: %+v", fake)
	}
}

func TestSaveErrorSurfaces(t *testing.T) {
	s, fake := newStore(t)
	fake.failPut = "klotho-state-demo"
	err := s.Save(context.Background(), "demo", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Save error = %v; want it to carry the underlying failure", err)
	}
}

func TestNewValidation(t *testing.T) {
	ctx := context.Background()
	// A nil sealer is rejected.
	if _, err := New(ctx, Config{Provider: "fake"}, nil, withDriver(newFakeDriver())); err == nil {
		t.Error("nil sealer accepted")
	}
	// An unknown provider is rejected (no driver passed, so newDriver runs).
	if _, err := New(ctx, Config{Provider: "oracle"}, fakeSealer{}); err == nil {
		t.Error("unknown provider accepted")
	}
	// An empty provider is rejected.
	if _, err := New(ctx, Config{}, fakeSealer{}); err == nil {
		t.Error("empty provider accepted")
	}
	s, err := New(ctx, Config{Provider: "fake"}, fakeSealer{}, withDriver(newFakeDriver()))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != "secret-manager" || s.Provider() != "fake" {
		t.Errorf("defaults: name=%q provider=%q", s.Name(), s.Provider())
	}
}

func keysOf(f *fakeDriver) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k := range f.secrets {
		keys = append(keys, k)
	}
	return keys
}
