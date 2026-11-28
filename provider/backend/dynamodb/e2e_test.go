package dynamodb

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsddb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// The end-to-end test drives the real DynamoDB client against a running
// DynamoDB Local instance. It runs only when KLOTHO_E2E_DYNAMODB=1, so a plain
// "go test ./..." needs no network and no container:
//
//	KLOTHO_E2E_DYNAMODB=1 go test ./provider/backend/dynamodb/ -run E2E -v
//
// Start DynamoDB Local yourself first (this test launches nothing and touches
// no container runtime), for example:
//
//	podman run --rm -p 8000:8000 amazon/dynamodb-local
//
// KLOTHO_E2E_DYNAMODB_ENDPOINT overrides the endpoint (default
// http://localhost:8000). DynamoDB Local ignores credentials and region, but
// the SDK requires both, so the test sets dummy static credentials.
const (
	e2eGate        = "KLOTHO_E2E_DYNAMODB"
	e2eEndpointEnv = "KLOTHO_E2E_DYNAMODB_ENDPOINT"
	e2eEndpoint    = "http://localhost:8000"
	e2eTable       = "klotho-e2e-state"
)

// e2eSealer seals a reservation to deterministic opaque bytes.
type e2eSealer struct{}

func (e2eSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

func TestE2E(t *testing.T) {
	if os.Getenv(e2eGate) != "1" {
		t.Skipf("set %s=1 to run the DynamoDB Local end-to-end test", e2eGate)
	}
	endpoint := os.Getenv(e2eEndpointEnv)
	if endpoint == "" {
		endpoint = e2eEndpoint
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := Config{
		Endpoint:        endpoint,
		Region:          DefaultRegion,
		Table:           e2eTable,
		AccessKeyID:     "dummy",
		SecretAccessKey: "dummy",
	}

	// Create the table the store expects; DynamoDB Local starts empty.
	admin, err := newClient(ctx, cfg)
	if err != nil {
		t.Fatalf("admin client: %v", err)
	}
	ddb := admin.(*awsddb.Client)
	_, err = ddb.CreateTable(ctx, &awsddb.CreateTableInput{
		TableName: aws.String(e2eTable),
		AttributeDefinitions: []ddbtypes.AttributeDefinition{
			{AttributeName: aws.String(AttrName), AttributeType: ddbtypes.ScalarAttributeTypeS},
		},
		KeySchema: []ddbtypes.KeySchemaElement{
			{AttributeName: aws.String(AttrName), KeyType: ddbtypes.KeyTypeHash},
		},
		BillingMode: ddbtypes.BillingModePayPerRequest,
	})
	if err != nil {
		// A rerun against a persistent instance may find it already there.
		t.Logf("create table (continuing): %v", err)
	}

	s, err := New(ctx, cfg, e2eSealer{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	name := "e2e-demo"
	// Clean any leftover from a previous run so Reserve starts fresh.
	_ = s.Delete(ctx, name)

	ok, err := s.Reserve(ctx, name)
	if err != nil || !ok {
		t.Fatalf("Reserve = %v, %v; want true, nil", ok, err)
	}
	// A second Reserve loses on the attribute_not_exists condition.
	if ok, err := s.Reserve(ctx, name); err != nil || ok {
		t.Fatalf("second Reserve = %v, %v; want false, nil", ok, err)
	}

	record := []byte("AGE-ENCRYPTED-OPAQUE\x00\x01\x02")
	if err := s.Save(ctx, name, record); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(ctx, name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !bytes.Equal(got, record) {
		t.Fatalf("Load = %q, want %q", got, record)
	}

	// Compare-and-swap: Save reset the version to 1, so a CAS against 1 wins and
	// a repeat against the stale version loses.
	_, version, err := s.LoadVersion(ctx, name)
	if err != nil {
		t.Fatalf("LoadVersion: %v", err)
	}
	if ok, err := s.SaveCAS(ctx, name, []byte("v-next"), version); err != nil || !ok {
		t.Fatalf("SaveCAS = %v, %v; want true, nil", ok, err)
	}
	if ok, err := s.SaveCAS(ctx, name, []byte("stale"), version); err != nil || ok {
		t.Fatalf("stale SaveCAS = %v, %v; want false, nil", ok, err)
	}

	names, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, n := range names {
		if n == name {
			found = true
		}
	}
	if !found {
		t.Fatalf("List = %v, want it to contain %q", names, name)
	}

	if err := s.Delete(ctx, name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := s.Delete(ctx, name); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second Delete = %v; want ErrNotFound", err)
	}
	if _, err := s.Load(ctx, name); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Load after Delete = %v; want ErrNotFound", err)
	}
}
