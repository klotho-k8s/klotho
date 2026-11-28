// Package secretmanager implements a backend.Store on a cloud secret manager:
// AWS Secrets Manager, GCP Secret Manager or Azure Key Vault. It is one
// backend kind, "secret-manager", with three pluggable drivers selected by the
// provider field; the outer Store is shared and only the driver differs.
//
// Each cluster's state record is one named secret, "klotho-state-<name>",
// holding opaque, already-sealed bytes produced by klotho's state codec. The
// store never sees plaintext state and does no encryption of its own: the bytes
// are age-encrypted before they reach the backend. A secret manager therefore
// adds no confidentiality klotho does not already have — its value here is
// operational: IAM-scoped access to cluster state, an audit trail of who read
// or changed it, and the cloud's own rotation and recovery machinery, not
// secrecy of the bytes.
//
// Reserve claims a name create-only: the driver's create fails when a secret of
// that name already exists, so exactly one of several concurrent callers wins.
// AWS (CreateSecret) and GCP (CreateSecret) reject a duplicate atomically;
// Azure Key Vault has no create-only secret operation, so its driver does a
// best-effort existence check before writing and is atomic only for a single
// operator (see the azure driver and the package README). Save is
// last-writer-wins: each cloud keeps the prior value as an earlier version, but
// the Store interface carries nothing to compare-and-swap against.
package secretmanager

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/pkg/state"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// Provider names selecting a driver.
const (
	ProviderAWS   = "aws"
	ProviderGCP   = "gcp"
	ProviderAzure = "azure"
)

// SecretPrefix is prepended to a cluster name to form its secret name. List
// uses it to tell klotho-owned secrets from anything else in the same account,
// project or vault.
const SecretPrefix = "klotho-state-"

var _ backend.Store = (*Store)(nil)

// namePattern is the cluster-name shape every klotho backend accepts. The
// per-driver validateSecretName may be stricter on the full secret name, since
// GCP and Azure forbid characters this pattern allows (see each driver).
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// errSecretNotFound is the sentinel a driver returns when a secret is absent.
// The Store maps it to backend.ErrNotFound; it never escapes the package.
var errSecretNotFound = errors.New("secret not found")

// driver is the cloud-specific half of the backend: put/get/list/delete of a
// named secret of opaque bytes. Each cloud SDK has one implementation, and
// tests fake it so no unit test dials a cloud.
type driver interface {
	// provider returns the driver's provider name (ProviderAWS and friends).
	provider() string
	// validateSecretName rejects a secret name the cloud would not accept, so
	// an invalid name fails before any request is sent.
	validateSecretName(secret string) error
	// create stores value under a new secret named secret. It returns false,
	// without error, when a secret of that name already exists.
	create(ctx context.Context, secret string, value []byte) (bool, error)
	// put stores a new value (a new version) of secret, last-writer-wins.
	put(ctx context.Context, secret string, value []byte) error
	// get returns the current value of secret, or errSecretNotFound.
	get(ctx context.Context, secret string) ([]byte, error)
	// remove deletes secret, or returns errSecretNotFound when it is absent.
	remove(ctx context.Context, secret string) error
	// list returns the names of every secret the driver can see. The Store
	// filters these to the klotho-owned ones.
	list(ctx context.Context) ([]string, error)
	// Close releases the underlying SDK client.
	Close() error
}

// Sealer turns a state into an opaque record. The store uses it only to write
// reservation records, so it never handles keys itself.
type Sealer interface {
	Seal(*cluster.State) ([]byte, error)
}

// Config is the store's settings. Provider is required; the other fields are
// read per provider. No field is a credential: each driver resolves the
// cloud's standard credential chain from the environment.
type Config struct {
	// Provider selects the driver: "aws", "gcp" or "azure".
	Provider string
	// Region is the AWS region for the aws driver. Empty uses the default AWS
	// credential chain's region (AWS_REGION, shared config).
	Region string
	// Project is the GCP project ID for the gcp driver. Required for gcp.
	Project string
	// VaultURL is the Azure Key Vault URL for the azure driver, e.g.
	// https://my-vault.vault.azure.net/. Required for azure.
	VaultURL string
}

// Option adjusts how New builds the store.
type Option func(*options)

type options struct {
	driver driver
}

// withDriver makes the store use d instead of a real cloud driver. Tests use
// it; New still validates the configuration.
func withDriver(d driver) Option {
	return func(o *options) { o.driver = d }
}

// Store is a backend.Store on a cloud secret manager.
type Store struct {
	driver driver
	sealer Sealer
}

// New builds a store for cfg, sealing reservation records with sealer. It
// creates the selected driver's SDK client (resolving credentials lazily on
// first use) but does not touch the network.
func New(ctx context.Context, cfg Config, sealer Sealer, opts ...Option) (*Store, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if sealer == nil {
		return nil, errors.New("secret-manager backend: sealer is required")
	}

	d := o.driver
	if d == nil {
		var err error
		if d, err = newDriver(ctx, cfg); err != nil {
			return nil, err
		}
	}
	return &Store{driver: d, sealer: sealer}, nil
}

// newDriver builds the real driver for cfg's provider.
func newDriver(ctx context.Context, cfg Config) (driver, error) {
	switch cfg.Provider {
	case ProviderAWS:
		return newAWSDriver(ctx, cfg)
	case ProviderGCP:
		return newGCPDriver(ctx, cfg)
	case ProviderAzure:
		return newAzureDriver(ctx, cfg)
	case "":
		return nil, errors.New("secret-manager backend: provider is required (aws, gcp or azure)")
	default:
		return nil, fmt.Errorf("secret-manager backend: provider %q is not one of %s, %s, %s", cfg.Provider, ProviderAWS, ProviderGCP, ProviderAzure)
	}
}

// Name returns "secret-manager".
func (s *Store) Name() string { return "secret-manager" }

// Provider returns the configured driver's provider name.
func (s *Store) Provider() string { return s.driver.provider() }

// Reserve claims name by creating its secret create-only. The driver's create
// rejects the write when a secret of that name already exists, so Reserve
// returns false without error in that case.
func (s *Store) Reserve(ctx context.Context, name string) (bool, error) {
	secret, err := s.secretName(name)
	if err != nil {
		return false, err
	}
	res := state.NewReservation()
	res.Spec.Name = name
	record, err := s.sealer.Seal(res)
	if err != nil {
		return false, fmt.Errorf("secret-manager backend: seal reservation for %s: %w", name, err)
	}
	created, err := s.driver.create(ctx, secret, record)
	if err != nil {
		return false, fmt.Errorf("secret-manager backend: reserve %s: %w", name, err)
	}
	return created, nil
}

// Load returns the record for name, or backend.ErrNotFound.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	secret, err := s.secretName(name)
	if err != nil {
		return nil, err
	}
	b, err := s.driver.get(ctx, secret)
	if err != nil {
		if errors.Is(err, errSecretNotFound) {
			return nil, fmt.Errorf("secret-manager backend: %s: %w", name, backend.ErrNotFound)
		}
		return nil, fmt.Errorf("secret-manager backend: load %s: %w", name, err)
	}
	return b, nil
}

// Save writes the record for name, replacing any reservation or previous
// record. It is last-writer-wins; the cloud keeps the prior record as an
// earlier secret version.
func (s *Store) Save(ctx context.Context, name string, record []byte) error {
	secret, err := s.secretName(name)
	if err != nil {
		return err
	}
	if err := s.driver.put(ctx, secret, record); err != nil {
		return fmt.Errorf("secret-manager backend: save %s: %w", name, err)
	}
	return nil
}

// Delete removes the record for name, or returns backend.ErrNotFound. Each
// driver honours its cloud's delete semantics (AWS deletes without a recovery
// window, GCP hard-deletes, Azure soft-deletes); see the drivers and README.
func (s *Store) Delete(ctx context.Context, name string) error {
	secret, err := s.secretName(name)
	if err != nil {
		return err
	}
	if err := s.driver.remove(ctx, secret); err != nil {
		if errors.Is(err, errSecretNotFound) {
			return fmt.Errorf("secret-manager backend: %s: %w", name, backend.ErrNotFound)
		}
		return fmt.Errorf("secret-manager backend: delete %s: %w", name, err)
	}
	return nil
}

// List returns the names of every klotho-owned cluster, sorted. Secrets whose
// name is not SecretPrefix+<valid-name> are ignored, so a secret a person
// created by hand in the same account is never mistaken for a cluster.
func (s *Store) List(ctx context.Context) ([]string, error) {
	secrets, err := s.driver.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("secret-manager backend: list: %w", err)
	}
	var names []string
	for _, secret := range secrets {
		name, ok := strings.CutPrefix(secret, SecretPrefix)
		if !ok || ValidateName(name) != nil {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Close releases the underlying SDK client.
func (s *Store) Close() error { return s.driver.Close() }

// ValidateName reports whether name is usable as a cluster name: it must match
// ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$, the same shape the file, proxmox, s3 and
// gcs backends accept. A given driver may reject the resulting secret name as
// further restricted by its cloud (see validateSecretName).
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("secret-manager backend: invalid cluster name %q: must match %s", name, namePattern)
	}
	return nil
}

// secretName is the secret holding the named cluster's record. It validates the
// cluster name against the shared shape and the full secret name against the
// driver's cloud-specific rules, so a name the cloud would reject fails before
// any request.
func (s *Store) secretName(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	secret := SecretPrefix + name
	if err := s.driver.validateSecretName(secret); err != nil {
		return "", err
	}
	return secret, nil
}
