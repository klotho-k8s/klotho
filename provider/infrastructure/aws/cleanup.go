package aws

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/cleanup"
	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

var (
	_ infrastructure.Cleaner         = (*Provider)(nil)
	_ infrastructure.PayloadEnricher = (*Provider)(nil)
	_ cleanup.Driver                 = (*finisherDriver)(nil)
)

// Resource kinds the finisher reclaims, beyond the instance and Elastic IP
// kinds Plan already uses.
const (
	ResourceKindLoadBalancer   = "load-balancer" // NLB/ALB (ID is the ARN) or classic ELB (ID is the name)
	ResourceKindTargetGroup    = "target-group"
	ResourceKindNATGateway     = "nat-gateway"
	ResourceKindNetworkIface   = "network-interface"
	ResourceKindSecurityGroup  = "security-group"
	ResourceKindSubnet         = "subnet"
	ResourceKindRouteTable     = "route-table"
	ResourceKindInternetGW     = "internet-gateway"
	ResourceKindVPC            = "vpc"
	ResourceKindInstanceProf   = "iam-instance-profile"
	ResourceKindIAMRole        = "iam-role"
	ResourceKindIgnitionBucket = "s3-bucket"
)

// Deletion tiers, lowest first. This is the dependency order of what CAPA
// builds: nothing may be removed while something in a lower tier still uses
// it.
const (
	orderInstance = iota
	orderLoadBalancer
	orderTargetGroup
	orderNATGateway
	orderEIP
	orderNetworkIface
	orderSecurityGroup
	orderSubnet
	orderRouteTable
	orderInternetGW
	orderVPC
	orderInstanceProfile
	orderIAMRole
	orderBucket
)

// Locus keys the finisher reads from Payload.Locus.
const (
	// LocusVPC records the user-supplied VPC, informationally.
	LocusVPC = "vpc"
	// LocusS3Bucket names the ignition bucket when it is known (variable
	// AWS_S3_BUCKET); otherwise buckets named with the cluster as prefix are
	// considered.
	LocusS3Bucket = "s3.bucket"
)

// VarS3Bucket is the optional template variable naming the ignition bucket.
const VarS3Bucket = "AWS_S3_BUCKET"

// Retry pacing for a delete that fails with a dependency violation: the
// resource a delete needs gone (an ENI, a NAT gateway, a load balancer) is
// often still going.
const (
	defaultDeleteRetryWait = 10 * time.Second
	defaultDeleteAttempts  = 18
)

// found is one AWS resource as the cloud adapter observed it, with all of its
// tags.
type found struct {
	Kind string
	ID   string
	Name string
	Tags map[string]string
}

// findQuery is what Find is asked for.
type findQuery struct {
	Cluster string
	// Tag is the klotho tag VALUE (Tag(cluster)); the key is ClusterTagKey.
	Tag string
	// Planned are resources klotho recorded creating, to be described by ID so
	// one that lost its tags is still reported.
	Planned []cleanup.Resource
	// Locus is Payload.Locus.
	Locus map[string]string
}

// cleanupCloud is the AWS surface the finisher needs, in the finisher's own
// terms so a test can fake it. The real implementation (sdkCloud) drives EC2,
// ELB/ELBv2, IAM and S3 with the AWS SDK.
type cleanupCloud interface {
	// Find lists every resource that carries klotho's tag, or CAPA's cluster
	// tag (owned or shared), or is in q.Planned and still exists. Read only.
	Find(ctx context.Context, q findQuery) ([]found, error)
	// ReleaseReferences revokes the rules of the given security groups so that
	// groups referencing each other can be deleted in any order.
	ReleaseReferences(ctx context.Context, securityGroupIDs []string) error
	// Remove deletes one resource, waiting for it to be gone where AWS deletes
	// asynchronously (instances, NAT gateways). It may return an AWS error; the
	// driver classifies not-found and dependency violations.
	Remove(ctx context.Context, c cleanup.Candidate) error
	// Present reports whether the resource still exists.
	Present(ctx context.Context, c cleanup.Candidate) (bool, error)
}

// Cleanup implements infrastructure.Cleaner: the AWS teardown finisher. It
// reclaims, from outside the cluster and after it is gone, the cluster-scoped
// network tier CAPA built and could not delete once its controllers died with
// the last control plane node, under the three-gate rule (see the cleanup
// package):
//
//  1. tag: the resource carries klotho's klotho.io/cluster=<cluster> (set in
//     the AWSCluster and machine templates' additionalTags at create time, so
//     it rides onto everything CAPA creates);
//  2. owned: the resource carries CAPA's
//     sigs.k8s.io/cluster-api-provider-aws/cluster/<cluster>=owned tag
//     ("shared", the BYO value, or no such tag is NOT owned); or klotho itself
//     recorded creating it (the payload plan); or it is an Elastic IP carrying
//     klotho's own tag, which Prepare writes directly and nothing else writes
//     on an EIP, so the plan is not needed to confirm it;
//  3. not in Payload.Denylist: the user-supplied VPC, subnet and security
//     group IDs, which are never deleted whatever their tags say.
//
// Credentials come from the host's default AWS chain; the region from the
// payload.
func (p *Provider) Cleanup(ctx context.Context, pl cleanup.Payload, o cleanup.Options) (cleanup.Result, error) {
	cloud, err := p.cleanupCloud(ctx, pl.Region)
	if err != nil {
		return cleanup.Result{}, err
	}
	wait, attempts := p.cleanupRetryWait, p.cleanupAttempts
	if wait == 0 {
		wait = defaultDeleteRetryWait
	}
	if attempts == 0 {
		attempts = defaultDeleteAttempts
	}
	return cleanup.Run(ctx, pl, &finisherDriver{cloud: cloud, wait: wait, attempts: attempts}, o)
}

func (p *Provider) cleanupCloud(ctx context.Context, region string) (cleanupCloud, error) {
	if p.cloud != nil {
		return p.cloud, nil
	}
	if region == "" {
		region = p.cfg.Region
	}
	if region == "" {
		return nil, errorf("cleanup: no region in the payload or configuration")
	}
	return newSDKCloud(ctx, region, p.cfg.Profile)
}

// awsIDPattern matches the AWS network resource IDs a user can bring.
var awsIDPattern = regexp.MustCompile(`^(vpc|subnet|sg|rtb|igw|nat|eipalloc|eni)-[0-9a-f]{8,17}$`)

// EnrichCleanupPayload implements infrastructure.PayloadEnricher. It records
// the region, and builds the bring-your-own denylist: every AWS network ID the
// user supplied, read straight from the cluster's configuration and spec
// variables, which klotho must never delete even if a tag is wrong:
//
//   - the configured VPC, subnet and security groups (aws.vpcId,
//     aws.subnetId, aws.securityGroupIds);
//   - the spec's variables AWS_VPC_ID and AWS_SUBNET_ID (what the generated
//     AWSCluster's network.vpc.id and network.subnets[].id are filled from),
//     and any other variable whose comma- or space-separated value is a VPC,
//     subnet, security group, route table, gateway, EIP allocation or ENI ID
//     (security group overrides and the like);
//   - a user-supplied control plane address, which matches an Elastic IP by
//     its public IP, when klotho did not allocate the Elastic IP itself.
func (p *Provider) EnrichCleanupPayload(state *cluster.State, base cleanup.Payload) cleanup.Payload {
	base.Region = p.cfg.Region
	if base.Locus == nil {
		base.Locus = map[string]string{}
	}
	if p.cfg.VPCID != "" {
		base.Locus[LocusVPC] = p.cfg.VPCID
	}
	var vars map[string]string
	if state != nil {
		vars = state.Spec.Variables
	}
	if b := vars[VarS3Bucket]; b != "" {
		base.Locus[LocusS3Bucket] = b
	}

	deny := map[string]bool{}
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !deny[id] {
			deny[id] = true
			base.Denylist = append(base.Denylist, id)
		}
	}
	add(p.cfg.VPCID)
	add(p.cfg.SubnetID)
	for _, sg := range p.cfg.SecurityGroupIDs {
		add(sg)
	}
	if p.cfg.ControlPlaneEndpoint != "" && !p.cfg.AllocateElasticIP {
		add(p.cfg.ControlPlaneEndpoint)
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := vars[k]
		if k == VarVPCID || k == VarSubnetID {
			add(v)
			continue
		}
		for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
			if awsIDPattern.MatchString(f) {
				add(f)
			}
		}
	}

	// Plan: what klotho recorded creating, in deletion order.
	sort.SliceStable(base.Plan, func(i, j int) bool { return kindOrder(base.Plan[i].Kind) < kindOrder(base.Plan[j].Kind) })
	return base
}

// kindOrder is the deletion tier of a resource kind.
func kindOrder(kind string) int {
	switch kind {
	case ResourceKindInstance:
		return orderInstance
	case ResourceKindLoadBalancer:
		return orderLoadBalancer
	case ResourceKindTargetGroup:
		return orderTargetGroup
	case ResourceKindNATGateway:
		return orderNATGateway
	case ResourceKindEIP:
		return orderEIP
	case ResourceKindNetworkIface:
		return orderNetworkIface
	case ResourceKindSecurityGroup:
		return orderSecurityGroup
	case ResourceKindSubnet:
		return orderSubnet
	case ResourceKindRouteTable:
		return orderRouteTable
	case ResourceKindInternetGW:
		return orderInternetGW
	case ResourceKindVPC:
		return orderVPC
	case ResourceKindInstanceProf:
		return orderInstanceProfile
	case ResourceKindIAMRole:
		return orderIAMRole
	case ResourceKindIgnitionBucket:
		return orderBucket
	}
	return orderBucket + 1
}

// finisherDriver is the AWS cleanup.Driver.
type finisherDriver struct {
	cloud    cleanupCloud
	wait     time.Duration
	attempts int

	// sgs are the security groups that passed gates 1 and 2 and are not
	// denylisted, found by Enumerate; their rules are released once, before the
	// first security group is deleted.
	sgs      []string
	released bool
}

// Enumerate implements cleanup.Driver. It lists everything carrying either of
// the cluster's two tags and fills in the evidence for gates 1 and 2.
func (d *finisherDriver) Enumerate(ctx context.Context, pl cleanup.Payload) ([]cleanup.Candidate, error) {
	_, tagValue := pl.TagParts()
	fs, err := d.cloud.Find(ctx, findQuery{Cluster: pl.Cluster, Tag: Tag(pl.Cluster), Planned: pl.Plan, Locus: pl.Locus})
	if err != nil {
		return nil, err
	}
	planned := map[string]bool{}
	for _, r := range pl.Plan {
		planned[r.Kind+"|"+r.ID] = true
	}
	var out []cleanup.Candidate
	seen := map[string]bool{}
	d.sgs = nil
	for _, f := range fs {
		key := f.Kind + "|" + f.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		c := candidateFor(f, pl.Cluster, tagValue, planned[key])
		out = append(out, c)
		if c.Kind == ResourceKindSecurityGroup && c.Owned && c.Tags[cleanup.OwnerTagKey] == tagValue && !pl.Denied(c.ID, c.Name) {
			d.sgs = append(d.sgs, c.ID)
		}
	}
	return out, nil
}

// candidateFor maps a found resource's AWS tags onto a Candidate: Gate 1 from
// klotho's tag, Gate 2 from CAPA's cluster tag ("owned") or klotho's own
// record of creating it.
func candidateFor(f found, clusterName, payloadClusterValue string, plannedByKlotho bool) cleanup.Candidate {
	c := cleanup.Candidate{Kind: f.Kind, ID: f.ID, Name: f.Name, Order: kindOrder(f.Kind), Tags: map[string]string{}}
	for k, v := range f.Tags {
		c.Tags[k] = v
	}
	// Gate 1: klotho's tag, normalized to the payload's cluster value.
	delete(c.Tags, cleanup.OwnerTagKey)
	if v, ok := f.Tags[ClusterTagKey]; ok && strings.EqualFold(v, Tag(clusterName)) {
		c.Tags[cleanup.OwnerTagKey] = payloadClusterValue
	}
	// Gate 2: CAPA's cluster-owned tag.
	switch f.Tags[capaClusterTagKey(clusterName)] {
	case capaOwnedValue:
		c.Owned = true
	case "shared":
		c.OwnedWhy = "tagged " + capaClusterTagKey(clusterName) + "=shared (bring-your-own), not owned by Cluster API"
	}
	if !c.Owned && plannedByKlotho {
		c.Owned = true
	}
	// A klotho-allocated Elastic IP carries only klotho's tag, never CAPA's
	// =owned: Prepare allocates and tags it directly (tagsFor), outside CAPA.
	// klotho is the only thing that writes klotho.io/cluster onto an EIP, so the
	// tag alone is sufficient ownership. Without this an EIP that passed gate 1
	// but is absent from the plan — a lost or truncated state record — would be
	// kept, leaking the one continuously-billed resource this provider creates.
	// A bring-your-own EIP never reaches here: klotho does not tag it, so it
	// fails gate 1; and a denylisted allocation ID is kept regardless.
	if !c.Owned && f.Kind == ResourceKindEIP && c.Tags[cleanup.OwnerTagKey] == payloadClusterValue {
		c.Owned = true
	}
	if !c.Owned && c.OwnedWhy == "" {
		c.OwnedWhy = "has no " + capaClusterTagKey(clusterName) + "=owned tag and klotho did not record creating it"
	}
	return c
}

// Delete implements cleanup.Driver. Already-gone is success; a dependency
// violation (the thing it depends on is still going) is retried.
func (d *finisherDriver) Delete(ctx context.Context, _ cleanup.Payload, c cleanup.Candidate) error {
	if c.Kind == ResourceKindSecurityGroup && !d.released {
		d.released = true
		if len(d.sgs) > 0 {
			if err := d.cloud.ReleaseReferences(ctx, d.sgs); err != nil && !isNotFound(err) {
				return fmt.Errorf("releasing security group rules: %w", err)
			}
		}
	}
	var err error
	for attempt := 1; ; attempt++ {
		err = d.cloud.Remove(ctx, c)
		if err == nil || isNotFound(err) {
			return nil
		}
		if !isRetryable(err) || attempt >= d.attempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.wait):
		}
	}
}

// Exists implements cleanup.Driver.
func (d *finisherDriver) Exists(ctx context.Context, _ cleanup.Payload, c cleanup.Candidate) (bool, error) {
	ok, err := d.cloud.Present(ctx, c)
	if err != nil && isNotFound(err) {
		return false, nil
	}
	return ok, err
}

// errCode returns an AWS API error's code, or "" for any other error. The AWS
// SDK's API errors (smithy.APIError) all implement ErrorCode.
func errCode(err error) string {
	var ce interface{ ErrorCode() string }
	if errors.As(err, &ce) {
		return ce.ErrorCode()
	}
	return ""
}

// isNotFound reports an AWS "it is already gone" error.
func isNotFound(err error) bool {
	code := errCode(err)
	switch code {
	case "NoSuchEntity", "NoSuchBucket", "LoadBalancerNotFound", "LoadBalancerNotFoundException",
		"TargetGroupNotFound", "NatGatewayNotFound", "ResourceNotFoundException":
		return true
	}
	return strings.HasSuffix(code, ".NotFound") || strings.HasSuffix(code, "NotFound")
}

// isRetryable reports an error that means "something this resource depends on
// or is attached to has not finished going away yet".
func isRetryable(err error) bool {
	switch errCode(err) {
	case "DependencyViolation", "ResourceInUse", "InvalidIPAddress.InUse", "InvalidNetworkInterface.InUse",
		"InvalidParameterValue.InUse", "Throttling", "ThrottlingException", "RequestLimitExceeded",
		"IncorrectInstanceState", "DeleteConflict", "OperationAborted":
		return true
	}
	return false
}
