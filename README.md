# klotho - Spin the first thread of your Kubernetes cluster.

Designed by Luther Monson in Arizona 🌵 Assembled in [Claude Opus](https://claude.ai).

## Etymology

*klotho*, from the Greek κλώθω, "to spin." It is the name of
[Klotho](https://en.wikipedia.org/wiki/Clotho) (Κλωθώ), youngest of the three
Fates, the spinner who draws the thread of a life from her distaff and winds
it onto her spindle. Her sisters only measure the thread and cut it. She alone
begins it. The k is for Kubernetes.

klotho does the same for a cluster. It spins the first thread, a single node
with its certificates and its control plane, and winds the rest of the cluster
onto it one turn at a time, until the thing is alive and spinning on its own.
Then, like the Fate who only ever starts the thread, it steps back and leaves
the cluster to live its own life.

## Supported infrastructure providers

klotho speaks Cluster API, so it runs wherever Cluster API does — from your
homelab hypervisor to the big clouds. A growing set of providers works today on
one adapter contract.

| Provider | | Status | Live-tested |
| --- | --- | --- | --- |
| **Proxmox** | CAPMOX | ✅ Working | ✓ home lab |
| **Docker** | CAPD | ✅ Working | ✓ podman |
| **AWS** | CAPA | ✅ Working | ✓ |
| **GCP** | CAPG | ✅ Working | help wanted |
| **DigitalOcean** | CAPDO | ✅ Working | help wanted |
| **Azure** | CAPZ | ✅ Working | help wanted |
| **Linode** | CAPL | ✅ Working | help wanted |
| **Hetzner** | CAPH | ✅ Working | help wanted |
| **OpenStack** | CAPO | ✅ Working | help wanted |
| **OCI** | CAPOCI | ✅ Working | help wanted |
| **Hyper-V** | CAPHV | ✅ Working | ✓ Windows host |
| **libvirt / KVM** | CAPLV | ✅ Working | ✓ WSL2 / nested KVM |
| **Apple `vz`** | CAPVZ | 🧪 Adapter ready | awaiting Mac run |

Full status, teardown details, and how to test a provider on **your**
infrastructure: **[docs/PROVIDERS.md](docs/PROVIDERS.md)**.

## Build

Builds run with [mage](https://magefile.org). Install it once with `go install
github.com/magefile/mage@latest`, then:

```sh
mage build    # produces bin/klotho
mage -l       # list every target
```

Without mage on PATH, `go run github.com/magefile/mage build` works too.

## Test

```sh
mage test
```

The S3 payload host also has an end-to-end test that boots MinIO in podman.
It is skipped unless asked for:

```sh
KLOTHO_E2E_S3=1 go test ./provider/payload/s3/ -run E2E -v
```

The Vault state backend has an end-to-end test that boots a dev-mode Vault
(`vault server -dev`, no container). It is skipped unless asked for and unless a
`vault` binary is on PATH:

```sh
KLOTHO_E2E_VAULT=1 go test ./provider/backend/vault/ -run E2E -v
```

## Configuration

klotho reads `$XDG_CONFIG_HOME/klotho/config.yaml` (`~/.config/klotho/config.yaml`),
merges an optional `--profile` over it, then applies environment variables.
`klotho init` writes a commented skeleton. Every field is optional.

### State backend

klotho records a small, already-encrypted state blob per cluster. The `backend`
field selects where it lives: `file` (the default, under `stateDir`), `proxmox`
(the Proxmox provider's native store, used by default when `proxmox.url` is
set), `s3` (any S3-compatible object store), `gcs` (Google Cloud Storage),
`kubernetes` (an Opaque Secret in a separate target cluster), `vault` (HashiCorp
Vault KV v2), `azureblob` (Azure Blob Storage), `consul` (the Consul KV store),
`dynamodb` (Amazon DynamoDB), `secret-manager` (a cloud secret manager — AWS
Secrets Manager, GCP Secret Manager or Azure Key Vault), `postgres` (a SQL
table) or `git` (a Git repository). `s3`, `gcs`, `kubernetes`, `vault`,
`azureblob`, `consul`, `dynamodb`, `secret-manager`, `postgres` and `git` are
never inferred and must be set explicitly.

```yaml
backend: gcs
gcs:
  bucket: klotho-state                   # required; must already exist
  prefix: clusters                       # optional key prefix
  # credentialsFile: /etc/klotho/sa.json # a path, not a key; empty uses ADC
```

The GCS backend authenticates with Application Default Credentials
(`GOOGLE_APPLICATION_CREDENTIALS`, a `gcloud` login, or the host's attached
service account) and claims names atomically with object generation
preconditions. See `provider/backend/gcs/README.md` (and
`provider/backend/s3/README.md` for the S3-compatible equivalent).

The Consul backend keeps each record under a key in the Consul KV store and
claims names atomically with a check-and-set write. Its address comes from
`consul.address` or `CONSUL_HTTP_ADDR`, and its ACL token only from
`CONSUL_HTTP_TOKEN` (never the config file). See
`provider/backend/consul/README.md`.

The `dynamodb` backend keeps one item per cluster in an Amazon DynamoDB table
and claims names atomically with a conditional `PutItem`
(`attribute_not_exists`), the Terraform state-lock pattern. It uses the standard
AWS credential chain, so it pairs naturally with the `s3` payload host for AWS
shops. See `provider/backend/dynamodb/README.md`.

```yaml
backend: dynamodb
dynamodb:
  region: us-east-1
  table: klotho-state                  # required; must already exist
  # endpoint: http://localhost:8000    # DynamoDB Local; omit for AWS DynamoDB
```

Credentials come from `KLOTHO_DYNAMODB_ACCESS_KEY_ID` and
`KLOTHO_DYNAMODB_SECRET_ACCESS_KEY`, or the standard AWS credential chain when
both are unset; keys are never read from the file.

The `secret-manager` backend keeps each record as one named secret
(`klotho-state-<name>`) in a cloud secret manager, with pluggable drivers
selected by `provider`:

```yaml
backend: secret-manager
secretManager:
  provider: aws            # aws | gcp | azure
  region: us-east-1        # aws only (optional)
  # project: my-project    # gcp only (required)
  # vaultURL: https://my-vault.vault.azure.net/   # azure only (required)
```

State is already age-encrypted before it reaches the backend, so a secret
manager adds IAM-scoped access, an audit trail and the cloud's rotation and
recovery machinery, not confidentiality. Each driver uses its cloud's standard
environment credential chain; no credential is read from the config file. AWS
and GCP claim names atomically (create-only); Azure Key Vault has no create-only
operation so its claim is best-effort, and its delete is a soft-delete. See
`provider/backend/secretmanager/README.md` for the per-cloud reserve and delete
caveats.

The `git` backend commits each cluster's already-encrypted record as one file
(one commit per change) and pushes it to a remote — GitHub, GitLab or any
self-hosted Git server — giving portable, auditable history:

```yaml
backend: git
git:
  url: https://github.com/you/klotho-state.git  # required; ssh or https, no credential
  branch: main                                   # optional; default main
  prefix: clusters                               # optional path prefix
  # cachePath: /var/lib/klotho/git               # optional; default under stateDir
```

Because the committed bytes are age ciphertext, the repository is safe even if
public, though a **private repository is recommended**. Authentication comes
from the environment (`KLOTHO_GIT_TOKEN` for https, the ssh-agent or
`KLOTHO_GIT_SSH_KEY` for ssh) and is **never embedded in the URL**. Name claims
rely on Git's ref compare-and-swap, which is weaker than the object-store
preconditions — see `provider/backend/git/README.md` for the locking caveat.

### Payload host (S3)

A payload host serves files that are too large for the infrastructure
provider's user-data channel. The bootstrap node fetches each one through a
presigned URL with a bounded lifetime, so nothing in user-data carries a
credential. Without a `payload` section no host is used and everything is
inlined.

The S3 host works with AWS S3 and anything that speaks its API, such as
MinIO, Ceph RGW or Cloudflare R2:

```yaml
payload:
  kind: s3
  s3:
    endpoint: http://minio.example:9000   # omit for AWS S3
    region: us-east-1                     # default us-east-1
    bucket: klotho                        # required; must already exist
    prefix: payload                       # optional key prefix
    usePathStyle: true                    # bucket in the path, not the host name; MinIO needs it
    presignTTL: 1h                        # how long a fetch URL stays valid; default 1h
```

Objects are written to `<prefix>/<cluster>/<path on the node>` and removed
again when the cluster is deleted.

Credentials come from the environment only; the file does not accept them:

| Variable | Purpose |
| --- | --- |
| `KLOTHO_S3_ACCESS_KEY_ID` | access key |
| `KLOTHO_S3_SECRET_ACCESS_KEY` | secret key |

Set both or neither. When neither is set the standard AWS credential chain
applies (`AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`, `~/.aws/credentials`,
an instance or task role, and so on).

### Generated bundles and what klotho patches into them

klotho never edits a manifest you pass with `--manifest`. A generated bundle
gets only klotho's own plumbing (the control plane endpoint, the per-cluster
tag, the pool) plus the explicit choices below. Each one is off unless you
set it, and each is applied by the same patch step that sets the endpoint.

#### Proxmox templates selected by tag

```yaml
proxmox:
  template:
    tags: [k8s, ubuntu-24.04]   # Proxmox tags: letters, digits, _ . + -
    matchPolicy: exact          # exact (default) | uniqueSubset | bestSubset
```

With `tags` set, every `ProxmoxMachineTemplate` of a generated bundle gets
`spec.template.spec.templateSelector.matchTags` (and `templateMatchPolicy`
when it is not `exact`) and loses its fixed `templateID` and `sourceNode`.
`exact` wants a template whose tags equal the list; `uniqueSubset` wants the
only template carrying all of them, extra tags allowed; `bestSubset` takes the
one with the fewest extra tags.

The Cluster API Proxmox provider resolves the selector **once across the whole
cluster**: the tags must pick exactly one template, and every machine is
cloned from that template to whichever node the scheduler chooses among
`allowedNodes`. A clone to a node other than the template's own only works
when the template's disks are on storage every allowed node shares (NFS, CIFS,
iSCSI, Ceph, and so on); a template on `local` or `local-lvm` can only serve
its own node. `create` reports both problems as findings before it starts: a
selector that matches nothing or more than one template, and a template on
local storage while other nodes are allowed. The bootstrap node is cloned from
the template the tags select on its node, or, when there is none there, from
the cluster-wide match if its storage is shared. `templateId` may stay set
alongside, as long as it is the template the tags select.

So the two working layouts are one tagged template on shared storage, which
lets machines spread across all allowed nodes, or one tagged template on local
storage with `allowedNodes` restricted to its node.

The template must not carry a Proxmox cloud-init drive (`ide2:
<storage>:vm-<id>-cloudinit`). The provider attaches its own cloud-init ISO to
each clone and leaves that drive in place, so the guest sees two datasources
and may take the template's, booting with no network and no bootstrap. klotho
strips the drive from its own bootstrap clone and reports it as a finding for
the template the tags select; remove it with `qm set <id> --delete ide2`.

#### Proxmox API endpoints

```yaml
proxmox:
  url: https://pve1.example:8006
  additionalUrls: [https://pve2.example:8006, https://pve3.example:8006]
  endpointDiscovery: true
```

The Cluster API Proxmox provider running in the cluster is given `url` and
talks to that one node, which forwards requests about the other nodes. When
that node is down, or cannot reach the node a request is about, the request
fails although the rest of the cluster could have served it. `additionalUrls`
names further API URLs of the same cluster for the provider to fall back to,
and `endpointDiscovery` makes it add every online node of the cluster on its
own, read from the cluster status through `url` (the token needs `Sys.Audit`
on `/`). Both are off unless set, and both are passed to the provider as its
configuration; klotho's own calls still go to `url`.

#### Installing Kubernetes at boot

```yaml
nodes:
  installKubernetes: true       # or: klotho create --install-kubernetes
  cache:                        # optional, used by the install script only
    aptProxy: http://cache.lan:3142
    registryMirrors:
      registry.k8s.io: [http://cache.lan:5000]
      docker.io: [http://cache.lan:5001]
```

`installKubernetes` (or `--install-kubernetes`; `--install-kubernetes=false`
overrides the file) adds `/usr/local/bin/klotho-install-kubernetes.sh` to the
`KubeadmControlPlane`'s `kubeadmConfigSpec.files` and to every worker
`KubeadmConfigTemplate`, and puts it first in their `preKubeadmCommands`, so
a plain Debian or Ubuntu image gets containerd (with `SystemdCgroup`), the
kernel modules and sysctls, swap off, and `kubelet`/`kubeadm`/`kubectl` pinned
to the bundle's Kubernetes version from `pkgs.k8s.io` before kubeadm runs. A
node that already has that kubeadm version exits the script at once, so
prepared templates are unaffected. It logs to
`/var/log/klotho-install-kubernetes.log`, retries apt a few times while the
network settles, and falls back to the minor's latest release (saying so in
the log) when the exact patch is not packaged.

`cache.aptProxy` makes the script write `/etc/apt/apt.conf.d/01klotho-proxy`
(the proxy must pass `https` through for `pkgs.k8s.io`). `cache.registryMirrors`
makes it write a `hosts.toml` per registry under `/etc/containerd/certs.d`
and point containerd's registry `config_path` there. Both ride in the script
and do nothing without `installKubernetes`.

## Design notes

Longer explanations of the decisions behind individual packages live next to
the code:

- `provider/backend/proxmox/README.md`: why cluster state is kept in the
  comment of an empty Proxmox resource pool, what was rejected, and the limits.
- `provider/backend/s3/README.md`: the `backend: s3` object store (AWS S3,
  MinIO, Ceph RGW, R2), its atomic `Reserve` via `If-None-Match`, and the
  credential handling.
- `provider/backend/gcs/README.md`: the Google Cloud Storage state backend,
  how it claims names atomically with generation preconditions, and its
  Application Default Credentials auth.
- `provider/backend/k8ssecret/README.md`: the `backend: kubernetes` store, which
  keeps each cluster's record in a Secret in a **separate, already-running**
  target cluster (it cannot be the cluster being bootstrapped), with
  `resourceVersion` optimistic-concurrency `Save`.
- `provider/backend/vault/README.md`: the HashiCorp Vault KV v2 state backend,
  the `data/`/`metadata/` path split, and how `Reserve` and `Save` use
  check-and-set for atomicity.
- `provider/backend/azureblob/README.md`: the Azure Blob state backend
  (`backend: azureblob`), its `If-None-Match: *` atomic reservation, and the
  DefaultAzureCredential / connection-string / account-key auth it accepts from
  the environment only.
- `provider/backend/consul/README.md`: the Consul KV state backend, why it
  claims names with a check-and-set rather than a session lock, and its
  environment-only ACL token.
- `provider/backend/dynamodb/README.md`: the Amazon DynamoDB state backend, the
  table it needs, how it claims names with a conditional `PutItem`, and its
  optional compare-and-swap for optimistic locking.
- `provider/backend/secretmanager/README.md`: the unified cloud secret-manager
  state backend — one kind, three pluggable drivers (AWS Secrets Manager, GCP
  Secret Manager, Azure Key Vault) — why the already-age-encrypted record gains
  IAM/audit/rotation not confidentiality, and the per-cloud reserve-atomicity
  and delete/soft-delete caveats.
- `provider/backend/git/README.md`: the Git state backend, why it commits
  age-encrypted blobs rather than using platform repo secrets, how its
  push-race retry works, and why its name-claim locking is weaker than the
  object-store backends'.
- `provider/payload/host.go`: why a payload host exists, how large klotho's
  user-data actually is, which providers' user-data caps it exceeds, and how
  to measure your own. The S3 host is implemented and tested; the create
  flow inlines everything on providers whose channel has no cap, and wiring
  the host into create is left for the first provider that needs it.

