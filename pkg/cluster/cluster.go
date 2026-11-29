// Package cluster holds the types shared by the command layer, the providers,
// and the state backend: what a cluster is asked to be, what was built for it,
// and what is remembered about it afterwards.
package cluster

import (
	"time"

	"github.com/klotho-k8s/klotho/provider/cleanup"
)

// Spec is the user's request for a cluster, resolved from flags, config, and
// provider discovery before any provider is called.
type Spec struct {
	Name         string `json:"name"`
	Namespace    string `json:"namespace,omitempty"`
	Provider     string `json:"provider"`
	ControlPlane string `json:"controlPlane"`
	Flavor       string `json:"flavor,omitempty"`
	// Variables are template substitutions, keyed by the template's own names.
	Variables map[string]string `json:"variables,omitempty"`
}

// Endpoint is where the API server will be reachable once the first node is up.
// Providers may allocate it or merely validate one the user supplied.
type Endpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// Node is the bootstrap machine a provider launched, as the provider identifies it.
type Node struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Addresses []string `json:"addresses,omitempty"`
}

// Resource is one thing a provider created or found, recorded so delete can
// remove it even when it cannot be found by tag.
type Resource struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// State is everything persisted about a cluster. It must contain enough to
// delete the cluster and to mint credentials for it, and nothing that is
// itself a usable credential.
type State struct {
	Spec     Spec     `json:"spec"`
	Endpoint Endpoint `json:"endpoint"`
	// ClientEndpoint, when set, is the host-reachable address klotho dials for
	// its own API calls (delete) instead of Endpoint, for clusters whose
	// controlPlaneEndpoint is not routable from the host (see
	// infrastructure.Prepared.ClientEndpoint). Zero means dial Endpoint.
	ClientEndpoint Endpoint   `json:"clientEndpoint,omitempty"`
	Bootstrap      *Node      `json:"bootstrap,omitempty"`
	Resources      []Resource `json:"resources,omitempty"`
	// CA is the PEM-encoded cluster CA certificate and key used to mint
	// short-lived client certificates on demand.
	CA        KeyPair   `json:"ca"`
	CreatedAt time.Time `json:"createdAt"`
	// Reserved marks a record that only claims the name; provisioning never
	// completed, or had not started, when it was written.
	Reserved bool `json:"reserved,omitempty"`
	// Cleanup is the teardown record: everything the finisher (`klotho
	// cleanup`) needs to reclaim the cluster's resources from outside it. It is
	// written at create time and the record is not removed until the finisher
	// confirms zero residue.
	Cleanup *cleanup.Payload `json:"cleanup,omitempty"`
	// Teardown is set once a delete has begun. A record that outlives a delete
	// with Phase TeardownUnreclaimed flags resources still to be reclaimed.
	Teardown *Teardown `json:"teardown,omitempty"`
}

// Teardown phases.
const (
	// TeardownDeleting: a delete was issued; the finisher has not yet confirmed
	// zero residue.
	TeardownDeleting = "deleting"
	// TeardownUnreclaimed: the finisher ran and owned resources remain.
	TeardownUnreclaimed = "unreclaimed"
)

// Teardown is the progress of a delete, kept in the state record until the
// finisher confirms zero residue.
type Teardown struct {
	Phase string `json:"phase"`
	// Unreclaimed lists owned resources still present after the last finisher
	// run (Phase TeardownUnreclaimed).
	Unreclaimed []cleanup.Resource `json:"unreclaimed,omitempty"`
	// Message is the last finisher failure, if any.
	Message   string    `json:"message,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// KeyPair is a PEM-encoded certificate and private key.
type KeyPair struct {
	Cert []byte `json:"cert,omitempty"`
	Key  []byte `json:"key,omitempty"`
}
