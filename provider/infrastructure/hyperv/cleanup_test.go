package hyperv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

func cleanupPayload(p *Provider, name string, vars map[string]string) cleanup.Payload {
	base := cleanup.Payload{Version: cleanup.PayloadVersion, Cluster: name, Provider: ProviderName, Tag: cleanup.TagFor(name)}
	return p.EnrichCleanupPayload(&cluster.State{Spec: cluster.Spec{Name: name, Variables: vars}}, base)
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEnrichDenylistsBYOSwitchAndImage(t *testing.T) {
	p := New(newFakeClient(), Config{Switch: "LabSwitch", Image: `C:\img\ubuntu.vhdx`, VMPath: "D:/vms", ISODir: "D:/iso"})
	pl := cleanupPayload(p, "lab1", nil)
	for _, want := range []string{"LabSwitch", "ubuntu.vhdx", `C:\img\ubuntu.vhdx`} {
		if !pl.Denied(want, "") {
			t.Errorf("%q not denylisted: %v", want, pl.Denylist)
		}
	}
	if pl.Locus[LocusVMPath] != "D:/vms" || pl.Locus[LocusISODir] != "D:/iso" {
		t.Errorf("locus = %v", pl.Locus)
	}
	pl = cleanupPayload(New(newFakeClient(), Config{}), "lab1", nil)
	if !pl.Denied(DefaultSwitch, "") {
		t.Errorf("default switch not denylisted: %v", pl.Denylist)
	}
}

func TestCleanupReclaimsVMsDisksAndISOInOrder(t *testing.T) {
	dir := t.TempDir()
	f := newFakeClient()
	tag := Tag("lab1")
	f.vms["lab1-bootstrap"] = &VM{Name: "lab1-bootstrap", Notes: tag, State: StateRunning}
	f.vms["lab1-control-plane-a"] = &VM{Name: "lab1-control-plane-a", Notes: tag}
	f.vms["lab1-md-0-b"] = &VM{Name: "lab1-md-0-b", Notes: tag}
	f.vms["lab1-mine"] = &VM{Name: "lab1-mine", Notes: "hand made"} // gate 1
	f.vms["other"] = &VM{Name: "other", Notes: tag}
	touch(t, filepath.Join(dir, "lab1-bootstrap", "lab1-bootstrap.vhdx"))
	touch(t, filepath.Join(dir, "lab1-bootstrap-cidata.iso"))
	golden := filepath.Join(dir, "golden.vhdx")
	touch(t, golden)

	p := New(f, Config{VMPath: dir, ISODir: dir, Image: golden})
	pl := cleanupPayload(p, "lab1", nil)
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Clean() {
		t.Fatalf("not clean: %+v", res)
	}
	var order []string
	for _, r := range res.Deleted {
		order = append(order, r.Kind+":"+r.Name)
	}
	got := strings.Join(order, ",")
	want := "vm:lab1-md-0-b,vm:lab1-control-plane-a,vm:lab1-bootstrap,vhdx:lab1-bootstrap.vhdx,iso:lab1-bootstrap-cidata.iso"
	if got != want {
		t.Errorf("order\n got %s\nwant %s", got, want)
	}
	if _, ok := f.vms["lab1-mine"]; !ok {
		t.Error("untagged VM deleted")
	}
	if _, ok := f.vms["other"]; !ok {
		t.Error("unrelated VM deleted")
	}
	if !fileExists(golden) {
		t.Error("base image deleted")
	}
	if len(res.Kept) != 1 || !strings.Contains(res.Kept[0].Reason, "gate 1") {
		t.Errorf("kept = %+v", res.Kept)
	}
	res, err = p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || len(res.Deleted) != 0 || !res.Clean() {
		t.Errorf("second run: %+v, %v", res, err)
	}
}

func TestCleanupKeepsDenylisted(t *testing.T) {
	dir := t.TempDir()
	f := newFakeClient()
	f.vms["lab1-bootstrap"] = &VM{Name: "lab1-bootstrap", Notes: Tag("lab1")}
	// The user's own base image happens to live in the VM directory with a
	// cluster-derived name; the denylist protects it.
	img := filepath.Join(dir, "lab1-base.vhdx")
	touch(t, img)
	touch(t, filepath.Join(dir, "lab1-bootstrap", "lab1-bootstrap.vhdx"))
	p := New(f, Config{VMPath: dir, Image: img})
	pl := cleanupPayload(p, "lab1", nil)
	pl.Denylist = append(pl.Denylist, "lab1-bootstrap")
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.vms["lab1-bootstrap"]; !ok || !fileExists(img) {
		t.Errorf("denylisted resource removed: %+v", res)
	}
}

func TestCleanupVMsOnlyWithoutLocus(t *testing.T) {
	f := newFakeClient()
	f.vms["lab1-bootstrap"] = &VM{Name: "lab1-bootstrap", Notes: Tag("lab1")}
	p := New(f, Config{})
	res, err := p.Cleanup(context.Background(), cleanupPayload(p, "lab1", nil), cleanup.Options{})
	if err != nil || !res.Clean() || len(res.Deleted) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// An untagged (hand-made) VM is kept, and so is its disk.
func TestCleanupKeepsDiskOfKeptVM(t *testing.T) {
	dir := t.TempDir()
	f := newFakeClient()
	f.vms["lab1-byo"] = &VM{Name: "lab1-byo", Notes: "mine"}
	disk := filepath.Join(dir, "lab1-byo", "lab1-byo.vhdx")
	touch(t, disk)
	p := New(f, Config{VMPath: dir})
	res, err := p.Cleanup(context.Background(), cleanupPayload(p, "lab1", nil), cleanup.Options{})
	if err != nil || len(res.Deleted) != 0 || !fileExists(disk) {
		t.Fatalf("%+v %v diskExists=%v", res, err, fileExists(disk))
	}
}
