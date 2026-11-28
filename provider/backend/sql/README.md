# postgres (sql) state backend

Keeps each cluster's sealed state record as one row in a single PostgreSQL
table:

```sql
CREATE TABLE klotho_state (
  name       text PRIMARY KEY,
  record     bytea NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);
```

The bytes in `record` are already encrypted by klotho's state codec before they
reach the backend, so the store holds only opaque data and never an encryption
key. The table is created on first use with `CREATE TABLE IF NOT EXISTS` (and
`CREATE SCHEMA IF NOT EXISTS` when a schema is configured), so pointing klotho
at an empty database is enough.

Select it with `backend: postgres` (or `sql`) and a `sql:` section:

```yaml
backend: postgres
sql:
  dsnEnv: KLOTHO_SQL_DSN   # env var holding the DSN (default: KLOTHO_SQL_DSN, then DATABASE_URL)
  schema: klotho           # optional; default search path when empty
  table: klotho_state      # optional; this is the default
```

## Connection

The connection string is read **only from the environment**, never from the
configuration file, because a DSN usually embeds a password. `sql.dsnEnv` names
the variable to read; when it is unset klotho tries `KLOTHO_SQL_DSN` and then
the conventional `DATABASE_URL`. The value is a libpq keyword/value string or a
`postgres://` URL, for example:

```sh
export KLOTHO_SQL_DSN='postgres://klotho:secret@db.example:5432/klotho?sslmode=require'
```

Put the TLS mode (`sslmode=...`) in the DSN itself. The backend needs
`INSERT`, `SELECT`, `UPDATE`, `DELETE` on the table and the right to create it
(or create it yourself beforehand and grant only DML).

## Reserving a name atomically

`Reserve` claims a cluster name by inserting its reservation row with
`INSERT ... ON CONFLICT (name) DO NOTHING`. The database itself rejects the
write when a row already exists, so exactly one of several concurrent callers
wins the name (the insert affects one row) and the rest get `false` without
error. No read-then-write is involved, so there is no race between callers —
the uniqueness of the primary key does the arbitration.

`Save` upserts the record inside a transaction that first takes a
`SELECT ... FOR UPDATE` row lock, so concurrent `Save`s of the same cluster
serialise on that row instead of racing on the write. The `backend.Store`
interface carries no version through `Save`, so the last committed writer wins;
the row lock makes that ordering genuine rather than a read-modify-write race.

`Delete` returns `ErrNotFound` when the record is absent, matching the file,
proxmox, s3 and gcs backends. `DELETE` reports the affected row count, so no
prior read is needed to keep that contract.

## Testing

Unit tests run against an in-memory fake of the small SQL surface the store
uses, so `go test ./provider/backend/sql/` dials nothing.

An end-to-end test (`-run E2E`, gated on `KLOTHO_E2E_POSTGRES=1`) boots a real
PostgreSQL in podman, waits for it, and runs the full round-trip — including a
concurrent double-`Reserve` and concurrent `Save`s — then removes the container
and its named volume on exit. Unlike the gcs/s3 e2e tests it manages its own
container, so it needs only podman on PATH:

```sh
KLOTHO_E2E_POSTGRES=1 go test ./provider/backend/sql/ -run E2E -v
```
