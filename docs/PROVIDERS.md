# Infrastructure Provider Support

klotho bootstraps **self-managed Cluster API clusters** — it boots node zero directly
(no kind, no separate management cluster), installs the CAPI operator plus an
infrastructure provider, adopts node zero, and pivots to self-managed. This page tracks
how far each infrastructure provider has been taken and, just as importantly, **where it
has actually been tested on real infrastructure**.

> **Maintainers and users: we want your environment.** Several providers are implemented
> and pass build + unit tests but have never run against live infrastructure, because we
> don't have access to every cloud/hypervisor. If you run one of the environments below,
> please run the provider's `TESTING.md` recipe and report back (see
> [How to report results](#how-to-report-results)). The gaps marked 🟡 are the ones we
> most need help with.

## Status legend

**Implementation**
- ✅ Implemented, and run end-to-end on live infrastructure
- 🟡 Implemented, build + unit tests green, **not yet run live — help wanted**
- 🧪 Experimental / in progress
- ❌ Not implemented yet

**Node-zero adoption** — how CAPI takes over the hand-booted first node
- *by name* — CAPI matches the VM/instance by name (klotho must not pre-set `providerID`)
- *by providerID* — klotho pre-sets `spec.providerID` and CAPI adopts that resource

**Teardown** — klotho's answer to the self-hosted deletion deadlock (the controller runs
on the last control-plane node it must delete, so it can't issue the final destroy from
inside)
- 🧹 Clean, hands-off `klotho delete` to zero, proven live
- ⚠️ Reaches zero, but not hands-off (needs `--force` / manual cleanup today)
- 🚧 External finisher not built yet
- — not applicable

## Support matrix

| Provider | CAP | Adoption | Endpoint / LB | Impl. | Live-tested | Teardown | Tested on |
|---|---|---|---|---|---|---|---|
| Proxmox | CAPMOX | by name | kube-vip / user-supplied | ✅ | ✅ | 🧹 LXC sidecar | Proxmox VE 9.x home lab |
| Docker | CAPD | by name + label | — (local) | ✅ | ✅ | 🧹 cleanup container + `--watch` | podman (Windows/WSL) |
| AWS | CAPA | by tag (no pre-set id) | $0 option (LB disabled) | ✅ | 🟡 not run E2E (build + unit + offline bundle only) | ⚠️ finisher built + unit-tested, live verification outstanding | — |
| Hyper-V | CAPHV | by name | node-zero IP | ✅ | ✅ create → pivot → clean delete | 🧹 `klotho cleanup` host-side finisher: VMs, VHDX, ISO; BYO switch/image denylisted (daemon untouched); finisher proven live | Windows 11, single node |
| libvirt / KVM | CAPLV | by name | node-zero IP | ✅ | ✅ create → pivot → clean delete | 🧹 `klotho cleanup` host-side finisher: domains + volumes; BYO pool/image/network denylisted (no sidecar); finisher proven live | WSL2 nested KVM |
| Linode | CAPL | by `providerID` | $0 option (NodeBalancer optional) | ✅ | 🟡 live run pending | 🚧 finisher TODO | — |
| GCP | CAPG | by name | managed LB (forced) | ✅ | 🟡 **help wanted** | 🚧 finisher TODO | — |
| Hetzner | CAPH | by name (no pre-set id) | $0 option (LB disabled) | ✅ | 🟡 **help wanted** | 🚧 finisher TODO | — |
| DigitalOcean | CAPDO | by `providerID` | managed LB (forced) | ✅ | 🟡 **help wanted** | 🚧 finisher TODO | — |
| OpenStack | CAPO | by name | $0 option (floating IP, no Octavia) | ✅ | 🟡 **help wanted** | 🚧 finisher TODO | — |
| Azure | CAPZ | by name (pre-set ok) | internal LB (forced) | ✅ | 🟡 **help wanted** | 🚧 finisher TODO | — |
| OCI | CAPOCI | by display-name + freeform tags | managed NLB skippable / user-supplied | ✅ | 🟡 **help wanted** | 🚧 finisher TODO | — |
| Apple `vz` | CAPVZ | by name / `providerID` | node-zero IP | ✅ adapter | 🟡 awaiting Mac run | 🧹 `klotho cleanup` daemon finisher (no deadlock); unit-tested, **live finisher run deferred (needs an Apple-Silicon Mac)** | macOS / Apple Silicon |
| vSphere | CAPV | by `providerID` | kube-vip / user-supplied | ✅ | 🟡 **help wanted** | 🧹 govmomi external finisher (no sidecar) | — |

## The teardown finisher (`klotho cleanup`)

A self-managed cluster's controllers die with its last control-plane node, so
cluster-scoped residue (and on a cloud the VPC/LB/SG/NAT) outlives a delete. The
finisher is one Go code path, `klotho cleanup`, that reclaims what klotho created from
outside the cluster once it is gone. It runs identically on the operator's machine,
from `klotho delete --watch`, in a sidecar, or in a Lambda; only the credentials and how
"gone" is detected differ.

- `klotho cleanup <name>` reads the teardown record (the state record's `cleanup`
  payload); `klotho cleanup --from-payload file.json` is self-contained for a detached
  host (`klotho cleanup <name> --export-payload` prints one).
- `--once` (default) checks the cluster API is gone, sweeps, or exits 3 to be re-invoked.
  `--watch` long-polls until it is gone. `--force` asserts it is gone. `--dry-run` prints
  the plan only.
- **Three gates, default keep.** A resource is deleted only if (1) it carries klotho's tag
  `klotho.io/cluster=<name>`, (2) the provider confirms it is natively owned, and (3) it
  is not in the payload's bring-your-own denylist. The plan ("will delete" / "will keep",
  with the reason) is printed before anything is destroyed.
- The state record is the teardown record: it is kept (`klotho list` shows a TEARDOWN
  column) until the finisher confirms zero residue, so an interrupted delete leaves a
  record flagged `deleting` or `unreclaimed`.

A provider opts in by implementing `infrastructure.Cleaner` (and optionally
`infrastructure.PayloadEnricher`); the shared loop lives in `provider/cleanup`. Providers
that have not opted in keep their existing `Teardown` path.

## Provider notes

### Proxmox (CAPMOX) — reference implementation
Adopts the running node-zero VM by name (no duplicate clone, no power cycle). Talks to the
Proxmox API through [go-proxmox](https://github.com/luthermonson/go-proxmox) with a
least-privilege API token (not root). This is the most exercised path — multiple clean
create/delete cycles on a live Proxmox VE 9.x cluster.

**Teardown finisher.** The finisher is `klotho cleanup`, one Go code path that reclaims
what klotho and CAPMOX created for a cluster from outside it (`klotho cleanup <name>` from
any host, or `klotho cleanup --from-payload <file>`); the Proxmox provider supplies only
the `cleanup.Driver` (enumerate with gate evidence, delete, exists). On Proxmox the host
that runs it after klotho has exited is the **cleanup sidecar**: a tiny unprivileged Alpine
LXC that `klotho create` provisions next to the cluster (stopped) carrying the klotho
binary, the cluster's cleanup payload and a credential, and that a fire-and-forget
`klotho delete` simply starts. Its init runs
`klotho cleanup --from-payload /etc/klotho/cleanup.json --watch --yes`: it waits for the
cluster API to stay gone, lets the VM set hold still (Cluster API has done what it can),
then sweeps. No shell sweep. The state record stays flagged `deleting` until a
`klotho cleanup <name>` from a host confirms zero residue (it finds nothing left and
removes the record).

- *Three gates, fail-safe.* A VM is destroyed only if it (1) carries the cluster tag
  `klotho-<name>` (Proxmox's spelling of `klotho.io/cluster=<name>`), (2) is confirmed
  owned — its name is the bootstrap VM's or derives from the cluster name the way CAPMOX
  names machines (`<name>-...`), and (3) is not in the bring-your-own denylist
  (`proxmox.sidecar.denylist`: VMIDs, VM names or volume IDs). Templates are never touched;
  anything that fails a gate is kept and reported with the gate. Workers go before control
  planes, then the bootstrap ISO (owned by its name), then stale sidecars, then the sidecar
  itself.
- *Scoped credential.* At create, klotho mints a privilege-separated API token for the
  cluster whose only ACL is the sidecar's own container. At delete it widens that ACL to
  exactly the VMs that pass the three gates, the storages their disks and the ISO live on,
  and read access to the nodes involved, then bounds the token's lifetime
  (`proxmox.sidecar.tokenTtl`, 30m). A VM the token cannot see is a VM it cannot delete. A
  cluster token that cannot mint tokens falls back to baking itself in, as before.
- *Who deletes the deleter.* The sidecar's last act is a force+purge destroy of its own
  container over the API (permitted by the ACL on `/vms/<sidecar>`); Proxmox stops it and
  removes rootfs and config. If that request never lands, the init shim powers the
  container off and it stays behind tagged `klotho-sidecar`; `Teardown` sweeps every sidecar
  carrying the cluster tag, so `klotho cleanup <name>` from a host removes it. The token
  cannot delete itself — it expires on its own, and the next create of a same-named cluster
  replaces it (dropping its ACLs). A cluster without a sidecar (older klotho, lost
  container) gets one provisioned on demand at delete.
- *Host requirement.* The sidecar needs a static linux/amd64 klotho build. On a linux/amd64
  host klotho bakes itself in; elsewhere set `proxmox.sidecar.klothoBinary` to a
  `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` build, or use `klotho delete --watch`, which needs
  no sidecar. The one-shot template is dropped right after the container is created.

### Docker (CAPD)
Uses the real upstream CAPD controller (klotho binds the Docker socket into it); the only
thing skipped versus `clusterctl` is the kind cluster. Teardown is a Docker-in-Docker
cleanup container plus `klotho delete --watch`, which hands off to the `klotho cleanup`
finisher once the API is gone. The finisher reclaims the cluster's containers, the named
volumes they mounted, and the network klotho created (labelled `klotho.io/managed`; a
pre-existing or still-shared network is kept). For CAPD, gate 1 is the cluster label
(`io.x-k8s.kind.cluster`) and gate 2 a CAPD role label. 100% teardown proven on podman.

### AWS (CAPA)
Adopts node zero by tag — klotho must **not** pre-set `providerID` (CAPA fails a machine
whose id is set but whose instance isn't found). A cost-safe template runs with no NAT and
the control-plane LB disabled, so the only resources klotho itself creates are node zero and
an Elastic IP (no VPC, NAT, load balancer or S3 ignition bucket — the VPC and subnet are
bring-your-own). The template and offline bundle are validated; **the live create has not
been run end-to-end yet** (see [`TESTING.md`](../provider/infrastructure/aws/TESTING.md) —
two blockers first: CAPA #6017 with the LB disabled, and no CNI in the template, which keeps
nodes `NotReady` until one is applied by hand).

**Teardown finisher (built, unit-tested, not yet live-tested).** AWS implements
`infrastructure.Cleaner` + `PayloadEnricher` (`provider/infrastructure/aws/cleanup.go`). It
enumerates by both tags — klotho's `klotho.io/cluster=<name>` (set in the AWSCluster's and
machine templates' `additionalTags` at create time) and CAPA's
`sigs.k8s.io/cluster-api-provider-aws/cluster/<name>`; gate 2 requires `=owned` (`shared`,
the BYO value, or no tag is kept) or klotho's own record of creating the resource. An Elastic
IP is the exception: Prepare allocates and tags it with klotho's tag directly (nothing else
writes that tag on an EIP), so the tag alone confirms ownership and a lost state record does
not leak it. The BYO denylist is the user's VPC / subnet / security-group IDs,
read from `aws.*` config and the spec variables. Delete order: instances, load balancers
(NLB/ALB/classic), target groups, NAT gateways, Elastic IPs, ENIs, security groups, subnets,
route tables, internet gateway, VPC, CAPA-managed IAM instance profiles then roles, ignition
S3 bucket. Hosting it (a Lambda, or an operator/CI run of `klotho cleanup`) is follow-up.
**Live AWS verification is outstanding.**

### Hyper-V (CAPHV) — experimental, single Windows node
See [cluster-api-provider-hyperv](https://github.com/klotho-k8s/cluster-api-provider-hyperv).
The in-cluster controller (Linux) drives a host-side gRPC daemon over TLS + token, because
Hyper-V's only API is local Windows WMI. The full CAPI provider stack has been brought up
healthy on a live host; unattended pivot and a clean, VM-destroying delete are in progress.
Intended for single-Windows-node **development** clusters only.

### Linode (CAPL)
Opposite of AWS: klotho **pre-sets** `spec.providerID` and CAPL adopts that. Implemented
with build + unit coverage; a live create/delete on a real Linode account is pending.

### GCP (CAPG) — help wanted
Adopts node zero by name. Stock CAPG always provisions a managed external load balancer
(an unavoidable ~$20–30/mo standing cost); klotho reserves the same global IP so the
endpoint is known before cert-minting. Build + unit green; **never run live** (no GCP
credentials in the dev environment). See `provider/infrastructure/gcp/TESTING.md`.

### Hetzner Cloud (CAPH) — help wanted
Adopts node zero by name (hcloud variant, not the bare-metal Robot path): klotho
boots a `<cluster>-bootstrap` Hetzner Cloud server with its cloud-init in the
server's `user_data`, and CAPH adopts it by name — on reconcile CAPH tries to
create a server of the same name, hits Hetzner's `uniqueness_error`, and resolves
it by finding and adopting the existing server, then setting `providerID`
(`hcloud://<id>`) itself. So klotho must **not** pre-set `spec.providerID` (the
GCP/CAPD model). The cost-safe flat template disables CAPH's managed load balancer
(`controlPlaneLoadBalancer.enabled: false`) and the private network, so the only
standing cost is the servers; klotho supplies the control plane endpoint (a DNS
name you point at node zero). No cloud controller manager — a `preKubeadmCommand`
reads the numeric server ID from Hetzner's instance-metadata service and sets the
kubelet `--provider-id=hcloud://<id>` directly. klotho reaches hcloud with the
official Go SDK ([`hcloud-go`](https://github.com/hetznercloud/hcloud-go)) using an
`HCLOUD_TOKEN`. Build + unit green; **never run live** (no Hetzner credentials in
the dev environment). See `provider/infrastructure/hetzner/TESTING.md`.

### DigitalOcean (CAPDO) — help wanted
Like Linode: klotho **pre-sets** `spec.providerID` (`digitalocean://<droplet-id>`)
and CAPDO adopts that droplet — CAPDO's only droplet lookup is by the ID parsed
from `spec.providerID`, and with none set it creates a duplicate, so the pre-set
ID is load-bearing. Stock CAPDO always fronts the API server with a managed
DigitalOcean load balancer (an unavoidable ~$12/mo standing cost) and overwrites
`controlPlaneEndpoint` with its IP; klotho creates that load balancer up front so
the endpoint is known before cert-minting and injects its UUID
(`spec.network.apiServerLoadbalancers.resourceId`) so CAPDO adopts it rather than
provisioning a second. Node zero is tagged with CAPDO's apiserver role tag so the
load balancer forwards to it. Build + unit green; **never run live** (no
DigitalOcean credentials in the dev environment). See
`provider/infrastructure/digitalocean/TESTING.md`.

### OpenStack (CAPO) — help wanted
Adopts node zero **by name** — klotho must **not** pre-set `providerID`. CAPO's
`OpenStackServer` reconciler, when it has no recorded instance ID, calls
`GetInstanceStatusByName(name)`, which lists Nova servers with an anchored-exact
name filter (`^<name>$`): exactly one match is reused (adopted) and its UUID
becomes the machine's `providerID`; zero creates a new server; more than one is a
`DuplicateServerNames` error. The Nova server name equals the OpenStackServer
object name equals the OpenStackMachine object name, so klotho boots node zero as
`<cluster>-bootstrap` and CAPO finds and reuses it. `spec.providerID` is
output-only (CAPO overwrites it to `openstack:///<uuid>` once ACTIVE), so klotho
leaves it unset. Confirmed against CAPO v0.15.2 source
(`controllers/openstackserver_controller.go` `getOrCreateServer`,
`pkg/cloud/services/compute/instance.go` `GetInstanceStatusByName`).

The endpoint is cost-aware with **no Octavia load balancer**: klotho allocates a
Neutron floating IP from the external network in `Prepare` (so the endpoint is
known before cert-minting), boots node zero, and associates the floating IP with
it; the flat template disables the managed LB and keeps that floating IP
(`spec.apiServer.floatingIP`) after adoption. Set `openstack.controlPlaneEndpoint`
to an existing floating IP / Octavia VIP / DNS name to bring your own instead
(nothing is allocated). The kubelet is given `openstack:///<nova-uuid>` directly,
so there is no cloud controller manager. klotho talks to Nova/Neutron/Glance with
the official `github.com/gophercloud/gophercloud/v2` SDK, authenticating from a
`clouds.yaml` entry (`openstack.cloud` / `OS_CLOUD`); that clouds.yaml is handed,
base64-encoded, to the in-cluster controller as a per-cluster credential Secret.
Build + unit green; **never run live** (no OpenStack in the dev environment —
self-hostable via DevStack/MicroStack). See
`provider/infrastructure/openstack/TESTING.md`. Teardown reaches zero (servers +
floating IP) but is not yet a hands-off finisher.

### Azure (CAPZ) — help wanted
Adopts node zero by name; a pre-set `providerID` is fine (CAPL-style). Uses an internal
API-server LB plus node zero's own public IP as the endpoint, a BYO resource
group/vnet/subnet, and an `AzureClusterIdentity` service principal. Build + unit green;
**never run live** (no Azure credentials in the dev environment). See
`provider/infrastructure/azure/TESTING.md`.

### OCI (CAPOCI) — help wanted
Adopts node zero by **display name cross-checked against CAPOCI's own ownership freeform
tags**. CAPOCI's machine reconciler finds an existing instance by listing the compartment
filtered to the OCIMachine's name and accepts it only when it carries
`CreatedBy=OCIClusterAPIProvider` and `ClusterResourceIdentifier=<OCICluster.spec.ociResourceIdentifier>`.
So klotho names the bootstrap instance `<cluster>-bootstrap`, pins `ociResourceIdentifier`
to the cluster name in the flat template, and stamps both CAPOCI tags (plus klotho's own
`klotho.io/cluster` ownership tag) on node zero before boot. `spec.providerID` is an output
(`oci://<instance-ocid>`) CAPOCI sets itself — klotho must **not** pre-set it (the GCP/CAPD
model, opposite of Linode). Cloud-init is delivered through the instance metadata `user_data`
key (base64), the same channel CAPOCI uses. Stock CAPOCI always fronts the API server with a
managed OCI load balancer (NLB by default); klotho's flat template instead sets the
`cluster.x-k8s.io/skip-apiserver-lb-management` annotation and a user-supplied
`controlPlaneEndpoint`, so no NLB is provisioned and the endpoint klotho minted the
certificates for stands (point it at node zero's own reserved public IP for a single node,
or an NLB you manage for HA). The cluster uses an **existing VCN + subnet** (networkSpec with
`vcn.skip: true`), the same one node zero booted into, so CAPOCI adopts in place. Host-side
auth is the OCI SDK config file (`~/.oci/config`) or instance principal; the in-cluster
controller uses an `OCIClusterIdentity`/instance principal set up out of band. Build + unit
green; **never run live** (no OCI credentials in the dev environment). Teardown reaches zero
by terminating tagged instances but is not yet hands-off (finisher TODO, like GCP/Linode).
See `provider/infrastructure/oci/TESTING.md`. The OCI Always Free tier (Ampere A1.Flex) or
trial credits are enough to run the recipe.

### libvirt / KVM (CAPLV) — experimental
Adopts node zero by name: klotho boots a `<cluster>-bootstrap` libvirt domain (a qcow2
overlay of a base cloud image with a NoCloud cidata seed on a NAT network), and the
Cluster API libvirt provider adopts it by `spec.domainName`. klotho reaches libvirtd
directly over the connection URI (`qemu:///system`, `qemu+tcp`, `qemu+tls`) with the
pure-Go [go-libvirt](https://github.com/digitalocean/go-libvirt) (no cgo). libvirt has no
load balancer, so the endpoint is node zero's own address (`CONTROL_PLANE_ENDPOINT_HOST`),
and `providerID` is `libvirt://<host>/<domain-uuid>`. Because libvirtd is reachable from
outside, teardown is the clean external finisher — klotho's own `Teardown` destroys and
undefines the domains and deletes the overlay/cidata volumes (the base image is untouched),
so no deletion sidecar is needed. Build + unit green, and **run live on real KVM**: in WSL2
`libvirtd` is the active systemd system daemon, `virsh` is 12.0.0, `/dev/kvm` is present, and
the invoking user is in the `libvirt` group, so `qemu:///system` works without sudo. A live
klotho run booted node zero on KVM and brought the full CAPI stack — including the in-cluster
libvirt infrastructure controller — to Ready and adopted the `LibvirtCluster`; the controller
is exercised live, and a full create → pivot → delete on the latest template is being
re-verified. Working connection details for reproducibility: the klotho CLI dials
`qemu:///system`, the in-cluster controller dials `qemu+tcp://192.168.122.1/system` (the
libvirt NAT bridge gateway, reachable from pods), and the pod CIDR **must** be `10.244.0.0/16`
— the default pod CIDR overlaps the libvirt `192.168.122.0/24` subnet and breaks pod
networking. See `provider/infrastructure/libvirt/TESTING.md` for a WSL2 nested-KVM runbook and
a remote `qemu+tls` (Proxmox Linux VM) alternative.

### Apple Virtualization (CAPVZ) — experimental
See [cluster-api-provider-vz](https://github.com/klotho-k8s/cluster-api-provider-vz). A
host-side gRPC daemon (`capvz-daemon`) supervises one `capvz-runner` process per VM
(launchd-managed), so the daemon can restart without killing VMs. macOS/Apple-Silicon only.
Adopts node zero by name: klotho boots a `<cluster>-bootstrap` vz VM through the daemon (the
daemon copies a raw arm64 base image and builds a NoCloud cidata seed on the Mac from the
bootstrap user-data klotho sends over `AttachCloudInit`), and the Cluster API vz provider
adopts it by `spec.vmName`. klotho reaches the daemon over gRPC with TLS and a bearer token
(the same transport the in-cluster controller uses), in a pure-Go client with no cgo. vz has
no load balancer, so the endpoint is node zero's own address (`CONTROL_PLANE_ENDPOINT_HOST`),
and `providerID` is `vz://<host>/<vmid>`. Because the daemon runs on the host, not inside the
cluster, teardown is the clean external finisher — klotho's own `Teardown` force-stops and
removes the VMs through the daemon (the base image is untouched), so no deletion sidecar is
needed. Build + unit green on any OS (pure Go); **not yet run live** (needs an Apple-Silicon
Mac). See `provider/infrastructure/vz/TESTING.md` for the Mac build/sign/run steps.

### vSphere (CAPV) — help wanted
Uses the upstream govmomi-based Cluster API provider for vSphere (CAPV), not the
supervisor/vm-operator variant. klotho boots a `<cluster>-bootstrap` VM by cloning
a vSphere template through the vCenter API with the official Go SDK
[govmomi](https://github.com/vmware/govmomi), delivering the bootstrap user-data
through the VMware **guestinfo** cloud-init datasource (`guestinfo.userdata` /
`guestinfo.metadata`, base64), and reads the VM's BIOS UUID for the provider ID
`vsphere://<uuid>`. vSphere has no cloud load balancer, so the control-plane
endpoint is a static VIP the user supplies (`CONTROL_PLANE_ENDPOINT_IP`), realised
by a kube-vip static pod on node zero. The flat single-node template runs **no
vSphere CPI/CSI**: the kubelet self-registers its provider ID from the guestinfo
metadata instance-id, so the Machine<->Node ref completes with no cloud controller
manager. Because vCenter is reachable from outside the cluster (like Proxmox),
teardown is the clean external finisher — klotho's own `Teardown` powers off and
deletes the VMs through govmomi (the template is untouched), so no deletion
sidecar is needed.

**Adoption is `providerID`-based (CAPL-style), and unverified live.** CAPV has no
field to adopt a pre-existing VM by name — its only native create path is
clone-from-template, and it identifies its VM by the BIOS UUID behind the provider
ID (confirmed against the `infrastructure.cluster.x-k8s.io/v1beta2` govmomi-mode
CRDs on CAPV `main`). So klotho pre-sets the `VSphereMachine`'s `spec.providerID`
to the running VM's `vsphere://<uuid>`, intending CAPV to adopt it rather than
clone a duplicate. This is **not** an officially documented CAPV feature and MUST
be confirmed on a live vCenter — see `provider/infrastructure/vsphere/TESTING.md`.
Build + unit green; **never run live** (no vCenter in the dev environment; `vcsim`
runs no real VMs, so it cannot exercise the lifecycle).

## Help wanted — test on your environment

If you have access to any of these, you can move a provider from 🟡 to ✅:

- **GCP** — a GCP project with Compute access. Run `provider/infrastructure/gcp/TESTING.md`.
- **Azure** — a subscription + a service principal. Run `provider/infrastructure/azure/TESTING.md`.
- **Linode** — an API token. Run `provider/infrastructure/linode/TESTING.md`.
- **Hetzner Cloud** — an hcloud API token and an SSH key in the project. Run
  `provider/infrastructure/hetzner/TESTING.md`.
- **vSphere** — a vCenter + ESXi host. Run `provider/infrastructure/vsphere/TESTING.md`
  (confirm CAPV adopts node zero rather than cloning a duplicate — the unverified path).
- **DigitalOcean** — an API token. Run `provider/infrastructure/digitalocean/TESTING.md`.
- **OpenStack** — any OpenStack cloud (a free local DevStack or MicroStack works). Run
  `provider/infrastructure/openstack/TESTING.md`.
- **OCI** — an Oracle Cloud tenancy (the Always Free tier / trial credits suffice). Run
  `provider/infrastructure/oci/TESTING.md`.

For each run, the three things we care about:
1. Does the cluster come up (node zero → CAPI stack Ready)?
2. Does it **pivot to self-managed**?
3. Does `klotho delete` reach **zero with no dangling resources**?

## How to report results

- **Quickest:** open a PR editing this file — update the provider's `Live-tested` and
  `Tested on` columns, and add a dated line to its notes (e.g. *"2026-11-30: full
  create/pivot/delete on GCP us-central1, e2-medium — clean."*).
- **Or** open an issue with the provider's `TESTING.md` checklist output, your environment
  (versions, region/host), and anything that needed a workaround.

Partial results are welcome — "came up and pivoted but delete left an orphan LB" is exactly
the kind of signal that closes gaps.
