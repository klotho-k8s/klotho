// Package dynamodb implements a backend.Store on Amazon DynamoDB. Each
// cluster's state record is one item in a configured table, keyed by the
// cluster name.
//
// The store holds opaque, already-sealed bytes produced by the caller's state
// codec. It never sees plaintext state and does no encryption of its own.
//
// Reserve is atomic: it writes the item with a PutItem carrying the condition
// attribute_not_exists(name), the Terraform-lock pattern, so DynamoDB itself
// rejects the write when an item already exists for the name and exactly one of
// several concurrent callers wins. Save is last-writer-wins. An optional
// compare-and-swap is available through SaveCAS and LoadVersion, which match a
// version attribute the item carries, for callers that want optimistic locking
// without a read-then-write race.
package dynamodb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awsddb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/pkg/state"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// Constants shaping the item layout and the client.
const (
	// DefaultRegion is used when no region is configured. DynamoDB always
	// requires a region; a DynamoDB Local endpoint ignores its value.
	DefaultRegion = "us-east-1"
	// AttrName is the partition-key attribute: the cluster name (a string).
	AttrName = "name"
	// AttrRecord is the attribute holding the opaque, already-sealed record
	// bytes (binary).
	AttrRecord = "record"
	// AttrVersion is the optimistic-lock version attribute (a number). Reserve
	// writes 1; SaveCAS matches it and writes the next value.
	AttrVersion = "version"

	// condNotExists claims a name only when no item for it exists.
	condNotExists = "attribute_not_exists(#name)"
	// condExists requires the item to be present, so a Delete of an absent name
	// is reported rather than silently succeeding.
	condExists = "attribute_exists(#name)"
	// condVersion is the compare-and-swap condition: the stored version must
	// equal the caller's expectation.
	condVersion = "#version = :want"
)

var _ backend.Store = (*Store)(nil)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// api is the slice of the DynamoDB client the store uses. *awsddb.Client
// satisfies it; tests fake it so no test dials AWS.
type api interface {
	PutItem(context.Context, *awsddb.PutItemInput, ...func(*awsddb.Options)) (*awsddb.PutItemOutput, error)
	GetItem(context.Context, *awsddb.GetItemInput, ...func(*awsddb.Options)) (*awsddb.GetItemOutput, error)
	DeleteItem(context.Context, *awsddb.DeleteItemInput, ...func(*awsddb.Options)) (*awsddb.DeleteItemOutput, error)
	Scan(context.Context, *awsddb.ScanInput, ...func(*awsddb.Options)) (*awsddb.ScanOutput, error)
}

// Sealer turns a state into an opaque record. The store uses it only to write
// reservation records, so it never handles keys itself.
type Sealer interface {
	Seal(*cluster.State) ([]byte, error)
}

// Config is the store's settings. Table is required; everything else has a
// default.
type Config struct {
	// Endpoint overrides the DynamoDB endpoint, e.g. http://localhost:8000 for
	// DynamoDB Local. Empty means real AWS DynamoDB.
	Endpoint string
	// Region is the AWS region; see DefaultRegion.
	Region string
	// Table must already exist, with partition key "name" (string). klotho does
	// not create it.
	Table string
	// AccessKeyID and SecretAccessKey are static credentials. Both or neither
	// must be set; neither selects the default AWS credential chain
	// (environment, shared config, instance role).
	AccessKeyID     string
	SecretAccessKey string
}

// Option adjusts how New builds the store.
type Option func(*options)

type options struct {
	client api
}

// withAPI makes the store use client instead of a real DynamoDB client. Tests
// use it; New still validates the configuration.
func withAPI(client api) Option {
	return func(o *options) { o.client = client }
}

// Store is a backend.Store on a DynamoDB table.
type Store struct {
	client api
	sealer Sealer
	table  string
}

// New builds a store for cfg, sealing reservation records with sealer. It does
// not touch the network: the table is not checked and credentials are resolved
// on first use.
func New(ctx context.Context, cfg Config, sealer Sealer, opts ...Option) (*Store, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if cfg.Table == "" {
		return nil, errors.New("dynamodb backend: table is required")
	}
	if sealer == nil {
		return nil, errors.New("dynamodb backend: sealer is required")
	}
	if (cfg.AccessKeyID == "") != (cfg.SecretAccessKey == "") {
		return nil, errors.New("dynamodb backend: access key ID and secret access key must be set together")
	}
	if cfg.Endpoint != "" {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("dynamodb backend: endpoint %q must be an http(s) URL", cfg.Endpoint)
		}
	}

	client := o.client
	if client == nil {
		var err error
		if client, err = newClient(ctx, cfg); err != nil {
			return nil, err
		}
	}
	return &Store{client: client, sealer: sealer, table: cfg.Table}, nil
}

// newClient builds a real DynamoDB client for cfg, reusing the s3 backend's
// credential conventions: static credentials when a key pair is given,
// otherwise the default AWS credential chain.
func newClient(ctx context.Context, cfg Config) (api, error) {
	region := cfg.Region
	if region == "" {
		region = DefaultRegion
	}
	var awsCfg aws.Config
	if cfg.AccessKeyID != "" {
		awsCfg = aws.Config{
			Region:      region,
			Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		}
	} else {
		var err error
		awsCfg, err = awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		if err != nil {
			return nil, fmt.Errorf("dynamodb backend: load AWS configuration: %w", err)
		}
	}
	return awsddb.NewFromConfig(awsCfg, func(do *awsddb.Options) {
		if cfg.Endpoint != "" {
			do.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	}), nil
}

// Name returns "dynamodb".
func (s *Store) Name() string { return "dynamodb" }

// Table returns the table holding the records.
func (s *Store) Table() string { return s.table }

// Reserve claims name with a conditional PutItem (attribute_not_exists) of a
// sealed reservation record at version 1. DynamoDB rejects the write when the
// item already exists, so Reserve returns false without error in that case.
func (s *Store) Reserve(ctx context.Context, name string) (bool, error) {
	if err := ValidateName(name); err != nil {
		return false, err
	}
	res := state.NewReservation()
	res.Spec.Name = name
	record, err := s.sealer.Seal(res)
	if err != nil {
		return false, fmt.Errorf("dynamodb backend: seal reservation for %s: %w", name, err)
	}
	_, err = s.client.PutItem(ctx, &awsddb.PutItemInput{
		TableName:                aws.String(s.table),
		Item:                     item(name, record, 1),
		ConditionExpression:      aws.String(condNotExists),
		ExpressionAttributeNames: map[string]string{"#name": AttrName},
	})
	if err != nil {
		if isConditionFailed(err) {
			return false, nil
		}
		return false, fmt.Errorf("dynamodb backend: reserve %s: %w", name, err)
	}
	return true, nil
}

// Load returns the record for name, or backend.ErrNotFound.
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	record, _, err := s.load(ctx, name)
	return record, err
}

// LoadVersion returns the record for name together with its optimistic-lock
// version, for a later SaveCAS. It returns backend.ErrNotFound when absent.
func (s *Store) LoadVersion(ctx context.Context, name string) ([]byte, int64, error) {
	return s.load(ctx, name)
}

func (s *Store) load(ctx context.Context, name string) ([]byte, int64, error) {
	if err := ValidateName(name); err != nil {
		return nil, 0, err
	}
	out, err := s.client.GetItem(ctx, &awsddb.GetItemInput{
		TableName:      aws.String(s.table),
		Key:            key(name),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("dynamodb backend: load %s: %w", name, err)
	}
	if len(out.Item) == 0 {
		return nil, 0, fmt.Errorf("dynamodb backend: %s: %w", name, backend.ErrNotFound)
	}
	record, ok := out.Item[AttrRecord].(*ddbtypes.AttributeValueMemberB)
	if !ok {
		return nil, 0, fmt.Errorf("dynamodb backend: load %s: item has no %s attribute", name, AttrRecord)
	}
	return record.Value, versionOf(out.Item), nil
}

// Save writes the record for name, replacing any reservation or previous
// record. It is last-writer-wins: it resets the version attribute to 1. Use
// SaveCAS for optimistic locking.
func (s *Store) Save(ctx context.Context, name string, record []byte) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if _, err := s.client.PutItem(ctx, &awsddb.PutItemInput{
		TableName: aws.String(s.table),
		Item:      item(name, record, 1),
	}); err != nil {
		return fmt.Errorf("dynamodb backend: save %s: %w", name, err)
	}
	return nil
}

// SaveCAS writes the record for name only when the item's stored version equals
// want, writing want+1 as the new version. It returns false, without error, on
// a version mismatch (another writer won), the DynamoDB compare-and-swap. The
// expected version comes from a prior LoadVersion.
func (s *Store) SaveCAS(ctx context.Context, name string, record []byte, want int64) (bool, error) {
	if err := ValidateName(name); err != nil {
		return false, err
	}
	_, err := s.client.PutItem(ctx, &awsddb.PutItemInput{
		TableName:                aws.String(s.table),
		Item:                     item(name, record, want+1),
		ConditionExpression:      aws.String(condVersion),
		ExpressionAttributeNames: map[string]string{"#version": AttrVersion},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
			":want": &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(want, 10)},
		},
	})
	if err != nil {
		if isConditionFailed(err) {
			return false, nil
		}
		return false, fmt.Errorf("dynamodb backend: save %s: %w", name, err)
	}
	return true, nil
}

// Delete removes the record for name, or returns backend.ErrNotFound. DynamoDB's
// DeleteItem is itself idempotent, so Delete guards it with an attribute_exists
// condition to keep the not-found contract of the other backends in one request.
func (s *Store) Delete(ctx context.Context, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if _, err := s.client.DeleteItem(ctx, &awsddb.DeleteItemInput{
		TableName:                aws.String(s.table),
		Key:                      key(name),
		ConditionExpression:      aws.String(condExists),
		ExpressionAttributeNames: map[string]string{"#name": AttrName},
	}); err != nil {
		if isConditionFailed(err) {
			return fmt.Errorf("dynamodb backend: %s: %w", name, backend.ErrNotFound)
		}
		return fmt.Errorf("dynamodb backend: delete %s: %w", name, err)
	}
	return nil
}

// List returns the names of every record in the table, sorted. The scan reads
// only the name attribute, and items whose name is not a valid cluster name are
// ignored, so a row written by hand is never mistaken for a cluster.
func (s *Store) List(ctx context.Context) ([]string, error) {
	var names []string
	pages := awsddb.NewScanPaginator(s.client, &awsddb.ScanInput{
		TableName:                aws.String(s.table),
		ProjectionExpression:     aws.String("#name"),
		ExpressionAttributeNames: map[string]string{"#name": AttrName},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("dynamodb backend: list: %w", err)
		}
		for _, it := range page.Items {
			n, ok := it[AttrName].(*ddbtypes.AttributeValueMemberS)
			if !ok || ValidateName(n.Value) != nil {
				continue
			}
			names = append(names, n.Value)
		}
	}
	sort.Strings(names)
	return names, nil
}

// ValidateName reports whether name is usable as a cluster name: it must match
// ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$, the same shape the file, proxmox, s3 and
// gcs backends accept.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("dynamodb backend: invalid cluster name %q: must match %s", name, namePattern)
	}
	return nil
}

// key is the primary key of the named cluster's item.
func key(name string) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{
		AttrName: &ddbtypes.AttributeValueMemberS{Value: name},
	}
}

// item is the full item for a cluster: its name, its opaque record and the
// optimistic-lock version.
func item(name string, record []byte, version int64) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{
		AttrName:    &ddbtypes.AttributeValueMemberS{Value: name},
		AttrRecord:  &ddbtypes.AttributeValueMemberB{Value: record},
		AttrVersion: &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(version, 10)},
	}
}

// versionOf reads the version number from an item, or 0 when it is absent or
// unparseable.
func versionOf(it map[string]ddbtypes.AttributeValue) int64 {
	v, ok := it[AttrVersion].(*ddbtypes.AttributeValueMemberN)
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(v.Value, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// isConditionFailed reports whether err is a DynamoDB conditional-write
// rejection, which is how DynamoDB says a condition such as
// attribute_not_exists or a version match did not hold.
func isConditionFailed(err error) bool {
	var ccf *ddbtypes.ConditionalCheckFailedException
	return errors.As(err, &ccf)
}
