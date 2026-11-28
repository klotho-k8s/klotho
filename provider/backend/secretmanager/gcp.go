package secretmanager

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	gax "github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// gcpSecretNamePattern is what GCP Secret Manager accepts for a secret ID:
// letters, digits, underscores and hyphens, up to 255 characters. Unlike the
// shared cluster-name shape it forbids ".", so a cluster name containing a dot
// is rejected by the gcp driver before any request (use "-" or "_" instead).
var gcpSecretNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// gcpAPI is the slice of the Secret Manager client the driver uses.
// *secretmanager.Client satisfies it; the per-driver test fakes it.
type gcpAPI interface {
	CreateSecret(context.Context, *secretmanagerpb.CreateSecretRequest, ...gax.CallOption) (*secretmanagerpb.Secret, error)
	AddSecretVersion(context.Context, *secretmanagerpb.AddSecretVersionRequest, ...gax.CallOption) (*secretmanagerpb.SecretVersion, error)
	AccessSecretVersion(context.Context, *secretmanagerpb.AccessSecretVersionRequest, ...gax.CallOption) (*secretmanagerpb.AccessSecretVersionResponse, error)
	DeleteSecret(context.Context, *secretmanagerpb.DeleteSecretRequest, ...gax.CallOption) error
	ListSecrets(context.Context, *secretmanagerpb.ListSecretsRequest, ...gax.CallOption) secretIterator
	Close() error
}

// secretIterator is the slice of *secretmanager.SecretIterator list uses; a
// fake returns its own in tests.
type secretIterator interface {
	Next() (*secretmanagerpb.Secret, error)
}

// gcpDriver is the GCP Secret Manager driver.
type gcpDriver struct {
	client  gcpAPI
	project string
}

// newGCPDriver builds the GCP driver for cfg. Credentials come from
// Application Default Credentials (GOOGLE_APPLICATION_CREDENTIALS, a gcloud
// login, or the host's attached service account); nothing is read from
// klotho's configuration file. The project ID is required.
func newGCPDriver(ctx context.Context, cfg Config) (driver, error) {
	if cfg.Project == "" {
		return nil, errors.New("secret-manager backend: gcp provider requires project")
	}
	c, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("secret-manager backend: build GCP client: %w", err)
	}
	return &gcpDriver{client: &gcpClient{client: c}, project: cfg.Project}, nil
}

func (g *gcpDriver) provider() string { return ProviderGCP }

func (g *gcpDriver) validateSecretName(secret string) error {
	if !gcpSecretNamePattern.MatchString(secret) {
		return fmt.Errorf("secret-manager backend: gcp secret name %q must match %s (GCP forbids '.')", secret, gcpSecretNamePattern)
	}
	return nil
}

func (g *gcpDriver) parent() string { return "projects/" + g.project }

func (g *gcpDriver) secretPath(secret string) string {
	return g.parent() + "/secrets/" + secret
}

// create makes the secret, then adds its first version. CreateSecret fails
// with AlreadyExists when the name is taken, so the claim is atomic: GCP itself
// rejects the second concurrent create of a name.
func (g *gcpDriver) create(ctx context.Context, secret string, value []byte) (bool, error) {
	_, err := g.client.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent:   g.parent(),
		SecretId: secret,
		Secret: &secretmanagerpb.Secret{
			Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{
					Automatic: &secretmanagerpb.Replication_Automatic{},
				},
			},
		},
	})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return false, nil
		}
		return false, err
	}
	if err := g.addVersion(ctx, secret, value); err != nil {
		return false, err
	}
	return true, nil
}

// put adds a new version of the secret, last-writer-wins. GCP keeps prior
// versions; only the latest is read.
func (g *gcpDriver) put(ctx context.Context, secret string, value []byte) error {
	return g.addVersion(ctx, secret, value)
}

func (g *gcpDriver) addVersion(ctx context.Context, secret string, value []byte) error {
	_, err := g.client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  g.secretPath(secret),
		Payload: &secretmanagerpb.SecretPayload{Data: value},
	})
	return err
}

// get returns the latest version's value, or errSecretNotFound.
func (g *gcpDriver) get(ctx context.Context, secret string) ([]byte, error) {
	resp, err := g.client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: g.secretPath(secret) + "/versions/latest",
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, errSecretNotFound
		}
		return nil, err
	}
	if resp.Payload == nil {
		return nil, nil
	}
	return resp.Payload.Data, nil
}

// remove hard-deletes the secret and all its versions, or returns
// errSecretNotFound. GCP has no soft-delete: the name is free to reuse at once.
func (g *gcpDriver) remove(ctx context.Context, secret string) error {
	err := g.client.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{
		Name: g.secretPath(secret),
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return errSecretNotFound
		}
		return err
	}
	return nil
}

// list returns the short name of every secret in the project. The Store filters
// these to the klotho-owned ones.
func (g *gcpDriver) list(ctx context.Context) ([]string, error) {
	it := g.client.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{Parent: g.parent()})
	var names []string
	for {
		s, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		// s.Name is projects/<project>/secrets/<name>; keep the short name.
		if i := strings.LastIndex(s.Name, "/secrets/"); i >= 0 {
			names = append(names, s.Name[i+len("/secrets/"):])
		}
	}
	return names, nil
}

// Close releases the underlying client.
func (g *gcpDriver) Close() error { return g.client.Close() }

// gcpClient is the real gcpAPI, backed by a *secretmanager.Client. It adapts
// the SDK's concrete *SecretIterator to the secretIterator interface so the
// driver's list is fakeable.
type gcpClient struct {
	client *secretmanager.Client
}

func (c *gcpClient) CreateSecret(ctx context.Context, req *secretmanagerpb.CreateSecretRequest, opts ...gax.CallOption) (*secretmanagerpb.Secret, error) {
	return c.client.CreateSecret(ctx, req, opts...)
}

func (c *gcpClient) AddSecretVersion(ctx context.Context, req *secretmanagerpb.AddSecretVersionRequest, opts ...gax.CallOption) (*secretmanagerpb.SecretVersion, error) {
	return c.client.AddSecretVersion(ctx, req, opts...)
}

func (c *gcpClient) AccessSecretVersion(ctx context.Context, req *secretmanagerpb.AccessSecretVersionRequest, opts ...gax.CallOption) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	return c.client.AccessSecretVersion(ctx, req, opts...)
}

func (c *gcpClient) DeleteSecret(ctx context.Context, req *secretmanagerpb.DeleteSecretRequest, opts ...gax.CallOption) error {
	return c.client.DeleteSecret(ctx, req, opts...)
}

func (c *gcpClient) ListSecrets(ctx context.Context, req *secretmanagerpb.ListSecretsRequest, opts ...gax.CallOption) secretIterator {
	return c.client.ListSecrets(ctx, req, opts...)
}

func (c *gcpClient) Close() error { return c.client.Close() }
