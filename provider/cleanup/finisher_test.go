package cleanup

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeDriver struct {
	cands   []Candidate
	gone    map[string]bool
	deleted []string
	failOn  string
	keepOn  string
}

func (f *fakeDriver) Enumerate(context.Context, Payload) ([]Candidate, error) {
	var out []Candidate
	for _, c := range f.cands {
		if !f.gone[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeDriver) Delete(_ context.Context, _ Payload, c Candidate) error {
	switch c.ID {
	case f.failOn:
		return errors.New("boom")
	case f.keepOn:
		return ErrKept
	}
	f.deleted = append(f.deleted, c.ID)
	f.gone[c.ID] = true
	return nil
}

func (f *fakeDriver) Exists(_ context.Context, _ Payload, c Candidate) (bool, error) {
	return !f.gone[c.ID], nil
}

func payload() Payload {
	return Payload{Version: 1, Cluster: "c1", Provider: "fake", Tag: TagFor("c1"), Denylist: []string{"byo"}}
}

func tagged(kind, id string, order int, owned bool) Candidate {
	return Candidate{Kind: kind, ID: id, Tags: map[string]string{OwnerTagKey: "c1"}, Owned: owned, Order: order}
}

func TestThreeGates(t *testing.T) {
	p := payload()
	cases := []struct {
		name string
		c    Candidate
		want Action
	}{
		{"all three pass", tagged("vm", "a", 0, true), ActionDelete},
		{"no klotho tag", Candidate{Kind: "vm", ID: "b", Owned: true}, ActionKeep},
		{"another cluster's tag", Candidate{Kind: "vm", ID: "b", Tags: map[string]string{OwnerTagKey: "c2"}, Owned: true}, ActionKeep},
		{"not provider-owned", tagged("vm", "c", 0, false), ActionKeep},
		{"denylisted by id", tagged("vm", "byo", 0, true), ActionKeep},
		{"denylisted by name", Candidate{Kind: "vm", ID: "x", Name: "byo", Tags: map[string]string{OwnerTagKey: "c1"}, Owned: true}, ActionKeep},
	}
	for _, tc := range cases {
		if got := Decide(p, tc.c).Action; got != tc.want {
			t.Errorf("%s: got %s want %s", tc.name, got, tc.want)
		}
	}
}

func TestRunOrderPlanAndZeroResidue(t *testing.T) {
	f := &fakeDriver{gone: map[string]bool{}, cands: []Candidate{
		tagged("network", "net", 2, true),
		tagged("vm", "worker", 0, true),
		tagged("vm", "byo", 0, true),
		tagged("vm", "cp", 1, true),
		{Kind: "vm", ID: "stranger", Order: 0},
	}}
	var out bytes.Buffer
	res, err := Run(context.Background(), payload(), f, Options{Report: &out})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.deleted, ","); got != "worker,cp,net" {
		t.Fatalf("delete order = %s", got)
	}
	if !res.Clean() || len(res.Kept) != 2 {
		t.Fatalf("result = %+v", res)
	}
	plan := out.String()
	if strings.Index(plan, "will delete: vm worker") > strings.Index(plan, "deleted vm worker") {
		t.Fatalf("plan must print before the first delete:\n%s", plan)
	}
	if !strings.Contains(plan, "will keep:   vm byo") || !strings.Contains(plan, "will keep:   vm stranger") {
		t.Fatalf("plan lacks keeps:\n%s", plan)
	}
	// Idempotent: a second run has nothing to do.
	res, _ = Run(context.Background(), payload(), f, Options{})
	if len(res.Deleted) != 0 || !res.Clean() {
		t.Fatalf("second run = %+v", res)
	}
}

func TestRunFailureLeavesResidueAndKeptIsNotResidue(t *testing.T) {
	f := &fakeDriver{gone: map[string]bool{}, failOn: "cp", keepOn: "net", cands: []Candidate{
		tagged("vm", "cp", 0, true), tagged("network", "net", 1, true),
	}}
	res, _ := Run(context.Background(), payload(), f, Options{})
	if res.Clean() || len(res.Residue) != 1 || res.Residue[0].ID != "cp" || len(res.Failed) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Kept) != 1 || res.Kept[0].Resource.ID != "net" {
		t.Fatalf("kept = %+v", res.Kept)
	}
}

func TestDryRunAndDeclineDeleteNothing(t *testing.T) {
	for _, o := range []Options{{DryRun: true}, {Confirm: func([]Decision) bool { return false }}} {
		f := &fakeDriver{gone: map[string]bool{}, cands: []Candidate{tagged("vm", "a", 0, true)}}
		res, _ := Run(context.Background(), payload(), f, o)
		if len(f.deleted) != 0 || res.Clean() {
			t.Fatalf("deleted %v, result %+v", f.deleted, res)
		}
	}
}

func TestPayloadRoundTripAndValidate(t *testing.T) {
	p := payload()
	p.Watch = WatchHint{Kind: WatchTCP, Address: "127.0.0.1:1"}
	b, err := p.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(b)
	if err != nil || got.Cluster != "c1" || got.Watch.Address != "127.0.0.1:1" {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	for _, bad := range []Payload{{}, {Cluster: "c", Provider: "p", Tag: "wrong"}, {Cluster: "c", Provider: "p", Tag: TagFor("c"), Watch: WatchHint{Kind: WatchTCP}}} {
		if bad.Validate() == nil {
			t.Errorf("%+v should not validate", bad)
		}
	}
}

func TestGoneTCP(t *testing.T) {
	// Port 1 on loopback is closed in any sane environment.
	if !Gone(context.Background(), WatchHint{Kind: WatchTCP, Address: "127.0.0.1:1"}) {
		t.Fatal("closed port should read as gone")
	}
	if !Gone(context.Background(), WatchHint{Kind: WatchNone}) {
		t.Fatal("WatchNone asserts gone")
	}
}
