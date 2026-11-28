# dynamodb state backend

Keeps each cluster's sealed state record as one item in an Amazon DynamoDB
table, keyed by the cluster name. The bytes are already encrypted by klotho's
state codec before they reach the backend, so the store holds only opaque data
and never an encryption key.

It pairs naturally with the `s3` payload host for AWS shops: the same AWS
credentials and region cover both.

Select it with `backend: dynamodb` and a `dynamodb:` section:

```yaml
backend: dynamodb
dynamodb:
  region: us-east-1
  table: klotho-state                  # required; must already exist
  # endpoint: http://localhost:8000    # DynamoDB Local; omit for AWS DynamoDB
```

Credentials come from `KLOTHO_DYNAMODB_ACCESS_KEY_ID` and
`KLOTHO_DYNAMODB_SECRET_ACCESS_KEY`, or, when both are unset, the standard AWS
credential chain (environment, shared config, instance or task role). Keys are
never read from the configuration file.

## The table

Create the table yourself; klotho does not create it. It needs a single
partition key named `name` of type string and no sort key. On-demand
(pay-per-request) billing suits the tiny, bursty access pattern:

```bash
aws dynamodb create-table \
  --table-name klotho-state \
  --attribute-definitions AttributeName=name,AttributeType=S \
  --key-schema AttributeName=name,KeyType=HASH \
  --billing-mode PAY_PER_REQUEST
```

Each item is `{ name (S), record (B), version (N) }`: the cluster name, the
opaque sealed record, and an optimistic-lock version.

## Reserving a name atomically

`Reserve` claims a cluster name by writing its item with a conditional
`PutItem` carrying `attribute_not_exists(name)` — the same create-only lock
Terraform uses for its DynamoDB state lock. DynamoDB itself rejects the write
with `ConditionalCheckFailedException` when an item already exists for the name,
so exactly one of several concurrent callers wins the name and the rest get
`false` without error. No read-then-write is involved, so there is no race
between callers.

`Save` is last-writer-wins. An optional compare-and-swap is available through
`LoadVersion` and `SaveCAS`, which match the item's `version` attribute: load
the record with its version, then `SaveCAS` writes only when the stored version
still equals what you read, advancing it by one. A concurrent writer who got
there first makes `SaveCAS` return `false` so you can reload and retry. The
`backend.Store` interface itself carries no version, so klotho's own create flow
uses `Reserve` + `Save`; `SaveCAS` is there for callers that want optimistic
locking on updates.

`Delete` returns `ErrNotFound` when the record is absent, matching the file and
proxmox backends. DynamoDB's own `DeleteItem` is idempotent, so `Delete` guards
it with an `attribute_exists(name)` condition to learn whether the item was
there, in a single request.

## End-to-end test

`e2e_test.go` drives the real client against a running DynamoDB Local instance.
It is skipped unless `KLOTHO_E2E_DYNAMODB=1`, so a plain `go test ./...` needs
no network and no container. Start DynamoDB Local yourself first:

```bash
podman run --rm -p 8000:8000 amazon/dynamodb-local
KLOTHO_E2E_DYNAMODB=1 go test ./provider/backend/dynamodb/ -run E2E -v
```

`KLOTHO_E2E_DYNAMODB_ENDPOINT` overrides the endpoint (default
`http://localhost:8000`). The test creates the table itself.
