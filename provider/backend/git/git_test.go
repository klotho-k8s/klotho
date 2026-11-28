package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// fakeSealer seals a reservation to deterministic opaque bytes. The store
// treats the result as opaque, so this never needs real encryption.
type fakeSealer struct{}

func (fakeSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

// bareRepo initialises an empty bare repository in a temp dir and returns its
// path, usable as a store URL. go-git pushes to it over the filesystem, so the
// tests need no network.
func bareRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := gogit.PlainInit(dir, true); err != nil {
		t.Fatalf("init bare repo: %v", err)
	}
	return dir
}

// newStore builds a store whose working copy is a fresh temp dir, with no auth
// (the URL is a local bare repo) and a small retry bound.
func newStore(t *testing.T, url string, cfg Config) *Store {
	t.Helper()
	cfg.URL = url
	if cfg.CachePath == "" {
		cfg.CachePath = t.TempDir()
	}
	s, err := New(cfg, fakeSealer{}, WithAuth(nil), withRetries(10))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestReserveSaveLoad(t *testing.T) {
	ctx := context.Background()
	url := bareRepo(t)
	s := newStore(t, url, Config{Prefix: "clusters"})

	ok, err := s.Reserve(ctx, "demo")
	if err != nil || !ok {
		t.Fatalf("Reserve = %v, %v; want true, nil", ok, err)
	}
	// A second Reserve of the same name loses.
	ok, err = s.Reserve(ctx, "demo")
	if err != nil {
		t.Fatalf("second Reserve error = %v", err)
	}
	if ok {
		t.Fatal("second Reserve = true; want false (name already taken)")
	}

	record := []byte("AGE-ENCRYPTED-OPAQUE-RECORD\x00\x01\x02")
	if err := s.Save(ctx, "demo", record); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(ctx, "demo")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !bytes.Equal(got, record) {
		t.Errorf("Load = %q, want %q", got, record)
	}
}

// TestChangesArePushed checks that a second, independent clone of the same
// remote sees what the first store committed: each op commits and pushes.
func TestChangesArePushed(t *testing.T) {
	ctx := context.Background()
	url := bareRepo(t)
	a := newStore(t, url, Config{Prefix: "clusters"})
	b := newStore(t, url, Config{Prefix: "clusters"})

	if _, err := a.Reserve(ctx, "shared"); err != nil {
		t.Fatal(err)
	}
	record := []byte("opaque")
	if err := a.Save(ctx, "shared", record); err != nil {
		t.Fatal(err)
	}
	// b is a separate working copy; it must pull a's push.
	got, err := b.Load(ctx, "shared")
	if err != nil {
		t.Fatalf("b.Load: %v", err)
	}
	if !bytes.Equal(got, record) {
		t.Errorf("b.Load = %q, want %q", got, record)
	}
}

// TestOneCommitPerChange verifies the model: one commit per Reserve/Save/Delete,
// each committed by the configured author.
func TestOneCommitPerChange(t *testing.T) {
	ctx := context.Background()
	url := bareRepo(t)
	s := newStore(t, url, Config{Prefix: "clusters", AuthorName: "tester", AuthorEmail: "t@example.com"})

	if _, err := s.Reserve(ctx, "demo"); err != nil { // commit 1
		t.Fatal(err)
	}
	if err := s.Save(ctx, "demo", []byte("x")); err != nil { // commit 2
		t.Fatal(err)
	}
	if err := s.Save(ctx, "demo", []byte("y")); err != nil { // commit 3
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "demo"); err != nil { // commit 4
		t.Fatal(err)
	}

	commits := commitLog(t, url)
	if len(commits) != 4 {
		t.Fatalf("got %d commits, want 4:\n%s", len(commits), strings.Join(messages(commits), "\n"))
	}
	wantPrefixes := []string{"klotho: delete demo", "klotho: save demo", "klotho: save demo", "klotho: reserve demo"}
	for i, c := range commits {
		if !strings.HasPrefix(c.Message, wantPrefixes[i]) {
			t.Errorf("commit %d message = %q, want prefix %q", i, c.Message, wantPrefixes[i])
		}
		if c.Author.Name != "tester" || c.Author.Email != "t@example.com" {
			t.Errorf("commit %d author = %s <%s>, want tester <t@example.com>", i, c.Author.Name, c.Author.Email)
		}
	}
}

func TestLoadMissingIsNotFound(t *testing.T) {
	s := newStore(t, bareRepo(t), Config{})
	_, err := s.Load(context.Background(), "ghost")
	if !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Load of missing = %v; want backend.ErrNotFound", err)
	}
}

func TestDeleteMissingIsNotFound(t *testing.T) {
	s := newStore(t, bareRepo(t), Config{Prefix: "clusters"})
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
	ctx := context.Background()
	s := newStore(t, bareRepo(t), Config{Prefix: "clusters"})
	for _, n := range []string{"beta", "alpha", "gamma"} {
		if _, err := s.Reserve(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	names, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := "alpha,beta,gamma"; strings.Join(names, ",") != want {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestListEmptyRepo(t *testing.T) {
	s := newStore(t, bareRepo(t), Config{Prefix: "clusters"})
	names, err := s.List(context.Background())
	if err != nil {
		t.Fatalf("List on empty repo = %v", err)
	}
	if len(names) != 0 {
		t.Errorf("List = %v, want empty", names)
	}
}

func TestListNoPrefix(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, bareRepo(t), Config{})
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

// TestConcurrentReserveOneWinner drives several independent stores (separate
// working copies, the same remote) at the same name at once. Git's ref
// compare-and-swap is the lock: exactly one push lands, and every loser reports
// not-reserved without error after its push is rejected non-fast-forward.
func TestConcurrentReserveOneWinner(t *testing.T) {
	ctx := context.Background()

	// Several rounds, each a fresh remote, so a single lucky schedule cannot pass
	// the test by accident: concurrent Reserve of one name must yield exactly one
	// winner every time.
	const rounds = 10
	for round := 0; round < rounds; round++ {
		url := bareRepo(t)

		const n = 6
		var wg sync.WaitGroup
		results := make([]bool, n)
		errs := make([]error, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				s := newStore(t, url, Config{Prefix: "clusters"})
				<-start
				results[i], errs[i] = s.Reserve(ctx, "shared")
			}(i)
		}
		close(start)
		wg.Wait()

		winners := 0
		for i := 0; i < n; i++ {
			if errs[i] != nil {
				t.Errorf("round %d store %d: Reserve error = %v", round, i, errs[i])
			}
			if results[i] {
				winners++
			}
		}
		if winners != 1 {
			t.Fatalf("round %d: got %d winners, want exactly 1", round, winners)
		}

		// The winner's claim is the only record, and it is readable.
		verify := newStore(t, url, Config{Prefix: "clusters"})
		names, err := verify.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(names, ",") != "shared" {
			t.Errorf("round %d: List after contention = %v, want [shared]", round, names)
		}
	}
}

// TestConcurrentSaveAllLand checks the Save race loop: concurrent saves of
// distinct names, from separate working copies, all eventually land (each loser
// refreshes and retries rather than giving up).
func TestConcurrentSaveAllLand(t *testing.T) {
	ctx := context.Background()
	url := bareRepo(t)

	const n = 5
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("c%d", i)
			s := newStore(t, url, Config{Prefix: "clusters"})
			<-start
			if _, err := s.Reserve(ctx, name); err != nil {
				errs[i] = err
				return
			}
			errs[i] = s.Save(ctx, name, []byte(name))
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Errorf("store %d: %v", i, errs[i])
		}
	}
	verify := newStore(t, url, Config{Prefix: "clusters"})
	names, err := verify.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := "c0,c1,c2,c3,c4"; strings.Join(names, ",") != want {
		t.Errorf("List = %v, want %v", names, want)
	}
}

func TestInvalidNamesRejected(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, bareRepo(t), Config{})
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

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{}, fakeSealer{}); err == nil {
		t.Error("empty URL accepted")
	}
	if _, err := New(Config{URL: "https://host/repo.git"}, nil); err == nil {
		t.Error("nil sealer accepted")
	}
	for _, bad := range []string{
		"https://user:tok@host/repo.git",
		"https://x-access-token@host/repo.git",
		"ssh://git:secret@host/repo.git",
	} {
		if _, err := New(Config{URL: bad}, fakeSealer{}); err == nil {
			t.Errorf("credential-bearing URL %q accepted", bad)
		}
	}
	// A clean URL with a bare ssh user is fine.
	if _, err := New(Config{URL: "ssh://git@host/repo.git"}, fakeSealer{}, WithAuth(nil)); err != nil {
		t.Errorf("clean ssh URL rejected: %v", err)
	}
	s, err := New(Config{URL: "https://host/repo.git"}, fakeSealer{}, WithAuth(nil))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name() != "git" || s.branch != DefaultBranch || s.URL() != "https://host/repo.git" {
		t.Errorf("defaults wrong: name=%s branch=%s url=%s", s.Name(), s.branch, s.URL())
	}
}

func TestClassifiers(t *testing.T) {
	for _, tc := range []struct {
		url  string
		http bool
		ssh  bool
	}{
		{"https://github.com/o/r.git", true, false},
		{"http://host/r.git", true, false},
		{"ssh://git@host/o/r.git", false, true},
		{"git@github.com:o/r.git", false, true},
		{"/tmp/local/bare", false, false},
		{"file:///tmp/bare", false, false},
	} {
		if got := isHTTPURL(tc.url); got != tc.http {
			t.Errorf("isHTTPURL(%q) = %v, want %v", tc.url, got, tc.http)
		}
		if got := isSSHURL(tc.url); got != tc.ssh {
			t.Errorf("isSSHURL(%q) = %v, want %v", tc.url, got, tc.ssh)
		}
	}
}

// commitLog returns the commits on the bare repo's default branch, newest
// first.
func commitLog(t *testing.T, url string) []*object.Commit {
	t.Helper()
	repo, err := gogit.PlainOpen(url)
	if err != nil {
		t.Fatalf("open bare: %v", err)
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(DefaultBranch), true)
	if err != nil {
		t.Fatalf("resolve branch: %v", err)
	}
	iter, err := repo.Log(&gogit.LogOptions{From: ref.Hash()})
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	var commits []*object.Commit
	if err := iter.ForEach(func(c *object.Commit) error {
		commits = append(commits, c)
		return nil
	}); err != nil {
		t.Fatalf("iterate log: %v", err)
	}
	return commits
}

func messages(commits []*object.Commit) []string {
	var out []string
	for _, c := range commits {
		out = append(out, c.Message)
	}
	return out
}
