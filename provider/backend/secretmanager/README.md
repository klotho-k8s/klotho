# secret-manager state backend

One backend kind, three clouds. The `secret-manager` backend keeps each
cluster's sealed state record as one named secret — `klotho-state-<name>` — in a
cloud secret manager, selected by `provider`:

- **aws** — AWS Secrets Manager
- **gcp** — GCP Secret Manager
- **azure** — Azure Key Vault

There is no single cross-cloud API, so the backend is one shared
`backend.Store` wrapping a small internal `driver` interface (put / get / list /
delete of a named secret of opaque bytes) with one implementation per cloud. The
driver is the only part that differs; name handling, reservation, list filtering
and the not-found contract are shared.

```yaml
backend: secret-manager
secretManager:
  provider: aws            # aws | gcp | azure
  region: us-east-1        # aws only (optional; the AWS chain can supply it)
  # project: my-project    # gcp only (required)
  # vaultURL: https://my-vault.vault.azure.net/   # azure only (required)
```

## The bytes are already encrypted

klotho age-encrypts state before it reaches any backend, so the secret value
stored here is opaque ciphertext. **The secret manager adds no confidentiality
klotho does not already have.** Its value is operational:

- **IAM scoping** — access to cluster state is a cloud IAM/RBAC decision, separate
  from access to the clusters themselves.
- **Audit** — every read, write and delete is in the cloud's audit log
  (CloudTrail, Cloud Audit Logs, Azure Monitor).
- **Rotation and recovery** — the cloud's own versioning and (where offered)
  soft-delete/recovery machinery applies to the record.

Pick this backend for those properties, not to protect the bytes — age already
does that.

## Credentials

Each driver resolves its cloud's **standard credential chain from the
environment**; no credential is ever read from klotho's config file.

- **aws** — the default AWS chain (environment, shared config/profile, instance
  role). `region` is optional and falls back to the chain's region.
- **gcp** — Application Default Credentials (`GOOGLE_APPLICATION_CREDENTIALS`, a
  `gcloud` login, or the host's attached service account). `project` is required.
- **azure** — `DefaultAzureCredential` (environment service principal, workload
  or managed identity, or the Azure CLI). `vaultURL` is required.

## Reserving a name

`Reserve` claims a cluster name create-only: the driver's create fails when a
secret of that name already exists, so exactly one of several concurrent callers
wins and the rest get `false` without error.

| Cloud | Create-only primitive | Atomic? |
|-------|-----------------------|---------|
| aws   | `CreateSecret` (fails with `ResourceExistsException`) | Yes — the service rejects the duplicate |
| gcp   | `CreateSecret` (fails with `AlreadyExists`) | Yes — the service rejects the duplicate |
| azure | none — `SetSecret` is an upsert | **Best-effort only** |

**Azure caveat:** Key Vault has no create-only secret operation (`SetSecret`
always succeeds, adding a new version), so the azure driver does a `GetSecret`
existence check before writing. That is atomic enough for a single operator but
races under truly concurrent creation of the same name. Use the azure driver
where one operator ever creates a given cluster, or accept the narrow window.

`Save` is last-writer-wins on every cloud: each keeps the prior record as an
earlier secret version, but the `Store` interface carries nothing to
compare-and-swap against.

## Deleting

`Delete` returns `ErrNotFound` when the record is absent, matching the file,
proxmox, s3 and gcs backends. The underlying delete semantics differ:

- **aws** — deleted with `ForceDeleteWithoutRecovery`, i.e. **no recovery
  window**. By default Secrets Manager schedules deletion 7–30 days out and
  blocks re-creating the name meanwhile; for reproducible state bookkeeping that
  window is only a hazard, so the name is freed immediately.
- **gcp** — a hard delete of the secret and all its versions; the name is free to
  reuse at once.
- **azure** — a **soft-delete**. The secret is recoverable (and, with purge
  protection, not purgeable) for the vault's retention period, during which its
  name cannot be reused. klotho does not purge — purge needs a separate
  permission and may be disabled outright. To recreate a just-deleted cluster of
  the same name on Azure, recover or purge the soft-deleted secret first.

## Naming rules

The cluster name must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$` (the shared
klotho shape). The secret name is `klotho-state-<cluster-name>`, which each
driver additionally validates against its cloud's rules **before any request**:

- **aws** — allows `A–Z a–z 0–9 / _ + = . @ -`; every klotho name fits.
- **gcp** — allows `A–Z a–z 0–9 _ -` only; **a cluster name containing `.` is
  rejected.**
- **azure** — allows `A–Z a–z 0–9 -` only; **a cluster name containing `.` or
  `_` is rejected.**

For portability across all three clouds, keep cluster names to letters, digits
and hyphens.

`List` returns only secrets named `klotho-state-<valid-name>`, so a secret
created by hand in the same account, project or vault is never mistaken for a
cluster.

## Binary values

AWS (`SecretBinary`) and GCP (`SecretPayload.Data`) store the opaque record as
raw bytes. Azure Key Vault secret values are strings, so the azure driver
base64-encodes the record on write and decodes it on read.
