package aws

import (
	"context"
	"fmt"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/klotho-k8s/klotho/provider/cleanup"
)

var _ cleanupCloud = (*sdkCloud)(nil)

// sdkCloud is the cleanupCloud backed by the AWS SDK. It holds no state about
// the cluster: Find lists by tag, Remove and Present work from the ID. It is
// deliberately thin (list, delete, describe); every decision about WHAT to
// delete is made by the finisher's three gates over what Find returns.
//
// It is not covered by unit tests, which need AWS; the live test is deferred
// (see the package TESTING notes).
type sdkCloud struct {
	ec2   *ec2.Client
	elbv2 *elasticloadbalancingv2.Client
	elb   *elasticloadbalancing.Client
	iam   *iam.Client
	s3    *s3.Client
	// region is where the cluster lives; used to scope the bucket listing.
	region string

	// poll and maxWait pace the waits for asynchronous deletes (instance
	// termination, NAT gateway deletion, ENI detach).
	poll    time.Duration
	maxWait time.Duration
}

// newSDKCloud builds the SDK clients from the default credential chain (env,
// shared profile, instance or Lambda role) in region.
func newSDKCloud(ctx context.Context, region, profile string) (cleanupCloud, error) {
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	if profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(profile))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, errorf("loading AWS config: %w", err)
	}
	return &sdkCloud{
		ec2:     ec2.NewFromConfig(cfg),
		elbv2:   elasticloadbalancingv2.NewFromConfig(cfg),
		elb:     elasticloadbalancing.NewFromConfig(cfg),
		iam:     iam.NewFromConfig(cfg),
		s3:      s3.NewFromConfig(cfg),
		region:  region,
		poll:    5 * time.Second,
		maxWait: 10 * time.Minute,
	}, nil
}

// ec2TagMap flattens EC2 tags.
func ec2TagMap(tags []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[awsString(t.Key)] = awsString(t.Value)
	}
	return m
}

// hasClusterTag reports whether tags carry klotho's tag for the cluster, or
// CAPA's cluster tag (owned or shared).
func hasClusterTag(tags map[string]string, q findQuery) bool {
	if strings.EqualFold(tags[ClusterTagKey], q.Tag) {
		return true
	}
	v := tags[capaClusterTagKey(q.Cluster)]
	return v == capaOwnedValue || v == "shared"
}

// filterSets are the two EC2 tag queries whose union is every resource that
// may belong to the cluster.
func filterSets(q findQuery) [][]ec2types.Filter {
	return [][]ec2types.Filter{
		{{Name: ptr("tag:" + ClusterTagKey), Values: []string{q.Tag}}},
		{{Name: ptr("tag:" + capaClusterTagKey(q.Cluster)), Values: []string{capaOwnedValue, "shared"}}},
	}
}

func nameOf(tags map[string]string, fallback string) string {
	if n := tags[nameTagKey]; n != "" {
		return n
	}
	return fallback
}

// Find implements cleanupCloud.
func (c *sdkCloud) Find(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, f := range []func(context.Context, findQuery) ([]found, error){
		c.findInstances, c.findLoadBalancers, c.findTargetGroups, c.findNATGateways, c.findEIPs,
		c.findNetworkInterfaces, c.findSecurityGroups, c.findSubnets, c.findRouteTables,
		c.findInternetGateways, c.findVPCs, c.findInstanceProfiles, c.findRoles, c.findBuckets,
	} {
		fs, err := f(ctx, q)
		if err != nil {
			return nil, err
		}
		out = append(out, fs...)
	}
	return out, nil
}

func (c *sdkCloud) findInstances(ctx context.Context, q findQuery) ([]found, error) {
	states := ec2types.Filter{Name: ptr("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped", "shutting-down"}}
	var out []found
	add := func(r ec2types.Reservation) {
		for _, in := range r.Instances {
			if in.State != nil && in.State.Name == ec2types.InstanceStateNameTerminated {
				continue
			}
			t := ec2TagMap(in.Tags)
			out = append(out, found{Kind: ResourceKindInstance, ID: awsString(in.InstanceId), Name: nameOf(t, ""), Tags: t})
		}
	}
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeInstancesPaginator(c.ec2, &ec2.DescribeInstancesInput{Filters: append(append([]ec2types.Filter{}, fs...), states)})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing instances: %w", err)
			}
			for _, r := range page.Reservations {
				add(r)
			}
		}
	}
	for _, r := range q.Planned {
		if r.Kind != ResourceKindInstance {
			continue
		}
		page, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{r.ID}})
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, errorf("describing instance %s: %w", r.ID, err)
		}
		for _, res := range page.Reservations {
			add(res)
		}
	}
	return out, nil
}

func (c *sdkCloud) findEIPs(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	add := func(as []ec2types.Address) {
		for _, a := range as {
			out = append(out, found{Kind: ResourceKindEIP, ID: awsString(a.AllocationId), Name: awsString(a.PublicIp), Tags: ec2TagMap(a.Tags)})
		}
	}
	for _, fs := range filterSets(q) {
		page, err := c.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{Filters: fs})
		if err != nil {
			return nil, errorf("listing Elastic IPs: %w", err)
		}
		add(page.Addresses)
	}
	for _, r := range q.Planned {
		if r.Kind != ResourceKindEIP {
			continue
		}
		page, err := c.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{r.ID}})
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, errorf("describing Elastic IP %s: %w", r.ID, err)
		}
		add(page.Addresses)
	}
	return out, nil
}

func (c *sdkCloud) findNATGateways(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeNatGatewaysPaginator(c.ec2, &ec2.DescribeNatGatewaysInput{Filter: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing NAT gateways: %w", err)
			}
			for _, n := range page.NatGateways {
				if n.State == ec2types.NatGatewayStateDeleted {
					continue
				}
				t := ec2TagMap(n.Tags)
				out = append(out, found{Kind: ResourceKindNATGateway, ID: awsString(n.NatGatewayId), Name: nameOf(t, ""), Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findNetworkInterfaces(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeNetworkInterfacesPaginator(c.ec2, &ec2.DescribeNetworkInterfacesInput{Filters: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing network interfaces: %w", err)
			}
			for _, n := range page.NetworkInterfaces {
				t := ec2TagMap(n.TagSet)
				out = append(out, found{Kind: ResourceKindNetworkIface, ID: awsString(n.NetworkInterfaceId), Name: nameOf(t, ""), Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findSecurityGroups(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeSecurityGroupsPaginator(c.ec2, &ec2.DescribeSecurityGroupsInput{Filters: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing security groups: %w", err)
			}
			for _, g := range page.SecurityGroups {
				if awsString(g.GroupName) == "default" {
					continue // a VPC's default group cannot be deleted; it goes with the VPC
				}
				t := ec2TagMap(g.Tags)
				out = append(out, found{Kind: ResourceKindSecurityGroup, ID: awsString(g.GroupId), Name: nameOf(t, awsString(g.GroupName)), Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findSubnets(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeSubnetsPaginator(c.ec2, &ec2.DescribeSubnetsInput{Filters: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing subnets: %w", err)
			}
			for _, s := range page.Subnets {
				t := ec2TagMap(s.Tags)
				out = append(out, found{Kind: ResourceKindSubnet, ID: awsString(s.SubnetId), Name: nameOf(t, ""), Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findRouteTables(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeRouteTablesPaginator(c.ec2, &ec2.DescribeRouteTablesInput{Filters: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing route tables: %w", err)
			}
			for _, rt := range page.RouteTables {
				if isMainRouteTable(rt) {
					continue // the main route table cannot be deleted; it goes with the VPC
				}
				t := ec2TagMap(rt.Tags)
				out = append(out, found{Kind: ResourceKindRouteTable, ID: awsString(rt.RouteTableId), Name: nameOf(t, ""), Tags: t})
			}
		}
	}
	return out, nil
}

func isMainRouteTable(rt ec2types.RouteTable) bool {
	for _, a := range rt.Associations {
		if awssdk.ToBool(a.Main) {
			return true
		}
	}
	return false
}

func (c *sdkCloud) findInternetGateways(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeInternetGatewaysPaginator(c.ec2, &ec2.DescribeInternetGatewaysInput{Filters: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing internet gateways: %w", err)
			}
			for _, g := range page.InternetGateways {
				t := ec2TagMap(g.Tags)
				out = append(out, found{Kind: ResourceKindInternetGW, ID: awsString(g.InternetGatewayId), Name: nameOf(t, ""), Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findVPCs(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	for _, fs := range filterSets(q) {
		pg := ec2.NewDescribeVpcsPaginator(c.ec2, &ec2.DescribeVpcsInput{Filters: fs})
		for pg.HasMorePages() {
			page, err := pg.NextPage(ctx)
			if err != nil {
				return nil, errorf("listing VPCs: %w", err)
			}
			for _, v := range page.Vpcs {
				t := ec2TagMap(v.Tags)
				out = append(out, found{Kind: ResourceKindVPC, ID: awsString(v.VpcId), Name: nameOf(t, ""), Tags: t})
			}
		}
	}
	return out, nil
}

// chunks splits s into slices of at most n.
func chunks[T any](s []T, n int) [][]T {
	var out [][]T
	for len(s) > n {
		out = append(out, s[:n])
		s = s[n:]
	}
	if len(s) > 0 {
		out = append(out, s)
	}
	return out
}

// findLoadBalancers lists NLB/ALBs (ID: ARN) and classic ELBs (ID: name) whose
// tags mark them as the cluster's. Neither API filters by tag, so every load
// balancer in the region is listed and its tags fetched 20 at a time.
func (c *sdkCloud) findLoadBalancers(ctx context.Context, q findQuery) ([]found, error) {
	var out []found

	var arns []string
	names := map[string]string{}
	pg := elasticloadbalancingv2.NewDescribeLoadBalancersPaginator(c.elbv2, &elasticloadbalancingv2.DescribeLoadBalancersInput{})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, errorf("listing load balancers: %w", err)
		}
		for _, lb := range page.LoadBalancers {
			arns = append(arns, awsString(lb.LoadBalancerArn))
			names[awsString(lb.LoadBalancerArn)] = awsString(lb.LoadBalancerName)
		}
	}
	for _, batch := range chunks(arns, 20) {
		tags, err := c.elbv2.DescribeTags(ctx, &elasticloadbalancingv2.DescribeTagsInput{ResourceArns: batch})
		if err != nil {
			return nil, errorf("reading load balancer tags: %w", err)
		}
		for _, d := range tags.TagDescriptions {
			t := map[string]string{}
			for _, tg := range d.Tags {
				t[awsString(tg.Key)] = awsString(tg.Value)
			}
			if hasClusterTag(t, q) {
				out = append(out, found{Kind: ResourceKindLoadBalancer, ID: awsString(d.ResourceArn), Name: names[awsString(d.ResourceArn)], Tags: t})
			}
		}
	}

	var classic []string
	cpg := elasticloadbalancing.NewDescribeLoadBalancersPaginator(c.elb, &elasticloadbalancing.DescribeLoadBalancersInput{})
	for cpg.HasMorePages() {
		page, err := cpg.NextPage(ctx)
		if err != nil {
			return nil, errorf("listing classic load balancers: %w", err)
		}
		for _, lb := range page.LoadBalancerDescriptions {
			classic = append(classic, awsString(lb.LoadBalancerName))
		}
	}
	for _, batch := range chunks(classic, 20) {
		tags, err := c.elb.DescribeTags(ctx, &elasticloadbalancing.DescribeTagsInput{LoadBalancerNames: batch})
		if err != nil {
			return nil, errorf("reading classic load balancer tags: %w", err)
		}
		for _, d := range tags.TagDescriptions {
			t := map[string]string{}
			for _, tg := range d.Tags {
				t[awsString(tg.Key)] = awsString(tg.Value)
			}
			if hasClusterTag(t, q) {
				out = append(out, found{Kind: ResourceKindLoadBalancer, ID: awsString(d.LoadBalancerName), Name: awsString(d.LoadBalancerName), Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findTargetGroups(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	var arns []string
	names := map[string]string{}
	pg := elasticloadbalancingv2.NewDescribeTargetGroupsPaginator(c.elbv2, &elasticloadbalancingv2.DescribeTargetGroupsInput{})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, errorf("listing target groups: %w", err)
		}
		for _, tg := range page.TargetGroups {
			arns = append(arns, awsString(tg.TargetGroupArn))
			names[awsString(tg.TargetGroupArn)] = awsString(tg.TargetGroupName)
		}
	}
	for _, batch := range chunks(arns, 20) {
		tags, err := c.elbv2.DescribeTags(ctx, &elasticloadbalancingv2.DescribeTagsInput{ResourceArns: batch})
		if err != nil {
			return nil, errorf("reading target group tags: %w", err)
		}
		for _, d := range tags.TagDescriptions {
			t := map[string]string{}
			for _, tg := range d.Tags {
				t[awsString(tg.Key)] = awsString(tg.Value)
			}
			if hasClusterTag(t, q) {
				out = append(out, found{Kind: ResourceKindTargetGroup, ID: awsString(d.ResourceArn), Name: names[awsString(d.ResourceArn)], Tags: t})
			}
		}
	}
	return out, nil
}

// iamNameMatches limits the IAM scan to names that mention the cluster: IAM's
// list calls return no tags, so every role would otherwise need a tag call.
// Account-wide roles and instance profiles (CAPA's shared
// control-plane.cluster-api-provider-aws.sigs.k8s.io) neither mention the
// cluster nor carry its tags, and are never candidates.
func iamNameMatches(name, path, cluster string) bool {
	if strings.HasPrefix(path, "/aws-service-role/") {
		return false
	}
	return strings.Contains(strings.ToLower(name), strings.ToLower(cluster))
}

func (c *sdkCloud) findInstanceProfiles(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	pg := iam.NewListInstanceProfilesPaginator(c.iam, &iam.ListInstanceProfilesInput{})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, errorf("listing IAM instance profiles: %w", err)
		}
		for _, ip := range page.InstanceProfiles {
			name := awsString(ip.InstanceProfileName)
			if !iamNameMatches(name, awsString(ip.Path), q.Cluster) {
				continue
			}
			t := map[string]string{}
			tpg := iam.NewListInstanceProfileTagsPaginator(c.iam, &iam.ListInstanceProfileTagsInput{InstanceProfileName: ptr(name)})
			for tpg.HasMorePages() {
				tp, err := tpg.NextPage(ctx)
				if err != nil {
					return nil, errorf("reading IAM instance profile %s tags: %w", name, err)
				}
				for _, tg := range tp.Tags {
					t[awsString(tg.Key)] = awsString(tg.Value)
				}
			}
			if hasClusterTag(t, q) {
				out = append(out, found{Kind: ResourceKindInstanceProf, ID: name, Name: name, Tags: t})
			}
		}
	}
	return out, nil
}

func (c *sdkCloud) findRoles(ctx context.Context, q findQuery) ([]found, error) {
	var out []found
	pg := iam.NewListRolesPaginator(c.iam, &iam.ListRolesInput{})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, errorf("listing IAM roles: %w", err)
		}
		for _, r := range page.Roles {
			name := awsString(r.RoleName)
			if !iamNameMatches(name, awsString(r.Path), q.Cluster) {
				continue
			}
			t := map[string]string{}
			tpg := iam.NewListRoleTagsPaginator(c.iam, &iam.ListRoleTagsInput{RoleName: ptr(name)})
			for tpg.HasMorePages() {
				tp, err := tpg.NextPage(ctx)
				if err != nil {
					return nil, errorf("reading IAM role %s tags: %w", name, err)
				}
				for _, tg := range tp.Tags {
					t[awsString(tg.Key)] = awsString(tg.Value)
				}
			}
			if hasClusterTag(t, q) {
				out = append(out, found{Kind: ResourceKindIAMRole, ID: name, Name: name, Tags: t})
			}
		}
	}
	return out, nil
}

// findBuckets considers the named ignition bucket (Locus s3.bucket) and every
// bucket in the region named with the cluster as a prefix, and reads their
// tags. An untagged bucket is returned with no tags so the report says why it
// is kept.
func (c *sdkCloud) findBuckets(ctx context.Context, q findQuery) ([]found, error) {
	names := map[string]bool{}
	var order []string
	add := func(n string) {
		if n != "" && !names[n] {
			names[n] = true
			order = append(order, n)
		}
	}
	add(q.Locus[LocusS3Bucket])
	pg := s3.NewListBucketsPaginator(c.s3, &s3.ListBucketsInput{Prefix: ptr(q.Cluster), BucketRegion: ptr(c.region)})
	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, errorf("listing S3 buckets: %w", err)
		}
		for _, b := range page.Buckets {
			add(awsString(b.Name))
		}
	}
	var out []found
	for _, n := range order {
		tags := map[string]string{}
		got, err := c.s3.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: ptr(n)})
		switch {
		case err == nil:
			for _, tg := range got.TagSet {
				tags[awsString(tg.Key)] = awsString(tg.Value)
			}
		case isNotFound(err) || errCode(err) == "NoSuchTagSet":
			if errCode(err) == "NoSuchBucket" {
				continue // named by Locus but gone
			}
		default:
			return nil, errorf("reading S3 bucket %s tags: %w", n, err)
		}
		out = append(out, found{Kind: ResourceKindIgnitionBucket, ID: n, Name: n, Tags: tags})
	}
	return out, nil
}

// ReleaseReferences implements cleanupCloud.
func (c *sdkCloud) ReleaseReferences(ctx context.Context, ids []string) error {
	for _, batch := range chunks(ids, 100) {
		out, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: batch})
		if err != nil {
			return err
		}
		for _, g := range out.SecurityGroups {
			if len(g.IpPermissions) > 0 {
				_, err := c.ec2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: g.GroupId, IpPermissions: g.IpPermissions})
				if err != nil && !isNotFound(err) {
					return err
				}
			}
			if len(g.IpPermissionsEgress) > 0 {
				_, err := c.ec2.RevokeSecurityGroupEgress(ctx, &ec2.RevokeSecurityGroupEgressInput{GroupId: g.GroupId, IpPermissions: g.IpPermissionsEgress})
				if err != nil && !isNotFound(err) {
					return err
				}
			}
		}
	}
	return nil
}

// until polls fn every c.poll until it reports done, c.maxWait passes, or ctx
// ends. Timing out is not an error: the delete was issued and Present will
// report what is left.
func (c *sdkCloud) until(ctx context.Context, fn func() (bool, error)) error {
	deadline := time.Now().Add(c.maxWait)
	for {
		done, err := fn()
		if err != nil || done {
			return err
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.poll):
		}
	}
}

// Remove implements cleanupCloud.
func (c *sdkCloud) Remove(ctx context.Context, cand cleanup.Candidate) error {
	id := cand.ID
	switch cand.Kind {
	case ResourceKindInstance:
		if _, err := c.ec2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{id}}); err != nil {
			return err
		}
		return c.until(ctx, func() (bool, error) {
			ok, err := c.Present(ctx, cand)
			return !ok, ignoreNotFound(err)
		})
	case ResourceKindLoadBalancer:
		if strings.HasPrefix(id, "arn:") {
			_, err := c.elbv2.DeleteLoadBalancer(ctx, &elasticloadbalancingv2.DeleteLoadBalancerInput{LoadBalancerArn: ptr(id)})
			if err != nil {
				return err
			}
			return c.until(ctx, func() (bool, error) {
				ok, err := c.Present(ctx, cand)
				return !ok, ignoreNotFound(err)
			})
		}
		_, err := c.elb.DeleteLoadBalancer(ctx, &elasticloadbalancing.DeleteLoadBalancerInput{LoadBalancerName: ptr(id)})
		return err
	case ResourceKindTargetGroup:
		_, err := c.elbv2.DeleteTargetGroup(ctx, &elasticloadbalancingv2.DeleteTargetGroupInput{TargetGroupArn: ptr(id)})
		return err
	case ResourceKindNATGateway:
		if _, err := c.ec2.DeleteNatGateway(ctx, &ec2.DeleteNatGatewayInput{NatGatewayId: ptr(id)}); err != nil {
			return err
		}
		return c.until(ctx, func() (bool, error) {
			ok, err := c.Present(ctx, cand)
			return !ok, ignoreNotFound(err)
		})
	case ResourceKindEIP:
		out, err := c.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{id}})
		if err != nil {
			return err
		}
		for _, a := range out.Addresses {
			if a.AssociationId != nil {
				if _, err := c.ec2.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{AssociationId: a.AssociationId}); err != nil && !isNotFound(err) {
					return err
				}
			}
		}
		_, err = c.ec2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: ptr(id)})
		return err
	case ResourceKindNetworkIface:
		out, err := c.ec2.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{NetworkInterfaceIds: []string{id}})
		if err != nil {
			return err
		}
		for _, n := range out.NetworkInterfaces {
			if n.Attachment != nil && n.Attachment.AttachmentId != nil && n.Status == ec2types.NetworkInterfaceStatusInUse {
				if _, err := c.ec2.DetachNetworkInterface(ctx, &ec2.DetachNetworkInterfaceInput{AttachmentId: n.Attachment.AttachmentId, Force: ptr(true)}); err != nil && !isNotFound(err) {
					return err
				}
				if err := c.until(ctx, func() (bool, error) {
					o, err := c.ec2.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{NetworkInterfaceIds: []string{id}})
					if err != nil {
						return false, ignoreNotFound(err)
					}
					return len(o.NetworkInterfaces) == 0 || o.NetworkInterfaces[0].Status == ec2types.NetworkInterfaceStatusAvailable, nil
				}); err != nil {
					return err
				}
			}
		}
		_, err = c.ec2.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: ptr(id)})
		return err
	case ResourceKindSecurityGroup:
		_, err := c.ec2.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: ptr(id)})
		return err
	case ResourceKindSubnet:
		_, err := c.ec2.DeleteSubnet(ctx, &ec2.DeleteSubnetInput{SubnetId: ptr(id)})
		return err
	case ResourceKindRouteTable:
		out, err := c.ec2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{id}})
		if err != nil {
			return err
		}
		for _, rt := range out.RouteTables {
			for _, a := range rt.Associations {
				if awssdk.ToBool(a.Main) || a.RouteTableAssociationId == nil {
					continue
				}
				if _, err := c.ec2.DisassociateRouteTable(ctx, &ec2.DisassociateRouteTableInput{AssociationId: a.RouteTableAssociationId}); err != nil && !isNotFound(err) {
					return err
				}
			}
		}
		_, err = c.ec2.DeleteRouteTable(ctx, &ec2.DeleteRouteTableInput{RouteTableId: ptr(id)})
		return err
	case ResourceKindInternetGW:
		out, err := c.ec2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{id}})
		if err != nil {
			return err
		}
		for _, g := range out.InternetGateways {
			for _, a := range g.Attachments {
				if a.VpcId == nil {
					continue
				}
				if _, err := c.ec2.DetachInternetGateway(ctx, &ec2.DetachInternetGatewayInput{InternetGatewayId: ptr(id), VpcId: a.VpcId}); err != nil && !isNotFound(err) && errCode(err) != "Gateway.NotAttached" {
					return err
				}
			}
		}
		_, err = c.ec2.DeleteInternetGateway(ctx, &ec2.DeleteInternetGatewayInput{InternetGatewayId: ptr(id)})
		return err
	case ResourceKindVPC:
		_, err := c.ec2.DeleteVpc(ctx, &ec2.DeleteVpcInput{VpcId: ptr(id)})
		return err
	case ResourceKindInstanceProf:
		got, err := c.iam.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: ptr(id)})
		if err != nil {
			return err
		}
		for _, r := range got.InstanceProfile.Roles {
			if _, err := c.iam.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: ptr(id), RoleName: r.RoleName}); err != nil && !isNotFound(err) {
				return err
			}
		}
		_, err = c.iam.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: ptr(id)})
		return err
	case ResourceKindIAMRole:
		return c.removeRole(ctx, id)
	case ResourceKindIgnitionBucket:
		return c.removeBucket(ctx, id)
	}
	return fmt.Errorf("aws provider: unknown resource kind %q", cand.Kind)
}

func ignoreNotFound(err error) error {
	if err != nil && isNotFound(err) {
		return nil
	}
	return err
}

// removeRole detaches and deletes everything hanging off a role, then the
// role.
func (c *sdkCloud) removeRole(ctx context.Context, name string) error {
	att := iam.NewListAttachedRolePoliciesPaginator(c.iam, &iam.ListAttachedRolePoliciesInput{RoleName: ptr(name)})
	for att.HasMorePages() {
		page, err := att.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, p := range page.AttachedPolicies {
			if _, err := c.iam.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: ptr(name), PolicyArn: p.PolicyArn}); err != nil && !isNotFound(err) {
				return err
			}
		}
	}
	inl := iam.NewListRolePoliciesPaginator(c.iam, &iam.ListRolePoliciesInput{RoleName: ptr(name)})
	for inl.HasMorePages() {
		page, err := inl.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, p := range page.PolicyNames {
			if _, err := c.iam.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: ptr(name), PolicyName: ptr(p)}); err != nil && !isNotFound(err) {
				return err
			}
		}
	}
	ips := iam.NewListInstanceProfilesForRolePaginator(c.iam, &iam.ListInstanceProfilesForRoleInput{RoleName: ptr(name)})
	for ips.HasMorePages() {
		page, err := ips.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, ip := range page.InstanceProfiles {
			if _, err := c.iam.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: ip.InstanceProfileName, RoleName: ptr(name)}); err != nil && !isNotFound(err) {
				return err
			}
		}
	}
	_, err := c.iam.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: ptr(name)})
	return err
}

// removeBucket empties the bucket (every object version and delete marker)
// and deletes it.
func (c *sdkCloud) removeBucket(ctx context.Context, name string) error {
	var keyMarker, versionMarker *string
	for {
		out, err := c.s3.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: ptr(name), KeyMarker: keyMarker, VersionIdMarker: versionMarker})
		if err != nil {
			return err
		}
		var ids []s3types.ObjectIdentifier
		for _, v := range out.Versions {
			ids = append(ids, s3types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		for _, m := range out.DeleteMarkers {
			ids = append(ids, s3types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
		}
		for _, batch := range chunks(ids, 1000) {
			if _, err := c.s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: ptr(name), Delete: &s3types.Delete{Objects: batch, Quiet: ptr(true)}}); err != nil {
				return err
			}
		}
		if !awssdk.ToBool(out.IsTruncated) {
			break
		}
		keyMarker, versionMarker = out.NextKeyMarker, out.NextVersionIdMarker
	}
	_, err := c.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: ptr(name)})
	return err
}

// Present implements cleanupCloud. A not-found error from AWS means absent.
func (c *sdkCloud) Present(ctx context.Context, cand cleanup.Candidate) (bool, error) {
	id := cand.ID
	switch cand.Kind {
	case ResourceKindInstance:
		out, err := c.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		for _, r := range out.Reservations {
			for _, in := range r.Instances {
				if in.State == nil || in.State.Name != ec2types.InstanceStateNameTerminated {
					return true, nil
				}
			}
		}
		return false, nil
	case ResourceKindLoadBalancer:
		if strings.HasPrefix(id, "arn:") {
			out, err := c.elbv2.DescribeLoadBalancers(ctx, &elasticloadbalancingv2.DescribeLoadBalancersInput{LoadBalancerArns: []string{id}})
			if err != nil {
				return false, ignoreNotFound(err)
			}
			return len(out.LoadBalancers) > 0, nil
		}
		out, err := c.elb.DescribeLoadBalancers(ctx, &elasticloadbalancing.DescribeLoadBalancersInput{LoadBalancerNames: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.LoadBalancerDescriptions) > 0, nil
	case ResourceKindTargetGroup:
		out, err := c.elbv2.DescribeTargetGroups(ctx, &elasticloadbalancingv2.DescribeTargetGroupsInput{TargetGroupArns: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.TargetGroups) > 0, nil
	case ResourceKindNATGateway:
		out, err := c.ec2.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{NatGatewayIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		for _, n := range out.NatGateways {
			if n.State != ec2types.NatGatewayStateDeleted {
				return true, nil
			}
		}
		return false, nil
	case ResourceKindEIP:
		out, err := c.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.Addresses) > 0, nil
	case ResourceKindNetworkIface:
		out, err := c.ec2.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{NetworkInterfaceIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.NetworkInterfaces) > 0, nil
	case ResourceKindSecurityGroup:
		out, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.SecurityGroups) > 0, nil
	case ResourceKindSubnet:
		out, err := c.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.Subnets) > 0, nil
	case ResourceKindRouteTable:
		out, err := c.ec2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.RouteTables) > 0, nil
	case ResourceKindInternetGW:
		out, err := c.ec2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.InternetGateways) > 0, nil
	case ResourceKindVPC:
		out, err := c.ec2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{id}})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return len(out.Vpcs) > 0, nil
	case ResourceKindInstanceProf:
		_, err := c.iam.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: ptr(id)})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return true, nil
	case ResourceKindIAMRole:
		_, err := c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: ptr(id)})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return true, nil
	case ResourceKindIgnitionBucket:
		_, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: ptr(id)})
		if err != nil {
			return false, ignoreNotFound(err)
		}
		return true, nil
	}
	return false, nil
}
