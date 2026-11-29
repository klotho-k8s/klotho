package hyperv

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// ResourceKindVHDX is a VM's virtual hard disk file.
const ResourceKindVHDX = "vhdx"

// cleanup.Payload.Locus keys the Hyper-V finisher reads: where klotho wrote
// VM disks and the cidata ISO. Unset means the host default, which the finisher
// cannot reconstruct, so it then reclaims VMs (whose disks Hyper-V removal
// deletes) only.
const (
	LocusVMPath = "vmpath"
	LocusISODir = "isodir"
)

// Deletion tiers: workers, control plane machines, the bootstrap VM, then the
// files the VMs leave behind. klotho creates no virtual switch on Hyper-V (the
// VM joins an existing one), so there is no switch tier.
const (
	orderWorker = iota
	orderControlPlane
	orderBootstrap
	orderVHDX
	orderISO
)

// Cleanup implements infrastructure.Cleaner: the Hyper-V finisher. klotho runs on
// the Hyper-V host, so this runs host-side with no sidecar: it reclaims the
// cluster's VMs, their VHDX disks and the cidata ISO under the three-gate rule
// (see the cleanup package). For Hyper-V the gates read:
//
//  1. tag: a VM carries Tag(cluster) in its Notes; a disk or ISO file is tagged
//     by being named for the cluster;
//  2. owned: the name is derived from the cluster ("<cluster>-..."), the way
//     klotho and the Cluster API Hyper-V provider name what they create;
//  3. not in Payload.Denylist: the virtual switch and base image the user
//     supplied (klotho creates neither, so neither is ever deleted).
func (p *Provider) Cleanup(ctx context.Context, pl cleanup.Payload, o cleanup.Options) (cleanup.Result, error) {
	return cleanup.Run(ctx, pl, &finisherDriver{p: p}, o)
}

// EnrichCleanupPayload implements infrastructure.PayloadEnricher: it records the
// disk and ISO directories in Locus and denylists the bring-your-own virtual
// switch and base image.
func (p *Provider) EnrichCleanupPayload(state *cluster.State, base cleanup.Payload) cleanup.Payload {
	var vars map[string]string
	if state != nil {
		vars = state.Spec.Variables
	}
	r := p.resolve(vars)
	if base.Locus == nil {
		base.Locus = map[string]string{}
	}
	if r.VMPath != "" {
		base.Locus[LocusVMPath] = r.VMPath
	}
	if r.ISODir != "" {
		base.Locus[LocusISODir] = r.ISODir
	}
	base.Denylist = append(base.Denylist, r.Switch)
	if r.Image != "" {
		// Split on either separator: the image path is a Windows path, but this
		// may be built on a host whose filepath does not treat "\" as one.
		name := r.Image[strings.LastIndexAny(r.Image, `\/`)+1:]
		base.Denylist = append(base.Denylist, r.Image, name)
	}
	return base
}

// finisherDriver is the Hyper-V cleanup.Driver.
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

// fileCandidate is a disk or ISO file named for the cluster. A file's name is
// both its tag and its proof of ownership.
func fileCandidate(kind, path, cluster string, order int) cleanup.Candidate {
	c := cleanup.Candidate{Kind: kind, ID: path, Name: filepath.Base(path), Order: order}
	if strings.HasPrefix(c.Name, namePrefix(cluster)) {
		c.Tags = ownerTags(cluster)
		c.Owned = true
	} else {
		c.OwnedWhy = fmt.Sprintf("file name %q is not derived from cluster %s", c.Name, cluster)
	}
	return c
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// hasTag reports whether Notes carry tag, as a whitespace- or comma-delimited
// token or, failing that, a substring.
func hasTag(notes, tag string) bool {
	if tag == "" {
		return false
	}
	for _, f := range strings.FieldsFunc(notes, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		if f == tag {
			return true
		}
	}
	return strings.Contains(notes, tag)
}

// Enumerate lists the VMs named for the cluster (plus any the plan recorded, so
// one that lost its tag is reported as kept) and the disk and ISO files of the
// cluster that still exist.
func (d *finisherDriver) Enumerate(ctx context.Context, pl cleanup.Payload) ([]cleanup.Candidate, error) {
	c := d.p.client
	vms, err := c.ListVMs(ctx, namePrefix(pl.Cluster))
	if err != nil {
		return nil, err
	}
	var out []cleanup.Candidate
	seen := map[string]bool{}
	// A disk is the VM's: it is tagged only when its VM is, so the disk of a VM
	// the gates keep (hand-made, untagged) is kept with it. The bootstrap VM's
	// disk may outlive the VM, in which case its name is its tag.
	names := []string{VMName(pl.Cluster)}
	vmTagged := map[string]bool{}
	for _, vm := range vms {
		seen[vm.Name] = true
		names = append(names, vm.Name)
		cand := vmCandidate(vm, pl.Cluster)
		vmTagged[vm.Name] = cand.Tags != nil
		out = append(out, cand)
	}
	for _, r := range pl.Plan {
		if r.Kind != ResourceKindVM || seen[r.ID] {
			continue
		}
		vm, err := c.GetVM(ctx, r.ID)
		if errors.Is(err, ErrVMNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seen[vm.Name] = true
		names = append(names, vm.Name)
		cand := vmCandidate(vm, pl.Cluster)
		vmTagged[vm.Name] = cand.Tags != nil
		out = append(out, cand)
	}
	if dir := pl.Locus[LocusVMPath]; dir != "" {
		done := map[string]bool{}
		for _, n := range names {
			path := filepath.Join(dir, n, n+".vhdx")
			if done[path] || !fileExists(path) {
				continue
			}
			done[path] = true
			fc := fileCandidate(ResourceKindVHDX, path, pl.Cluster, orderVHDX)
			if tagged, vmExists := vmTagged[n]; vmExists && !tagged {
				fc.Tags = nil
			}
			out = append(out, fc)
		}
	}
	if dir := pl.Locus[LocusISODir]; dir != "" {
		if path := filepath.Join(dir, ISOName(pl.Cluster)); fileExists(path) {
			out = append(out, fileCandidate(ResourceKindISO, path, pl.Cluster, orderISO))
		}
	}
	return out, nil
}

// Delete implements cleanup.Driver. A VM's tag is re-verified at delete time.
func (d *finisherDriver) Delete(ctx context.Context, pl cleanup.Payload, c cleanup.Candidate) error {
	switch c.Kind {
	case ResourceKindVM:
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
		return d.p.client.RemoveVM(ctx, c.ID)
	case ResourceKindVHDX, ResourceKindISO:
		if err := os.Remove(c.ID); err != nil && !os.IsNotExist(err) {
			return err
		}
		if c.Kind == ResourceKindVHDX {
			removeEmptyTree(filepath.Dir(c.ID))
		}
		return nil
	}
	return fmt.Errorf("hyperv provider: unknown resource kind %q", c.Kind)
}

// removeEmptyTree removes the per-VM directory a disk lived in, best effort,
// only when nothing but empty folders (Hyper-V leaves its "Virtual Machines"
// skeleton behind) remain in it. A directory holding any file is left alone.
func removeEmptyTree(dir string) {
	hasFile := false
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			hasFile = true
			return filepath.SkipAll
		}
		return nil
	})
	if !hasFile {
		_ = os.RemoveAll(dir)
	}
}

// Exists implements cleanup.Driver.
func (d *finisherDriver) Exists(ctx context.Context, _ cleanup.Payload, c cleanup.Candidate) (bool, error) {
	switch c.Kind {
	case ResourceKindVM:
		_, err := d.p.client.GetVM(ctx, c.ID)
		if errors.Is(err, ErrVMNotFound) {
			return false, nil
		}
		return err == nil, err
	case ResourceKindVHDX, ResourceKindISO:
		return fileExists(c.ID), nil
	}
	return false, nil
}
