package state

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/waldman/anchor/config"
)

// Store records apply events.
type Store interface {
	Write(ctx context.Context, r Record) error
}

// Record holds the result of a single apply event.
type Record struct {
	Hostname      string
	Node          string
	SHA           string
	Status        string // "success" / "failed" / "skipped"
	ApplyTime     time.Time
	DurationS     int
	DaemonVersion string
	Error         string
	Trigger       string      // "sha_change" / "reconcile"; empty for "skipped"
	ChangedCount  *int        // nil for "skipped" or when the recap could not be read
	Networking    *Networking // nil when collection failed or found nothing
	PublicKey     string      // base64 X25519 public key (specs/12_host_key.md)
}

// Networking is the host's published IPv4 networking (specs/10_networking.md):
// three maps keyed by interface name, plus "default" for the interface of the
// IPv4 default route. The three maps always have the same keys.
type Networking struct {
	IP      map[string]string `json:"ip"`      // "10.0.1.15"
	Prefix  map[string]int    `json:"prefix"`  // 24
	Network map[string]string `json:"network"` // "10.0.1.0/24"
}

// compositeStore writes to both local file and DynamoDB, treating both as best-effort.
type compositeStore struct {
	local  Store
	dynamo Store
}

func NewCompositeStore(awscfg aws.Config, cfg *config.Config, workingDir string) Store {
	return &compositeStore{
		local:  newLocalStore(workingDir),
		dynamo: newDynamoStore(awscfg, cfg),
	}
}

func (s *compositeStore) Write(ctx context.Context, r Record) error {
	if err := s.local.Write(ctx, r); err != nil {
		slog.Error("local state write failed", "error", err)
	}
	if err := s.dynamo.Write(ctx, r); err != nil {
		slog.Error("dynamodb state write failed", "error", err)
	}
	return nil
}

// localStore writes state.json.
type localStore struct {
	dir string
}

func newLocalStore(dir string) Store {
	return &localStore{dir: dir}
}

type jsonRecord struct {
	Hostname      string      `json:"hostname"`
	Node          string      `json:"node"`
	SHA           string      `json:"sha"`
	Status        string      `json:"status"`
	ApplyTime     string      `json:"apply_time"`
	DurationS     int         `json:"duration_s"`
	DaemonVersion string      `json:"daemon_version"`
	Error         string      `json:"error"`
	Trigger       string      `json:"trigger,omitempty"`
	ChangedCount  *int        `json:"changed_count,omitempty"`
	Networking    *Networking `json:"networking,omitempty"`
	PublicKey     string      `json:"public_key,omitempty"`
}

func (s *localStore) Write(_ context.Context, r Record) error {
	data, err := json.MarshalIndent(jsonRecord{
		Hostname:      r.Hostname,
		Node:          r.Node,
		SHA:           r.SHA,
		Status:        r.Status,
		ApplyTime:     r.ApplyTime.UTC().Format(time.RFC3339),
		DurationS:     r.DurationS,
		DaemonVersion: r.DaemonVersion,
		Error:         r.Error,
		Trigger:       r.Trigger,
		ChangedCount:  r.ChangedCount,
		Networking:    r.Networking,
		PublicKey:     r.PublicKey,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "state.json"), data, 0644); err != nil {
		return fmt.Errorf("write state.json: %w", err)
	}
	return nil
}

// dynamoStore writes to DynamoDB.
type dynamoStore struct {
	client  *dynamodb.Client
	table   string
	ttlDays int
}

func newDynamoStore(awscfg aws.Config, cfg *config.Config) Store {
	return &dynamoStore{
		client:  dynamodb.NewFromConfig(awscfg),
		table:   cfg.State.DynamoDBTable,
		ttlDays: cfg.State.TTLDays,
	}
}

func (s *dynamoStore) Write(ctx context.Context, r Record) error {
	_, err := s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table),
		Item:      dynamoItem(r, s.ttlDays),
	})
	if err != nil {
		return fmt.Errorf("dynamodb put item: %w", err)
	}
	return nil
}

// dynamoItem builds the DynamoDB item for r. trigger, changed_count,
// networking and public_key are written only when set (see specs/06_state.md).
func dynamoItem(r Record, ttlDays int) map[string]types.AttributeValue {
	ttl := r.ApplyTime.Add(time.Duration(ttlDays) * 24 * time.Hour).Unix()
	item := map[string]types.AttributeValue{
		"hostname":       &types.AttributeValueMemberS{Value: r.Hostname},
		"node":           &types.AttributeValueMemberS{Value: r.Node},
		"sha":            &types.AttributeValueMemberS{Value: r.SHA},
		"status":         &types.AttributeValueMemberS{Value: r.Status},
		"apply_time":     &types.AttributeValueMemberS{Value: r.ApplyTime.UTC().Format(time.RFC3339)},
		"duration_s":     &types.AttributeValueMemberN{Value: fmt.Sprintf("%d", r.DurationS)},
		"daemon_version": &types.AttributeValueMemberS{Value: r.DaemonVersion},
		"error":          &types.AttributeValueMemberS{Value: r.Error},
		"ttl":            &types.AttributeValueMemberN{Value: fmt.Sprintf("%d", ttl)},
	}
	if r.Trigger != "" {
		item["trigger"] = &types.AttributeValueMemberS{Value: r.Trigger}
	}
	if r.ChangedCount != nil {
		item["changed_count"] = &types.AttributeValueMemberN{Value: fmt.Sprintf("%d", *r.ChangedCount)}
	}
	if r.Networking != nil {
		item["networking"] = networkingItem(r.Networking)
	}
	if r.PublicKey != "" {
		item["public_key"] = &types.AttributeValueMemberS{Value: r.PublicKey}
	}
	return item
}

func networkingItem(n *Networking) types.AttributeValue {
	ip := map[string]types.AttributeValue{}
	for k, v := range n.IP {
		ip[k] = &types.AttributeValueMemberS{Value: v}
	}
	prefix := map[string]types.AttributeValue{}
	for k, v := range n.Prefix {
		prefix[k] = &types.AttributeValueMemberN{Value: fmt.Sprintf("%d", v)}
	}
	network := map[string]types.AttributeValue{}
	for k, v := range n.Network {
		network[k] = &types.AttributeValueMemberS{Value: v}
	}
	return &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{
		"ip":      &types.AttributeValueMemberM{Value: ip},
		"prefix":  &types.AttributeValueMemberM{Value: prefix},
		"network": &types.AttributeValueMemberM{Value: network},
	}}
}
