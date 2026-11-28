# git state backend

Keeps each cluster's sealed state record as one file committed at
`<prefix>/<name>.record` in a Git repository: **one commit per change**, pushed
to a remote. The remote can be GitHub, GitLab or any self-hosted Git server —
nothing here is platform-specific.

Select it with `backend: git` and a `git:` section:

```yaml
backend: git
git:
  url: https://github.com/you/klotho-state.git   # required; ssh or https
  branch: main                                    # optional; default "main"
  prefix: clusters                                # optional path prefix
  # cachePath: /var/lib/klotho/git                # optional local working copy
  # authorName: klotho                            # optional commit identity
  # authorEmail: klotho@localhost
```

## Encrypted blobs, not repo secrets

klotho age-encrypts the state record before it reaches any backend, so this
backend commits the **opaque ciphertext** as a file and pushes it. It
deliberately does **not** use a platform's "repository secrets" or "actions
secrets" API:

- it is portable across any Git remote, with no platform-specific API or token
  scope;
- the full history is auditable with ordinary `git log`;
- restoring or inspecting state needs nothing but `git` and the age identity.

Because what lands in the repository is age ciphertext, the repository is safe
even if public. **A private repository is still recommended**: it keeps the set
of cluster names, their change cadence and the record sizes off the public
record, and it is one less thing to get wrong. The age identity is what protects
the contents; the repository's privacy is defence in depth.

## Credentials come from the environment, never the URL

Authentication is resolved from the environment based on the URL scheme, and a
credential is **never** embedded in the repository URL. A credential in the URL
is written in plaintext into the working copy's `.git/config` and leaks through
every later `git remote -v`, failed-push error and log line; `New` refuses a URL
that carries one.

| Remote | How it authenticates |
| --- | --- |
| `https://…` | `KLOTHO_GIT_TOKEN` as the basic-auth password (username `KLOTHO_GIT_USERNAME`, default `x-access-token`), else `KLOTHO_GIT_USERNAME` + `KLOTHO_GIT_PASSWORD`, else none (a public repo) |
| `ssh://…`, `git@host:…` | `KLOTHO_GIT_SSH_KEY` (decrypted with `KLOTHO_GIT_SSH_KEY_PASSPHRASE`), else the ssh-agent |

A local path or `file://` URL needs no auth; that is how the tests push to a
bare repository with no network.

## How an operation works

A single local working copy (the cache directory) serves every operation; the
store serialises its own operations with a mutex. For each operation it:

1. fetches the remote branch and hard-resets the working copy onto it, so it
   starts from the latest committed state;
2. reads, writes or removes `<prefix>/<name>.record`;
3. for a mutating operation, commits the change and pushes it.

`List` reads the committed files under `<prefix>/`; files that are not
`<prefix>/<valid-name>.record` are ignored, so a file added to the repository by
hand is never mistaken for a cluster. The first operation clones the repository
into the cache directory, or — when the remote is empty or has no such branch
yet — initialises a fresh working copy whose first push creates the branch.

## Reserving a name, and the locking caveat

`Reserve` claims a name by committing an empty reservation record and pushing
it. **Git's ref compare-and-swap is the lock.** After a fetch-and-reset,
`Reserve` fails fast (`false`, no error) if the record already exists; otherwise
it commits the claim and pushes. If the push is rejected because another writer
advanced the branch first — a non-fast-forward update, a branch-creation race,
or a ref compare-and-swap mismatch — the store resets onto the winner's commit
and retries, bounded. On retry it re-checks existence, so a writer that lost the
race to the **same** name sees it taken and returns not-reserved; a writer that
merely collided on an **unrelated** name re-commits and pushes again.

Each reservation commit carries a per-attempt nonce in its message. The record
itself is an identical, name-only claim for every caller, so without the nonce
two concurrent reservers of the same name would build byte-identical commits
with the same SHA — Git would treat each push as already-up-to-date and report
*both* a winner. The nonce makes every attempt a distinct object, so exactly one
wins the ref and the rest are rejected and retry. Pushes to one remote are also
serialised within the process, so several `Store` values sharing a remote (and
a local bare repo, whose `git-receive-pack` is not built for concurrent writers)
do not thrash; cross-process races are left to the remote's own ref update.

This is weaker than the conditional writes the `s3` and `gcs` backends use:

- **It is only as atomic as the remote's ref update.** "First push to land wins"
  holds on a normal Git server, which updates a ref atomically and rejects a
  stale update. It does *not* hold against a remote that does not serialise ref
  updates.
- `Save` is **last-writer-wins** at the record level: a push race forces a
  refresh and retry, never a merge. Two writers saving the *same* cluster
  concurrently will not corrupt the repository, but the later push overwrites the
  earlier record.
- The retry loop is bounded. Under sustained contention `Save`/`Delete` return a
  "lost the push race" error rather than looping forever, and `Reserve` reports
  not-reserved.

For a single operator, or a team that does not create clusters of the same name
at the same instant, this is entirely adequate. For high-contention automation
that must guarantee exactly-once name claims, prefer the `s3` or `gcs` backend,
whose conditional writes the object store itself enforces.

`Delete` returns `ErrNotFound` when the record is absent, matching the file,
proxmox, s3 and gcs backends.

## Tests

The unit tests push to a local **bare repository** that go-git initialises on a
temp directory, so `go test ./...` needs no network and no Git server. They
cover reserve/save/load/list/delete, the one-commit-per-change model, and the
concurrent-push-rejection path (several independent working copies racing to
reserve the same name, where exactly one wins and the rest report not-reserved).
