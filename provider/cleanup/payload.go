// Package cleanup is klotho's teardown finisher: the one code path that
// reclaims what klotho created for a cluster after the cluster itself is gone.
//
// A self-managed cluster's Cluster API controllers run on the cluster, so they
// can tear down workers and control-plane machines in order but die with the
// last control-plane node. Whatever is cluster-scoped (and, on a cloud, the
// VPC, load balancer, security groups and NAT) is stranded. The finisher runs
// from OUTSIDE the cluster, after it is gone, and reclaims exactly what klotho
// owns. It is host-agnostic: `klotho cleanup` runs identically on the
// operator's machine, from `klotho delete --watch`, in a sidecar, or in a
// Lambda. Only identity/credentials and the way "the cluster is gone" is
// detected vary per host; both are carried by a Payload.
//
// # Three-gate deletion rule (fail-safe, default = keep)
//
// A resource is deleted only if ALL of the following hold:
//
//  1. it carries klotho's ownership tag (Payload.Tag, klotho.io/cluster=<name>);
//  2. the provider confirms it is natively owned (its own owned-tag; for CAPD,
//     a container created by klotho/Cluster API for this cluster);
//  3. it is not in Payload.Denylist (user-supplied "bring your own" resource
//     IDs that klotho must never delete).
//
// Anything ambiguous is kept. The worst case is a leaked owned resource, never
// a deleted user resource. The finisher prints what it will delete and what it
// will keep before it destroys anything.
package cleanup

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// OwnerTagKey is the klotho ownership tag key. A cluster's tag is
// "klotho.io/cluster=<name>". Providers whose native tag mechanism cannot hold
// that exact key (CAPD uses its cluster label) normalize the observed tag to
// it when they enumerate, see Candidate.Tags.
const OwnerTagKey = "klotho.io/cluster"

// PayloadVersion is the current Payload schema version.
const PayloadVersion = 1

// Payload carries everything the finisher needs to reclaim a cluster's
// resources with no access to the original machine or the (gone) cluster. It
// holds no secrets: identity/credentials come from the host the finisher runs
// on. It is persisted in the cluster's state record at create time and can be
// exported with `klotho cleanup --export-payload` and consumed with
// `klotho cleanup --from-payload <file>` (JSON).
type Payload struct {
	// Version is the schema version (PayloadVersion).
	Version int `json:"version"`
	// Cluster is the cluster name.
	Cluster string `json:"cluster"`
	// Provider is the infrastructure provider id ("docker", "proxmox", ...).
	Provider string `json:"provider"`
	// Tag is the ownership tag, "klotho.io/cluster=<Cluster>". Gate 1.
	Tag string `json:"tag"`
	// Region is the region/zone/datacenter/project the resources live in, when
	// the provider has one. Empty when not applicable.
	Region string `json:"region,omitempty"`
	// Locus holds further provider-specific scoping needed to find the
	// resources (e.g. docker: "network"; proxmox: "node", "pool"; aws: "vpc").
	Locus map[string]string `json:"locus,omitempty"`
	// Denylist lists user-supplied (bring-your-own) resource IDs or names that
	// must NEVER be deleted, whatever else says they are owned. Gate 3. Matched
	// against Candidate.ID and Candidate.Name of any kind.
	Denylist []string `json:"denylist,omitempty"`
	// Plan is an optional dependency-ordered list of the resources klotho
	// recorded creating, first-to-delete first. It is a hint that lets a
	// provider find resources that cannot be found by tag alone; it never
	// bypasses the gates.
	Plan []Resource `json:"plan,omitempty"`
	// Watch tells a host how to know the cluster is gone.
	Watch WatchHint `json:"watch"`
}

// Resource is one resource in a Payload plan or a Result.
type Resource struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

func (r Resource) String() string {
	if r.Name != "" && r.Name != r.ID {
		return r.Kind + " " + r.ID + " (" + r.Name + ")"
	}
	return r.Kind + " " + r.ID
}

// WatchHint kinds.
const (
	// WatchTCP: the cluster is gone when a TCP connection to Address fails.
	WatchTCP = "tcp"
	// WatchNone: no detection; the host that invokes the finisher asserts the
	// cluster is gone (for example a delete that already saw it die).
	WatchNone = "none"
)

// WatchHint is how a host learns the cluster is gone.
type WatchHint struct {
	// Kind is WatchTCP or WatchNone.
	Kind string `json:"kind"`
	// Address is "host:port" to dial for WatchTCP: the host-reachable API
	// endpoint.
	Address string `json:"address,omitempty"`
	// Grace is how long the endpoint must stay continuously unreachable before
	// it counts as gone, as a Go duration ("30s"). Empty means DefaultGrace.
	Grace string `json:"grace,omitempty"`
}

// DefaultGrace is the continuous-unreachability window used when
// WatchHint.Grace is empty.
const DefaultGrace = 30 * time.Second

// GraceDuration returns the grace window.
func (w WatchHint) GraceDuration() time.Duration {
	if d, err := time.ParseDuration(w.Grace); err == nil && d >= 0 {
		return d
	}
	return DefaultGrace
}

// TagFor returns the ownership tag for a cluster, "klotho.io/cluster=<name>".
func TagFor(cluster string) string { return OwnerTagKey + "=" + cluster }

// TagParts splits Payload.Tag into key and value.
func (p Payload) TagParts() (key, value string) {
	k, v, _ := strings.Cut(p.Tag, "=")
	return k, v
}

// Validate reports a malformed payload.
func (p Payload) Validate() error {
	switch {
	case p.Cluster == "":
		return fmt.Errorf("cleanup payload: cluster is required")
	case p.Provider == "":
		return fmt.Errorf("cleanup payload: provider is required")
	case p.Tag != TagFor(p.Cluster):
		return fmt.Errorf("cleanup payload: tag %q must be %q", p.Tag, TagFor(p.Cluster))
	case p.Version > PayloadVersion:
		return fmt.Errorf("cleanup payload: version %d is newer than this klotho understands (%d)", p.Version, PayloadVersion)
	}
	switch p.Watch.Kind {
	case WatchTCP:
		if p.Watch.Address == "" {
			return fmt.Errorf("cleanup payload: watch kind %q needs an address", WatchTCP)
		}
	case WatchNone, "":
	default:
		return fmt.Errorf("cleanup payload: unknown watch kind %q", p.Watch.Kind)
	}
	return nil
}

// Denied reports whether id or name is in the BYO denylist.
func (p Payload) Denied(id, name string) bool {
	for _, d := range p.Denylist {
		if d != "" && (d == id || (name != "" && d == name)) {
			return true
		}
	}
	return false
}

// Marshal encodes the payload as indented JSON.
func (p Payload) Marshal() ([]byte, error) { return json.MarshalIndent(p, "", "  ") }

// Parse decodes and validates a JSON payload.
func Parse(b []byte) (Payload, error) {
	var p Payload
	if err := json.Unmarshal(b, &p); err != nil {
		return Payload{}, fmt.Errorf("cleanup payload: %w", err)
	}
	if p.Version == 0 {
		p.Version = PayloadVersion
	}
	return p, p.Validate()
}
