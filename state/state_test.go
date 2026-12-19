package state

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestLocalStore_Write(t *testing.T) {
	dir := t.TempDir()
	store := newLocalStore(dir)

	applyTime := time.Date(2026, 8, 10, 14, 23, 1, 0, time.UTC)
	r := Record{
		Hostname:      "web-01.example.com",
		Node:          "home/production/acme_webserver",
		SHA:           "abc1234def5678",
		Status:        "success",
		ApplyTime:     applyTime,
		DurationS:     47,
		DaemonVersion: "0.1.0",
		Error:         "",
	}

	if err := store.Write(context.Background(), r); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}

	var got jsonRecord
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}

	if got.Hostname != r.Hostname {
		t.Errorf("hostname = %q, want %q", got.Hostname, r.Hostname)
	}
	if got.Node != r.Node {
		t.Errorf("node = %q, want %q", got.Node, r.Node)
	}
	if got.SHA != r.SHA {
		t.Errorf("sha = %q, want %q", got.SHA, r.SHA)
	}
	if got.Status != r.Status {
		t.Errorf("status = %q, want %q", got.Status, r.Status)
	}
	if got.ApplyTime != "2026-08-10T14:23:01Z" {
		t.Errorf("apply_time = %q, want %q", got.ApplyTime, "2026-08-10T14:23:01Z")
	}
	if got.DurationS != r.DurationS {
		t.Errorf("duration_s = %d, want %d", got.DurationS, r.DurationS)
	}
	if got.DaemonVersion != r.DaemonVersion {
		t.Errorf("daemon_version = %q, want %q", got.DaemonVersion, r.DaemonVersion)
	}
}

func TestLocalStore_Write_Overwrites(t *testing.T) {
	dir := t.TempDir()
	store := newLocalStore(dir)
	ctx := context.Background()

	r1 := Record{Hostname: "web-01", SHA: "aaa", Status: "success", ApplyTime: time.Now()}
	r2 := Record{Hostname: "web-01", SHA: "bbb", Status: "failed", ApplyTime: time.Now(), Error: "boom"}

	if err := store.Write(ctx, r1); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, r2); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	var got jsonRecord
	json.Unmarshal(data, &got)

	if got.SHA != "bbb" {
		t.Errorf("sha = %q, want bbb (second write should overwrite)", got.SHA)
	}
	if got.Error != "boom" {
		t.Errorf("error = %q, want boom", got.Error)
	}
}

func TestLocalStore_Write_BadDir(t *testing.T) {
	store := newLocalStore("/does/not/exist")
	err := store.Write(context.Background(), Record{ApplyTime: time.Now()})
	if err == nil {
		t.Fatal("expected error writing to nonexistent dir, got nil")
	}
}

func TestLocalStore_WritesTriggerAndChangedCount(t *testing.T) {
	dir := t.TempDir()
	changed := 2
	r := Record{
		Hostname: "web-01.example.com", Node: "home/production/web", SHA: "abc",
		Status: "success", ApplyTime: time.Now().UTC(), DaemonVersion: "dev",
		Trigger: "reconcile", ChangedCount: &changed,
	}
	if err := newLocalStore(dir).Write(context.Background(), r); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["trigger"] != "reconcile" {
		t.Errorf("trigger = %v, want reconcile", got["trigger"])
	}
	if got["changed_count"] != float64(2) {
		t.Errorf("changed_count = %v, want 2", got["changed_count"])
	}
}

func TestLocalStore_OmitsTriggerAndChangedCountWhenUnset(t *testing.T) {
	dir := t.TempDir()
	r := Record{
		Hostname: "web-01.example.com", Node: "home/production/web", SHA: "abc",
		Status: "skipped", ApplyTime: time.Now().UTC(), DaemonVersion: "dev",
	}
	if err := newLocalStore(dir).Write(context.Background(), r); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := got["trigger"]; ok {
		t.Error("trigger should be omitted on skipped")
	}
	if _, ok := got["changed_count"]; ok {
		t.Error("changed_count should be omitted when unknown")
	}
}

func TestDynamoItem_TriggerAndChangedCount(t *testing.T) {
	changed := 0
	r := Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), Trigger: "reconcile", ChangedCount: &changed}
	item := dynamoItem(r, 15)
	if _, ok := item["trigger"]; !ok {
		t.Error("trigger attribute missing")
	}
	if _, ok := item["changed_count"]; !ok {
		t.Error("changed_count attribute missing (0 must still be written)")
	}

	skipped := dynamoItem(Record{Hostname: "h", Status: "skipped", ApplyTime: time.Now().UTC()}, 15)
	if _, ok := skipped["trigger"]; ok {
		t.Error("trigger should be absent on skipped")
	}
	if _, ok := skipped["changed_count"]; ok {
		t.Error("changed_count should be absent when unknown")
	}
}

func testNetworking() *Networking {
	return &Networking{
		IP:      map[string]string{"default": "10.0.1.15", "eth0": "10.0.1.15", "eth1": "192.168.50.15"},
		Prefix:  map[string]int{"default": 24, "eth0": 24, "eth1": 24},
		Network: map[string]string{"default": "10.0.1.0/24", "eth0": "10.0.1.0/24", "eth1": "192.168.50.0/24"},
	}
}

func TestLocalStore_WritesNetworking(t *testing.T) {
	dir := t.TempDir()
	r := Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), Networking: testNetworking()}
	if err := newLocalStore(dir).Write(context.Background(), r); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	var got struct {
		Networking *Networking `json:"networking"`
	}
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(got.Networking, testNetworking()) {
		t.Errorf("networking = %+v, want %+v", got.Networking, testNetworking())
	}
	if !strings.Contains(string(data), `"prefix"`) || !strings.Contains(string(data), `"network"`) {
		t.Errorf("state.json must use the spec field names ip/prefix/network:\n%s", data)
	}
}

func TestLocalStore_OmitsNetworkingWhenNil(t *testing.T) {
	dir := t.TempDir()
	if err := newLocalStore(dir).Write(context.Background(), Record{Hostname: "h", ApplyTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	json.Unmarshal(data, &got)
	if _, ok := got["networking"]; ok {
		t.Error("networking should be omitted when nil")
	}
}

func TestDynamoItem_Networking(t *testing.T) {
	item := dynamoItem(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), Networking: testNetworking()}, 15)

	nw, ok := item["networking"].(*types.AttributeValueMemberM)
	if !ok {
		t.Fatalf("networking attribute missing or not a map: %T", item["networking"])
	}
	ip := nw.Value["ip"].(*types.AttributeValueMemberM).Value
	if s := ip["eth1"].(*types.AttributeValueMemberS).Value; s != "192.168.50.15" {
		t.Errorf("networking.ip.eth1 = %q", s)
	}
	prefix := nw.Value["prefix"].(*types.AttributeValueMemberM).Value
	if n, ok := prefix["default"].(*types.AttributeValueMemberN); !ok || n.Value != "24" {
		t.Errorf("networking.prefix.default must be the number 24, got %#v", prefix["default"])
	}
	network := nw.Value["network"].(*types.AttributeValueMemberM).Value
	if s := network["eth0"].(*types.AttributeValueMemberS).Value; s != "10.0.1.0/24" {
		t.Errorf("networking.network.eth0 = %q", s)
	}
	if len(ip) != 3 || len(prefix) != 3 || len(network) != 3 {
		t.Errorf("each map must have 3 keys: ip=%d prefix=%d network=%d", len(ip), len(prefix), len(network))
	}

	none := dynamoItem(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC()}, 15)
	if _, ok := none["networking"]; ok {
		t.Error("networking should be absent when nil")
	}
}

// ── public key (spec 12) ─────────────────────────────────────────────────────

const testPublicKey = "q3V0bXlwdWJsaWNrZXlpc3RoaXJ0eXR3b2J5dGVzIT0="

func TestLocalStore_WritesPublicKey(t *testing.T) {
	dir := t.TempDir()
	r := Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), PublicKey: testPublicKey}
	if err := newLocalStore(dir).Write(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	json.Unmarshal(data, &got)
	if got["public_key"] != testPublicKey {
		t.Errorf("public_key = %v, want %q", got["public_key"], testPublicKey)
	}
}

func TestLocalStore_OmitsPublicKeyWhenEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := newLocalStore(dir).Write(context.Background(), Record{Hostname: "h", ApplyTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	json.Unmarshal(data, &got)
	if _, ok := got["public_key"]; ok {
		t.Error("public_key should be omitted when empty")
	}
}

func TestDynamoItem_PublicKey(t *testing.T) {
	item := dynamoItem(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), PublicKey: testPublicKey}, 15)
	s, ok := item["public_key"].(*types.AttributeValueMemberS)
	if !ok || s.Value != testPublicKey {
		t.Errorf("public_key = %#v, want the string %q", item["public_key"], testPublicKey)
	}

	none := dynamoItem(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC()}, 15)
	if _, ok := none["public_key"]; ok {
		t.Error("public_key should be absent when empty")
	}
}
