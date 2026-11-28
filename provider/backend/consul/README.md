# consul state backend

Keeps each cluster's sealed state record as one key at `<prefix>/<name>.record`
in the [Consul KV store](https://developer.hashicorp.com/consul/docs/dynamic-app-config/kv).
The bytes are already encrypted by klotho's state codec before they reach the
backend, so the store holds only opaque data and never an encryption key. KV
values are raw `[]byte`, so the record is written as-is with no extra encoding.

Select it with `backend: consul` and a `consul:` section:

```yaml
backend: consul
consul:
  address: consul.example:8500   # host:port or http(s):// URL; omit for the local agent
  prefix: klotho/clusters         # optional key prefix
  datacenter: dc1                 # optional; omit for the agent's own
```

The address may also come from `CONSUL_HTTP_ADDR` (used when `consul.address` is
unset). The ACL token comes **only** from `CONSUL_HTTP_TOKEN` and is never read
from or written to the configuration file. The client is built from the Consul
SDK's default configuration, so the rest of the standard Consul environment
(`CONSUL_CACERT`, `CONSUL_CLIENT_CERT`, `CONSUL_HTTP_SSL`, …) is honoured too.

## Reserving a name atomically

`Reserve` claims a cluster name by writing its key with a **check-and-set** of
`ModifyIndex: 0`. Consul applies the write only when the key does not yet exist,
so exactly one of several concurrent callers wins the name and the rest get
`false` without error. No read-then-write is involved, so there is no race
between callers.

`Save` is also a check-and-set, not a blind overwrite: it reads the key's
current `ModifyIndex` and writes against it, so a racing writer that moved the
index in between loses the CAS. `Save` then re-reads and retries a bounded
number of times (`saveAttempts`), and returns an error rather than silently
clobbering another writer if the conflict persists.

## Why CAS rather than a Consul session lock

Consul sessions (an acquired lock on a key) are the other way to serialise
writers. A session has to be created, health-checked, renewed before its TTL,
and reaped on exit, and a leaked session holds the lock until it expires. The KV
check-and-set gives the same single-winner guarantee for `Reserve` and `Save`
with none of that lifecycle: the atomicity is in the one write call. Sessions
would be worth their cost only for a long-held, fenced lock across many
operations, which this backend does not need.

`Delete` returns `ErrNotFound` when the record is absent, matching the file,
proxmox, s3 and gcs backends. Consul's own `Delete` is idempotent and reports
nothing about prior existence, so `Delete` first confirms the key is there with
a read.
