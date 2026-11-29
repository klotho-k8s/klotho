package vz

import (
	"context"
	"strings"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

func cleanupPayload(p *Provider, name string) cleanup.Payload {
	base := cleanup.Payload{Version: cleanup.PayloadVersion, Cluster: name, Provider: ProviderName, Tag: cleanup.TagFor(name)}
	return p.EnrichCleanupPayload(&cluster.State{Spec: cluster.Spec{Name: name}}, base)
}

func TestEnrichDenylistsBaseImage(t *testing.T) {
	p := New(newFakeClient(), Config{Image: "/Users/me/base/ubuntu.img"})
	pl := cleanupPayload(p, "lab1")
	if !pl.Denied("/Users/me/base/ubuntu.img", "") || !pl.Denied("ubuntu.img", "") {
		t.Errorf("base image not denylisted: %v", pl.Denylist)
	}
}

func TestCleanupGatesAndOrder(t *testing.T) {
	f := newFakeClient()
	tag := Tag("lab1")
	f.seed("lab1-bootstrap", "1", tag)
	f.seed("lab1-control-plane-a", "2", tag)
	f.seed("lab1-md-0-b", "3", tag)
	f.seed("lab1-mine", "4", "hand made")        // gate 1: no klotho tag
	f.seed("other", "5", tag)                    // not the cluster's: never listed
	f.seed("lab1-denied", "6", tag)              // gate 3: denylisted
	f.seed("lab10-bootstrap", "7", Tag("lab10")) // another cluster sharing the prefix text

	p := New(f, Config{})
	pl := cleanupPayload(p, "lab1")
	pl.Denylist = append(pl.Denylist, "lab1-denied")
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Clean() {
		t.Fatalf("not clean: %+v", res)
	}
	got := strings.Join(f.removed, ",")
	if want := "lab1-md-0-b,lab1-control-plane-a,lab1-bootstrap"; got != want {
		t.Errorf("removal order\n got %s\nwant %s", got, want)
	}
	for _, keep := range []string{"lab1-mine", "other", "lab1-denied", "lab10-bootstrap"} {
		if _, ok := f.vms[keep]; !ok {
			t.Errorf("%s was deleted", keep)
		}
	}
	reasons := ""
	for _, k := range res.Kept {
		reasons += k.Reason + "|"
	}
	if !strings.Contains(reasons, "gate 1") || !strings.Contains(reasons, "gate 3") {
		t.Errorf("kept reasons = %s", reasons)
	}
	// Idempotent.
	res, err = p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || len(res.Deleted) != 0 {
		t.Errorf("second run: %+v %v", res, err)
	}
}

func TestCleanupDryRun(t *testing.T) {
	f := newFakeClient()
	f.seed("lab1-bootstrap", "1", Tag("lab1"))
	p := New(f, Config{})
	res, err := p.Cleanup(context.Background(), cleanupPayload(p, "lab1"), cleanup.Options{DryRun: true})
	if err != nil || !res.DryRun || len(f.removed) != 0 {
		t.Fatalf("%+v %v removed=%v", res, err, f.removed)
	}
}

func TestCleanupRefusesVMThatLostItsTag(t *testing.T) {
	f := newFakeClient()
	f.seed("lab1-bootstrap", "1", Tag("lab1"))
	p := New(f, Config{})
	d := &finisherDriver{p: p}
	f.vms["lab1-bootstrap"].Notes = "retagged"
	err := d.Delete(context.Background(), cleanupPayload(p, "lab1"), cleanup.Candidate{Kind: ResourceKindVM, ID: "lab1-bootstrap"})
	if err == nil || len(f.removed) != 0 {
		t.Fatalf("expected refusal, got %v removed=%v", err, f.removed)
	}
}
