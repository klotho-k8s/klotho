package docker

import (
	"context"
	"fmt"
	"sort"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

var (
	_ infrastructure.Cleaner         = (*Provider)(nil)
	_ infrastructure.PayloadEnricher = (*Provider)(nil)
	_ cleanup.Driver                 = (*finisherDriver)(nil)
)

// ResourceKindVolume is a named/anonymous volume mounted into a cluster
// container.
const ResourceKindVolume = "volume"

// Deletion tiers: workers, then control plane, then the load balancer, then
// the volumes they leave behind, then the network.
const (
	orderWorker = iota
	orderControlPlane
	orderLoadBalancer
	orderVolume
	orderNetwork
)

// LocusNetwork is the cleanup.Payload.Locus key naming the Docker network the
// cluster joined.
const LocusNetwork = "network"

// Cleanup implements infrastructure.Cleaner: the CAPD finisher. It reclaims the
// cluster's containers, the named volumes those containers mounted, and the
// network klotho created for it, under the three-gate rule (see the cleanup
// package), over the local container runtime.
//
// For CAPD the gates read:
//
//  1. tag: a container carries the cluster label (ClusterLabelKey=<cluster>),
//     which is how CAPD and klotho express klotho.io/cluster=<cluster> on
//     containers; a volume is tagged through the labelled container that
//     mounts it; the network and anything else is tagged only by being
//     recorded in the payload plan;
//  2. owned: a container also carries a CAPD role label, so it was created by
//     klotho or Cluster API, not hand-labelled; a volume is owned when its
//     container is; a network is owned only when it carries ManagedLabelKey, so
//     a pre-existing network is kept;
//  3. not in Payload.Denylist.
//
// A volume still used by something else, or a network that still has attached
// containers, is kept rather than forced.
func (p *Provider) Cleanup(ctx context.Context, pl cleanup.Payload, o cleanup.Options) (cleanup.Result, error) {
	return cleanup.Run(ctx, pl, &finisherDriver{p: p}, o)
}

// EnrichCleanupPayload implements infrastructure.PayloadEnricher. It records
// the Docker network in Locus and the cluster's recorded containers and network
// as the plan, containers first (dependency order).
func (p *Provider) EnrichCleanupPayload(state *cluster.State, base cleanup.Payload) cleanup.Payload {
	if base.Locus == nil {
		base.Locus = map[string]string{}
	}
	base.Locus[LocusNetwork] = p.clusterNetwork(state)
	base.Plan = nil
	var nets []cleanup.Resource
	if state != nil {
		for _, r := range state.Resources {
			res := cleanup.Resource{Kind: r.Kind, ID: r.ID, Name: r.Name}
			if r.Kind == ResourceKindNetwork {
				nets = append(nets, res)
			} else {
				base.Plan = append(base.Plan, res)
			}
		}
	}
	base.Plan = append(base.Plan, nets...)
	return base
}

// finisherDriver is the CAPD cleanup.Driver.
type finisherDriver struct{ p *Provider }

func ownerTags(cluster string) map[string]string {
	return map[string]string{cleanup.OwnerTagKey: cluster}
}

func containerOrder(role string) int {
	switch role {
	case RoleWorker:
		return orderWorker
	case RoleControlPlane:
		return orderControlPlane
	default:
		return orderLoadBalancer
	}
}

// Enumerate implements cleanup.Driver.
func (d *finisherDriver) Enumerate(ctx context.Context, pl cleanup.Payload) ([]cleanup.Candidate, error) {
	rt := d.p.rt
	var out []cleanup.Candidate
	seen := map[string]bool{}
	add := func(c cleanup.Candidate) {
		key := c.Kind + "|" + c.ID
		if !seen[key] {
			seen[key] = true
			out = append(out, c)
		}
	}

	listed, err := rt.List(ctx, clusterLabels(pl.Cluster))
	if err != nil {
		return nil, fmt.Errorf("listing containers of %q: %w", pl.Cluster, err)
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
	var names []string
	for _, c := range listed {
		names = append(names, c.Name)
	}
	// Containers recorded in the plan that no longer carry the cluster label are
	// still enumerated, untagged, so the report shows them as kept.
	for _, r := range pl.Plan {
		if r.Kind == ResourceKindContainer {
			names = append(names, r.ID)
		}
	}
	for _, name := range names {
		c, ok, err := rt.Inspect(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("inspecting %s: %w", name, err)
		}
		if !ok {
			continue
		}
		cand := cleanup.Candidate{Kind: ResourceKindContainer, ID: c.Name, Name: c.Name}
		if c.Labels[ClusterLabelKey] == pl.Cluster {
			cand.Tags = ownerTags(pl.Cluster)
		}
		role := c.Labels[RoleLabelKey]
		cand.Owned = role != ""
		if !cand.Owned {
			cand.OwnedWhy = "no " + RoleLabelKey + " label, so not created by klotho or Cluster API"
		}
		cand.Order = containerOrder(role)
		add(cand)
		for _, vol := range c.Volumes {
			add(cleanup.Candidate{
				Kind: ResourceKindVolume, ID: vol, Name: vol,
				Tags: cand.Tags, Owned: cand.Owned, OwnedWhy: "its container is not provider-owned",
				Order: orderVolume,
			})
		}
	}

	// Volumes and networks recorded in the plan, and the locus network.
	netIDs := map[string]bool{}
	for _, r := range pl.Plan {
		switch r.Kind {
		case ResourceKindVolume:
			ok, err := rt.VolumeExists(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			if ok {
				add(cleanup.Candidate{Kind: ResourceKindVolume, ID: r.ID, Name: r.Name, Tags: ownerTags(pl.Cluster), Owned: true, Order: orderVolume})
			}
		case ResourceKindNetwork:
			netIDs[r.ID] = true
		}
	}
	if n := pl.Locus[LocusNetwork]; n != "" {
		netIDs[n] = true
	}
	var nets []string
	for n := range netIDs {
		nets = append(nets, n)
	}
	sort.Strings(nets)
	for _, name := range nets {
		n, ok, err := rt.InspectNetwork(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("inspecting network %s: %w", name, err)
		}
		if !ok {
			continue
		}
		managed := n.Labels[ManagedLabelKey] == "true"
		cand := cleanup.Candidate{
			Kind: ResourceKindNetwork, ID: name, Name: name,
			// Recorded in this cluster's own plan, so klotho's tag by record.
			Tags: ownerTags(pl.Cluster), Owned: managed, Order: orderNetwork,
		}
		if !managed {
			cand.OwnedWhy = "network was not created by klotho (no " + ManagedLabelKey + " label); it may be yours"
		}
		add(cand)
	}
	return out, nil
}

// Delete implements cleanup.Driver.
func (d *finisherDriver) Delete(ctx context.Context, pl cleanup.Payload, c cleanup.Candidate) error {
	rt := d.p.rt
	switch c.Kind {
	case ResourceKindContainer:
		cur, ok, err := rt.Inspect(ctx, c.ID)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		// Defense in depth: re-verify the tag at delete time.
		if cur.Labels[ClusterLabelKey] != pl.Cluster {
			return fmt.Errorf("refusing to remove container %q: it does not carry label %s=%s", c.ID, ClusterLabelKey, pl.Cluster)
		}
		return rt.Remove(ctx, c.ID)
	case ResourceKindVolume:
		if err := rt.RemoveVolume(ctx, c.ID); err != nil {
			return err
		}
		if ok, err := rt.VolumeExists(ctx, c.ID); err == nil && ok {
			return fmt.Errorf("%w: volume %s is still in use outside the cluster", cleanup.ErrKept, c.ID)
		}
		return nil
	case ResourceKindNetwork:
		n, ok, err := rt.InspectNetwork(ctx, c.ID)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if len(n.Containers) > 0 {
			return fmt.Errorf("%w: network %s still has attached containers %v (shared with another cluster?)", cleanup.ErrKept, c.ID, n.Containers)
		}
		if err := rt.RemoveNetwork(ctx, c.ID); err != nil {
			return err
		}
		if _, still, err := rt.InspectNetwork(ctx, c.ID); err == nil && still {
			return fmt.Errorf("%w: network %s could not be removed (built-in or in use)", cleanup.ErrKept, c.ID)
		}
		return nil
	}
	return fmt.Errorf("docker provider: unknown resource kind %q", c.Kind)
}

// Exists implements cleanup.Driver.
func (d *finisherDriver) Exists(ctx context.Context, _ cleanup.Payload, c cleanup.Candidate) (bool, error) {
	rt := d.p.rt
	switch c.Kind {
	case ResourceKindContainer:
		_, ok, err := rt.Inspect(ctx, c.ID)
		return ok, err
	case ResourceKindVolume:
		return rt.VolumeExists(ctx, c.ID)
	case ResourceKindNetwork:
		_, ok, err := rt.InspectNetwork(ctx, c.ID)
		return ok, err
	}
	return false, nil
}
