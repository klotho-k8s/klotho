package secretmanager

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

// awsSecretNamePattern is what AWS Secrets Manager accepts for a secret name:
// alphanumerics and /_+=.@- up to 512 characters. A klotho secret name
// (SecretPrefix + cluster name) always fits, so this never rejects a valid
// cluster name; it exists to fail a malformed one before a request.
var awsSecretNamePattern = regexp.MustCompile(`^[A-Za-z0-9/_+=.@-]{1,512}$`)

// awsAPI is the slice of the Secrets Manager client the driver uses.
// *secretsmanager.Client satisfies it; the per-driver test fakes it.
type awsAPI interface {
	CreateSecret(context.Context, *secretsmanager.CreateSecretInput, ...func(*secretsmanager.Options)) (*secretsmanager.CreateSecretOutput, error)
	PutSecretValue(context.Context, *secretsmanager.PutSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.PutSecretValueOutput, error)
	GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
	DeleteSecret(context.Context, *secretsmanager.DeleteSecretInput, ...func(*secretsmanager.Options)) (*secretsmanager.DeleteSecretOutput, error)
	ListSecrets(context.Context, *secretsmanager.ListSecretsInput, ...func(*secretsmanager.Options)) (*secretsmanager.ListSecretsOutput, error)
}

// awsDriver is the AWS Secrets Manager driver.
type awsDriver struct {
	client awsAPI
}

// newAWSDriver builds the AWS driver for cfg. Credentials come from the
// standard AWS credential chain (environment, shared config, instance role);
// nothing is read from klotho's configuration file. The region comes from
// cfg.Region, else the chain's own region (AWS_REGION, shared config).
func newAWSDriver(ctx context.Context, cfg Config) (driver, error) {
	var loadOpts []func(*awsconfig.LoadOptions) error
	if cfg.Region != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(cfg.Region))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("secret-manager backend: load AWS configuration: %w", err)
	}
	return &awsDriver{client: secretsmanager.NewFromConfig(awsCfg)}, nil
}

func (a *awsDriver) provider() string { return ProviderAWS }

func (a *awsDriver) validateSecretName(secret string) error {
	if !awsSecretNamePattern.MatchString(secret) {
		return fmt.Errorf("secret-manager backend: aws secret name %q must match %s", secret, awsSecretNamePattern)
	}
	return nil
}

// create stores value under a new secret with CreateSecret, which fails with
// ResourceExistsException when the name is taken. The record is opaque bytes,
// so it goes in SecretBinary, never SecretString. The claim is atomic: AWS
// itself rejects the second concurrent CreateSecret of a name.
func (a *awsDriver) create(ctx context.Context, secret string, value []byte) (bool, error) {
	_, err := a.client.CreateSecret(ctx, &secretsmanager.CreateSecretInput{
		Name:         aws.String(secret),
		SecretBinary: value,
	})
	if err != nil {
		var exists *smtypes.ResourceExistsException
		if errors.As(err, &exists) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// put writes a new version of the secret's value, last-writer-wins. AWS keeps
// the prior version labelled AWSPREVIOUS.
func (a *awsDriver) put(ctx context.Context, secret string, value []byte) error {
	_, err := a.client.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{
		SecretId:     aws.String(secret),
		SecretBinary: value,
	})
	return err
}

// get returns the current value of the secret, or errSecretNotFound.
func (a *awsDriver) get(ctx context.Context, secret string) ([]byte, error) {
	out, err := a.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{
		SecretId: aws.String(secret),
	})
	if err != nil {
		if isAWSNotFound(err) {
			return nil, errSecretNotFound
		}
		return nil, err
	}
	// klotho always writes SecretBinary, but tolerate SecretString in case a
	// value was set by other means.
	if out.SecretBinary != nil {
		return out.SecretBinary, nil
	}
	if out.SecretString != nil {
		return []byte(*out.SecretString), nil
	}
	return nil, nil
}

// remove deletes the secret with no recovery window. State is reproducible
// bookkeeping, not a credential, so the default 7-to-30-day recovery window is
// only a hazard: it would block a later CreateSecret of the same name while the
// deleted secret lingers. ForceDeleteWithoutRecovery makes Delete final so a
// cluster of the same name can be created again at once.
func (a *awsDriver) remove(ctx context.Context, secret string) error {
	_, err := a.client.DeleteSecret(ctx, &secretsmanager.DeleteSecretInput{
		SecretId:                   aws.String(secret),
		ForceDeleteWithoutRecovery: aws.Bool(true),
	})
	if err != nil {
		if isAWSNotFound(err) {
			return errSecretNotFound
		}
		return err
	}
	return nil
}

// list returns the name of every secret in the account/region. The Store
// filters these to the klotho-owned ones.
func (a *awsDriver) list(ctx context.Context) ([]string, error) {
	var names []string
	paginator := secretsmanager.NewListSecretsPaginator(a.client, &secretsmanager.ListSecretsInput{})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, entry := range page.SecretList {
			if entry.Name != nil {
				names = append(names, *entry.Name)
			}
		}
	}
	return names, nil
}

// Close releases the client. The AWS SDK client needs no explicit close.
func (a *awsDriver) Close() error { return nil }

// isAWSNotFound reports whether err is a Secrets Manager "no such secret".
func isAWSNotFound(err error) bool {
	var nf *smtypes.ResourceNotFoundException
	return errors.As(err, &nf)
}
