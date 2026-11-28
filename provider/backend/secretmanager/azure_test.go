package secretmanager

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azsecrets"
)

// fakeAzure is an in-memory azureAPI. Key Vault's SetSecret is an upsert, so
// the fake has no create-only operation of its own: the driver's create builds
// atomicity-for-one-operator on top of GetSecret, which this exercises.
type fakeAzure struct {
	vault   string
	secrets map[string]string // name -> stored (base64) value
	deleted int
}

func newFakeAzure() *fakeAzure {
	return &fakeAzure{vault: "https://v.vault.azure.net", secrets: map[string]string{}}
}

func notFoundErr() error {
	return &azcore.ResponseError{StatusCode: http.StatusNotFound}
}

func (f *fakeAzure) SetSecret(_ context.Context, name string, parameters azsecrets.SetSecretParameters, _ *azsecrets.SetSecretOptions) (azsecrets.SetSecretResponse, error) {
	if parameters.Value != nil {
		f.secrets[name] = *parameters.Value
	}
	return azsecrets.SetSecretResponse{}, nil
}

func (f *fakeAzure) GetSecret(_ context.Context, name, _ string, _ *azsecrets.GetSecretOptions) (azsecrets.GetSecretResponse, error) {
	v, ok := f.secrets[name]
	if !ok {
		return azsecrets.GetSecretResponse{}, notFoundErr()
	}
	val := v
	return azsecrets.GetSecretResponse{Secret: azsecrets.Secret{Value: &val}}, nil
}

func (f *fakeAzure) DeleteSecret(_ context.Context, name string, _ *azsecrets.DeleteSecretOptions) (azsecrets.DeleteSecretResponse, error) {
	f.deleted++
	if _, ok := f.secrets[name]; !ok {
		return azsecrets.DeleteSecretResponse{}, notFoundErr()
	}
	delete(f.secrets, name)
	return azsecrets.DeleteSecretResponse{}, nil
}

func (f *fakeAzure) NewListSecretPropertiesPager(_ *azsecrets.ListSecretPropertiesOptions) azurePager {
	var props []*azsecrets.SecretProperties
	for name := range f.secrets {
		id := azsecrets.ID(f.vault + "/secrets/" + name + "/v1")
		props = append(props, &azsecrets.SecretProperties{ID: &id})
	}
	return &fakeAzurePager{props: props}
}

type fakeAzurePager struct {
	props []*azsecrets.SecretProperties
	done  bool
}

func (p *fakeAzurePager) More() bool { return !p.done }

func (p *fakeAzurePager) NextPage(context.Context) (azsecrets.ListSecretPropertiesResponse, error) {
	p.done = true
	return azsecrets.ListSecretPropertiesResponse{
		SecretPropertiesListResult: azsecrets.SecretPropertiesListResult{Value: p.props},
	}, nil
}

func TestAzureDriver(t *testing.T) {
	fake := newFakeAzure()
	d := &azureDriver{client: fake}
	ctx := context.Background()

	if d.provider() != ProviderAzure {
		t.Errorf("provider = %q", d.provider())
	}

	// create claims the name; a second create of the same name loses (the
	// GetSecret existence check sees it present).
	ok, err := d.create(ctx, "klotho-state-demo", []byte("v1\x00\x01"))
	if err != nil || !ok {
		t.Fatalf("create = %v, %v; want true, nil", ok, err)
	}
	ok, err = d.create(ctx, "klotho-state-demo", []byte("v1b"))
	if err != nil || ok {
		t.Fatalf("second create = %v, %v; want false, nil", ok, err)
	}

	// Binary round-trips through the base64 the driver stores for Key Vault.
	got, err := d.get(ctx, "klotho-state-demo")
	if err != nil || !bytes.Equal(got, []byte("v1\x00\x01")) {
		t.Fatalf("get = %q, %v; want binary v1", got, err)
	}

	// put replaces the value (last-writer-wins).
	if err := d.put(ctx, "klotho-state-demo", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	got, _ = d.get(ctx, "klotho-state-demo")
	if !bytes.Equal(got, []byte("v2")) {
		t.Errorf("get after put = %q; want v2", got)
	}

	// get of a missing secret is errSecretNotFound.
	if _, err := d.get(ctx, "klotho-state-ghost"); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("get missing = %v; want errSecretNotFound", err)
	}

	// list returns the secret's short name parsed from its ID.
	names, err := d.list(ctx)
	sort.Strings(names)
	if err != nil || strings.Join(names, ",") != "klotho-state-demo" {
		t.Fatalf("list = %v, %v", names, err)
	}

	// delete removes it, and is not-found the second time.
	if err := d.remove(ctx, "klotho-state-demo"); err != nil {
		t.Fatal(err)
	}
	if err := d.remove(ctx, "klotho-state-demo"); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("second remove = %v; want errSecretNotFound", err)
	}
}

func TestAzureValidateSecretName(t *testing.T) {
	d := &azureDriver{}
	if err := d.validateSecretName("klotho-state-demo-1"); err != nil {
		t.Errorf("Azure rejected a valid name: %v", err)
	}
	// Key Vault forbids a dot and an underscore.
	for _, bad := range []string{"klotho-state-has.dot", "klotho-state-has_underscore"} {
		if err := d.validateSecretName(bad); err == nil {
			t.Errorf("Azure accepted %q", bad)
		}
	}
}
