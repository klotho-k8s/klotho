package proxmox

import (
	"strings"
	"testing"

	gp "github.com/luthermonson/go-proxmox"

	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

// cleanupWorld sets the fake up the way a deleted cluster "demo" leaves
// Proxmox once Cluster API has done what it can: the last control plane VM
// (the bootstrap VM) still running, a CAPMOX-created VM it never got to, a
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

func demoPayload() infrastructure.CleanupPayload {
	return infrastructure.CleanupPayload{
		Cluster:  "demo",
		Provider: ProviderName,
		Tag:      "klotho-demo",
		Denylist: []string{"vm:123"},
		Watch:    infrastructure.CleanupWatch{PollSeconds: 1, StableRounds: 1, MaxWaitSeconds: 60},
		ProviderData: map[string]string{
			PayloadSidecarNode: "pve1",
			PayloadSidecarVMID: "130",
		},
	}
}

func itemIDs(items []infrastructure.CleanupItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Kind+" "+it.ID)
	}
	return out
}

func hasItem(items []infrastructure.CleanupItem, kind, id string) bool {
	for _, it := range items {
		if it.Kind == kind && it.ID == id {
			return true
		}
	}
	return false
}

func reasonOf(items []infrastructure.CleanupItem, id string) string {
	for _, it := range items {
		if it.ID == id {
			return it.Reason
		}
	}
	return ""
}

func TestCleanupThreeGates(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	p := sidecarProvider(t, f)

	res, err := p.Cleanup(t.Context(), demoPayload())
	if err != nil {
		t.Fatal(err)
	}

	// Gate-passing resources are gone: tagged, name-owned, not denylisted.
	for _, want := range [][2]string{
		{ResourceKindVM, "pve1/9100"},
		{ResourceKindVM, "pve2/121"},
		{ResourceKindISO, "pve1/local:iso/demo-bootstrap-cidata.iso"},
		{ResourceKindSidecar, "pve1/130"},
	} {
		if !hasItem(res.Deleted, want[0], want[1]) {
			t.Errorf("%s %s not deleted; deleted=%v", want[0], want[1], itemIDs(res.Deleted))
		}
	}
	// Everything else is kept, with the gate named.
	if r := reasonOf(res.Kept, "pve2/122"); !strings.Contains(r, "ownership unconfirmed") {
		t.Errorf("foreign-named VM 122: kept reason = %q", r)
	}
	if r := reasonOf(res.Kept, "pve1/123"); !strings.Contains(r, "denylist") {
		t.Errorf("denylisted VM 123: kept reason = %q", r)
	}
	if len(res.Errors) != 0 {
		t.Errorf("errors: %v", res.Errors)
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
	// Self-deletion is the very last act, forced (the container is running).
	if last := ops[len(ops)-1]; last != "delete-lxc 130 force=true" {
		t.Errorf("last operation = %q, want the sidecar's forced self-delete; ops=%v", last, ops)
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
	payload := demoPayload()
	payload.Watch.StableRounds = 3
	res, err := p.Cleanup(t.Context(), payload)
	if err != nil {
		t.Fatal(err)
	}
	if hasOp(f.ops(), "delete-vm 121") {
		t.Errorf("the finisher deleted a VM Cluster API was removing: %v", f.ops())
	}
	if !hasItem(res.Deleted, ResourceKindVM, "pve1/9100") {
		t.Errorf("the last control plane VM was not swept: %v", itemIDs(res.Deleted))
	}
	if listings < 5 {
		t.Errorf("expected the finisher to keep polling until the listing held still, got %d listings", listings)
	}
}

func TestCleanupFromHostLeavesNoSelf(t *testing.T) {
	// Run from a host (no sidecar identity in the payload) against a cluster
	// whose sidecar sits stopped: the sidecar is swept like any stale one,
	// unforced since it is not running.
	f := newFake()
	cleanupWorld(f)
	f.find(130).Status = "stopped"
	p := sidecarProvider(t, f)
	payload := demoPayload()
	payload.ProviderData = nil

	res, err := p.Cleanup(t.Context(), payload)
	if err != nil {
		t.Fatal(err)
	}
	if !hasItem(res.Deleted, ResourceKindSidecar, "pve1/130") {
		t.Errorf("stale sidecar not removed: %v", itemIDs(res.Deleted))
	}
	if !hasOp(f.ops(), "delete-lxc 130 force=false") {
		t.Errorf("stale stopped sidecar should be deleted unforced: %v", f.ops())
	}
}

func TestCleanupRefusesForeignTag(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	p := sidecarProvider(t, f)
	payload := demoPayload()
	payload.Tag = "klotho-other"
	if _, err := p.Cleanup(t.Context(), payload); err == nil {
		t.Fatal("expected a refusal for a payload whose tag is not the cluster's")
	}
	if ops := f.ops(); len(ops) != 0 {
		t.Errorf("a refused payload must touch nothing: %v", ops)
	}
	if _, err := p.Cleanup(t.Context(), infrastructure.CleanupPayload{Provider: ProviderName}); err == nil {
		t.Fatal("expected a refusal for a payload without a cluster")
	}
}

func TestCleanupReportsPerResourceErrors(t *testing.T) {
	f := newFake()
	cleanupWorld(f)
	f.fail["delete-vm 121"] = errPermissionDenied
	p := sidecarProvider(t, f)
	res, err := p.Cleanup(t.Context(), demoPayload())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "pve2/121") {
		t.Errorf("errors = %v", res.Errors)
	}
	// The failure did not stop the rest, including the self-delete.
	if !hasItem(res.Deleted, ResourceKindVM, "pve1/9100") || !hasItem(res.Deleted, ResourceKindSidecar, "pve1/130") {
		t.Errorf("deleted = %v", itemIDs(res.Deleted))
	}
}

func TestVMKeepReason(t *testing.T) {
	deny := newDenylist([]string{"VM:7", "8", "named-vm"})
	tagged := func(vmid uint64, name string, extra ...string) *gp.ClusterResource {
		return &gp.ClusterResource{Type: "qemu", VMID: vmid, Name: name, Tags: strings.Join(append([]string{"KLOTHO-Demo"}, extra...), ";")}
	}
	cases := []struct {
		name string
		res  *gp.ClusterResource
		want string
	}{
		{"bootstrap", tagged(1, "demo-bootstrap"), ""},
		{"capmox machine", tagged(2, "demo-control-plane-abcde"), ""},
		{"case-insensitive tag", tagged(3, "Demo-md-0-x"), ""},
		{"untagged", &gp.ClusterResource{Type: "qemu", VMID: 4, Name: "demo-bootstrap"}, "does not carry tag"},
		{"template", &gp.ClusterResource{Type: "qemu", VMID: 5, Name: "demo-bootstrap", Template: 1, Tags: "klotho-demo"}, "template"},
		{"lxc", &gp.ClusterResource{Type: "lxc", VMID: 6, Name: "demo-x", Tags: "klotho-demo"}, "not a QEMU"},
		{"denylisted by kind:id", tagged(7, "demo-x"), "denylist"},
		{"denylisted by bare id", tagged(8, "demo-y"), "denylist"},
		{"denylisted by name", tagged(9, "named-vm"), "denylist"},
		{"foreign name", tagged(10, "demodb"), "ownership unconfirmed"},
		{"empty name", tagged(11, ""), "ownership unconfirmed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := vmKeepReason(c.res, "demo", "klotho-demo", deny)
			if (c.want == "" && got != "") || (c.want != "" && !strings.Contains(got, c.want)) {
				t.Fatalf("vmKeepReason = %q, want %q", got, c.want)
			}
		})
	}
}

func TestDenylist(t *testing.T) {
	d := newDenylist([]string{" Storage:NFS ", "iso/local:iso/x.iso", "120", ""})
	for _, c := range []struct {
		kind, id string
		want     bool
	}{
		{"storage", "nfs", true},
		{"storage", "local", false},
		{"iso", "local:iso/x.iso", true},
		{"volume", "local:iso/x.iso", false},
		{"vm", "120", true},
		{"vm", "121", false},
		{"vm", "", false},
	} {
		if got := d.matches(c.kind, c.id); got != c.want {
			t.Errorf("matches(%q, %q) = %v, want %v", c.kind, c.id, got, c.want)
		}
	}
}
