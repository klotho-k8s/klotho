package secretmanager

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azsecrets"
)

// azureSecretNamePattern is what Azure Key Vault accepts for a secret name:
// alphanumerics and hyphens only, up to 127 characters. It is the strictest of
// the three clouds: a cluster name containing "." or "_" is rejected by the
// azure driver before any request (use "-").
var azureSecretNamePattern = regexp.MustCompile(`^[0-9a-zA-Z-]{1,127}$`)

// azureAPI is the slice of the Key Vault secrets client the driver uses.
// *azsecrets.Client satisfies it; the per-driver test fakes it.
type azureAPI interface {
	SetSecret(ctx context.Context, name string, parameters azsecrets.SetSecretParameters, options *azsecrets.SetSecretOptions) (azsecrets.SetSecretResponse, error)
	GetSecret(ctx context.Context, name, version string, options *azsecrets.GetSecretOptions) (azsecrets.GetSecretResponse, error)
	DeleteSecret(ctx context.Context, name string, options *azsecrets.DeleteSecretOptions) (azsecrets.DeleteSecretResponse, error)
	NewListSecretPropertiesPager(options *azsecrets.ListSecretPropertiesOptions) azurePager
}

// azurePager is the slice of the SDK's *runtime.Pager the driver's list needs.
// The real *runtime.Pager[azsecrets.ListSecretPropertiesResponse] satisfies it;
// the per-driver test fakes it.
type azurePager interface {
	More() bool
	NextPage(ctx context.Context) (azsecrets.ListSecretPropertiesResponse, error)
}

// azureDriver is the Azure Key Vault driver.
type azureDriver struct {
	client azureAPI
}

// newAzureDriver builds the Azure driver for cfg. Credentials come from the
// DefaultAzureCredential chain (environment service principal, workload or
// managed identity, Azure CLI); nothing is read from klotho's configuration
// file. The vault URL is required.
func newAzureDriver(_ context.Context, cfg Config) (driver, error) {
	if cfg.VaultURL == "" {
		return nil, errors.New("secret-manager backend: azure provider requires vaultURL")
	}
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("secret-manager backend: azure credential: %w", err)
	}
	c, err := azsecrets.NewClient(cfg.VaultURL, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("secret-manager backend: build Key Vault client: %w", err)
	}
	return &azureDriver{client: &azureClient{client: c}}, nil
}

func (a *azureDriver) provider() string { return ProviderAzure }

func (a *azureDriver) validateSecretName(secret string) error {
	if !azureSecretNamePattern.MatchString(secret) {
		return fmt.Errorf("secret-manager backend: azure secret name %q must match %s (Key Vault forbids '.' and '_')", secret, azureSecretNamePattern)
	}
	return nil
}

// create stores value only when no enabled secret of that name exists. Key
// Vault has no create-only secret operation (SetSecret is an upsert that just
// adds a version), so the claim is a GetSecret existence check followed by
// SetSecret. This is atomic enough for a single operator but races under truly
// concurrent creation of the same name: see the package README. A soft-deleted
// secret of the same name still blocks SetSecret with a 409, which surfaces as
// an error rather than a false claim.
func (a *azureDriver) create(ctx context.Context, secret string, value []byte) (bool, error) {
	_, err := a.client.GetSecret(ctx, secret, "", nil)
	switch {
	case err == nil:
		return false, nil
	case isAzureNotFound(err):
		// Not present: fall through and claim it.
	default:
		return false, err
	}
	if err := a.put(ctx, secret, value); err != nil {
		return false, err
	}
	return true, nil
}

// put sets a new version of the secret, last-writer-wins. Key Vault secret
// values are strings, so the opaque (age-encrypted, binary) record is
// base64-encoded here and decoded on get.
func (a *azureDriver) put(ctx context.Context, secret string, value []byte) error {
	encoded := base64.StdEncoding.EncodeToString(value)
	_, err := a.client.SetSecret(ctx, secret, azsecrets.SetSecretParameters{Value: &encoded}, nil)
	return err
}

// get returns the latest version's decoded value, or errSecretNotFound.
func (a *azureDriver) get(ctx context.Context, secret string) ([]byte, error) {
	resp, err := a.client.GetSecret(ctx, secret, "", nil)
	if err != nil {
		if isAzureNotFound(err) {
			return nil, errSecretNotFound
		}
		return nil, err
	}
	if resp.Value == nil {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(*resp.Value)
	if err != nil {
		return nil, fmt.Errorf("decode key vault secret value: %w", err)
	}
	return decoded, nil
}

// remove deletes the secret, or returns errSecretNotFound. Key Vault delete is
// a soft-delete: the secret is recoverable (and, with purge protection, not
// purgeable) for the vault's retention period, during which its name cannot be
// reused. klotho does not purge, since purge needs a separate permission and
// may be blocked outright; an operator who must recreate a just-deleted cluster
// of the same name purges or recovers it themselves. See the package README.
func (a *azureDriver) remove(ctx context.Context, secret string) error {
	_, err := a.client.DeleteSecret(ctx, secret, nil)
	if err != nil {
		if isAzureNotFound(err) {
			return errSecretNotFound
		}
		return err
	}
	return nil
}

// list returns the name of every enabled secret in the vault. The Store filters
// these to the klotho-owned ones.
func (a *azureDriver) list(ctx context.Context) ([]string, error) {
	pager := a.client.NewListSecretPropertiesPager(nil)
	var names []string
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, prop := range page.Value {
			if prop != nil && prop.ID != nil {
				names = append(names, prop.ID.Name())
			}
		}
	}
	return names, nil
}

// Close releases the client. The Key Vault client needs no explicit close.
func (a *azureDriver) Close() error { return nil }

// isAzureNotFound reports whether err is a Key Vault 404.
func isAzureNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}

// azureClient is the real azureAPI, backed by an *azsecrets.Client. It adapts
// the SDK's concrete *runtime.Pager to the azurePager interface so the driver's
// list is fakeable.
type azureClient struct {
	client *azsecrets.Client
}

func (c *azureClient) SetSecret(ctx context.Context, name string, parameters azsecrets.SetSecretParameters, options *azsecrets.SetSecretOptions) (azsecrets.SetSecretResponse, error) {
	return c.client.SetSecret(ctx, name, parameters, options)
}

func (c *azureClient) GetSecret(ctx context.Context, name, version string, options *azsecrets.GetSecretOptions) (azsecrets.GetSecretResponse, error) {
	return c.client.GetSecret(ctx, name, version, options)
}

func (c *azureClient) DeleteSecret(ctx context.Context, name string, options *azsecrets.DeleteSecretOptions) (azsecrets.DeleteSecretResponse, error) {
	return c.client.DeleteSecret(ctx, name, options)
}

func (c *azureClient) NewListSecretPropertiesPager(options *azsecrets.ListSecretPropertiesOptions) azurePager {
	return c.client.NewListSecretPropertiesPager(options)
}
