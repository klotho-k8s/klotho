# klotho

**klotho is a command-line tool that bootstraps self-managed
[Cluster API](https://cluster-api.sigs.k8s.io) Kubernetes clusters.** Point it
at your infrastructure and it builds a cluster that manages itself — no separate
management cluster to run first, and no throwaway `kind` cluster along the way.

```sh
klotho create prod --provider proxmox --control-plane-count 3 --worker-count 3
```

## How it works

Cluster API is the Kubernetes-native way to declare and manage clusters, but it
normally needs a cluster to run in — so you start by standing up a *management*
cluster (often a local `kind` cluster) just to create your real one. klotho
removes that step.

klotho boots the first node directly from cloud-init, installs the Cluster API
controllers plus your chosen infrastructure provider onto it, adopts that node,
and **pivots** management onto the new cluster. From then on the cluster runs
its own Cluster API and reconciles itself. klotho spins the first thread and
steps back; there is never a second cluster to look after.

Teardown is the mirror image. Because the controllers live *on* the cluster
they manage, deleting the last control-plane node would kill the controller
mid-delete. `klotho cleanup` is an external finisher that reclaims whatever
klotho created once the cluster is gone — safely, with a default-keep policy.
See **[docs/PROVIDERS.md § teardown](docs/PROVIDERS.md#the-teardown-finisher-klotho-cleanup)**.

## Quick start

```sh
mage build                     # produces bin/klotho (see Build, below)

klotho init                    # write a commented ~/.config/klotho/config.yaml
klotho create dev --provider docker        # bootstrap a cluster
klotho list                                # show clusters and teardown state
klotho shell dev                           # open a kubeconfig'd shell at the cluster
klotho delete dev --watch                  # delete, then finish cleanup from outside
```

`create` takes the infrastructure provider (`--provider`), an optional control
plane (`--control-plane kubeadm|k0s|k3s|rke2`, default kubeadm), machine counts,
Kubernetes version, and more; `--dry-run <dir>` renders the manifests and
user-data without provisioning. klotho reports problems as findings and refuses
to start unless you pass `--force`; it never edits a manifest you supply with
`--manifest`. Run `klotho <command> --help` for the full flag set.

## Supported infrastructure providers

klotho speaks Cluster API, so it runs wherever Cluster API does — from your
homelab hypervisor to the big clouds — on one adapter contract. Every provider
below is implemented and passes build + unit tests; the **Live-tested** column
is where the full create→pivot→delete flow has been exercised on real
infrastructure.

| Provider | CAPI | Live-tested |
| --- | --- | --- |
| **Proxmox** | CAPMOX | ✅ home lab |
| **Docker** | CAPD | ✅ podman |
| **Hyper-V** | CAPHV | ✅ Windows host |
| **libvirt / KVM** | CAPLV | ✅ WSL2 / nested KVM |
| **AWS** | CAPA | 🟡 build + unit only — help wanted |
| **GCP** | CAPG | 🟡 help wanted |
| **Azure** | CAPZ | 🟡 help wanted |
| **DigitalOcean** | CAPDO | 🟡 help wanted |
| **Linode** | CAPL | 🟡 help wanted |
| **Hetzner** | CAPH | 🟡 help wanted |
| **OpenStack** | CAPO | 🟡 help wanted |
| **OCI** | CAPOCI | 🟡 help wanted |
| **vSphere** | CAPV | 🟡 help wanted |
| **Apple `vz`** | CAPVZ | 🧪 awaiting Mac run |

Full implementation status, node-zero adoption, teardown details, and how to
test a provider on **your** infrastructure (we want your environment):
**[docs/PROVIDERS.md](docs/PROVIDERS.md)**.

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

Two end-to-end tests are skipped unless asked for. The S3 payload host boots
MinIO in podman; the Vault state backend boots a dev-mode Vault (`vault server
-dev`, no container, needs a `vault` binary on PATH):

```sh
KLOTHO_E2E_S3=1    go test ./provider/payload/s3/     -run E2E -v
KLOTHO_E2E_VAULT=1 go test ./provider/backend/vault/  -run E2E -v
```

## Configuration

klotho reads `$XDG_CONFIG_HOME/klotho/config.yaml`
(`~/.config/klotho/config.yaml`), merges an optional `--profile` over it, then
applies environment variables. `klotho init` writes a commented skeleton, and
every field is optional. The config file selects the state backend (where
klotho keeps its small, already-encrypted per-cluster record), an optional
payload host, and what klotho patches into a generated bundle.

The full reference — all twelve state backends, the S3 payload host, Proxmox
template selection and endpoint discovery, boot-time Kubernetes install, and the
per-package design notes — is in **[docs/CONFIGURATION.md](docs/CONFIGURATION.md)**.

## Documentation

- **[docs/PROVIDERS.md](docs/PROVIDERS.md)** — per-provider status, adoption,
  teardown, and test recipes.
- **[docs/CONFIGURATION.md](docs/CONFIGURATION.md)** — the config file in depth.
- **[docs/day-2-operations.md](docs/day-2-operations.md)** — operating a cluster
  after it is up.
- **[docs/UPGRADES.md](docs/UPGRADES.md)** — `klotho upgrade`.
- **[docs/AUTOSCALER.md](docs/AUTOSCALER.md)** — the cluster autoscaler.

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

---

Designed by Luther Monson in Arizona 🌵 Assembled in [Claude Opus](https://claude.ai).
