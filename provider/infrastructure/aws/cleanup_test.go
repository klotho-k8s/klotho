package aws

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

// apiErr is an AWS-style API error carrying a code, as the SDK's are.
type apiErr struct{ code string }

func (e apiErr) Error() string     { return "api error " + e.code }
func (e apiErr) ErrorCode() string { return e.code }

// fakeCloud is an in-memory cleanupCloud. It models the dependency rule that
// makes the delete order matter: a resource cannot be removed while anything in
// blockers[its key] still exists (DependencyViolation), exactly as AWS refuses
// to delete a VPC that still has subnets.
type fakeCloud struct {
	res      map[string]found
	order    []string // keys in the order Remove succeeded
	blockers map[string][]string
	// failFirst makes the first n Remove calls of a key fail with the code.
	failFirst map[string]int
	failCode  string
	// stuck resources are reported removed but stay present (residue).
	stuck    map[string]bool
	released [][]string
	removeN  map[string]int
}

func key(kind, id string) string { return kind + "|" + id }

func newFakeCloud(fs ...found) *fakeCloud {
	f := &fakeCloud{res: map[string]found{}, blockers: map[string][]string{}, failFirst: map[string]int{}, stuck: map[string]bool{}, removeN: map[string]int{}}
	for _, r := range fs {
		f.res[key(r.Kind, r.ID)] = r
	}
	return f
}

func (f *fakeCloud) Find(_ context.Context, q findQuery) ([]found, error) {
	planned := map[string]bool{}
	for _, r := range q.Planned {
		planned[key(r.Kind, r.ID)] = true
	}
	var out []found
	for k, r := range f.res {
		if hasClusterTag(r.Tags, q) || planned[k] {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b found) int { return strings.Compare(key(a.Kind, a.ID), key(b.Kind, b.ID)) })
	return out, nil
}

func (f *fakeCloud) ReleaseReferences(_ context.Context, ids []string) error {
	f.released = append(f.released, append([]string(nil), ids...))
	return nil
}

func (f *fakeCloud) Remove(_ context.Context, c cleanup.Candidate) error {
	k := key(c.Kind, c.ID)
	f.removeN[k]++
	if _, ok := f.res[k]; !ok {
		return apiErr{"InvalidVpcID.NotFound"}
	}
	if n := f.failFirst[k]; n > 0 {
		f.failFirst[k] = n - 1
		return apiErr{f.failCode}
	}
	for _, b := range f.blockers[k] {
		if _, ok := f.res[b]; ok {
			return apiErr{"DependencyViolation"}
		}
	}
	if f.stuck[k] {
		return nil
	}
	delete(f.res, k)
	f.order = append(f.order, k)
	return nil
}

func (f *fakeCloud) Present(_ context.Context, c cleanup.Candidate) (bool, error) {
	_, ok := f.res[key(c.Kind, c.ID)]
	return ok, nil
}

const testCluster = "demo"

func owned(kind, id string) found {
	return found{Kind: kind, ID: id, Name: id, Tags: map[string]string{
		ClusterTagKey:                               Tag(testCluster),
		capaClusterTagKey(testCluster):              capaOwnedValue,
		"sigs.k8s.io/cluster-api-provider-aws/role": "common",
	}}
}

func shared(kind, id string) found {
	return found{Kind: kind, ID: id, Name: id, Tags: map[string]string{
		ClusterTagKey:                  Tag(testCluster),
		capaClusterTagKey(testCluster): "shared",
	}}
}

func testPayload(deny ...string) cleanup.Payload {
	return cleanup.Payload{
		Version: cleanup.PayloadVersion, Cluster: testCluster, Provider: ProviderName,
		Tag: cleanup.TagFor(testCluster), Region: "us-east-1", Denylist: deny,
		Watch: cleanup.WatchHint{Kind: cleanup.WatchNone},
	}
}

func cleanupProvider(f *fakeCloud) *Provider {
	p := New(newFakeEC2(), Config{Region: "us-east-1"})
	p.cloud = f
	p.cleanupRetryWait = 1
	p.cleanupAttempts = 5
	return p
}

// fullCluster is a CAPA-built cluster: instance, API load balancer + target
// group, NAT + EIP, security groups, subnets, route table, IGW, VPC, managed
// IAM and the ignition bucket, all owned.
func fullCluster() *fakeCloud {
	f := newFakeCloud(
		owned(ResourceKindInstance, "i-cp0"),
		owned(ResourceKindLoadBalancer, "arn:aws:elasticloadbalancing:us-east-1:1:loadbalancer/net/demo-apiserver/abc"),
		owned(ResourceKindTargetGroup, "arn:aws:elasticloadbalancing:us-east-1:1:targetgroup/demo-apiserver/def"),
		owned(ResourceKindNATGateway, "nat-1"),
		owned(ResourceKindEIP, "eipalloc-nat"),
		owned(ResourceKindNetworkIface, "eni-1"),
		owned(ResourceKindSecurityGroup, "sg-cp"),
		owned(ResourceKindSecurityGroup, "sg-node"),
		owned(ResourceKindSubnet, "subnet-priv"),
		owned(ResourceKindSubnet, "subnet-pub"),
		owned(ResourceKindRouteTable, "rtb-1"),
		owned(ResourceKindInternetGW, "igw-1"),
		owned(ResourceKindVPC, "vpc-1"),
		owned(ResourceKindInstanceProf, "demo-nodes"),
		owned(ResourceKindIAMRole, "demo-nodes"),
		owned(ResourceKindIgnitionBucket, "demo-ignition"),
	)
	lb := key(ResourceKindLoadBalancer, "arn:aws:elasticloadbalancing:us-east-1:1:loadbalancer/net/demo-apiserver/abc")
	tg := key(ResourceKindTargetGroup, "arn:aws:elasticloadbalancing:us-east-1:1:targetgroup/demo-apiserver/def")
	inst := key(ResourceKindInstance, "i-cp0")
	nat := key(ResourceKindNATGateway, "nat-1")
	eip := key(ResourceKindEIP, "eipalloc-nat")
	eni := key(ResourceKindNetworkIface, "eni-1")
	sgs := []string{key(ResourceKindSecurityGroup, "sg-cp"), key(ResourceKindSecurityGroup, "sg-node")}
	subs := []string{key(ResourceKindSubnet, "subnet-priv"), key(ResourceKindSubnet, "subnet-pub")}
	rtb := key(ResourceKindRouteTable, "rtb-1")
	igw := key(ResourceKindInternetGW, "igw-1")
	f.blockers[tg] = []string{lb}
	f.blockers[eip] = []string{nat, inst}
	f.blockers[eni] = []string{inst, lb, nat}
	f.blockers[sgs[0]] = []string{inst, lb, eni}
	f.blockers[sgs[1]] = []string{inst, lb, eni}
	f.blockers[subs[0]] = []string{inst, nat, eni, lb}
	f.blockers[subs[1]] = []string{inst, nat, eni, lb}
	f.blockers[rtb] = append([]string{}, subs...)
	f.blockers[igw] = []string{eip}
	f.blockers[key(ResourceKindVPC, "vpc-1")] = append(append(append([]string{}, sgs...), subs...), rtb, igw)
	f.blockers[key(ResourceKindIAMRole, "demo-nodes")] = []string{key(ResourceKindInstanceProf, "demo-nodes")}
	return f
}

func TestCleanupReclaimsCAPABuiltClusterInDependencyOrder(t *testing.T) {
	f := fullCluster()
	p := cleanupProvider(f)
	var report bytes.Buffer
	res, err := p.Cleanup(context.Background(), testPayload(), cleanup.Options{Report: &report})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if !res.Clean() {
		t.Fatalf("not clean: failed=%v residue=%v\n%s", res.Failed, res.Residue, report.String())
	}
	if len(res.Deleted) != 16 || len(f.res) != 0 {
		t.Fatalf("deleted %d, %d left: %v", len(res.Deleted), len(f.res), f.res)
	}
	// The exact tier order, lowest first.
	var kinds []string
	for _, k := range f.order {
		kinds = append(kinds, strings.SplitN(k, "|", 2)[0])
	}
	var tiers []int
	for _, k := range kinds {
		tiers = append(tiers, kindOrder(k))
	}
	if !slices.IsSorted(tiers) {
		t.Errorf("not deleted in dependency order: %v", kinds)
	}
	want := []string{ResourceKindInstance, ResourceKindLoadBalancer, ResourceKindTargetGroup, ResourceKindNATGateway, ResourceKindEIP,
		ResourceKindNetworkIface, ResourceKindSecurityGroup, ResourceKindSecurityGroup, ResourceKindSubnet, ResourceKindSubnet,
		ResourceKindRouteTable, ResourceKindInternetGW, ResourceKindVPC, ResourceKindInstanceProf, ResourceKindIAMRole, ResourceKindIgnitionBucket}
	if !slices.Equal(kinds, want) {
		t.Errorf("order = %v\nwant    %v", kinds, want)
	}
	// Security group rules are released once, for both owned groups, before any
	// security group is deleted.
	if len(f.released) != 1 || len(f.released[0]) != 2 {
		t.Errorf("ReleaseReferences calls = %v, want one call with both owned groups", f.released)
	}
}

// The key safety case: a shared (bring-your-own) VPC and subnet are kept while
// the owned resources CAPA created inside them are deleted.
func TestCleanupKeepsSharedAndBYOKeepsOwned(t *testing.T) {
	f := newFakeCloud(
		// BYO network: CAPA tags it shared, klotho's tag may ride along too.
		shared(ResourceKindVPC, "vpc-byo"),
		shared(ResourceKindSubnet, "subnet-byo"),
		// Wrongly tagged BYO: looks fully owned, but the user supplied it.
		owned(ResourceKindVPC, "vpc-mistagged"),
		owned(ResourceKindSecurityGroup, "sg-byo"),
		// Untagged by klotho: CAPA owned tag only (gate 1).
		found{Kind: ResourceKindSubnet, ID: "subnet-capa-only", Tags: map[string]string{capaClusterTagKey(testCluster): capaOwnedValue}},
		// Klotho tag only, nothing says CAPA owns it and klotho did not create it (gate 2).
		found{Kind: ResourceKindSecurityGroup, ID: "sg-stray", Tags: map[string]string{ClusterTagKey: Tag(testCluster)}},
		// What CAPA/klotho really created, inside the BYO network.
		owned(ResourceKindInstance, "i-1"),
		owned(ResourceKindSecurityGroup, "sg-cp"),
		owned(ResourceKindLoadBalancer, "demo-classic-elb"),
	)
	p := cleanupProvider(f)
	var report bytes.Buffer
	res, err := p.Cleanup(context.Background(), testPayload("vpc-byo", "subnet-byo", "vpc-mistagged", "sg-byo"), cleanup.Options{Report: &report})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if !res.Clean() {
		t.Fatalf("not clean: %+v\n%s", res, report.String())
	}
	for _, k := range []string{
		key(ResourceKindVPC, "vpc-byo"), key(ResourceKindSubnet, "subnet-byo"), key(ResourceKindVPC, "vpc-mistagged"),
		key(ResourceKindSecurityGroup, "sg-byo"), key(ResourceKindSubnet, "subnet-capa-only"), key(ResourceKindSecurityGroup, "sg-stray"),
	} {
		if _, ok := f.res[k]; !ok {
			t.Errorf("%s was deleted; it must be kept", k)
		}
		if f.removeN[k] != 0 {
			t.Errorf("Remove was called for %s", k)
		}
	}
	for _, k := range []string{key(ResourceKindInstance, "i-1"), key(ResourceKindSecurityGroup, "sg-cp"), key(ResourceKindLoadBalancer, "demo-classic-elb")} {
		if _, ok := f.res[k]; ok {
			t.Errorf("%s should have been deleted", k)
		}
	}
	reasons := map[string]string{}
	for _, k := range res.Kept {
		reasons[k.Resource.ID] = k.Reason
	}
	for id, sub := range map[string]string{
		"vpc-byo":          "denylist", // denylist is checked first, ahead of the shared tag
		"subnet-byo":       "denylist",
		"vpc-mistagged":    "denylist",
		"sg-byo":           "denylist",
		"subnet-capa-only": "gate 1",
		"sg-stray":         "gate 2",
	} {
		if !strings.Contains(reasons[id], sub) {
			t.Errorf("kept %s reason = %q, want it to mention %q", id, reasons[id], sub)
		}
	}
	// Only the real owned security group's rules are released; the BYO and
	// stray groups' rules are never touched.
	if len(f.released) != 1 || !slices.Equal(f.released[0], []string{"sg-cp"}) {
		t.Errorf("ReleaseReferences = %v, want [[sg-cp]]", f.released)
	}
}

// A BYO resource that is NOT denylisted but is tagged shared is still kept by
// gate 2, with the reason in the report.
func TestSharedNotOwnedEvenWithoutDenylist(t *testing.T) {
	f := newFakeCloud(shared(ResourceKindVPC, "vpc-byo"), owned(ResourceKindInstance, "i-1"))
	p := cleanupProvider(f)
	res, err := p.Cleanup(context.Background(), testPayload(), cleanup.Options{})
	if err != nil || !res.Clean() {
		t.Fatalf("Cleanup: %v %+v", err, res)
	}
	if _, ok := f.res[key(ResourceKindVPC, "vpc-byo")]; !ok {
		t.Fatal("shared VPC was deleted")
	}
	if len(res.Kept) != 1 || !strings.Contains(res.Kept[0].Reason, "=shared") || !strings.Contains(res.Kept[0].Reason, "gate 2") {
		t.Errorf("kept = %+v", res.Kept)
	}
}

// An Elastic IP klotho allocated in Prepare carries only klotho's tag (never
// CAPA's =owned). Because klotho is the sole writer of that tag on an EIP, the
// tag alone proves ownership: the EIP is reclaimed whether or not it is still
// in the payload plan, so a lost or truncated state record does not leak it.
func TestKlothoTaggedEIPIsReclaimedWithOrWithoutPlan(t *testing.T) {
	klothoOnly := func(id string) found {
		return found{Kind: ResourceKindEIP, ID: id, Name: "203.0.113.9", Tags: map[string]string{ClusterTagKey: Tag(testCluster)}}
	}
	f := newFakeCloud(klothoOnly("eipalloc-planned"), klothoOnly("eipalloc-unplanned"))
	pl := testPayload()
	// Only one is recorded in the plan; the other stands only on its klotho tag,
	// as it would after a lost state record.
	pl.Plan = []cleanup.Resource{{Kind: ResourceKindEIP, ID: "eipalloc-planned"}}
	res, err := cleanupProvider(f).Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || !res.Clean() {
		t.Fatalf("Cleanup: %v %+v", err, res)
	}
	if _, ok := f.res[key(ResourceKindEIP, "eipalloc-planned")]; ok {
		t.Error("the planned EIP should be released")
	}
	if _, ok := f.res[key(ResourceKindEIP, "eipalloc-unplanned")]; ok {
		t.Error("a klotho-tagged EIP must be released even when absent from the plan (no record-dependent leak)")
	}
}

func TestPlannedResourceWithoutTagIsKept(t *testing.T) {
	f := newFakeCloud(found{Kind: ResourceKindEIP, ID: "eipalloc-x", Tags: map[string]string{}})
	pl := testPayload()
	pl.Plan = []cleanup.Resource{{Kind: ResourceKindEIP, ID: "eipalloc-x"}}
	res, err := cleanupProvider(f).Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.res[key(ResourceKindEIP, "eipalloc-x")]; !ok || len(res.Kept) != 1 || !strings.Contains(res.Kept[0].Reason, "gate 1") {
		t.Errorf("an untagged planned resource must be kept by gate 1: %+v", res)
	}
}

func TestDependencyViolationIsRetried(t *testing.T) {
	f := newFakeCloud(owned(ResourceKindNATGateway, "nat-1"), owned(ResourceKindVPC, "vpc-1"))
	f.failFirst[key(ResourceKindNATGateway, "nat-1")] = 3
	f.failCode = "DependencyViolation"
	res, err := cleanupProvider(f).Cleanup(context.Background(), testPayload(), cleanup.Options{})
	if err != nil || !res.Clean() {
		t.Fatalf("Cleanup: %v %+v", err, res)
	}
	if f.removeN[key(ResourceKindNATGateway, "nat-1")] != 4 {
		t.Errorf("NAT removed after %d attempts, want 4", f.removeN[key(ResourceKindNATGateway, "nat-1")])
	}
}

func TestPersistentDependencyViolationIsReportedNotHidden(t *testing.T) {
	f := newFakeCloud(owned(ResourceKindVPC, "vpc-1"))
	// Something outside the gates (a non-owned subnet) still lives in the VPC.
	f.res[key(ResourceKindSubnet, "subnet-user")] = found{Kind: ResourceKindSubnet, ID: "subnet-user", Tags: map[string]string{}}
	f.blockers[key(ResourceKindVPC, "vpc-1")] = []string{key(ResourceKindSubnet, "subnet-user")}
	res, err := cleanupProvider(f).Cleanup(context.Background(), testPayload(), cleanup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Clean() || len(res.Failed) != 1 || len(res.Residue) != 1 {
		t.Fatalf("the VPC must fail and remain as residue: %+v", res)
	}
	if _, ok := f.res[key(ResourceKindSubnet, "subnet-user")]; !ok {
		t.Error("the user's subnet must be untouched")
	}
	if f.removeN[key(ResourceKindVPC, "vpc-1")] != 5 {
		t.Errorf("VPC attempts = %d, want the configured 5", f.removeN[key(ResourceKindVPC, "vpc-1")])
	}
}

func TestNonRetryableErrorFailsFast(t *testing.T) {
	f := newFakeCloud(owned(ResourceKindVPC, "vpc-1"))
	f.failFirst[key(ResourceKindVPC, "vpc-1")] = 9
	f.failCode = "UnauthorizedOperation"
	res, _ := cleanupProvider(f).Cleanup(context.Background(), testPayload(), cleanup.Options{})
	if f.removeN[key(ResourceKindVPC, "vpc-1")] != 1 || len(res.Failed) != 1 {
		t.Errorf("attempts=%d failed=%v, want one attempt and a failure", f.removeN[key(ResourceKindVPC, "vpc-1")], res.Failed)
	}
}

func TestAlreadyGoneIsSuccessAndSecondRunIsNoop(t *testing.T) {
	f := newFakeCloud(owned(ResourceKindSubnet, "subnet-1"))
	p := cleanupProvider(f)
	// Enumerate saw it, then it vanished before Delete (CAPA got there first).
	d := &finisherDriver{cloud: f, wait: 1, attempts: 2}
	cands, err := d.Enumerate(context.Background(), testPayload())
	if err != nil || len(cands) != 1 {
		t.Fatalf("Enumerate: %v %v", cands, err)
	}
	delete(f.res, key(ResourceKindSubnet, "subnet-1"))
	if err := d.Delete(context.Background(), testPayload(), cands[0]); err != nil {
		t.Errorf("deleting an already-gone resource: %v", err)
	}
	ok, err := d.Exists(context.Background(), testPayload(), cands[0])
	if ok || err != nil {
		t.Errorf("Exists = %v, %v", ok, err)
	}
	res, err := p.Cleanup(context.Background(), testPayload(), cleanup.Options{})
	if err != nil || !res.Clean() || len(res.Deleted) != 0 {
		t.Errorf("second run: %v %+v", err, res)
	}
}

func TestResidueDetectedWhenDeleteDoesNotTake(t *testing.T) {
	f := newFakeCloud(owned(ResourceKindNATGateway, "nat-1"))
	f.stuck[key(ResourceKindNATGateway, "nat-1")] = true
	res, _ := cleanupProvider(f).Cleanup(context.Background(), testPayload(), cleanup.Options{})
	if res.Clean() || len(res.Residue) != 1 || res.Residue[0].ID != "nat-1" {
		t.Errorf("residue not reported: %+v", res)
	}
}

func TestDryRunDeletesNothing(t *testing.T) {
	f := fullCluster()
	var report bytes.Buffer
	res, err := cleanupProvider(f).Cleanup(context.Background(), testPayload(), cleanup.Options{DryRun: true, Report: &report})
	if err != nil || !res.DryRun || len(f.order) != 0 || len(f.res) != 16 {
		t.Fatalf("dry run changed things: %v %+v left=%d", err, res, len(f.res))
	}
	if !strings.Contains(report.String(), "will delete: vpc vpc-1") {
		t.Errorf("plan missing from report:\n%s", report.String())
	}
}

func TestCleanupNeedsARegion(t *testing.T) {
	p := New(newFakeEC2(), Config{})
	pl := testPayload()
	pl.Region = ""
	if _, err := p.Cleanup(context.Background(), pl, cleanup.Options{}); err == nil || !strings.Contains(err.Error(), "region") {
		t.Errorf("err = %v, want a region error", err)
	}
}

func TestCandidateMapsBothTags(t *testing.T) {
	_, v := testPayload().TagParts()
	c := candidateFor(owned(ResourceKindVPC, "vpc-1"), testCluster, v, false)
	if c.Tags[cleanup.OwnerTagKey] != testCluster || !c.Owned || c.Order != orderVPC {
		t.Errorf("owned candidate = %+v", c)
	}
	// Tag values compare case-insensitively (AWS tag values keep their case,
	// klotho lowercases the cluster name).
	up := owned(ResourceKindVPC, "vpc-2")
	up.Tags[ClusterTagKey] = "DEMO"
	if c := candidateFor(up, testCluster, v, false); c.Tags[cleanup.OwnerTagKey] != testCluster {
		t.Errorf("mixed-case tag not normalized: %+v", c.Tags)
	}
	other := owned(ResourceKindVPC, "vpc-3")
	other.Tags[ClusterTagKey] = "someone-else"
	if c := candidateFor(other, testCluster, v, false); c.Tags[cleanup.OwnerTagKey] != "" {
		t.Errorf("another cluster's tag must not map to ours: %+v", c.Tags)
	}
	if c := candidateFor(shared(ResourceKindVPC, "vpc-4"), testCluster, v, false); c.Owned || c.OwnedWhy == "" {
		t.Errorf("shared = %+v", c)
	}
	if c := candidateFor(found{Kind: ResourceKindVPC, ID: "vpc-5", Tags: map[string]string{ClusterTagKey: testCluster}}, testCluster, v, false); c.Owned || c.OwnedWhy == "" {
		t.Errorf("klotho-tag-only = %+v", c)
	}
	// An EIP is the exception: klotho's tag alone proves ownership (klotho
	// allocates and tags it directly, and nothing else writes that tag on an
	// EIP), so it is owned without the plan — unlike the VPC just above.
	if c := candidateFor(found{Kind: ResourceKindEIP, ID: "eipalloc-9", Tags: map[string]string{ClusterTagKey: testCluster}}, testCluster, v, false); !c.Owned {
		t.Errorf("klotho-tagged EIP must be owned without the plan: %+v", c)
	}
}

func TestErrorClassification(t *testing.T) {
	for _, code := range []string{"InvalidVpcID.NotFound", "InvalidInstanceID.NotFound", "NoSuchEntity", "NoSuchBucket", "LoadBalancerNotFound", "TargetGroupNotFound"} {
		if !isNotFound(apiErr{code}) {
			t.Errorf("%s should be not-found", code)
		}
	}
	for _, code := range []string{"DependencyViolation", "ResourceInUse", "InvalidIPAddress.InUse"} {
		if !isRetryable(apiErr{code}) {
			t.Errorf("%s should be retryable", code)
		}
	}
	wrapped := fmt.Errorf("deleting: %w", apiErr{"DependencyViolation"})
	if !isRetryable(wrapped) || isNotFound(wrapped) {
		t.Error("wrapped errors must classify through errors.As")
	}
	if isRetryable(fmt.Errorf("plain")) || isNotFound(nil) {
		t.Error("non-AWS errors are neither")
	}
}

func TestEnrichSourcesBYODenylistFromSpec(t *testing.T) {
	cfg := Config{
		Region: "eu-west-1", VPCID: "vpc-0aaa1111", SubnetID: "subnet-0bbb2222",
		SecurityGroupIDs:     []string{"sg-0ccc3333"},
		ControlPlaneEndpoint: "203.0.113.50",
	}
	p := New(newFakeEC2(), cfg)
	st := &cluster.State{Spec: cluster.Spec{Name: testCluster, Variables: map[string]string{
		VarVPCID:                 "vpc-0aaa1111",
		VarSubnetID:              "subnet-0bbb2222",
		"AWS_SECURITY_GROUP_IDS": "sg-0ddd4444, sg-0eee5555",
		"AWS_EXTRA_SUBNETS":      "subnet-0fff6666;subnet-0aaa7777",
		"AWS_AMI_ID":             "ami-0123456789abcdef0",
		"AWS_SSH_KEY_NAME":       "mykey",
		VarS3Bucket:              "demo-ignition",
		"SOME_INSTANCE":          "i-0123456789abcdef0",
	}}}
	base := cleanup.Payload{Version: 1, Cluster: testCluster, Provider: ProviderName, Tag: cleanup.TagFor(testCluster),
		Plan: []cleanup.Resource{{Kind: ResourceKindVPC, ID: "vpc-x"}, {Kind: ResourceKindEIP, ID: "eipalloc-1"}, {Kind: ResourceKindInstance, ID: "i-1"}}}
	got := p.EnrichCleanupPayload(st, base)
	if got.Region != "eu-west-1" || got.Locus[LocusVPC] != "vpc-0aaa1111" || got.Locus[LocusS3Bucket] != "demo-ignition" {
		t.Errorf("region/locus = %q %v", got.Region, got.Locus)
	}
	for _, want := range []string{"vpc-0aaa1111", "subnet-0bbb2222", "sg-0ccc3333", "sg-0ddd4444", "sg-0eee5555", "subnet-0fff6666", "subnet-0aaa7777", "203.0.113.50"} {
		if !slices.Contains(got.Denylist, want) {
			t.Errorf("denylist %v is missing %s", got.Denylist, want)
		}
	}
	for _, not := range []string{"ami-0123456789abcdef0", "mykey", "i-0123456789abcdef0", "demo-ignition"} {
		if slices.Contains(got.Denylist, not) {
			t.Errorf("denylist must not hold %s", not)
		}
	}
	seen := map[string]int{}
	for _, d := range got.Denylist {
		seen[d]++
		if seen[d] > 1 {
			t.Errorf("duplicate denylist entry %s", d)
		}
	}
	// The plan is ordered for deletion: instance, EIP, VPC.
	if got.Plan[0].Kind != ResourceKindInstance || got.Plan[1].Kind != ResourceKindEIP || got.Plan[2].Kind != ResourceKindVPC {
		t.Errorf("plan order = %+v", got.Plan)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("enriched payload invalid: %v", err)
	}
	// A klotho-allocated Elastic IP's address is not a BYO address.
	cfg.AllocateElasticIP, cfg.ControlPlaneEndpoint = true, ""
	if g := New(newFakeEC2(), cfg).EnrichCleanupPayload(nil, base); slices.Contains(g.Denylist, "203.0.113.50") {
		t.Error("no endpoint to deny when klotho allocates the Elastic IP")
	}
}

// The denylist built by Enrich is what protects a mis-tagged BYO network end to
// end: Enrich, then Cleanup.
func TestEnrichedDenylistProtectsMistaggedBYONetwork(t *testing.T) {
	p := cleanupProvider(newFakeCloud())
	p.cfg = Config{Region: "us-east-1", VPCID: "vpc-0aaa1111", SubnetID: "subnet-0bbb2222", SecurityGroupIDs: []string{"sg-0ccc3333"}}
	pl := p.EnrichCleanupPayload(&cluster.State{Spec: cluster.Spec{Name: testCluster}},
		cleanup.Payload{Version: 1, Cluster: testCluster, Provider: ProviderName, Tag: cleanup.TagFor(testCluster)})
	f := newFakeCloud(
		owned(ResourceKindVPC, "vpc-0aaa1111"), owned(ResourceKindSubnet, "subnet-0bbb2222"), owned(ResourceKindSecurityGroup, "sg-0ccc3333"),
		owned(ResourceKindInstance, "i-1"),
	)
	p.cloud = f
	res, err := p.Cleanup(context.Background(), pl, cleanup.Options{})
	if err != nil || !res.Clean() {
		t.Fatalf("%v %+v", err, res)
	}
	if len(f.res) != 3 || f.removeN[key(ResourceKindInstance, "i-1")] != 1 {
		t.Errorf("only the instance may go; left: %v", f.res)
	}
}

func TestSDKCloudHelpers(t *testing.T) {
	q := findQuery{Cluster: testCluster, Tag: Tag(testCluster)}
	if !hasClusterTag(map[string]string{ClusterTagKey: "DEMO"}, q) || !hasClusterTag(map[string]string{capaClusterTagKey(testCluster): "shared"}, q) {
		t.Error("hasClusterTag should accept klotho's tag (any case) and CAPA's owned/shared")
	}
	if hasClusterTag(map[string]string{ClusterTagKey: "other", capaClusterTagKey("other"): "owned"}, q) {
		t.Error("another cluster's tags must not match")
	}
	sets := filterSets(q)
	if len(sets) != 2 || *sets[0][0].Name != "tag:klotho.io/cluster" || *sets[1][0].Name != "tag:"+capaClusterTagKey(testCluster) {
		t.Errorf("filterSets = %+v", sets)
	}
	if !iamNameMatches("demo-nodes", "/", "demo") || iamNameMatches("nodes.cluster-api-provider-aws.sigs.k8s.io", "/", "demo") ||
		iamNameMatches("demo-svc", "/aws-service-role/x/", "demo") {
		t.Error("iamNameMatches")
	}
	if got := chunks([]int{1, 2, 3, 4, 5}, 2); len(got) != 3 || len(got[2]) != 1 {
		t.Errorf("chunks = %v", got)
	}
	if kindOrder("nonsense") <= orderBucket {
		t.Error("unknown kinds sort last")
	}
}
