package proxmox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	gp "github.com/luthermonson/go-proxmox"

	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

// Keys the Proxmox finisher reads from CleanupPayload.ProviderData: the
// sidecar's own container, which it deletes last. Both unset means the
// finisher runs from a host, not a sidecar, and has nothing of itself to
// remove.
const (
	PayloadSidecarNode = "proxmox.sidecar.node"
	PayloadSidecarVMID = "proxmox.sidecar.vmid"
)

// Default watch pacing for a zero CleanupWatch: how often the cluster's VMs
// are re-listed while Cluster API deletes what it can, how many unchanged
// listings mean it is done (the last control plane node cannot delete itself),
// and the absolute cap.
const (
	DefaultCleanupPollSeconds    = 15
	DefaultCleanupStableRounds   = 3
	DefaultCleanupMaxWaitSeconds = 30 * 60
)

var _ infrastructure.Cleaner = (*Provider)(nil)

// Cleanup is the Proxmox teardown finisher: it reclaims what klotho and the
// Cluster API Proxmox provider created for the cluster from outside it, after
// the cluster's own controllers are gone. It runs identically from a host
// (`klotho cleanup <cluster>`) and from the cleanup sidecar
// (`klotho cleanup --from-payload`); only the credential differs.
//
// It first lets Cluster API delete what it can (payload.Watch paces the
// wait), then applies the three-gate rule to every remaining VM: a VM is
// destroyed only when it (1) carries the cluster's tag, (2) is confirmed owned,
// meaning its name is the bootstrap VM's or derives from the cluster name the
// way the Cluster API Proxmox provider names machines ("<cluster>-..."), and
// (3) is not in payload.Denylist. Templates are never touched, and a VM that
// fails any gate is kept and reported with the gate's reason. The cluster's
// bootstrap ISO is then freed wherever it is found, stale cleanup sidecars of
// the cluster are removed, and, when the payload names this sidecar, its own
// container is deleted as the very last act.
//
// The result lists every decision. An error is returned for a payload that
// cannot be acted on (no cluster, a tag that is not this cluster's) and for a
// cancelled context; per-resource failures go to CleanupResult.Errors so the
// rest is still reclaimed.
func (p *Provider) Cleanup(ctx context.Context, payload infrastructure.CleanupPayload) (infrastructure.CleanupResult, error) {
	var res infrastructure.CleanupResult
	name := payload.Cluster
	if name == "" {
		return res, errorf("cleanup payload has no cluster name")
	}
	tag := Tag(name)
	if payload.Tag != "" && !strings.EqualFold(payload.Tag, tag) {
		return res, errorf("cleanup payload tag %q is not cluster %s's Proxmox tag %q; refusing to delete anything", payload.Tag, name, tag)
	}
	deny := newDenylist(payload.Denylist)
	log := p.log().With("cluster", name)

	vms, err := p.awaitDrain(ctx, tag, payload.Watch, log)
	if err != nil {
		return res, err
	}
	for _, v := range vms {
		item := infrastructure.CleanupItem{Kind: ResourceKindVM, ID: vmID(v.Node, int(v.VMID)), Name: v.Name}
		if reason := vmKeepReason(v, name, tag, deny); reason != "" {
			item.Reason = reason
			res.Kept = append(res.Kept, item)
			log.Info("keeping VM", "id", item.ID, "name", v.Name, "reason", reason)
			continue
		}
		log.Info("destroying VM", "id", item.ID, "name", v.Name)
		if err := p.destroyVM(ctx, v.Node, int(v.VMID)); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("VM %s (%s): %v", item.ID, v.Name, err))
			continue
		}
		res.Deleted = append(res.Deleted, item)
	}

	isos, err := p.findISOs(ctx, name)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("looking for the bootstrap ISO: %v", err))
	}
	for _, iso := range isos {
		item := infrastructure.CleanupItem{Kind: ResourceKindISO, ID: iso.node + "/" + iso.volid, Name: iso.file}
		if deny.matches("iso", iso.volid) || deny.matches("volume", iso.volid) {
			item.Reason = "in the denylist"
			res.Kept = append(res.Kept, item)
			continue
		}
		log.Info("freeing bootstrap ISO", "volid", iso.volid, "node", iso.node)
		upid, err := p.deleteVolume(ctx, iso.node, iso.storage, iso.volid)
		if err == nil {
			err = p.wait(ctx, upid)
		}
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("ISO %s on %s: %v", iso.volid, iso.node, err))
			continue
		}
		res.Deleted = append(res.Deleted, item)
	}

	// Sidecars of the cluster: stale ones first, this one last. The sidecar
	// is the host of this very process when the payload names it, so its
	// deletion ends the process; nothing may follow it.
	selfNode, selfVMID := payload.ProviderData[PayloadSidecarNode], atoiOr(payload.ProviderData[PayloadSidecarVMID], 0)
	sidecars, err := p.findSidecars(ctx, name)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("looking for cleanup sidecars: %v", err))
	}
	var self *sidecar
	for _, sc := range sidecars {
		if sc.node == selfNode && sc.vmid == selfVMID {
			self = sc
			continue
		}
		item := infrastructure.CleanupItem{Kind: ResourceKindSidecar, ID: vmID(sc.node, sc.vmid), Name: sc.name}
		if deny.matches("vm", strconv.Itoa(sc.vmid)) || deny.matches("sidecar", strconv.Itoa(sc.vmid)) {
			item.Reason = "in the denylist"
			res.Kept = append(res.Kept, item)
			continue
		}
		log.Info("removing stale cleanup sidecar", "id", item.ID)
		if err := p.destroyContainer(ctx, sc.node, sc.vmid); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("sidecar %s: %v", item.ID, err))
			continue
		}
		res.Deleted = append(res.Deleted, item)
	}
	if selfVMID > 0 && self == nil {
		// Named but not found by tag: either already gone or not ours. Either
		// way nothing to do, and nothing to report as kept.
		log.Warn("own sidecar container not found by tag; not deleting it", "node", selfNode, "vmid", selfVMID)
	}
	if self != nil {
		item := infrastructure.CleanupItem{Kind: ResourceKindSidecar, ID: vmID(self.node, self.vmid), Name: self.name}
		log.Info("deleting self; this is the sidecar's last act", "id", item.ID)
		if err := p.deleteSelf(ctx, self.node, self.vmid); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("deleting own sidecar %s: %v", item.ID, err))
		} else {
			res.Deleted = append(res.Deleted, item)
		}
	}
	return res, nil
}

// awaitDrain polls the cluster's tagged VMs until none remain, the count has
// held still for StableRounds listings, or MaxWaitSeconds have passed, and
// returns the final listing. It is how the finisher lets Cluster API delete
// what it can before sweeping the rest.
func (p *Provider) awaitDrain(ctx context.Context, tag string, w infrastructure.CleanupWatch, log *slog.Logger) ([]*gp.ClusterResource, error) {
	poll := time.Duration(intOr(w.PollSeconds, DefaultCleanupPollSeconds)) * time.Second
	if p.cleanupPoll > 0 {
		poll = p.cleanupPoll
	}
	stableRounds := intOr(w.StableRounds, DefaultCleanupStableRounds)
	deadline := time.Now().Add(time.Duration(intOr(w.MaxWaitSeconds, DefaultCleanupMaxWaitSeconds)) * time.Second)
	prev, stable := -1, 0
	for {
		vms, err := p.taggedVMs(ctx, tag)
		if err != nil {
			return nil, err
		}
		n := len(vms)
		if n == 0 {
			return vms, nil
		}
		if n == prev {
			stable++
		} else {
			stable = 0
		}
		if stable >= stableRounds {
			log.Info("Cluster API has done what it can; sweeping the rest", "remaining", n)
			return vms, nil
		}
		if !time.Now().Before(deadline) {
			log.Warn("timed out waiting for Cluster API; sweeping the rest", "remaining", n)
			return vms, nil
		}
		log.Info("waiting for Cluster API to delete the cluster", "remaining", n)
		prev = n
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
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

// vmKeepReason applies the three-gate rule to a VM and returns why it must be
// kept, or "" when it may be destroyed.
func vmKeepReason(v *gp.ClusterResource, cluster, tag string, deny denylist) string {
	switch {
	case v.Type != "qemu":
		return "not a QEMU VM"
	case v.Template != 0:
		return "is a template"
	case !resHasTag(v, tag):
		return "does not carry tag " + tag
	case deny.matches("vm", strconv.FormatUint(v.VMID, 10)) || deny.matches("vm", v.Name):
		return "in the denylist"
	case !ownedVMName(v.Name, cluster):
		return fmt.Sprintf("name %q is not derived from cluster %s; ownership unconfirmed", v.Name, cluster)
	}
	return ""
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

// denylist is the payload's set of resources never to delete. Entries are
// matched case-insensitively as "<kind>:<id>", "<kind>/<id>" or a bare "<id>".
type denylist map[string]bool

func newDenylist(entries []string) denylist {
	d := denylist{}
	for _, e := range entries {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			d[e] = true
		}
	}
	return d
}

func (d denylist) matches(kind, id string) bool {
	if id == "" {
		return false
	}
	kind, id = strings.ToLower(kind), strings.ToLower(id)
	return d[kind+":"+id] || d[kind+"/"+id] || d[id]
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

// deleteSelf destroys the sidecar's own container with force and purge. The
// request stops the container, which kills this process, so a successful call
// usually never returns; when it does, the task was accepted and the init
// shim's power-off finishes the job.
func (p *Provider) deleteSelf(ctx context.Context, node string, vmid int) error {
	_, err := p.deleteContainer(ctx, node, vmid, true)
	if errors.Is(err, errVMNotFound) {
		return nil
	}
	return err
}

func intOr(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
