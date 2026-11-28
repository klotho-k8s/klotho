package secretmanager

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	gax "github.com/googleapis/gax-go/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeGCP is an in-memory gcpAPI with CreateSecret's AlreadyExists semantics,
// so the gcp driver is tested without dialing GCP. Secret bodies are keyed by
// their short name; the metadata object exists once a secret is created, and
// the version data once a version is added.
type fakeGCP struct {
	project  string
	created  map[string]bool
	versions map[string][]byte
}

func newFakeGCP() *fakeGCP {
	return &fakeGCP{project: "proj", created: map[string]bool{}, versions: map[string][]byte{}}
}

// shortName strips projects/<p>/secrets/ and any trailing /versions/... .
func shortName(path string) string {
	s := path
	if i := strings.Index(s, "/secrets/"); i >= 0 {
		s = s[i+len("/secrets/"):]
	}
	if i := strings.Index(s, "/versions/"); i >= 0 {
		s = s[:i]
	}
	return s
}

func (f *fakeGCP) CreateSecret(_ context.Context, req *secretmanagerpb.CreateSecretRequest, _ ...gax.CallOption) (*secretmanagerpb.Secret, error) {
	if f.created[req.SecretId] {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	f.created[req.SecretId] = true
	return &secretmanagerpb.Secret{Name: "projects/" + f.project + "/secrets/" + req.SecretId}, nil
}

func (f *fakeGCP) AddSecretVersion(_ context.Context, req *secretmanagerpb.AddSecretVersionRequest, _ ...gax.CallOption) (*secretmanagerpb.SecretVersion, error) {
	name := shortName(req.Parent)
	if !f.created[name] {
		return nil, status.Error(codes.NotFound, "no secret")
	}
	f.versions[name] = req.Payload.Data
	return &secretmanagerpb.SecretVersion{}, nil
}

func (f *fakeGCP) AccessSecretVersion(_ context.Context, req *secretmanagerpb.AccessSecretVersionRequest, _ ...gax.CallOption) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	name := shortName(req.Name)
	v, ok := f.versions[name]
	if !ok {
		return nil, status.Error(codes.NotFound, "no version")
	}
	return &secretmanagerpb.AccessSecretVersionResponse{Payload: &secretmanagerpb.SecretPayload{Data: v}}, nil
}

func (f *fakeGCP) DeleteSecret(_ context.Context, req *secretmanagerpb.DeleteSecretRequest, _ ...gax.CallOption) error {
	name := shortName(req.Name)
	if !f.created[name] {
		return status.Error(codes.NotFound, "no secret")
	}
	delete(f.created, name)
	delete(f.versions, name)
	return nil
}

func (f *fakeGCP) ListSecrets(_ context.Context, _ *secretmanagerpb.ListSecretsRequest, _ ...gax.CallOption) secretIterator {
	var secrets []*secretmanagerpb.Secret
	for name := range f.created {
		secrets = append(secrets, &secretmanagerpb.Secret{Name: "projects/" + f.project + "/secrets/" + name})
	}
	return &fakeSecretIterator{secrets: secrets}
}

func (f *fakeGCP) Close() error { return nil }

type fakeSecretIterator struct {
	secrets []*secretmanagerpb.Secret
	i       int
}

func (it *fakeSecretIterator) Next() (*secretmanagerpb.Secret, error) {
	if it.i >= len(it.secrets) {
		return nil, iterator.Done
	}
	s := it.secrets[it.i]
	it.i++
	return s, nil
}

func TestGCPDriver(t *testing.T) {
	fake := newFakeGCP()
	d := &gcpDriver{client: fake, project: "proj"}
	ctx := context.Background()

	if d.provider() != ProviderGCP {
		t.Errorf("provider = %q", d.provider())
	}

	// create makes the secret and its first version atomically; a second create
	// loses.
	ok, err := d.create(ctx, "klotho-state-demo", []byte("v1"))
	if err != nil || !ok {
		t.Fatalf("create = %v, %v; want true, nil", ok, err)
	}
	ok, err = d.create(ctx, "klotho-state-demo", []byte("v1b"))
	if err != nil || ok {
		t.Fatalf("second create = %v, %v; want false, nil", ok, err)
	}
	got, err := d.get(ctx, "klotho-state-demo")
	if err != nil || !bytes.Equal(got, []byte("v1")) {
		t.Fatalf("get = %q, %v; want v1", got, err)
	}

	// put adds a new version (last-writer-wins).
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

	// list returns the short name.
	names, err := d.list(ctx)
	sort.Strings(names)
	if err != nil || strings.Join(names, ",") != "klotho-state-demo" {
		t.Fatalf("list = %v, %v", names, err)
	}

	// delete is a hard delete, and not-found the second time.
	if err := d.remove(ctx, "klotho-state-demo"); err != nil {
		t.Fatal(err)
	}
	if err := d.remove(ctx, "klotho-state-demo"); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("second remove = %v; want errSecretNotFound", err)
	}
}

func TestGCPValidateSecretName(t *testing.T) {
	d := &gcpDriver{}
	if err := d.validateSecretName("klotho-state-demo-1"); err != nil {
		t.Errorf("GCP rejected a valid name: %v", err)
	}
	// GCP forbids a dot.
	if err := d.validateSecretName("klotho-state-has.dot"); err == nil {
		t.Error("GCP accepted a name with a dot")
	}
}
