# memory state backend

Keeps each cluster's sealed state record entirely in process memory: a
`map[string][]byte` guarded by a mutex. Nothing touches the disk or the
network, and the records live for exactly as long as the `Store` (and the
process holding it) does. The bytes are already encrypted by klotho's state
codec before they reach the backend, so the store holds only opaque data and
never an encryption key.

Select it with `backend: memory`. It has no configuration of its own:

```yaml
backend: memory
```

## Ideal for: klotho embedded as a library

This backend is built for **embedding klotho as a Go library inside a
long-lived process** - for example an ephemeral-environment daemon or a CI
runner - that creates a throwaway cluster and later deletes it **within that
same process**:

- State lives in RAM for exactly the cluster's lifetime.
- There is nothing to clean up: no files, no buckets, no external store.
- No disk and no network round-trips, so it is the cheapest, simplest backend
  for an ephemeral/CI cluster whose whole lifecycle is managed in one process.

`Reserve` claims a name atomically **within the process**: the existence check
and the insert happen under one lock, so exactly one of several concurrent
goroutines wins a name and the rest get `false` without error. `Save` is
last-writer-wins. `Save` stores a copy of the record and `Load` returns a copy,
so a caller mutating a slice it passed in or got back can never corrupt the
store. `Delete` of an unknown name returns `ErrNotFound`, matching every other
backend.

## It does NOT persist across separate `klotho` CLI invocations

**Each process starts with an empty store.** State is held only in the live
`Store` value and vanishes when the process exits. That means:

- A standalone **`klotho create`** in one process, then a later **`klotho
  delete`** in a *new* process, will **NOT** find the state - the second
  process starts empty and cannot see the cluster the first one recorded.
- Nothing is shared between concurrent `klotho` processes either: each has its
  own in-memory map.

If you run klotho as a CLI across separate invocations and still want
RAM-backed, no-cleanup state, use the **`file`** backend pointed at a
tmpfs/RAM-backed path instead (for example `KLOTHO_STATE_DIR=/dev/shm/klotho`
on Linux). The file backend persists records between invocations for as long as
that path survives, which the memory backend deliberately does not do.
