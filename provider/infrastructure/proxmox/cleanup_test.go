package proxmox

import (
	"strings"
	"testing"

	gp "github.com/luthermonson/go-proxmox"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

// cleanupWorld sets the fake up the way a deleted cluster "demo" leaves
// Proxmox once Cluster API has done what it can: the last control plane VM
// (the bootstrap VM) still running, a CAPMOX-created worker it never got to, a
// foreign VM someone tagged by hand, a bring-your-own VM, a tagged template,
// the bootstrap ISO, and the running cleanup sidecar (130 on pve1) this very
// process is meant to be in.
func cleanupWorld(f *fake) {
	f.vms = append(f.vms,
		vmRes{ID: "qemu/9100", Type: "qemu", VMID: 9100, Name: "demo-bootstrap", Node: "pve1", Status: "running", Tags: []string{"klotho-demo"}},
		vmRes{ID: "qemu/121", Type: "qemu", VMID: 121, Name: "demo-md-0-q9z4m", Node: "pve2", Status: "stopped", Tags: []string{"klotho-demo"}},
		vmRes{ID: "qemu/122", Type: "qemu", VMID: 122, Name: "payroll-db", Node: "pve2", Status: "running", Tags: []string{"klotho-demo"}},
		vmRes{ID: "qemu/123", Type: "qemu", VMID: 123, Name: "demo-byo-gateway", Node: "pve1", Status: "running", Tags: []string{"klotho-demo"}},
		vmRes{ID: "lxc/130", Type: "lxc", VMID: 130, Name: "klotho-cleanup-demo", Node: "pve1", Status: "running", Tags: []string{"klotho-demo", "klotho-sidecar"}},
	)
	// A template that carries the tag (someone tagged it) must never go.
	f.vms[0].Tags = append(f.vms[0].Tags, "klotho-demo")
	f.volumes["pve1/local"] = append(f.volumes["pve1/local"], volRes{VolID: "local:iso/demo-bootstrap-cidata.iso", Size: 400_000})
}

// demoPayload is what the demo sidecar (130 on pve1) carries.
func demoPayload() cleanup.Payload {
	return cleanup.Payload{
		Version:  cleanup.PayloadVersion,
		Cluster:  "demo",
		Provider: ProviderName,
		Tag:      cleanup.TagFor("demo"),
		Denylist: []string{"123"},
		Watch:    cleanup.WatchHint{Kind: cleanup.WatchNone},
		Locus:    map[string]string{LocusSidecarNode: "pve1", LocusSidecarVMID: "130"},
	}
}

func hasResource(rs []cleanup.Resource, kind, id string) bool {
	for _, r := range rs {
		if r.Kind == kind && r.ID == id {
			return true
		}
	}
	return false
}

func keptReason(kept []cleanup.KeptResource, id string) string {
	for _, k := range kept {
		if k.Resource.ID == id {
			return k.Reason
		}
	}
	return ""
}

func TestCleanupThreeGates(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	p := sidecarProvider(t, f)

	res, err := p.Cleanup(t.Context(), demoPayload(), cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}

	// Gate-passing resources are gone: tagged, name-owned, not denylisted.
	for _, want := range [][2]string{
		{ResourceKindVM, "9100"},
		{ResourceKindVM, "121"},
		{ResourceKindISO, "local:iso/demo-bootstrap-cidata.iso"},
		{ResourceKindSidecar, "130"},
	} {
		if !hasResource(res.Deleted, want[0], want[1]) {
			t.Errorf("%s %s not deleted; deleted=%v", want[0], want[1], res.Deleted)
		}
	}
	// Everything else is kept, with the gate named.
	if r := keptReason(res.Kept, "122"); !strings.Contains(r, "not derived from cluster") || !strings.Contains(r, "gate 2") {
		t.Errorf("foreign-named VM 122: kept reason = %q", r)
	}
	if r := keptReason(res.Kept, "123"); !strings.Contains(r, "denylist") {
		t.Errorf("denylisted VM 123: kept reason = %q", r)
	}
	if r := keptReason(res.Kept, "9000"); !strings.Contains(r, "template") {
		t.Errorf("tagged template 9000: kept reason = %q", r)
	}
	if len(res.Failed) != 0 || len(res.Residue) != 0 || !res.Clean() {
		t.Errorf("failed=%v residue=%v clean=%v", res.Failed, res.Residue, res.Clean())
	}

	ops := f.ops()
	for _, forbidden := range []string{"delete-vm 122", "delete-vm 123", "delete-vm 100", "delete-vm 9000", "stop 122", "stop 123", "stop 100"} {
		if hasOp(ops, forbidden) {
			t.Errorf("forbidden operation %q in %v", forbidden, ops)
		}
	}
	for _, want := range []string{"stop 9100", "delete-vm 9100", "delete-vm 121", "delete-volume pve1/local:iso/demo-bootstrap-cidata.iso"} {
		if !hasOp(ops, want) {
			t.Errorf("missing operation %q in %v", want, ops)
		}
	}
	// Order: the worker before the bootstrap control plane, the ISO after the
	// VMs, and the sidecar's own forced destroy as the very last mutation.
	idx := func(op string) int {
		for i, o := range ops {
			if o == op {
				return i
			}
		}
		return -1
	}
	if !(idx("delete-vm 121") < idx("delete-vm 9100") && idx("delete-vm 9100") < idx("delete-volume pve1/local:iso/demo-bootstrap-cidata.iso")) {
		t.Errorf("deletion order wrong: %v", ops)
	}
	if self := idx("delete-lxc 130 force=true"); self < 0 || self < idx("delete-volume pve1/local:iso/demo-bootstrap-cidata.iso") {
		t.Errorf("self-delete missing or not last among mutations: %v", ops)
	}
	remaining := map[int]bool{}
	for _, v := range f.vms {
		remaining[v.VMID] = true
	}
	for _, id := range []int{100, 9000, 122, 123} {
		if !remaining[id] {
			t.Errorf("VM %d should still exist", id)
		}
	}
	for _, id := range []int{9100, 121, 130} {
		if remaining[id] {
			t.Errorf("VM %d should be gone", id)
		}
	}
}

func TestCleanupWaitsForClusterAPI(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	p := sidecarProvider(t, f)

	// Cluster API deletes the worker VM between the finisher's listings; the
	// finisher must notice and never touch it itself.
	listings := 0
	f.listHook = func() {
		listings++
		if listings == 2 {
			out := f.vms[:0]
			for _, v := range f.vms {
				if v.VMID != 121 {
					out = append(out, v)
				}
			}
			f.vms = out
		}
	}
	res, err := p.Cleanup(t.Context(), demoPayload(), cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if hasOp(f.ops(), "delete-vm 121") {
		t.Errorf("the finisher deleted a VM Cluster API was removing: %v", f.ops())
	}
	if !hasResource(res.Deleted, ResourceKindVM, "9100") {
		t.Errorf("the last control plane VM was not swept: %v", res.Deleted)
	}
	if listings < 5 {
		t.Errorf("expected the finisher to keep listing until the set held still, got %d listings", listings)
	}
}

func TestCleanupFromHostSweepsStaleSidecar(t *testing.T) {
	// Run from a host (no sidecar identity in the locus) against a cluster
	// whose sidecar sits stopped: the sidecar is swept like any stale one,
	// unforced since it is not running.
	f := newFake()
	cleanupWorld(f)
	f.find(130).Status = "stopped"
	p := sidecarProvider(t, f)
	payload := demoPayload()
	payload.Locus = nil

	res, err := p.Cleanup(t.Context(), payload, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !hasResource(res.Deleted, ResourceKindSidecar, "130") {
		t.Errorf("stale sidecar not removed: %v", res.Deleted)
	}
	if !hasOp(f.ops(), "delete-lxc 130 force=false") {
		t.Errorf("stale stopped sidecar should be deleted unforced: %v", f.ops())
	}
	if !res.Clean() {
		t.Errorf("residue=%v failed=%v", res.Residue, res.Failed)
	}
}

func TestCleanupRefusesForeignTag(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	p := sidecarProvider(t, f)
	payload := demoPayload()
	payload.Tag = cleanup.TagFor("other")
	if _, err := p.Cleanup(t.Context(), payload, cleanup.Options{}); err == nil {
		t.Fatal("expected a refusal for a payload whose tag is not the cluster's")
	}
	if ops := f.ops(); len(ops) != 0 {
		t.Errorf("a refused payload must touch nothing: %v", ops)
	}
}

func TestCleanupDryRunDeletesNothing(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	p := sidecarProvider(t, f)
	res, err := p.Cleanup(t.Context(), demoPayload(), cleanup.Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || len(res.Deleted) != 0 {
		t.Errorf("dry run deleted: %v", res.Deleted)
	}
	for _, op := range f.ops() {
		if strings.HasPrefix(op, "delete") || strings.HasPrefix(op, "stop") {
			t.Errorf("dry run mutated the fake: %v", f.ops())
		}
	}
}

func TestCleanupReportsPerResourceFailures(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	f.fail["delete-vm 121"] = errPermissionDenied
	p := sidecarProvider(t, f)
	res, err := p.Cleanup(t.Context(), demoPayload(), cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 || res.Failed[0].Resource.ID != "121" {
		t.Errorf("failed = %v", res.Failed)
	}
	if !hasResource(res.Residue, ResourceKindVM, "121") || res.Clean() {
		t.Errorf("the failed VM must be reported as residue: %v", res.Residue)
	}
	// The failure did not stop the rest, including the self-delete, and the
	// self-delete is not residue even though the fake container is gone only
	// because the forced destroy was accepted.
	if !hasResource(res.Deleted, ResourceKindVM, "9100") || !hasResource(res.Deleted, ResourceKindSidecar, "130") {
		t.Errorf("deleted = %v", res.Deleted)
	}
	if hasResource(res.Residue, ResourceKindSidecar, "130") {
		t.Errorf("own sidecar reported as residue")
	}
}

func TestCleanupRefusesVMThatLostItsTag(t *testing.T) {
	// A VM in the payload plan that no longer carries the tag is enumerated
	// (so the report explains it) but kept, and even if a stale decision
	// reached Delete the tag is re-verified there.
	f := newFake()
	cleanupWorld(f)
	f.find(121).Tags = nil
	p := sidecarProvider(t, f)
	payload := demoPayload()
	payload.Plan = []cleanup.Resource{{Kind: ResourceKindVM, ID: "121", Name: "demo-md-0-q9z4m"}}
	res, err := p.Cleanup(t.Context(), payload, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r := keptReason(res.Kept, "121"); !strings.Contains(r, "gate 1") {
		t.Errorf("untagged planned VM: kept reason = %q", r)
	}
	if hasOp(f.ops(), "delete-vm 121") {
		t.Errorf("deleted a VM without the tag: %v", f.ops())
	}
	d := &finisherDriver{p: p}
	err = d.Delete(t.Context(), payload, cleanup.Candidate{Kind: ResourceKindVM, ID: "121"})
	if err == nil || !strings.Contains(err.Error(), "no longer carries tag") {
		t.Errorf("Delete did not re-verify the tag: %v", err)
	}
}

func TestEnrichCleanupPayload(t *testing.T) {
	p := New(nil, Config{Node: "pve1", Sidecar: SidecarConfig{Denylist: []string{"9020", "shared-nas"}}})
	base := cleanup.Payload{Version: 1, Cluster: "demo", Provider: ProviderName, Tag: cleanup.TagFor("demo"), Denylist: []string{"pre"}}
	got := p.EnrichCleanupPayload(&cluster.State{}, base)
	if got.Locus["node"] != "pve1" {
		t.Errorf("locus = %v", got.Locus)
	}
	if strings.Join(got.Denylist, ",") != "pre,9020,shared-nas" {
		t.Errorf("denylist = %v", got.Denylist)
	}
}

func TestVMCandidate(t *testing.T) {
	tagged := func(vmid uint64, name string, template int) *vmResCandidate {
		return &vmResCandidate{vmid: vmid, name: name, tags: "KLOTHO-Demo;other", template: template}
	}
	cases := []struct {
		name      string
		in        *vmResCandidate
		tagged    bool
		owned     bool
		whyHas    string
		wantOrder int
	}{
		{"bootstrap", tagged(1, "demo-bootstrap", 0), true, true, "", orderBootstrap},
		{"control plane", tagged(2, "demo-control-plane-abcde", 0), true, true, "", orderControlPlane},
		{"worker", tagged(3, "Demo-md-0-x", 0), true, true, "", orderWorker},
		{"untagged", &vmResCandidate{vmid: 4, name: "demo-bootstrap"}, false, true, "", orderBootstrap},
		{"template", tagged(5, "demo-bootstrap", 1), true, false, "template", orderBootstrap},
		{"foreign name", tagged(6, "demodb", 0), true, false, "not derived", orderWorker},
		{"empty name", tagged(7, "", 0), true, false, "not derived", orderWorker},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := vmCandidate(c.in.resource(), "demo")
			if (got.Tags[cleanup.OwnerTagKey] == "demo") != c.tagged {
				t.Errorf("tagged = %v, want %v (%v)", !c.tagged, c.tagged, got.Tags)
			}
			if got.Owned != c.owned || !strings.Contains(got.OwnedWhy, c.whyHas) {
				t.Errorf("owned = %v (%q), want %v (%q)", got.Owned, got.OwnedWhy, c.owned, c.whyHas)
			}
			if got.Order != c.wantOrder {
				t.Errorf("order = %d, want %d", got.Order, c.wantOrder)
			}
		})
	}
}

// vmResCandidate is a compact way to spell a listed guest in table tests.
type vmResCandidate struct {
	vmid     uint64
	name     string
	tags     string
	template int
}

func (v *vmResCandidate) resource() *gp.ClusterResource {
	return &gp.ClusterResource{Type: "qemu", VMID: v.vmid, Name: v.name, Tags: v.tags, Template: uint64(v.template)}
}
