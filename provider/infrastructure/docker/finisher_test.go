package docker

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

// finisherFixture builds a cluster c1 on network "kind" with a control plane
// (with a named volume), a worker, the load balancer, plus a bystander
// container and volume that must survive.
func finisherFixture(t *testing.T) (*fakeRuntime, *Provider, cleanup.Payload) {
	t.Helper()
	rt := newFakeRuntime()
	p := newProvider(rt)
	ctx := context.Background()
	if _, err := p.Prepare(ctx, &cluster.Spec{Name: "c1"}); err != nil {
		t.Fatal(err)
	}
	add := func(name, role string, vols ...string) {
		if _, err := rt.RunNode(ctx, RunOpts{Name: name, Network: "kind", Role: role, Labels: map[string]string{ClusterLabelKey: "c1", RoleLabelKey: role}}); err != nil {
			t.Fatal(err)
		}
		rt.containers[name].Volumes = vols
		for _, v := range vols {
			rt.volumes[v] = true
		}
	}
	add("c1-bootstrap", RoleControlPlane, "cpvol")
	add("c1-md-0-w", RoleWorker, "wvol")
	// A bystander on another cluster, and a user container with a stray label.
	rt.containers["other-cp"] = &Container{Name: "other-cp", Labels: map[string]string{ClusterLabelKey: "other", RoleLabelKey: RoleControlPlane}, Volumes: []string{"othervol"}}
	rt.attached["other-cp"] = "elsewhere"
	rt.volumes["othervol"] = true
	rt.containers["hand"] = &Container{Name: "hand", Labels: map[string]string{ClusterLabelKey: "c1"}}
	rt.attached["hand"] = "kind"

	st := &cluster.State{Spec: cluster.Spec{Name: "c1"}, Resources: []cluster.Resource{
		{Kind: ResourceKindNetwork, ID: "kind", Name: "kind"},
		{Kind: ResourceKindContainer, ID: "c1-lb", Name: "c1-lb"},
	}}
	base := cleanup.Payload{Version: 1, Cluster: "c1", Provider: ProviderName, Tag: cleanup.TagFor("c1"), Watch: cleanup.WatchHint{Kind: cleanup.WatchNone}}
	return rt, p, p.EnrichCleanupPayload(st, base)
}

func TestCleanupReclaimsOwnedKeepsRest(t *testing.T) {
	rt, p, pl := finisherFixture(t)
	if pl.Locus[LocusNetwork] != "kind" || len(pl.Plan) != 2 || pl.Plan[1].Kind != ResourceKindNetwork {
		t.Fatalf("enriched payload = %+v", pl)
	}
	var out bytes.Buffer
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{Report: &out})
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"c1-bootstrap", "c1-md-0-w", "c1-lb"} {
		if _, ok := rt.containers[gone]; ok {
			t.Errorf("%s was not removed", gone)
		}
	}
	for _, v := range []string{"cpvol", "wvol"} {
		if rt.volumes[v] {
			t.Errorf("volume %s was not removed", v)
		}
	}
	if _, ok := rt.containers["other-cp"]; !ok || !rt.volumes["othervol"] {
		t.Error("another cluster's container or volume was touched")
	}
	// The hand-labelled container has the cluster label but no role label: gate 2
	// keeps it, and with it still attached the network must be kept too.
	if _, ok := rt.containers["hand"]; !ok {
		t.Error("hand-labelled container (no CAPD role) must be kept")
	}
	if !rt.networks["kind"] {
		t.Error("network with an attached kept container must be kept")
	}
	if res.Clean() == false && len(res.Residue) != 0 {
		t.Fatalf("kept resources must not count as residue: %+v", res)
	}
	plan := out.String()
	if !strings.Contains(plan, "will keep:   container hand") || !strings.Contains(plan, "gate 2") {
		t.Fatalf("plan should explain the keep:\n%s", plan)
	}
	// Containers are deleted before volumes before the network.
	if strings.Index(plan, "deleted container c1-bootstrap") > strings.Index(plan, "deleted volume cpvol") {
		t.Fatalf("containers must be deleted before their volumes:\n%s", plan)
	}
}

func TestCleanupZeroResidueRemovesNetworkAndIsIdempotent(t *testing.T) {
	rt, p, pl := finisherFixture(t)
	delete(rt.containers, "hand")
	delete(rt.attached, "hand")
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || !res.Clean() {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if rt.networks["kind"] {
		t.Error("klotho-managed network should be removed once empty")
	}
	res, err = p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || !res.Clean() || len(res.Deleted) != 0 {
		t.Fatalf("second run = %+v, %v", res, err)
	}
}

func TestCleanupKeepsUnmanagedNetworkAndHonorsDenylist(t *testing.T) {
	rt, p, pl := finisherFixture(t)
	delete(rt.containers, "hand")
	rt.unmanagedNets["kind"] = true
	pl.Denylist = []string{"c1-md-0-w"}
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !rt.networks["kind"] {
		t.Error("a network without the klotho managed label must be kept")
	}
	if _, ok := rt.containers["c1-md-0-w"]; !ok {
		t.Error("a denylisted container must never be deleted")
	}
	if !res.Clean() {
		t.Fatalf("kept resources are not residue: %+v", res)
	}
}
