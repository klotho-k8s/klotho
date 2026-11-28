package dynamodb

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsddb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// fakeDDB is an in-memory api: just enough of DynamoDB for the store, including
// the condition semantics Reserve, Delete and SaveCAS depend on.
type fakeDDB struct {
	mu    sync.Mutex
	items map[string]map[string]ddbtypes.AttributeValue

	puts, gets, deletes, scans int

	// failPut makes PutItem of this name fail with a generic (non-condition)
	// error, to test that a write error is surfaced rather than swallowed.
	failPut string
}

func newFakeDDB() *fakeDDB {
	return &fakeDDB{items: map[string]map[string]ddbtypes.AttributeValue{}}
}

func nameOfKey(m map[string]ddbtypes.AttributeValue) string {
	if v, ok := m[AttrName].(*ddbtypes.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func (f *fakeDDB) PutItem(_ context.Context, in *awsddb.PutItemInput, _ ...func(*awsddb.Options)) (*awsddb.PutItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	name := nameOfKey(in.Item)
	if name == f.failPut {
		return nil, errors.New("boom")
	}
	existing, exists := f.items[name]
	if in.ConditionExpression != nil {
		switch *in.ConditionExpression {
		case condNotExists:
			if exists {
				return nil, conditionFailed()
			}
		case condVersion:
			want := in.ExpressionAttributeValues[":want"].(*ddbtypes.AttributeValueMemberN).Value
			if !exists || versionOf(existing) != parseN(want) {
				return nil, conditionFailed()
			}
		}
	}
	f.items[name] = in.Item
	return &awsddb.PutItemOutput{}, nil
}

func (f *fakeDDB) GetItem(_ context.Context, in *awsddb.GetItemInput, _ ...func(*awsddb.Options)) (*awsddb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	it, ok := f.items[nameOfKey(in.Key)]
	if !ok {
		return &awsddb.GetItemOutput{}, nil
	}
	return &awsddb.GetItemOutput{Item: it}, nil
}

func (f *fakeDDB) DeleteItem(_ context.Context, in *awsddb.DeleteItemInput, _ ...func(*awsddb.Options)) (*awsddb.DeleteItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	name := nameOfKey(in.Key)
	if in.ConditionExpression != nil && *in.ConditionExpression == condExists {
		if _, ok := f.items[name]; !ok {
			return nil, conditionFailed()
		}
	}
	delete(f.items, name)
	return &awsddb.DeleteItemOutput{}, nil
}

func (f *fakeDDB) Scan(_ context.Context, _ *awsddb.ScanInput, _ ...func(*awsddb.Options)) (*awsddb.ScanOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scans++
	out := &awsddb.ScanOutput{}
	for name := range f.items {
		out.Items = append(out.Items, map[string]ddbtypes.AttributeValue{
			AttrName: &ddbtypes.AttributeValueMemberS{Value: name},
		})
	}
	return out, nil
}

func parseN(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// conditionFailed is the error DynamoDB returns when a ConditionExpression does
// not hold.
func conditionFailed() error {
	return &ddbtypes.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
}

// fakeSealer seals a reservation to deterministic opaque bytes. The store
// treats the result as opaque, so this never needs real encryption.
type fakeSealer struct{}

func (fakeSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

func newStore(t *testing.T) (*Store, *fakeDDB) {
	t.Helper()
	fake := newFakeDDB()
	s, err := New(context.Background(), Config{Table: "state"}, fakeSealer{}, withAPI(fake))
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
	if _, exists := fake.items["demo"]; !exists {
		t.Fatalf("reservation item not written; items = %v", keysOf(fake))
	}

	// A second Reserve of the same name loses: the conditional PutItem is rejected.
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
	if len(fake.items) != 0 {
		t.Errorf("items after Delete = %v", keysOf(fake))
	}
	// Deleting again reports not found, matching the file and proxmox backends.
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
	// Noise the store should ignore: an item written by hand whose name is not a
	// valid cluster name.
	fake.items["not a cluster"] = item("not a cluster", []byte("x"), 1)

	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha", "beta", "gamma"}; strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestCompareAndSwap(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if _, err := s.Reserve(ctx, "demo"); err != nil {
		t.Fatal(err)
	}

	// Reserve wrote version 1; a CAS against 1 wins and advances to 2.
	_, version, err := s.LoadVersion(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("version after Reserve = %d, want 1", version)
	}
	ok, err := s.SaveCAS(ctx, "demo", []byte("v2"), version)
	if err != nil || !ok {
		t.Fatalf("first SaveCAS = %v, %v; want true, nil", ok, err)
	}

	// A second CAS against the stale version 1 loses: another writer advanced it.
	ok, err = s.SaveCAS(ctx, "demo", []byte("stale"), version)
	if err != nil {
		t.Fatalf("stale SaveCAS error = %v; want nil", err)
	}
	if ok {
		t.Fatal("stale SaveCAS = true; want false (version moved on)")
	}

	// The winning write is intact and the version advanced.
	got, version, err := s.LoadVersion(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("v2")) || version != 2 {
		t.Fatalf("LoadVersion = %q, %d; want \"v2\", 2", got, version)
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
		if _, err := s.SaveCAS(ctx, name, []byte("x"), 1); err == nil {
			t.Errorf("SaveCAS(%q) accepted", name)
		}
	}
	if fake.puts+fake.gets+fake.deletes != 0 {
		t.Errorf("requests were sent for invalid names: %+v", fake)
	}
}

func TestSaveErrorSurfaces(t *testing.T) {
	s, fake := newStore(t)
	fake.failPut = "demo"
	err := s.Save(context.Background(), "demo", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Save error = %v; want it to carry the underlying failure", err)
	}
}

func TestNewValidation(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range map[string]Config{
		"no table":           {AccessKeyID: "a", SecretAccessKey: "b"},
		"key without secret": {Table: "t", AccessKeyID: "a"},
		"secret without key": {Table: "t", SecretAccessKey: "s"},
		"bad endpoint":       {Table: "t", Endpoint: "localhost:8000"},
		"ftp endpoint":       {Table: "t", Endpoint: "ftp://localhost"},
	} {
		if _, err := New(ctx, cfg, fakeSealer{}, withAPI(newFakeDDB())); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(ctx, Config{Table: "t"}, nil, withAPI(newFakeDDB())); err == nil {
		t.Error("nil sealer accepted")
	}
	s, err := New(ctx, Config{Table: "t"}, fakeSealer{}, withAPI(newFakeDDB()))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != "dynamodb" || s.Table() != "t" {
		t.Errorf("defaults: %+v", s)
	}
}

func keysOf(f *fakeDDB) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k := range f.items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
