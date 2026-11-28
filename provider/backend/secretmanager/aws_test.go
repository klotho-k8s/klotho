package secretmanager

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

// fakeAWS is an in-memory awsAPI with the create-only semantics of
// CreateSecret, so the aws driver is tested without dialing AWS.
type fakeAWS struct {
	secrets map[string][]byte
	// forceDeletes records the ForceDeleteWithoutRecovery flag of the last
	// DeleteSecret, so the test can assert state is deleted without a recovery
	// window.
	lastForceDelete *bool
}

func newFakeAWS() *fakeAWS { return &fakeAWS{secrets: map[string][]byte{}} }

func (f *fakeAWS) CreateSecret(_ context.Context, in *secretsmanager.CreateSecretInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.CreateSecretOutput, error) {
	name := aws.ToString(in.Name)
	if _, exists := f.secrets[name]; exists {
		return nil, &smtypes.ResourceExistsException{}
	}
	f.secrets[name] = in.SecretBinary
	return &secretsmanager.CreateSecretOutput{}, nil
}

func (f *fakeAWS) PutSecretValue(_ context.Context, in *secretsmanager.PutSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.PutSecretValueOutput, error) {
	name := aws.ToString(in.SecretId)
	if _, exists := f.secrets[name]; !exists {
		return nil, &smtypes.ResourceNotFoundException{}
	}
	f.secrets[name] = in.SecretBinary
	return &secretsmanager.PutSecretValueOutput{}, nil
}

func (f *fakeAWS) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	v, ok := f.secrets[aws.ToString(in.SecretId)]
	if !ok {
		return nil, &smtypes.ResourceNotFoundException{}
	}
	return &secretsmanager.GetSecretValueOutput{SecretBinary: v}, nil
}

func (f *fakeAWS) DeleteSecret(_ context.Context, in *secretsmanager.DeleteSecretInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.DeleteSecretOutput, error) {
	name := aws.ToString(in.SecretId)
	f.lastForceDelete = in.ForceDeleteWithoutRecovery
	if _, ok := f.secrets[name]; !ok {
		return nil, &smtypes.ResourceNotFoundException{}
	}
	delete(f.secrets, name)
	return &secretsmanager.DeleteSecretOutput{}, nil
}

func (f *fakeAWS) ListSecrets(_ context.Context, _ *secretsmanager.ListSecretsInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.ListSecretsOutput, error) {
	out := &secretsmanager.ListSecretsOutput{}
	for name := range f.secrets {
		out.SecretList = append(out.SecretList, smtypes.SecretListEntry{Name: aws.String(name)})
	}
	return out, nil
}

func TestAWSDriver(t *testing.T) {
	fake := newFakeAWS()
	d := &awsDriver{client: fake}
	ctx := context.Background()

	if d.provider() != ProviderAWS {
		t.Errorf("provider = %q", d.provider())
	}

	// create is atomic: a second create of the same name loses.
	ok, err := d.create(ctx, "klotho-state-demo", []byte("v1"))
	if err != nil || !ok {
		t.Fatalf("create = %v, %v; want true, nil", ok, err)
	}
	ok, err = d.create(ctx, "klotho-state-demo", []byte("v1b"))
	if err != nil || ok {
		t.Fatalf("second create = %v, %v; want false, nil", ok, err)
	}

	// put replaces the value; get reads it back.
	if err := d.put(ctx, "klotho-state-demo", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	got, err := d.get(ctx, "klotho-state-demo")
	if err != nil || !bytes.Equal(got, []byte("v2")) {
		t.Fatalf("get = %q, %v; want v2", got, err)
	}

	// get of a missing secret is errSecretNotFound.
	if _, err := d.get(ctx, "klotho-state-ghost"); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("get missing = %v; want errSecretNotFound", err)
	}

	// list returns the stored name.
	names, err := d.list(ctx)
	sort.Strings(names)
	if err != nil || strings.Join(names, ",") != "klotho-state-demo" {
		t.Fatalf("list = %v, %v", names, err)
	}

	// delete removes the secret with no recovery window, and is not-found the
	// second time.
	if err := d.remove(ctx, "klotho-state-demo"); err != nil {
		t.Fatal(err)
	}
	if fake.lastForceDelete == nil || !*fake.lastForceDelete {
		t.Error("DeleteSecret did not force-delete without a recovery window")
	}
	if err := d.remove(ctx, "klotho-state-demo"); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("second remove = %v; want errSecretNotFound", err)
	}
}

func TestAWSValidateSecretName(t *testing.T) {
	d := &awsDriver{}
	// A dot is allowed by AWS, so a dotted cluster name is fine here.
	if err := d.validateSecretName("klotho-state-has.dot"); err != nil {
		t.Errorf("AWS rejected a valid name: %v", err)
	}
	if err := d.validateSecretName("klotho-state-bad space"); err == nil {
		t.Error("AWS accepted a name with a space")
	}
}
