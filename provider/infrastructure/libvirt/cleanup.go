package libvirt

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

var (
	_ infrastructure.Cleaner         = (*Provider)(nil)
	_ infrastructure.PayloadEnricher = (*Provider)(nil)
	_ cleanup.Driver                 = (*finisherDriver)(nil)
)

// ResourceKindVolume is a storage volume in the pool.
const ResourceKindVolume = "volume"

// cleanup.Payload.Locus keys the libvirt finisher reads.
const (
	// LocusPool is the storage pool holding the cluster's volumes.
	LocusPool = "pool"
)

// Deletion tiers: workers, control plane machines, the bootstrap domain, then
// the volumes the domains leave behind. klotho creates no virtual network on
// libvirt (the NIC joins an existing network), so there is no network tier.
const (
	orderWorker = iota
	orderControlPlane
	orderBootstrap
	orderVolume
)

// Cleanup implements infrastructure.Cleaner: the libvirt finisher. klotho runs
// where it can reach libvirtd, so this runs host-side with no sidecar: it
// reclaims the cluster's domains and their volumes through the libvirt API under
// the three-gate rule (see the cleanup package). For libvirt the gates read:
//
//  1. tag: a domain carries Tag(cluster) in its description; a volume is tagged
//     by being named for the cluster (the bootstrap overlay and cidata seed);
//  2. owned: the name is derived from the cluster ("<cluster>-..."), the way
//     klotho and the Cluster API libvirt provider name what they create;
//  3. not in Payload.Denylist: the pool, base image and network the user
//     supplied (klotho creates none of these, so none is ever deleted).
func (p *Provider) Cleanup(ctx context.Context, pl cleanup.Payload, o cleanup.Options) (cleanup.Result, error) {
	return cleanup.Run(ctx, pl, &finisherDriver{p: p}, o)
}

// EnrichCleanupPayload implements infrastructure.PayloadEnricher: it records the
// storage pool in Locus and puts the bring-your-own pool, base image and network
// on the denylist so they can never be deleted, whatever their name.
func (p *Provider) EnrichCleanupPayload(state *cluster.State, base cleanup.Payload) cleanup.Payload {
	var vars map[string]string
	if state != nil {
		vars = state.Spec.Variables
	}
	r := p.resolve(vars)
	if base.Locus == nil {
		base.Locus = map[string]string{}
	}
	base.Locus[LocusPool] = r.StoragePool
	deny := []string{r.StoragePool, r.Network}
	if r.Image != "" {
		deny = append(deny, r.Image, r.StoragePool+"/"+r.Image)
	}
	base.Denylist = append(base.Denylist, deny...)
	return base
}

// finisherDriver is the libvirt cleanup.Driver.
type finisherDriver struct{ p *Provider }

func ownerTags(cluster string) map[string]string {
	return map[string]string{cleanup.OwnerTagKey: cluster}
}

func domainOrder(name, cluster string) int {
	switch {
	case name == DomainName(cluster):
		return orderBootstrap
	case strings.Contains(strings.ToLower(name), "-control-plane-"):
		return orderControlPlane
	}
	return orderWorker
}

func domainCandidate(d *Domain, cluster string) cleanup.Candidate {
	c := cleanup.Candidate{Kind: ResourceKindDomain, ID: d.Name, Name: d.Name, Order: domainOrder(d.Name, cluster)}
	if hasTag(d.Description, Tag(cluster)) {
		c.Tags = ownerTags(cluster)
	}
	if strings.HasPrefix(d.Name, namePrefix(cluster)) {
		c.Owned = true
	} else {
		c.OwnedWhy = fmt.Sprintf("name %q is not derived from cluster %s", d.Name, cluster)
	}
	return c
}

func volumeCandidate(pool, vol, cluster string) cleanup.Candidate {
	c := cleanup.Candidate{Kind: ResourceKindVolume, ID: pool + "/" + vol, Name: vol, Order: orderVolume}
	if strings.HasPrefix(vol, namePrefix(cluster)) {
		c.Tags = ownerTags(cluster)
		c.Owned = true
	} else {
		c.OwnedWhy = fmt.Sprintf("volume name %q is not derived from cluster %s", vol, cluster)
	}
	return c
}

// splitVolume splits a volume candidate ID "<pool>/<vol>".
func splitVolume(id string) (pool, vol string) {
	pool, vol, _ = strings.Cut(id, "/")
	return pool, vol
}

// Enumerate lists the domains named for the cluster (plus any the plan
// recorded, so one that lost its tag is reported as kept) and the bootstrap
// overlay and cidata volumes that still exist in the pool.
func (d *finisherDriver) Enumerate(ctx context.Context, pl cleanup.Payload) ([]cleanup.Candidate, error) {
	c := d.p.client
	doms, err := c.ListDomains(ctx, namePrefix(pl.Cluster))
	if err != nil {
		return nil, err
	}
	var out []cleanup.Candidate
	seen := map[string]bool{}
	byName := map[string]cleanup.Candidate{}
	for _, dom := range doms {
		seen[dom.Name] = true
		cand := domainCandidate(dom, pl.Cluster)
		byName[dom.Name] = cand
		out = append(out, cand)
	}
	for _, r := range pl.Plan {
		if r.Kind != ResourceKindDomain || seen[r.ID] {
			continue
		}
		dom, err := c.GetDomain(ctx, r.ID)
		if errors.Is(err, ErrDomainNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seen[dom.Name] = true
		cand := domainCandidate(dom, pl.Cluster)
		byName[dom.Name] = cand
		out = append(out, cand)
	}
	pool := pl.Locus[LocusPool]
	if pool == "" {
		pool = DefaultStoragePool
	}
	for _, vol := range []string{OverlayName(pl.Cluster), CIDataName(pl.Cluster)} {
		ok, err := c.VolumeExists(ctx, pool, vol)
		if err != nil {
			// A missing pool means the volumes cannot exist.
			continue
		}
		if !ok {
			continue
		}
		vc := volumeCandidate(pool, vol, pl.Cluster)
		// The overlay and seed are the bootstrap domain's: when that domain is
		// there but the gates keep it (hand-made, untagged), they stay with it.
		if bd, found := byName[DomainName(pl.Cluster)]; found && bd.Tags == nil {
			vc.Tags = nil
		}
		out = append(out, vc)
	}
	return out, nil
}

// Delete implements cleanup.Driver. A domain's tag is re-verified at delete time.
func (d *finisherDriver) Delete(ctx context.Context, pl cleanup.Payload, c cleanup.Candidate) error {
	cl := d.p.client
	switch c.Kind {
	case ResourceKindDomain:
		dom, err := cl.GetDomain(ctx, c.ID)
		if errors.Is(err, ErrDomainNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !hasTag(dom.Description, Tag(pl.Cluster)) {
			return fmt.Errorf("refusing to delete domain %s: it no longer carries tag %s", c.ID, Tag(pl.Cluster))
		}
		if err := cl.DestroyDomain(ctx, c.ID); err != nil {
			return err
		}
		// Undefining also removes the domain's own overlay and cidata volumes.
		return cl.UndefineDomain(ctx, c.ID)
	case ResourceKindVolume:
		pool, vol := splitVolume(c.ID)
		return cl.DeleteVolume(ctx, pool, vol)
	}
	return fmt.Errorf("libvirt provider: unknown resource kind %q", c.Kind)
}

// Exists implements cleanup.Driver.
func (d *finisherDriver) Exists(ctx context.Context, _ cleanup.Payload, c cleanup.Candidate) (bool, error) {
	cl := d.p.client
	switch c.Kind {
	case ResourceKindDomain:
		_, err := cl.GetDomain(ctx, c.ID)
		if errors.Is(err, ErrDomainNotFound) {
			return false, nil
		}
		return err == nil, err
	case ResourceKindVolume:
		pool, vol := splitVolume(c.ID)
		return cl.VolumeExists(ctx, pool, vol)
	}
	return false, nil
}
