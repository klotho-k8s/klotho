// Package git implements a backend.Store on a Git repository. Each cluster's
// state record is one file committed at <prefix>/<name>.record, one commit per
// change, pushed to a remote. The remote can be GitHub, GitLab or any
// self-hosted Git server: nothing here is platform-specific, and the backend
// never uses a host's "repository secrets" API.
//
// The store holds opaque, already-sealed bytes produced by the caller's state
// codec. klotho age-encrypts the record before it reaches the backend, so what
// is committed is ciphertext: safe even in a public repository, though a
// private one is recommended (see package README). The store never sees
// plaintext state and does no encryption of its own.
//
// Locking is weak and advisory. Git's own ref compare-and-swap is the lock:
// Reserve commits a claim and pushes it, and a push that the server rejects as
// non-fast-forward means another writer won the race. The store handles that
// with a bounded pull-reset-retry loop, but there is no stronger guarantee than
// "the first push to land wins" — see the README for when that is and is not
// enough.
package git

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	gogit "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"

	billyutil "github.com/go-git/go-billy/v5/util"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/pkg/state"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// Constants shaping the file layout, defaults and the push-race loop.
const (
	// Suffix is the extension of a cluster record. It matches the file, s3 and
	// gcs backends so a repository and a directory of records read alike.
	Suffix = ".record"
	// DefaultBranch is the branch records are committed to when none is set.
	DefaultBranch = "main"
	// DefaultAuthorName and DefaultAuthorEmail identify the commits klotho makes
	// when no author is configured.
	DefaultAuthorName  = "klotho"
	DefaultAuthorEmail = "klotho@localhost"
	// remoteName is the single remote the working copy tracks.
	remoteName = "origin"
	// defaultRetries bounds the pull-reset-retry loop a push race triggers.
	defaultRetries = 5
)

// Environment variables the backend reads credentials from. A credential never
// comes from the configuration file and is never embedded in the repository
// URL.
const (
	// EnvToken is a personal access / deploy token used as the password of HTTP
	// basic auth for an https remote.
	EnvToken = "KLOTHO_GIT_TOKEN"
	// EnvUsername overrides the HTTP basic-auth username. Empty defaults to
	// "x-access-token", which GitHub, GitLab and Gitea all accept alongside a
	// token.
	EnvUsername = "KLOTHO_GIT_USERNAME"
	// EnvPassword is an HTTP basic-auth password, used when no token is set.
	EnvPassword = "KLOTHO_GIT_PASSWORD"
	// EnvSSHKeyFile points at a private key for an ssh remote; empty uses the
	// ssh-agent.
	EnvSSHKeyFile = "KLOTHO_GIT_SSH_KEY"
	// EnvSSHKeyPassphrase decrypts the key named by EnvSSHKeyFile.
	EnvSSHKeyPassphrase = "KLOTHO_GIT_SSH_KEY_PASSPHRASE"
)

var _ backend.Store = (*Store)(nil)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// Sealer turns a state into an opaque record. The store uses it only to write
// reservation records, so it never handles keys itself.
type Sealer interface {
	Seal(*cluster.State) ([]byte, error)
}

// Config is the store's settings. URL is required; everything else has a
// default.
type Config struct {
	// URL is the remote repository, ssh ("git@host:owner/repo.git",
	// "ssh://git@host/owner/repo.git") or https
	// ("https://host/owner/repo.git"). It MUST NOT embed a credential; auth
	// comes from the environment. A local path or file:// URL is accepted too,
	// which is how the tests push to a bare repository with no network.
	URL string
	// Branch records are committed to; empty means DefaultBranch.
	Branch string
	// Prefix is a path below which every record is committed. Leading and
	// trailing slashes are ignored.
	Prefix string
	// CachePath is the local working copy. Empty derives a stable per-repo path
	// under the OS temp directory, which is cloned once and reused.
	CachePath string
	// AuthorName and AuthorEmail identify the commits; empty use the defaults.
	AuthorName  string
	AuthorEmail string
}

// Option adjusts how New builds the store.
type Option func(*options)

type options struct {
	auth       transport.AuthMethod
	authSet    bool
	maxRetries int
}

// WithAuth overrides the authentication method, bypassing the environment. The
// tests use it (with none) to push to a local bare repository.
func WithAuth(auth transport.AuthMethod) Option {
	return func(o *options) { o.auth = auth; o.authSet = true }
}

// withRetries overrides the push-race retry bound. Tests use it.
func withRetries(n int) Option {
	return func(o *options) { o.maxRetries = n }
}

// Store is a backend.Store backed by a Git repository. A single working copy
// serves every operation, so the store serialises its own operations with a
// mutex; the push race it cannot serialise — two processes, two working
// copies — is handled by Git's ref compare-and-swap.
type Store struct {
	url        string
	branch     string
	prefix     string
	cacheDir   string
	author     object.Signature
	auth       transport.AuthMethod
	sealer     Sealer
	maxRetries int

	mu sync.Mutex
}

// New builds a store for cfg, sealing reservation records with sealer. It does
// not touch the network: the working copy is cloned (or initialised) lazily on
// the first operation.
func New(cfg Config, sealer Sealer, opts ...Option) (*Store, error) {
	o := options{maxRetries: defaultRetries}
	for _, opt := range opts {
		opt(&o)
	}
	if cfg.URL == "" {
		return nil, errors.New("git backend: repository URL is required")
	}
	if sealer == nil {
		return nil, errors.New("git backend: sealer is required")
	}
	if cred, ok := credentialInURL(cfg.URL); ok {
		return nil, fmt.Errorf("git backend: repository URL must not embed a credential (%s); set %s instead", cred, EnvToken)
	}

	auth := o.auth
	if !o.authSet {
		var err error
		if auth, err = authFromEnv(cfg.URL); err != nil {
			return nil, err
		}
	}

	cache := cfg.CachePath
	if cache == "" {
		cache = defaultCachePath(cfg.URL, branchOr(cfg.Branch))
	}

	return &Store{
		url:      cfg.URL,
		branch:   branchOr(cfg.Branch),
		prefix:   strings.Trim(cfg.Prefix, "/"),
		cacheDir: cache,
		author: object.Signature{
			Name:  firstNonEmpty(cfg.AuthorName, DefaultAuthorName),
			Email: firstNonEmpty(cfg.AuthorEmail, DefaultAuthorEmail),
		},
		auth:       auth,
		sealer:     sealer,
		maxRetries: o.maxRetries,
	}, nil
}

// Name returns "git".
func (s *Store) Name() string { return "git" }

// URL returns the remote repository, as configured (without any credential).
func (s *Store) URL() string { return s.url }

// Reserve claims name by committing an empty reservation record and pushing it.
// It returns false, without error, when the record already exists in the
// repository (the name is taken) or when a concurrent writer wins the push
// race for the same name. Other push failures (auth, network) are returned.
func (s *Store) Reserve(ctx context.Context, name string) (bool, error) {
	rel, err := s.rel(name)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, err := s.open(ctx)
	if err != nil {
		return false, err
	}
	res := state.NewReservation()
	res.Spec.Name = name
	record, err := s.sealer.Seal(res)
	if err != nil {
		return false, fmt.Errorf("git backend: seal reservation for %s: %w", name, err)
	}

	for attempt := 0; attempt < s.maxRetries; attempt++ {
		wt, err := s.refresh(ctx, repo)
		if err != nil {
			return false, err
		}
		exists, err := fileExists(wt, rel)
		if err != nil {
			return false, fmt.Errorf("git backend: reserve %s: %w", name, err)
		}
		if exists {
			return false, nil
		}
		// The reservation record is identical for every caller (an empty,
		// name-only claim), so without a unique element every concurrent reserver
		// of the same name would build a byte-identical commit with the same SHA.
		// Git would then treat each push as already-up-to-date and report every
		// caller a winner. A per-attempt nonce in the commit message makes each
		// reservation a distinct object, so Git's ref update picks exactly one
		// winner and the losers are rejected non-fast-forward and retry.
		msg := fmt.Sprintf("klotho: reserve %s\n\nreservation-id: %s", name, newNonce())
		if err := s.writeCommit(wt, rel, record, msg); err != nil {
			return false, fmt.Errorf("git backend: reserve %s: %w", name, err)
		}
		err = s.push(ctx, repo)
		if err == nil {
			return true, nil
		}
		if isNonFastForward(err) {
			// Someone else pushed. Loop: refresh resets onto their commit, and
			// the existence check above then reports whether they took this name.
			continue
		}
		return false, fmt.Errorf("git backend: reserve %s: %w", name, err)
	}
	// Every attempt lost the push race, yet the name was never found taken:
	// persistent contention on other names. Report not-reserved rather than
	// claiming a name that was never committed.
	return false, nil
}

// Load returns the record for name, or backend.ErrNotFound.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	rel, err := s.rel(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	wt, err := s.refresh(ctx, repo)
	if err != nil {
		return nil, err
	}
	b, err := billyutil.ReadFile(wt.Filesystem, rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("git backend: %s: %w", name, backend.ErrNotFound)
		}
		return nil, fmt.Errorf("git backend: load %s: %w", name, err)
	}
	return b, nil
}

// Save writes the record for name, replacing any reservation or previous
// record, and pushes it. It is last-writer-wins at the record level: a push
// race only forces a refresh and retry, never a merge.
func (s *Store) Save(ctx context.Context, name string, record []byte) error {
	rel, err := s.rel(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, err := s.open(ctx)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < s.maxRetries; attempt++ {
		wt, err := s.refresh(ctx, repo)
		if err != nil {
			return err
		}
		if err := s.writeCommit(wt, rel, record, "klotho: save "+name); err != nil {
			return fmt.Errorf("git backend: save %s: %w", name, err)
		}
		err = s.push(ctx, repo)
		if err == nil {
			return nil
		}
		if isNonFastForward(err) {
			continue
		}
		return fmt.Errorf("git backend: save %s: %w", name, err)
	}
	return fmt.Errorf("git backend: save %s: lost the push race after %d attempts", name, s.maxRetries)
}

// Delete removes the record for name, or returns backend.ErrNotFound, and
// pushes the removal.
func (s *Store) Delete(ctx context.Context, name string) error {
	rel, err := s.rel(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, err := s.open(ctx)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < s.maxRetries; attempt++ {
		wt, err := s.refresh(ctx, repo)
		if err != nil {
			return err
		}
		exists, err := fileExists(wt, rel)
		if err != nil {
			return fmt.Errorf("git backend: delete %s: %w", name, err)
		}
		if !exists {
			return fmt.Errorf("git backend: %s: %w", name, backend.ErrNotFound)
		}
		if _, err := wt.Remove(rel); err != nil {
			return fmt.Errorf("git backend: delete %s: %w", name, err)
		}
		if _, err := wt.Commit("klotho: delete "+name, s.commitOptions()); err != nil {
			return fmt.Errorf("git backend: delete %s: %w", name, err)
		}
		err = s.push(ctx, repo)
		if err == nil {
			return nil
		}
		if isNonFastForward(err) {
			continue
		}
		return fmt.Errorf("git backend: delete %s: %w", name, err)
	}
	return fmt.Errorf("git backend: delete %s: lost the push race after %d attempts", name, s.maxRetries)
}

// List returns the names of every committed record under the prefix, sorted.
// Files that are not <prefix>/<valid-name>.record are ignored, so a file a
// person added to the repository by hand is never mistaken for a cluster.
func (s *Store) List(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	wt, err := s.refresh(ctx, repo)
	if err != nil {
		return nil, err
	}
	dir := s.prefix
	if dir == "" {
		dir = "."
	}
	entries, err := wt.Filesystem.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("git backend: list %s: %w", s.prefix, err)
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name, ok := strings.CutSuffix(e.Name(), Suffix)
		if !ok || ValidateName(name) != nil {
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
		return fmt.Errorf("git backend: invalid cluster name %q: must match %s", name, namePattern)
	}
	return nil
}

// rel is the repository-relative, slash-separated path of the named cluster's
// record.
func (s *Store) rel(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if s.prefix == "" {
		return name + Suffix, nil
	}
	return path.Join(s.prefix, name+Suffix), nil
}

// commitOptions returns the commit options with the configured author and
// committer.
func (s *Store) commitOptions() *gogit.CommitOptions {
	sig := s.author
	sig.When = time.Now()
	return &gogit.CommitOptions{Author: &sig, Committer: &sig}
}

// writeCommit writes record at rel, stages it and commits it with msg.
func (s *Store) writeCommit(wt *gogit.Worktree, rel string, record []byte, msg string) error {
	if dir := path.Dir(rel); dir != "." && dir != "" {
		if err := wt.Filesystem.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if err := billyutil.WriteFile(wt.Filesystem, rel, record, 0o600); err != nil {
		return err
	}
	if _, err := wt.Add(rel); err != nil {
		return err
	}
	if _, err := wt.Commit(msg, s.commitOptions()); err != nil {
		return err
	}
	return nil
}

// open returns the working copy, cloning or initialising it on first use.
func (s *Store) open(ctx context.Context) (*gogit.Repository, error) {
	repo, err := gogit.PlainOpen(s.cacheDir)
	if err == nil {
		return repo, nil
	}
	if !errors.Is(err, gogit.ErrRepositoryNotExists) {
		return nil, fmt.Errorf("git backend: open working copy %s: %w", s.cacheDir, err)
	}
	// Not cloned yet. Try a clone of the configured branch; fall back to a fresh
	// repository when the remote is empty or has no such branch yet.
	repo, err = gogit.PlainCloneContext(ctx, s.cacheDir, false, &gogit.CloneOptions{
		URL:           s.url,
		Auth:          s.auth,
		ReferenceName: plumbing.NewBranchReferenceName(s.branch),
		SingleBranch:  true,
	})
	if err == nil {
		return repo, nil
	}
	if isEmptyOrMissingBranch(err) {
		return s.initFresh()
	}
	return nil, fmt.Errorf("git backend: clone %s: %w", s.url, err)
}

// initFresh creates an empty working copy on the configured branch with origin
// pointed at the remote. The first push creates the branch there.
func (s *Store) initFresh() (*gogit.Repository, error) {
	// The cache directory is klotho's own (a temp or state subdirectory); a
	// partial clone may have left a .git behind, so clear it before init.
	if err := os.RemoveAll(s.cacheDir); err != nil {
		return nil, fmt.Errorf("git backend: reset working copy %s: %w", s.cacheDir, err)
	}
	if err := os.MkdirAll(s.cacheDir, 0o700); err != nil {
		return nil, fmt.Errorf("git backend: create working copy %s: %w", s.cacheDir, err)
	}
	repo, err := gogit.PlainInitWithOptions(s.cacheDir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName(s.branch)},
	})
	if err != nil {
		return nil, fmt.Errorf("git backend: init working copy: %w", err)
	}
	if _, err := repo.CreateRemote(&gitconfig.RemoteConfig{Name: remoteName, URLs: []string{s.url}}); err != nil {
		return nil, fmt.Errorf("git backend: configure remote: %w", err)
	}
	return repo, nil
}

// refresh fetches the remote branch and hard-resets the working copy onto it,
// so every operation starts from the latest committed state. When the remote
// has no such branch yet it leaves the fresh working copy untouched.
func (s *Store) refresh(ctx context.Context, repo *gogit.Repository) (*gogit.Worktree, error) {
	spec := gitconfig.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", s.branch, remoteName, s.branch))
	err := repo.FetchContext(ctx, &gogit.FetchOptions{
		RemoteName: remoteName,
		Auth:       s.auth,
		RefSpecs:   []gitconfig.RefSpec{spec},
		Force:      true,
	})
	switch {
	case err == nil, errors.Is(err, gogit.NoErrAlreadyUpToDate), isEmptyOrMissingBranch(err):
		// Up to date, or nothing upstream yet.
	default:
		return nil, fmt.Errorf("git backend: fetch %s: %w", s.url, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return nil, fmt.Errorf("git backend: worktree: %w", err)
	}
	remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, s.branch), true)
	if err != nil {
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return wt, nil // fresh branch, nothing to reset onto
		}
		return nil, fmt.Errorf("git backend: resolve %s: %w", s.branch, err)
	}
	if err := wt.Reset(&gogit.ResetOptions{Commit: remoteRef.Hash(), Mode: gogit.HardReset}); err != nil {
		return nil, fmt.Errorf("git backend: reset to %s: %w", s.branch, err)
	}
	return wt, nil
}

// remotePushLocks serialises pushes to each remote URL within this process.
// Across processes a real Git server serialises its own ref updates; this lock
// covers the in-process case where several Store values share a remote (and a
// local bare repo, whose git-receive-pack is not built for concurrent writers
// and fails transiently under them). Serialising pushes means a loser reads an
// advertisement that already reflects the winner's commit and is cleanly
// rejected non-fast-forward, rather than racing git's object migration.
var (
	remotePushLocksMu sync.Mutex
	remotePushLocks   = map[string]*sync.Mutex{}
)

func remotePushLock(url string) *sync.Mutex {
	remotePushLocksMu.Lock()
	defer remotePushLocksMu.Unlock()
	m := remotePushLocks[url]
	if m == nil {
		m = new(sync.Mutex)
		remotePushLocks[url] = m
	}
	return m
}

// push sends the local branch to the remote. A non-fast-forward rejection is
// returned as-is for the caller's race loop to classify. Pushes to the same
// remote are serialised within the process (see remotePushLocks).
func (s *Store) push(ctx context.Context, repo *gogit.Repository) error {
	lock := remotePushLock(s.url)
	lock.Lock()
	defer lock.Unlock()
	spec := gitconfig.RefSpec(fmt.Sprintf("refs/heads/%s:refs/heads/%s", s.branch, s.branch))
	err := repo.PushContext(ctx, &gogit.PushOptions{
		RemoteName: remoteName,
		Auth:       s.auth,
		RefSpecs:   []gitconfig.RefSpec{spec},
	})
	if errors.Is(err, gogit.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// fileExists reports whether rel is a committed file in the working copy.
func fileExists(wt *gogit.Worktree, rel string) (bool, error) {
	_, err := wt.Filesystem.Stat(rel)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// isNonFastForward reports whether a push was rejected because another writer
// won the race: the compare-and-swap that makes Git the lock. Two forms occur.
// When the branch already existed and advanced, the server rejects the update
// as "non-fast-forward" (go-git returns a bare formatted error for this on
// push, not the ErrNonFastForwardUpdate sentinel, which is a pull/merge error).
// When two writers both create the branch from an empty remote, the loser's
// create is rejected as "reference already exists". When the branch's tip moved
// between a writer's reference discovery and its atomic ref update, the
// compare-and-swap is rejected as "incorrect old value provided", "cannot lock
// ref", "failed to lock" or "fetch first" depending on the server, or "failed
// to update ref" from go-git's in-process server. ErrForceNeeded covers the
// "some refs were not updated" path. All of these mean the same thing to
// Reserve: another writer won, so refresh and re-check rather than fail.
func isNonFastForward(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gogit.ErrForceNeeded) || errors.Is(err, gogit.ErrNonFastForwardUpdate) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "non-fast-forward") ||
		strings.Contains(msg, "reference already exists") ||
		strings.Contains(msg, "incorrect old value provided") ||
		strings.Contains(msg, "failed to update ref") ||
		strings.Contains(msg, "cannot lock ref") ||
		strings.Contains(msg, "failed to lock") ||
		strings.Contains(msg, "fetch first") ||
		// Transient git-receive-pack contention when several pushes hit one
		// repository at once (notably a local bare repo): the push did not land,
		// so refresh and retry rather than fail.
		strings.Contains(msg, "unable to migrate objects to permanent storage") ||
		strings.Contains(msg, "cannot lock")
}

// isEmptyOrMissingBranch reports whether err means the remote is reachable but
// has no commits, or no such branch yet — both "nothing upstream", handled by
// starting a fresh branch rather than failing.
func isEmptyOrMissingBranch(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, transport.ErrEmptyRemoteRepository) ||
		errors.Is(err, gogit.NoMatchingRefSpecError{}) ||
		errors.Is(err, plumbing.ErrReferenceNotFound) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "remote repository is empty") ||
		strings.Contains(msg, "reference not found") ||
		strings.Contains(msg, "couldn't find remote ref") ||
		strings.Contains(msg, "no matching ref")
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func branchOr(b string) string {
	if b == "" {
		return DefaultBranch
	}
	return b
}

// newNonce returns a token unique to this reservation attempt, used to make the
// reservation commit a distinct Git object even when the record bytes, author,
// message and second-resolution timestamp are identical to a concurrent peer's.
// It mixes the high-resolution clock (distinct per goroutine) with random bytes
// (distinct per process), so no two attempts collide.
func newNonce() string {
	var b [12]byte
	_, _ = cryptorand.Read(b[:])
	return fmt.Sprintf("%x-%x", time.Now().UnixNano(), b)
}
