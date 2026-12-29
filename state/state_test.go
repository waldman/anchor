package state

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	item := dynamoUpdate(r, 15).Set
	if _, ok := item["trigger"]; !ok {
		t.Error("trigger attribute missing")
	}
	if _, ok := item["changed_count"]; !ok {
		t.Error("changed_count attribute missing (0 must still be written)")
	}

	skipped := dynamoUpdate(Record{Hostname: "h", Status: "skipped", ApplyTime: time.Now().UTC()}, 15).Set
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
	item := dynamoUpdate(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), Networking: testNetworking()}, 15).Set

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

	none := dynamoUpdate(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC()}, 15).Set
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
	item := dynamoUpdate(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC(), PublicKey: testPublicKey}, 15).Set
	s, ok := item["public_key"].(*types.AttributeValueMemberS)
	if !ok || s.Value != testPublicKey {
		t.Errorf("public_key = %#v, want the string %q", item["public_key"], testPublicKey)
	}

	none := dynamoUpdate(Record{Hostname: "h", Status: "success", ApplyTime: time.Now().UTC()}, 15).Set
	if _, ok := none["public_key"]; ok {
		t.Error("public_key should be absent when empty")
	}
}

// ── host identity (spec 13) ──────────────────────────────────────────────────

const testID = "3f9a2c1e5b7d40a8c6e2f1b9d3a7c5e8f0b2d4a6c8e1f3b5d7a9c0e2f4b6d8a1"

var testApplyTime = time.Date(2026, 12, 29, 10, 41, 7, 0, time.UTC)

func skippedRecord() Record {
	return Record{
		ID: testID, Hostname: "web-01.example.com", Node: "home/production/web", SHA: "abc",
		Status: "skipped", ApplyTime: testApplyTime, DaemonVersion: "0.6.0",
	}
}

func TestDynamoUpdate_KeyIsID(t *testing.T) {
	u := dynamoUpdate(skippedRecord(), 15)

	if len(u.Key) != 1 {
		t.Fatalf("key = %v, want only id", u.Key)
	}
	if s, ok := u.Key["id"].(*types.AttributeValueMemberS); !ok || s.Value != testID {
		t.Errorf("key id = %#v, want the string %q", u.Key["id"], testID)
	}
	if _, ok := u.Set["id"]; ok {
		t.Error("id is the key; it must not be in SET (DynamoDB refuses to update a key attribute)")
	}
	if s, ok := u.Set["hostname"].(*types.AttributeValueMemberS); !ok || s.Value != "web-01.example.com" {
		t.Errorf("hostname = %#v, want an ordinary attribute", u.Set["hostname"])
	}
}

func TestDynamoUpdate_FirstRunTimeOnlyIfNotExists(t *testing.T) {
	u := dynamoUpdate(skippedRecord(), 15)

	if _, ok := u.Set["first_run_time"]; ok {
		t.Error("first_run_time must never be overwritten: it belongs in SetIfNotExists, not Set")
	}
	if len(u.SetIfNotExists) != 1 {
		t.Errorf("SetIfNotExists = %v, want only first_run_time", u.SetIfNotExists)
	}
	s, ok := u.SetIfNotExists["first_run_time"].(*types.AttributeValueMemberS)
	if !ok || s.Value != "2026-12-29T10:41:07Z" {
		t.Errorf("first_run_time = %#v, want the apply_time 2026-12-29T10:41:07Z", u.SetIfNotExists["first_run_time"])
	}
}

func TestDynamoUpdate_RemovesAbsentOptionalAttributes(t *testing.T) {
	skipped := dynamoUpdate(skippedRecord(), 15)
	if want := []string{"changed_count", "networking", "trigger"}; !reflect.DeepEqual(skipped.Remove, want) {
		t.Errorf("Remove = %v, want %v (sorted), so the record matches what PutItem would leave", skipped.Remove, want)
	}

	changed := 1
	full := skippedRecord()
	full.Status, full.Trigger, full.ChangedCount, full.Networking = "success", "reconcile", &changed, testNetworking()
	if u := dynamoUpdate(full, 15); len(u.Remove) != 0 {
		t.Errorf("Remove = %v, want nothing when every optional attribute is set", u.Remove)
	}
}

func TestDynamoUpdate_SetHoldsEveryWrittenAttribute(t *testing.T) {
	r := skippedRecord()
	r.PublicKey = testPublicKey
	u := dynamoUpdate(r, 15)

	var got []string
	for name := range u.Set {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"apply_time", "daemon_version", "duration_s", "error", "hostname", "node", "public_key", "sha", "status", "ttl"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Set attributes = %v, want %v", got, want)
	}
	ttl, ok := u.Set["ttl"].(*types.AttributeValueMemberN)
	if want := fmt.Sprintf("%d", testApplyTime.Add(15*24*time.Hour).Unix()); !ok || ttl.Value != want {
		t.Errorf("ttl = %#v, want %s (apply_time + ttl_days)", u.Set["ttl"], want)
	}
}

func TestItemUpdate_Input(t *testing.T) {
	in := dynamoUpdate(skippedRecord(), 15).input("fleet-state")

	if aws.ToString(in.TableName) != "fleet-state" {
		t.Errorf("table = %q", aws.ToString(in.TableName))
	}
	if s, ok := in.Key["id"].(*types.AttributeValueMemberS); !ok || s.Value != testID {
		t.Errorf("key = %#v", in.Key)
	}

	want := "SET #apply_time = :apply_time, #daemon_version = :daemon_version, #duration_s = :duration_s, " +
		"#error = :error, #hostname = :hostname, #node = :node, #sha = :sha, #status = :status, #ttl = :ttl, " +
		"#first_run_time = if_not_exists(#first_run_time, :first_run_time) " +
		"REMOVE #changed_count, #networking, #trigger"
	if got := aws.ToString(in.UpdateExpression); got != want {
		t.Errorf("UpdateExpression =\n  %s\nwant\n  %s", got, want)
	}

	for _, name := range []string{"apply_time", "daemon_version", "duration_s", "error", "hostname", "node", "sha", "status", "ttl", "first_run_time", "changed_count", "networking", "trigger"} {
		if in.ExpressionAttributeNames["#"+name] != name {
			t.Errorf("ExpressionAttributeNames[#%s] = %q, want %q", name, in.ExpressionAttributeNames["#"+name], name)
		}
	}
	if len(in.ExpressionAttributeNames) != 13 {
		t.Errorf("ExpressionAttributeNames has %d entries, want 13", len(in.ExpressionAttributeNames))
	}
	for _, name := range []string{"apply_time", "daemon_version", "duration_s", "error", "hostname", "node", "sha", "status", "ttl", "first_run_time"} {
		if _, ok := in.ExpressionAttributeValues[":"+name]; !ok {
			t.Errorf("ExpressionAttributeValues lacks :%s", name)
		}
	}
	if len(in.ExpressionAttributeValues) != 10 {
		t.Errorf("ExpressionAttributeValues has %d entries, want 10 (REMOVE takes no values)", len(in.ExpressionAttributeValues))
	}
}

func TestItemUpdate_Input_NoRemoveClauseWhenNothingToRemove(t *testing.T) {
	changed := 0
	r := skippedRecord()
	r.Status, r.Trigger, r.ChangedCount, r.Networking = "success", "reconcile", &changed, testNetworking()
	expr := aws.ToString(dynamoUpdate(r, 15).input("fleet-state").UpdateExpression)
	if strings.Contains(expr, "REMOVE") {
		t.Errorf("UpdateExpression = %q, want no REMOVE clause", expr)
	}
}

func TestLocalStore_WritesIDButNotFirstRunTime(t *testing.T) {
	dir := t.TempDir()
	if err := newLocalStore(dir).Write(context.Background(), skippedRecord()); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	json.Unmarshal(data, &got)
	if got["id"] != testID {
		t.Errorf("id = %v, want %q", got["id"], testID)
	}
	if _, ok := got["first_run_time"]; ok {
		t.Error("state.json has no first_run_time: the daemon does not read its record back")
	}
}
