package klotho

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

// cleanerInfra is fakeInfra plus the teardown finisher.
type cleanerInfra struct {
	*fakeInfra
	result cleanup.Result
	got    *cleanup.Payload
}

func (c *cleanerInfra) Cleanup(_ context.Context, p cleanup.Payload, _ cleanup.Options) (cleanup.Result, error) {
	c.rec.add("infra.Cleanup %s", p.Cluster)
	c.got = &p
	return c.result, nil
}

func finisherHarness(t *testing.T) (*harness, *cleanerInfra) {
	t.Helper()
	h := newHarness(t)
	ci := &cleanerInfra{fakeInfra: h.infra}
	h.deps.Infra = ci
	return h, ci
}

func TestCreatePersistsCleanupPayload(t *testing.T) {
	h, _ := finisherHarness(t)
	if _, err := Create(t.Context(), h.deps, request()); err != nil {
		t.Fatal(err)
	}
	p := h.store.state("demo").Cleanup
	if p == nil {
		t.Fatal("no cleanup payload persisted at create time")
	}
	if p.Cluster != "demo" || p.Provider != "fake" || p.Tag != "klotho.io/cluster=demo" {
		t.Fatalf("payload = %+v", p)
	}
	if p.Watch.Kind != cleanup.WatchTCP || p.Watch.Address != "10.0.0.10:6443" {
		t.Fatalf("watch hint = %+v", p.Watch)
	}
}

func TestDeleteWatchRoutesThroughFinisherAndClearsRecord(t *testing.T) {
	h, ci := finisherHarness(t)
	if _, err := Create(t.Context(), h.deps, request()); err != nil {
		t.Fatal(err)
	}
	h.infra.planSeq = []int{1, 1, 0}
	if err := Delete(t.Context(), h.deps, "demo", DeleteOptions{Watch: true}); err != nil {
		t.Fatal(err)
	}
	assertOrder(t, h.rec.list(), "kube.Delete Cluster demo", "infra.Cleanup demo", "store.Delete demo")
	if h.rec.has("infra.Teardown") {
		t.Fatalf("the ad-hoc teardown ran instead of the finisher: %v", h.rec.list())
	}
	if ci.got == nil || h.store.state("demo") != nil {
		t.Fatal("finisher not invoked, or record not cleared on zero residue")
	}
}

func TestDeleteKeepsRecordFlaggedWhenResidueRemains(t *testing.T) {
	h, ci := finisherHarness(t)
	if _, err := Create(t.Context(), h.deps, request()); err != nil {
		t.Fatal(err)
	}
	ci.result = cleanup.Result{Residue: []cleanup.Resource{{Kind: "vm", ID: "9"}}}
	err := Delete(t.Context(), h.deps, "demo", DeleteOptions{Force: true})
	if !errors.Is(err, ErrUnreclaimed) {
		t.Fatalf("err = %v, want ErrUnreclaimed", err)
	}
	st := h.store.state("demo")
	if st == nil || st.Teardown == nil || st.Teardown.Phase != cluster.TeardownUnreclaimed || len(st.Teardown.Unreclaimed) != 1 {
		t.Fatalf("record not flagged: %+v", st)
	}
	// The flagged record is surfaceable later.
	sums, _ := List(t.Context(), h.deps)
	if len(sums) != 1 || sums[0].Teardown != cluster.TeardownUnreclaimed {
		t.Fatalf("list = %+v", sums)
	}
	// A later cleanup that finds zero residue clears it.
	ci.result = cleanup.Result{Deleted: []cleanup.Resource{{Kind: "vm", ID: "9"}}}
	if _, err := Cleanup(t.Context(), h.deps, "demo", CleanupOptions{AssumeGone: true}); err != nil {
		t.Fatal(err)
	}
	if h.store.state("demo") != nil {
		t.Fatal("record not cleared after a clean finisher run")
	}
}

func TestFireAndForgetKeepsRecordUntilCleanup(t *testing.T) {
	h, _ := finisherHarness(t)
	if _, err := Create(t.Context(), h.deps, request()); err != nil {
		t.Fatal(err)
	}
	if err := Delete(t.Context(), h.deps, "demo", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	st := h.store.state("demo")
	if st == nil || st.Teardown == nil || st.Teardown.Phase != cluster.TeardownDeleting {
		t.Fatalf("record should remain flagged deleting: %+v", st)
	}
	// Standalone `klotho cleanup <name>` after the bare delete: the API is gone.
	payload := *st.Cleanup
	payload.Watch = cleanup.WatchHint{Kind: cleanup.WatchNone}
	if _, err := Cleanup(t.Context(), h.deps, "demo", CleanupOptions{Payload: &payload}); err != nil {
		t.Fatal(err)
	}
	if h.store.state("demo") != nil {
		t.Fatal("record not cleared by cleanup")
	}
}

func TestCleanupRefusesWhileClusterAnswers(t *testing.T) {
	h, ci := finisherHarness(t)
	if _, err := Create(t.Context(), h.deps, request()); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	payload := *h.store.state("demo").Cleanup
	payload.Watch = cleanup.WatchHint{Kind: cleanup.WatchTCP, Address: ln.Addr().String()}
	_, err = Cleanup(t.Context(), h.deps, "demo", CleanupOptions{Payload: &payload})
	if !errors.Is(err, ErrNotGone) {
		t.Fatalf("err = %v, want ErrNotGone", err)
	}
	if ci.got != nil || h.store.state("demo") == nil {
		t.Fatal("a live cluster must not be swept")
	}
}
