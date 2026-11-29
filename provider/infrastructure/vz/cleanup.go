package vz

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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

// Deletion tiers: workers, control plane machines, then the bootstrap VM.
const (
	orderWorker = iota
	orderControlPlane
	orderBootstrap
)

// Cleanup implements infrastructure.Cleaner: the vz finisher. klotho reaches the
// capvz-daemon on the Mac directly, so this runs host-side with no sidecar: it
// reclaims the cluster's VMs through the daemon under the three-gate rule (see
// the cleanup package). The daemon deletes a VM's per-VM working disk and seed
// image with the VM, and exposes no separate disk API, so disks are reclaimed
// with their VM, not as candidates of their own. For vz the gates read:
//
//  1. tag: a VM carries Tag(cluster) in its notes;
//  2. owned: the name is derived from the cluster ("<cluster>-..."), the way
//     klotho and the Cluster API vz provider name what they create;
//  3. not in Payload.Denylist: the user's base image (klotho creates no network
//     or other shared resource on vz, so there is nothing else to protect).
func (p *Provider) Cleanup(ctx context.Context, pl cleanup.Payload, o cleanup.Options) (cleanup.Result, error) {
	return cleanup.Run(ctx, pl, &finisherDriver{p: p}, o)
}

// EnrichCleanupPayload implements infrastructure.PayloadEnricher: it denylists
// the bring-your-own base image (by path and base name).
func (p *Provider) EnrichCleanupPayload(state *cluster.State, base cleanup.Payload) cleanup.Payload {
	var vars map[string]string
	if state != nil {
		vars = state.Spec.Variables
	}
	if img := p.resolve(vars).Image; img != "" {
		base.Denylist = append(base.Denylist, img, filepath.Base(img))
	}
	return base
}

// finisherDriver is the vz cleanup.Driver.
type finisherDriver struct{ p *Provider }

func ownerTags(cluster string) map[string]string {
	return map[string]string{cleanup.OwnerTagKey: cluster}
}

func vmOrder(name, cluster string) int {
	switch {
	case name == VMName(cluster):
		return orderBootstrap
	case strings.Contains(strings.ToLower(name), "-control-plane-"):
		return orderControlPlane
	}
	return orderWorker
}

func vmCandidate(vm *VM, cluster string) cleanup.Candidate {
	c := cleanup.Candidate{Kind: ResourceKindVM, ID: vm.Name, Name: vm.Name, Order: vmOrder(vm.Name, cluster)}
	if hasTag(vm.Notes, Tag(cluster)) {
		c.Tags = ownerTags(cluster)
	}
	if strings.HasPrefix(vm.Name, namePrefix(cluster)) {
		c.Owned = true
	} else {
		c.OwnedWhy = fmt.Sprintf("name %q is not derived from cluster %s", vm.Name, cluster)
	}
	return c
}

// Enumerate lists the VMs named for the cluster, plus any the plan recorded so
// one that lost its tag is reported as kept.
func (d *finisherDriver) Enumerate(ctx context.Context, pl cleanup.Payload) ([]cleanup.Candidate, error) {
	vms, err := d.p.client.ListVMs(ctx)
	if err != nil {
		return nil, err
	}
	planned := map[string]bool{}
	for _, r := range pl.Plan {
		if r.Kind == ResourceKindVM {
			planned[r.ID] = true
		}
	}
	var out []cleanup.Candidate
	for _, vm := range vms {
		if strings.HasPrefix(vm.Name, namePrefix(pl.Cluster)) || planned[vm.Name] {
			out = append(out, vmCandidate(vm, pl.Cluster))
		}
	}
	return out, nil
}

// Delete implements cleanup.Driver. The tag is re-verified at delete time.
func (d *finisherDriver) Delete(ctx context.Context, pl cleanup.Payload, c cleanup.Candidate) error {
	if c.Kind != ResourceKindVM {
		return fmt.Errorf("vz provider: unknown resource kind %q", c.Kind)
	}
	vm, err := d.p.client.GetVM(ctx, c.ID)
	if errors.Is(err, ErrVMNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !hasTag(vm.Notes, Tag(pl.Cluster)) {
		return fmt.Errorf("refusing to delete VM %s: it no longer carries tag %s", c.ID, Tag(pl.Cluster))
	}
	if err := d.p.client.StopVM(ctx, c.ID, true); err != nil {
		return err
	}
	return d.p.client.RemoveVM(ctx, c.ID)
}

// Exists implements cleanup.Driver.
func (d *finisherDriver) Exists(ctx context.Context, _ cleanup.Payload, c cleanup.Candidate) (bool, error) {
	return d.p.client.Exists(ctx, c.ID)
}
