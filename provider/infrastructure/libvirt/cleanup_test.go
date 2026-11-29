package libvirt

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

func cleanupPayload(t *testing.T, p *Provider, name string, vars map[string]string) cleanup.Payload {
	t.Helper()
	base := cleanup.Payload{Version: cleanup.PayloadVersion, Cluster: name, Provider: ProviderName, Tag: cleanup.TagFor(name)}
	return p.EnrichCleanupPayload(&cluster.State{Spec: cluster.Spec{Name: name, Variables: vars}}, base)
}

func TestEnrichDenylistsBYO(t *testing.T) {
	p := New(newFakeClient(), Config{StoragePool: "mypool", Image: "ubuntu.qcow2", Network: "br-lab", NetworkType: "bridge"})
	pl := cleanupPayload(t, p, "lab1", nil)
	for _, want := range []string{"mypool", "ubuntu.qcow2", "mypool/ubuntu.qcow2", "br-lab"} {
		if !pl.Denied(want, "") {
			t.Errorf("%q not denylisted: %v", want, pl.Denylist)
		}
	}
	if pl.Locus[LocusPool] != "mypool" {
		t.Errorf("pool locus = %q", pl.Locus[LocusPool])
	}
	// Defaults (and template variables) are protected too.
	pl = cleanupPayload(t, New(newFakeClient(), Config{}), "lab1", map[string]string{VarImage: "img.qcow2"})
	for _, want := range []string{"default", "img.qcow2"} {
		if !pl.Denied(want, "") {
			t.Errorf("%q not denylisted: %v", want, pl.Denylist)
		}
	}
}

func TestCleanupReclaimsDomainsAndVolumesInOrder(t *testing.T) {
	f := newFakeClient()
	tag := Tag("lab1")
	f.domains["lab1-bootstrap"] = &Domain{Name: "lab1-bootstrap", Description: tag, State: StateRunning}
	f.domains["lab1-control-plane-abc"] = &Domain{Name: "lab1-control-plane-abc", Description: tag}
	f.domains["lab1-md-0-xyz"] = &Domain{Name: "lab1-md-0-xyz", Description: tag}
	// Hand-made domain with the cluster prefix but no klotho tag: gate 1.
	f.domains["lab1-mine"] = &Domain{Name: "lab1-mine", Description: "mine"}
	// Unrelated domain: never listed.
	f.domains["other"] = &Domain{Name: "other", Description: tag}
	f.volumes["default/lab1-bootstrap.qcow2"] = true
	f.volumes["default/lab1-bootstrap-cidata.iso"] = true
	f.volumes["default/lab1-golden.qcow2"] = true // not klotho's overlay name; not enumerated

	p := New(f, Config{Image: "base.qcow2"})
	pl := cleanupPayload(t, p, "lab1", nil)
	var out bytes.Buffer
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{Report: &out})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Clean() {
		t.Fatalf("not clean: %+v\n%s", res, out.String())
	}
	var order []string
	for _, r := range res.Deleted {
		order = append(order, r.Kind+":"+r.ID)
	}
	got := strings.Join(order, ",")
	want := "domain:lab1-md-0-xyz,domain:lab1-control-plane-abc,domain:lab1-bootstrap,volume:default/lab1-bootstrap.qcow2,volume:default/lab1-bootstrap-cidata.iso"
	if got != want {
		t.Errorf("delete order\n got %s\nwant %s", got, want)
	}
	if _, ok := f.domains["lab1-mine"]; !ok {
		t.Error("untagged domain was deleted")
	}
	if _, ok := f.domains["other"]; !ok {
		t.Error("unrelated domain was deleted")
	}
	if !f.volumes["default/base.qcow2"] || !f.volumes["default/lab1-golden.qcow2"] {
		t.Error("base image or unrelated volume was deleted")
	}
	if len(res.Kept) != 1 || !strings.Contains(res.Kept[0].Reason, "gate 1") {
		t.Errorf("kept = %+v", res.Kept)
	}
	// Idempotent: a second run finds nothing to delete.
	res, err = p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || len(res.Deleted) != 0 {
		t.Errorf("second run: %+v, %v", res, err)
	}
}

func TestCleanupKeepsBYOByDenylist(t *testing.T) {
	f := newFakeClient()
	tag := Tag("lab1")
	// A user's base image that happens to be named for the cluster, and a
	// domain the user listed as BYO.
	f.volumes["default/lab1-bootstrap.qcow2"] = true
	f.domains["lab1-bootstrap"] = &Domain{Name: "lab1-bootstrap", Description: tag}
	p := New(f, Config{Image: "lab1-bootstrap.qcow2"})
	pl := cleanupPayload(t, p, "lab1", nil)
	pl.Denylist = append(pl.Denylist, "lab1-bootstrap")
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deleted) != 0 {
		t.Fatalf("deleted BYO: %+v", res.Deleted)
	}
	if _, ok := f.domains["lab1-bootstrap"]; !ok || !f.volumes["default/lab1-bootstrap.qcow2"] {
		t.Error("denylisted resource was removed")
	}
}

func TestCleanupDryRunDeletesNothing(t *testing.T) {
	f := newFakeClient()
	f.domains["lab1-bootstrap"] = &Domain{Name: "lab1-bootstrap", Description: Tag("lab1")}
	p := New(f, Config{})
	res, err := p.Cleanup(context.Background(), cleanupPayload(t, p, "lab1", nil), cleanup.Options{DryRun: true})
	if err != nil || !res.DryRun || len(f.undefined) != 0 {
		t.Fatalf("dry run: %+v %v undefined=%v", res, err, f.undefined)
	}
}

// An untagged (hand-made) bootstrap domain is kept, and so are its volumes.
func TestCleanupKeepsVolumesOfKeptDomain(t *testing.T) {
	f := newFakeClient()
	f.domains["lab1-bootstrap"] = &Domain{Name: "lab1-bootstrap", Description: "mine"}
	f.volumes["default/lab1-bootstrap.qcow2"] = true
	f.volumes["default/lab1-bootstrap-cidata.iso"] = true
	p := New(f, Config{})
	res, err := p.Cleanup(context.Background(), cleanupPayload(t, p, "lab1", nil), cleanup.Options{})
	if err != nil || len(res.Deleted) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if !f.volumes["default/lab1-bootstrap.qcow2"] || !f.volumes["default/lab1-bootstrap-cidata.iso"] {
		t.Error("volumes of a kept domain were deleted")
	}
}
