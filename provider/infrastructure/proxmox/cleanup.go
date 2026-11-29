package proxmox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	gp "github.com/luthermonson/go-proxmox"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

var (
	_ infrastructure.Cleaner         = (*Provider)(nil)
	_ infrastructure.PayloadEnricher = (*Provider)(nil)
	_ cleanup.Driver                 = (*finisherDriver)(nil)
)

// cleanup.Payload.Locus keys the Proxmox finisher reads: the sidecar's own
// container, which it deletes last. Both unset means the finisher runs from a
// host, not a sidecar, and has nothing of itself to remove.
const (
	LocusSidecarNode = "sidecar.node"
	LocusSidecarVMID = "sidecar.vmid"
)

// Deletion tiers: workers, then control plane machines, then the bootstrap
// VM, then the bootstrap ISO, then stale sidecars, then this sidecar itself.
const (
	orderWorker = iota
	orderControlPlane
	orderBootstrap
	orderISO
	orderSidecar
	orderSelf
)

// Settle pacing: how often the cluster's VMs are re-listed while Cluster API
// finishes what it can, and how many unchanged listings mean it is done (the
// last control plane node cannot delete itself, so the set stops shrinking
// rather than reaching zero).
const (
	settlePoll   = 5 * time.Second
	settleRounds = 3
	settleMax    = 10 * time.Minute
)

// Cleanup implements infrastructure.Cleaner: the Proxmox teardown finisher. It
// reclaims what klotho and the Cluster API Proxmox provider created for the
// cluster from outside it, under the three-gate rule (see the cleanup
// package), through the Proxmox API. It runs identically from a host
// (`klotho cleanup <cluster>`) and from the cleanup sidecar
// (`klotho cleanup --from-payload`); only the credential differs.
//
// For Proxmox the gates read:
//
//  1. tag: the VM carries the cluster's Proxmox tag Tag(cluster), which is
//     how klotho and the Cluster API Proxmox provider express
//     klotho.io/cluster=<cluster> on guests (Proxmox tags cannot hold "/" or
//     "="); the bootstrap ISO is tagged by its name, ISOName(cluster);
//  2. owned: the VM's name proves it was created for the cluster, being the
//     bootstrap VM's or derived from the cluster name the way the Cluster API
//     Proxmox provider names machines ("<cluster>-..."); a sidecar container
//     also carries SidecarTag; templates are never owned;
//  3. not in Payload.Denylist (VMIDs, VM names or volume IDs).
//
// Enumerate first lets Cluster API finish what it can (the listing must hold
// still), so a worker a controller is still destroying is not raced.
func (p *Provider) Cleanup(ctx context.Context, pl cleanup.Payload, o cleanup.Options) (cleanup.Result, error) {
	return cleanup.Run(ctx, pl, &finisherDriver{p: p, settle: true}, o)
}

// EnrichCleanupPayload implements infrastructure.PayloadEnricher: the
// bring-your-own denylist from configuration, and the preferred node as the
// locus. Nothing else is needed: Proxmox resources are found by tag and name
// across the whole cluster.
func (p *Provider) EnrichCleanupPayload(_ *cluster.State, base cleanup.Payload) cleanup.Payload {
	if base.Locus == nil {
		base.Locus = map[string]string{}
	}
	if p.cfg.Node != "" {
		base.Locus["node"] = p.cfg.Node
	}
	base.Denylist = append(base.Denylist, p.cfg.Sidecar.Denylist...)
	return base
}

// finisherDriver is the Proxmox cleanup.Driver.
type finisherDriver struct {
	p *Provider
	// settle makes Enumerate wait for the cluster's VM set to hold still.
	settle bool
	// selfDeleted records that this sidecar's own destroy was accepted: the
	// container is going away with this process, so Exists reports it gone.
	selfDeleted bool
}

func ownerTags(cluster string) map[string]string {
	return map[string]string{cleanup.OwnerTagKey: cluster}
}

// vmOrder tiers a VM by the role its name reveals.
func vmOrder(name, cluster string) int {
	lower := strings.ToLower(name)
	switch {
	case strings.EqualFold(name, VMName(cluster)):
		return orderBootstrap
	case strings.Contains(lower, "-control-plane-"):
		return orderControlPlane
	}
	return orderWorker
}

// ownedVMName reports whether a VM name proves the VM was created for
// cluster: it is the bootstrap VM's name, or starts with "<cluster>-" the way
// the Cluster API Proxmox provider names the machines it clones (the VM name
// is the Machine name).
func ownedVMName(name, cluster string) bool {
	if name == "" || cluster == "" {
		return false
	}
	if strings.EqualFold(name, VMName(cluster)) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(name), strings.ToLower(cluster)+"-")
}

// vmCandidate turns a listed guest into a candidate with its gate evidence.
func vmCandidate(v *gp.ClusterResource, cluster string) cleanup.Candidate {
	c := cleanup.Candidate{Kind: ResourceKindVM, ID: strconv.FormatUint(v.VMID, 10), Name: v.Name, Order: vmOrder(v.Name, cluster)}
	if resHasTag(v, Tag(cluster)) {
		c.Tags = ownerTags(cluster)
	}
	switch {
	case v.Template != 0:
		c.OwnedWhy = "is a template"
	case !ownedVMName(v.Name, cluster):
		c.OwnedWhy = fmt.Sprintf("name %q is not derived from cluster %s, so not created by klotho or Cluster API", v.Name, cluster)
	default:
		c.Owned = true
	}
	return c
}

// Enumerate implements cleanup.Driver: every QEMU VM carrying the cluster's
// tag (plus VMs in the payload plan, so a VM that lost its tag is reported as
// kept), the bootstrap ISO wherever it is found, and the cluster's cleanup
// sidecars, this one last.
func (d *finisherDriver) Enumerate(ctx context.Context, pl cleanup.Payload) ([]cleanup.Candidate, error) {
	p := d.p
	if d.settle {
		if err := p.awaitSettled(ctx, Tag(pl.Cluster)); err != nil {
			return nil, err
		}
	}
	res, err := p.resources(ctx, resourceVM)
	if err != nil {
		return nil, err
	}
	sortByVMID(res)
	var out []cleanup.Candidate
	seen := map[string]bool{}
	add := func(c cleanup.Candidate) {
		key := c.Kind + "|" + c.ID
		if !seen[key] {
			seen[key] = true
			out = append(out, c)
		}
	}

	planned := map[string]bool{}
	for _, r := range pl.Plan {
		if r.Kind == ResourceKindVM {
			planned[r.ID] = true
		}
	}
	tag, selfNode, selfVMID := Tag(pl.Cluster), pl.Locus[LocusSidecarNode], pl.Locus[LocusSidecarVMID]
	var self *cleanup.Candidate
	for _, v := range res {
		id := strconv.FormatUint(v.VMID, 10)
		switch v.Type {
		case "qemu":
			if resHasTag(v, tag) || planned[id] || planned[vmID(v.Node, int(v.VMID))] {
				add(vmCandidate(v, pl.Cluster))
			}
		case "lxc":
			if !resHasTag(v, tag) {
				continue
			}
			c := cleanup.Candidate{Kind: ResourceKindSidecar, ID: id, Name: v.Name, Tags: ownerTags(pl.Cluster), Order: orderSidecar}
			if resHasTag(v, SidecarTag) {
				c.Owned = true
			} else {
				c.OwnedWhy = "container does not carry " + SidecarTag + ", so not a klotho cleanup sidecar"
			}
			if v.Node == selfNode && id == selfVMID {
				c.Order = orderSelf
				self = &c
				continue
			}
			add(c)
		}
	}

	isos, err := p.findISOs(ctx, pl.Cluster)
	if err != nil {
		return nil, fmt.Errorf("looking for the bootstrap ISO: %w", err)
	}
	for _, iso := range isos {
		// Named ISOName(cluster) on purpose by klotho: that name is both its
		// tag and its proof of ownership.
		add(cleanup.Candidate{Kind: ResourceKindISO, ID: iso.volid, Name: iso.file, Tags: ownerTags(pl.Cluster), Owned: true, Order: orderISO})
	}
	if self != nil {
		// Last: deleting it ends this process.
		add(*self)
	}
	return out, nil
}

// Delete implements cleanup.Driver. The tag is re-verified at delete time.
func (d *finisherDriver) Delete(ctx context.Context, pl cleanup.Payload, c cleanup.Candidate) error {
	p := d.p
	switch c.Kind {
	case ResourceKindVM, ResourceKindSidecar:
		v, err := p.findGuest(ctx, c.ID)
		if err != nil {
			return err
		}
		if v == nil {
			return nil
		}
		if !resHasTag(v, Tag(pl.Cluster)) {
			return fmt.Errorf("refusing to delete %s %s (%s): it no longer carries tag %s", c.Kind, c.ID, v.Name, Tag(pl.Cluster))
		}
		if c.Kind == ResourceKindVM {
			if v.Type != "qemu" {
				return fmt.Errorf("refusing to delete %s: it is a %s, not a QEMU VM", c.ID, v.Type)
			}
			return p.destroyVM(ctx, v.Node, int(v.VMID))
		}
		if v.Node == pl.Locus[LocusSidecarNode] && c.ID == pl.Locus[LocusSidecarVMID] {
			// Self: a forced destroy stops the container (killing this process)
			// and removes rootfs and config. The task was accepted when the call
			// returns, which is as much as this process will ever see.
			p.log().Info("deleting own sidecar container; this is the finisher's last act", "vmid", c.ID, "node", v.Node)
			_, err := p.deleteContainer(ctx, v.Node, int(v.VMID), true)
			if err == nil || errors.Is(err, errVMNotFound) {
				d.selfDeleted = true
				return nil
			}
			return err
		}
		return p.destroyContainer(ctx, v.Node, int(v.VMID))
	case ResourceKindISO:
		isos, err := p.findISOs(ctx, pl.Cluster)
		if err != nil {
			return err
		}
		for _, iso := range isos {
			if iso.volid != c.ID {
				continue
			}
			upid, err := p.deleteVolume(ctx, iso.node, iso.storage, iso.volid)
			if err == nil {
				err = p.wait(ctx, upid)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("proxmox provider: unknown resource kind %q", c.Kind)
}

// Exists implements cleanup.Driver.
func (d *finisherDriver) Exists(ctx context.Context, pl cleanup.Payload, c cleanup.Candidate) (bool, error) {
	p := d.p
	switch c.Kind {
	case ResourceKindVM, ResourceKindSidecar:
		if d.selfDeleted && c.Kind == ResourceKindSidecar && c.ID == pl.Locus[LocusSidecarVMID] {
			return false, nil
		}
		v, err := p.findGuest(ctx, c.ID)
		return v != nil, err
	case ResourceKindISO:
		isos, err := p.findISOs(ctx, pl.Cluster)
		if err != nil {
			return false, err
		}
		for _, iso := range isos {
			if iso.volid == c.ID {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

// findGuest looks a guest (QEMU or LXC) up by VMID across the cluster. It
// returns nil when there is none.
func (p *Provider) findGuest(ctx context.Context, id string) (*gp.ClusterResource, error) {
	vmid, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("proxmox provider: malformed VMID %q", id)
	}
	res, err := p.resources(ctx, resourceVM)
	if err != nil {
		return nil, err
	}
	for _, v := range res {
		if v.VMID == vmid {
			return v, nil
		}
	}
	return nil, nil
}

// awaitSettled polls the cluster's tagged VMs until none remain, the count has
// held still for settleRounds listings, or settleMax has passed. It is how the
// finisher lets Cluster API delete what it can before sweeping the rest.
func (p *Provider) awaitSettled(ctx context.Context, tag string) error {
	poll := settlePoll
	if p.cleanupPoll > 0 {
		poll = p.cleanupPoll
	}
	log := p.log()
	deadline := time.Now().Add(settleMax)
	prev, stable := -1, 0
	for {
		vms, err := p.taggedVMs(ctx, tag)
		if err != nil {
			return err
		}
		n := len(vms)
		if n == 0 {
			return nil
		}
		if n == prev {
			stable++
		} else {
			stable = 0
		}
		if stable >= settleRounds {
			log.Info("Cluster API has done what it can; sweeping the rest", "remaining", n)
			return nil
		}
		if !time.Now().Before(deadline) {
			log.Warn("timed out waiting for Cluster API; sweeping the rest", "remaining", n)
			return nil
		}
		log.Info("waiting for Cluster API to delete the cluster", "remaining", n)
		prev = n
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// taggedVMs lists the non-template QEMU VMs carrying tag, in VMID order.
func (p *Provider) taggedVMs(ctx context.Context, tag string) ([]*gp.ClusterResource, error) {
	vms, err := p.resources(ctx, resourceVM)
	if err != nil {
		return nil, err
	}
	var out []*gp.ClusterResource
	for _, v := range vms {
		if v.Type == "qemu" && v.Template == 0 && resHasTag(v, tag) {
			out = append(out, v)
		}
	}
	sortByVMID(out)
	return out, nil
}

// isoVolume is one copy of the cluster's bootstrap ISO.
type isoVolume struct {
	node, storage, volid, file string
}

// findISOs returns every copy of the cluster's bootstrap ISO on an active,
// iso-capable storage of an online node (shared storages once).
func (p *Provider) findISOs(ctx context.Context, cluster string) ([]isoVolume, error) {
	nodes, err := p.onlineNodes(ctx)
	if err != nil {
		return nil, err
	}
	file := ISOName(cluster)
	sharedSeen := map[string]bool{}
	var out []isoVolume
	for _, n := range nodes {
		storages, err := p.client.NodeRef(n.Node).Storages(ctx)
		if err != nil {
			return nil, err
		}
		for _, s := range storages {
			if !storageSupports(s, "iso") || s.Active == 0 || (p.cfg.ISOStorage != "" && s.Name != p.cfg.ISOStorage) {
				continue
			}
			if s.Shared != 0 {
				if sharedSeen[s.Name] {
					continue
				}
				sharedSeen[s.Name] = true
			}
			vols, err := p.listISOs(ctx, n.Node, s.Name)
			if err != nil {
				return nil, err
			}
			want := s.Name + ":iso/" + file
			for _, v := range vols {
				if v.Volid == want {
					out = append(out, isoVolume{node: n.Node, storage: s.Name, volid: v.Volid, file: file})
				}
			}
		}
	}
	return out, nil
}
