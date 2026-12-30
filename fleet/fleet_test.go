package fleet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ── fake DynamoDB ──────────────────────────────────────────────────────────

const (
	stateTable = "fleet-state"
	factsTable = "fleet-state-facts"
	node       = "home/production/es"
	otherNode  = "home/production/kafka"
)

var tables = Tables{State: stateTable, Facts: factsTable}

type item = map[string]types.AttributeValue

// fakeDB holds the two tables in memory and serves the calls Members and
// Forget make. Query pages pageSize items at a time.
type fakeDB struct {
	items    map[string][]item
	pageSize int

	unprocessed     int // delete requests the next batches return unprocessed, in total
	batchCalls      int
	deleteItemCalls int
	failDeleteItem  int // the DeleteItem call (1-based) that fails; 0 never
	deletes         int // items deleted, by any call
}

func newFakeDB() *fakeDB {
	return &fakeDB{items: map[string][]item{}, pageSize: 2}
}

func keyNames(table string) []string {
	if table == factsTable {
		return []string{"reader", "fact"}
	}
	return []string{"id"}
}

func str(av types.AttributeValue) string {
	if s, ok := av.(*types.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

func (f *fakeDB) find(table string, key item) int {
	for i, it := range f.items[table] {
		match := true
		for _, k := range keyNames(table) {
			if str(it[k]) != str(key[k]) {
				match = false
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func (f *fakeDB) remove(table string, key item) item {
	i := f.find(table, key)
	if i < 0 {
		return nil
	}
	old := f.items[table][i]
	f.items[table] = append(f.items[table][:i], f.items[table][i+1:]...)
	f.deletes++
	return old
}

func (f *fakeDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if i := f.find(*in.TableName, in.Key); i >= 0 {
		return &dynamodb.GetItemOutput{Item: f.items[*in.TableName][i]}, nil
	}
	return &dynamodb.GetItemOutput{}, nil
}

func (f *fakeDB) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	f.deleteItemCalls++
	if f.deleteItemCalls == f.failDeleteItem {
		return nil, errors.New("ProvisionedThroughputExceededException")
	}
	old := f.remove(*in.TableName, in.Key)
	out := &dynamodb.DeleteItemOutput{}
	if in.ReturnValues == types.ReturnValueAllOld {
		out.Attributes = old
	}
	return out, nil
}

// Query serves the two queries the commands make: node-index by :node, and a
// facts partition by :reader.
func (f *fakeDB) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	var attr, want string
	if in.IndexName != nil {
		if *in.IndexName != "node-index" || *in.TableName != stateTable {
			return nil, fmt.Errorf("unexpected query on %s/%s", *in.TableName, *in.IndexName)
		}
		attr, want = "node", str(in.ExpressionAttributeValues[":node"])
	} else {
		if *in.TableName != factsTable {
			return nil, fmt.Errorf("unexpected query on %s", *in.TableName)
		}
		attr, want = "reader", str(in.ExpressionAttributeValues[":reader"])
	}
	var all []item
	for _, it := range f.items[*in.TableName] {
		if str(it[attr]) == want {
			all = append(all, it)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return str(all[i]["id"])+str(all[i]["fact"]) < str(all[j]["id"])+str(all[j]["fact"])
	})
	start := 0
	if in.ExclusiveStartKey != nil {
		start, _ = strconv.Atoi(str(in.ExclusiveStartKey["_offset"]))
	}
	end := start + f.pageSize
	out := &dynamodb.QueryOutput{}
	if end < len(all) {
		out.LastEvaluatedKey = item{"_offset": &types.AttributeValueMemberS{Value: strconv.Itoa(end)}}
	} else {
		end = len(all)
	}
	out.Items = all[start:end]
	return out, nil
}

func (f *fakeDB) BatchWriteItem(_ context.Context, in *dynamodb.BatchWriteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error) {
	f.batchCalls++
	out := &dynamodb.BatchWriteItemOutput{UnprocessedItems: map[string][]types.WriteRequest{}}
	for table, reqs := range in.RequestItems {
		if len(reqs) > 25 {
			return nil, fmt.Errorf("batch of %d requests", len(reqs))
		}
		for _, r := range reqs {
			if r.DeleteRequest == nil {
				return nil, errors.New("not a delete request")
			}
			if f.unprocessed > 0 {
				f.unprocessed--
				out.UnprocessedItems[table] = append(out.UnprocessedItems[table], r)
				continue
			}
			f.remove(table, r.DeleteRequest.Key)
		}
	}
	return out, nil
}

// ── fixtures ───────────────────────────────────────────────────────────────

// keyPair returns a public key (base64) and its id for seed.
func keyPair(seed string) (string, string) {
	pub := sha256.Sum256([]byte(seed))
	sum := sha256.Sum256(pub[:])
	return base64.StdEncoding.EncodeToString(pub[:]), hex.EncodeToString(sum[:])
}

type host struct {
	hostname, node, ip, version string
	firstRun, lastRun           time.Time
	seed                        string
}

func ts(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

// put writes h's state record and returns its id.
func (f *fakeDB) put(h host) string {
	pub, id := keyPair(h.seed)
	f.putRecord(h, id, pub)
	return id
}

func (f *fakeDB) putRecord(h host, id, pub string) {
	it := item{
		"id":             &types.AttributeValueMemberS{Value: id},
		"hostname":       &types.AttributeValueMemberS{Value: h.hostname},
		"node":           &types.AttributeValueMemberS{Value: h.node},
		"status":         &types.AttributeValueMemberS{Value: "success"},
		"daemon_version": &types.AttributeValueMemberS{Value: h.version},
		"first_run_time": &types.AttributeValueMemberS{Value: h.firstRun.UTC().Format(time.RFC3339)},
		"apply_time":     &types.AttributeValueMemberS{Value: h.lastRun.UTC().Format(time.RFC3339)},
		"public_key":     &types.AttributeValueMemberS{Value: pub},
	}
	if h.ip != "" {
		it["networking"] = &types.AttributeValueMemberM{Value: item{
			"ip": &types.AttributeValueMemberM{Value: item{
				"default": &types.AttributeValueMemberS{Value: h.ip},
				"eth0":    &types.AttributeValueMemberS{Value: h.ip},
			}},
		}}
	}
	f.items[stateTable] = append(f.items[stateTable], it)
}

// save writes a fact the way the collection does: the saver's own copy, with
// the readers map (id -> hostname), and one copy per other reader.
func (f *fakeDB) save(saver, name string, readers map[string]string) {
	fact := node + "#" + name + "#" + saver
	m := item{}
	for id, hostname := range readers {
		m[id] = &types.AttributeValueMemberS{Value: hostname}
	}
	f.items[factsTable] = append(f.items[factsTable], item{
		"reader":  &types.AttributeValueMemberS{Value: saver},
		"fact":    &types.AttributeValueMemberS{Value: fact},
		"readers": &types.AttributeValueMemberM{Value: m},
	})
	for id := range readers {
		if id == saver {
			continue
		}
		f.items[factsTable] = append(f.items[factsTable], item{
			"reader": &types.AttributeValueMemberS{Value: id},
			"fact":   &types.AttributeValueMemberS{Value: fact},
		})
	}
}

func (f *fakeDB) has(table string, key ...string) bool {
	k := item{}
	for i, name := range keyNames(table) {
		k[name] = &types.AttributeValueMemberS{Value: key[i]}
	}
	return f.find(table, k) >= 0
}

func init() { retryWait = func(int) time.Duration { return 0 } }

// esNode is the reprovisioned cluster of the spec: es-01 twice (the old one
// dead since 2026-12-14), es-02, and a kafka host in another node.
func esNode(f *fakeDB) (newES1, oldES1, es2, kafka string) {
	newES1 = f.put(host{"es-01", node, "10.0.1.17", "0.6.0", ts("2026-12-28 09:40"), ts("2026-12-29 10:41"), "new-es-01"})
	oldES1 = f.put(host{"es-01", node, "10.0.1.11", "0.5.0", ts("2026-11-02 14:02"), ts("2026-12-14 09:00"), "old-es-01"})
	es2 = f.put(host{"es-02", node, "10.0.1.18", "0.6.0", ts("2026-12-28 09:41"), ts("2026-12-29 10:40"), "es-02"})
	kafka = f.put(host{"kafka-1", otherNode, "10.0.2.5", "0.6.0", ts("2026-12-01 08:00"), ts("2026-12-29 10:40"), "kafka-1"})
	return
}

func members(t *testing.T, f *fakeDB, n string, long bool) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := Members(context.Background(), f, tables, n, long, &out, &errOut)
	return out.String(), errOut.String(), err
}

func forget(t *testing.T, f *fakeDB, n string, refs ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Forget(context.Background(), f, tables, n, refs, &out)
	return out.String(), err
}

// ── members ────────────────────────────────────────────────────────────────

// Spec 14 test 1.
func TestMembers_ListsNodeSortedByHostnameThenFirstRun(t *testing.T) {
	f := newFakeDB()
	newES1, oldES1, es2, _ := esNode(f)

	out, errOut, err := members(t, f, node, false)
	if err != nil || errOut != "" {
		t.Fatalf("err=%v stderr=%q", err, errOut)
	}
	want := strings.Join([]string{
		"HOSTNAME  ID       IP         FIRST RUN         LAST RUN          STATUS   VERSION",
		"es-01     " + oldES1[:7] + "  10.0.1.11  2026-11-02 14:02  2026-12-14 09:00  success  0.5.0",
		"es-01     " + newES1[:7] + "  10.0.1.17  2026-12-28 09:40  2026-12-29 10:41  success  0.6.0",
		"es-02     " + es2[:7] + "  10.0.1.18  2026-12-28 09:41  2026-12-29 10:40  success  0.6.0",
	}, "\n") + "\n"
	if out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestMembers_NoIPPrintsDash(t *testing.T) {
	f := newFakeDB()
	id := f.put(host{"es-03", node, "", "0.6.0", ts("2026-12-28 09:40"), ts("2026-12-29 10:41"), "es-03"})
	out, _, _ := members(t, f, node, false)
	if !strings.Contains(out, "es-03     "+id[:7]+"  -   ") {
		t.Errorf("no dash for a missing IP:\n%s", out)
	}
}

func TestMembers_EmptyNode(t *testing.T) {
	f := newFakeDB()
	esNode(f)
	out, _, err := members(t, f, "home/production/nothing", false)
	if err != nil {
		t.Fatal(err)
	}
	if out != "no hosts in home/production/nothing\n" {
		t.Errorf("got %q", out)
	}
}

// Spec 14 test 2: -l shows full ids.
func TestMembers_LongShowsFullIDs(t *testing.T) {
	f := newFakeDB()
	newES1, oldES1, es2, _ := esNode(f)
	out, _, _ := members(t, f, node, true)
	for _, id := range []string{newES1, oldES1, es2} {
		if !strings.Contains(out, "  "+id+"  ") {
			t.Errorf("full id %s missing:\n%s", id, out)
		}
	}
}

// collidingSeeds finds two seeds whose ids share their first 7 characters.
func collidingSeeds(t *testing.T) (string, string) {
	t.Helper()
	seen := map[string]string{}
	for i := 0; i < 1<<22; i++ {
		seed := fmt.Sprintf("collide-%d", i)
		_, id := keyPair(seed)
		if other, ok := seen[id[:7]]; ok {
			return other, seed
		}
		seen[id[:7]] = seed
	}
	t.Fatal("no collision found")
	return "", ""
}

// Spec 14 test 2: two hosts sharing their first 7 characters get longer ids.
func TestMembers_ShortIDsLengthenOnCollision(t *testing.T) {
	f := newFakeDB()
	a, b := collidingSeeds(t)
	idA := f.put(host{"es-01", node, "10.0.1.1", "0.6.0", ts("2026-12-01 00:00"), ts("2026-12-29 00:00"), a})
	idB := f.put(host{"es-02", node, "10.0.1.2", "0.6.0", ts("2026-12-01 00:00"), ts("2026-12-29 00:00"), b})
	n := 7 // the shortest length at which the two differ
	for idA[:n] == idB[:n] {
		n++
	}
	out, _, _ := members(t, f, node, false)
	for _, id := range []string{idA, idB} {
		if !strings.Contains(out, " "+id[:n]+"  ") {
			t.Errorf("want %s (%d characters) in:\n%s", id[:n], n, out)
		}
	}
}

func TestShortIDs(t *testing.T) {
	got := ShortIDs([]string{"abcdef0111", "abcdef0222", "1234567999", "abcdef1000"})
	want := map[string]string{
		"abcdef0111": "abcdef01",
		"abcdef0222": "abcdef02",
		"1234567999": "1234567",
		"abcdef1000": "abcdef1",
	}
	for id, s := range want {
		if got[id] != s {
			t.Errorf("ShortIDs[%s] = %q, want %q", id, got[id], s)
		}
	}
}

// Spec 14 test 3.
func TestMembers_SkipsRecordWhoseIDIsNotItsKeyHash(t *testing.T) {
	f := newFakeDB()
	newES1, _, _, _ := esNode(f)
	pub, _ := keyPair("someone-else")
	forged := strings.Repeat("f", 64)
	f.putRecord(host{"es-09", node, "10.0.1.99", "0.6.0", ts("2026-12-28 00:00"), ts("2026-12-29 00:00"), ""}, forged, pub)

	out, errOut, err := members(t, f, node, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "es-09") {
		t.Errorf("forged record listed:\n%s", out)
	}
	if !strings.Contains(out, newES1[:7]) {
		t.Errorf("good records missing:\n%s", out)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.Contains(errOut, forged) {
		t.Errorf("want one warning naming %s, got %q", forged, errOut)
	}
}

func TestMembers_NeverWrites(t *testing.T) {
	f := newFakeDB()
	esNode(f)
	members(t, f, node, false)
	if f.deletes != 0 || f.batchCalls != 0 || f.deleteItemCalls != 0 {
		t.Errorf("members wrote: %+v", f)
	}
}

// ── forget ─────────────────────────────────────────────────────────────────

// Spec 14 test 4: hostname, short id, full id; a full id in another node.
func TestForget_ResolvesHostnameShortIDAndFullID(t *testing.T) {
	f := newFakeDB()
	_, oldES1, es2, kafka := esNode(f)

	out, err := forget(t, f, node, "es-02", oldES1[:7], kafka)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, id := range []string{es2, oldES1, kafka} {
		if f.has(stateTable, id) {
			t.Errorf("%s still has a record", id)
		}
	}
	if len(f.items[stateTable]) != 1 {
		t.Errorf("want only the new es-01 left, have %d records", len(f.items[stateTable]))
	}
	want := []string{
		"forgot es-02 " + es2[:7] + ": state record, 0 facts saved, 0 copies held",
		"forgot es-01 " + oldES1[:7] + ": state record, 0 facts saved, 0 copies held",
		"forgot kafka-1 " + kafka[:7] + ": state record, 0 facts saved, 0 copies held",
	}
	if got := strings.Split(strings.TrimSpace(out), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}
}

// Spec 14 test 5.
func TestForget_AmbiguousDeletesNothing(t *testing.T) {
	f := newFakeDB()
	newES1, oldES1, _, _ := esNode(f)

	out, err := forget(t, f, node, "es-02", "es-01")
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	for _, s := range []string{"es-01", "matches 2 members of " + node, newES1[:7], oldES1[:7], "pass the id of one"} {
		if !strings.Contains(msg, s) {
			t.Errorf("error %q lacks %q", msg, s)
		}
	}
	if out != "" || f.deletes != 0 || f.deleteItemCalls != 0 {
		t.Errorf("something was deleted: out=%q deletes=%d", out, f.deletes)
	}
}

// Spec 14 test 6.
func TestForget_DeletesRecordSavedCopiesAndPartition(t *testing.T) {
	f := newFakeDB()
	newES1, oldES1, es2, _ := esNode(f)
	// The old es-01 saved two facts; es-02 saved one, with a copy for it.
	f.save(oldES1, "cluster_id", map[string]string{oldES1: "es-01", newES1: "es-01", es2: "es-02"})
	f.save(oldES1, "token", map[string]string{oldES1: "es-01", es2: "es-02"})
	f.save(es2, "pubkey", map[string]string{es2: "es-02", oldES1: "es-01", newES1: "es-01"})

	out, err := forget(t, f, node, oldES1[:7])
	if err != nil {
		t.Fatal(err)
	}
	if want := "forgot es-01 " + oldES1[:7] + ": state record, 2 facts saved, 1 copy held\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if f.has(stateTable, oldES1) {
		t.Error("state record left")
	}
	for _, it := range f.items[factsTable] {
		if str(it["reader"]) == oldES1 || strings.HasSuffix(str(it["fact"]), "#"+oldES1) {
			t.Errorf("left: reader=%s fact=%s", str(it["reader"]), str(it["fact"]))
		}
	}
	// es-02's own fact and its copy for the new es-01 stay.
	if !f.has(factsTable, es2, node+"#pubkey#"+es2) || !f.has(factsTable, newES1, node+"#pubkey#"+es2) {
		t.Error("other hosts' items were deleted")
	}
	if len(f.items[stateTable]) != 3 || len(f.items[factsTable]) != 2 {
		t.Errorf("want 3 records and 2 facts left, have %d and %d", len(f.items[stateTable]), len(f.items[factsTable]))
	}
}

// Spec 14 test 7.
func TestForget_FullIDWithoutRecordCleansFacts(t *testing.T) {
	f := newFakeDB()
	_, gone := keyPair("expired-host")
	es2 := f.put(host{"es-02", node, "10.0.1.18", "0.6.0", ts("2026-12-28 09:41"), ts("2026-12-29 10:40"), "es-02"})
	f.save(gone, "cluster_id", map[string]string{gone: "es-01", es2: "es-02"})

	out, err := forget(t, f, node, gone)
	if err != nil {
		t.Fatal(err)
	}
	if want := "forgot " + gone[:7] + ": no state record, 1 fact saved, 0 copies held\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if len(f.items[factsTable]) != 0 {
		t.Errorf("facts left: %d", len(f.items[factsTable]))
	}
}

// Spec 14 test 7.
func TestForget_UnmatchedHostnameIsReported(t *testing.T) {
	f := newFakeDB()
	esNode(f)
	out, err := forget(t, f, node, "es-09")
	if err != nil {
		t.Fatal(err)
	}
	if want := "es-09: no host in " + node + " matches\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if f.deletes != 0 {
		t.Error("deleted something")
	}
}

// Spec 14 test 8.
func TestForget_TwiceDeletesNothingTheSecondTime(t *testing.T) {
	f := newFakeDB()
	_, oldES1, es2, _ := esNode(f)
	f.save(oldES1, "cluster_id", map[string]string{oldES1: "es-01", es2: "es-02"})

	if _, err := forget(t, f, node, oldES1); err != nil {
		t.Fatal(err)
	}
	before := f.deletes
	out, err := forget(t, f, node, oldES1)
	if err != nil {
		t.Fatal(err)
	}
	if f.deletes != before {
		t.Errorf("second forget deleted %d items", f.deletes-before)
	}
	if want := "forgot " + oldES1[:7] + ": no state record, 0 facts saved, 0 copies held\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if out, _ := forget(t, f, node, oldES1[:7]); out != oldES1[:7]+": no host in "+node+" matches\n" {
		t.Errorf("by short id: %q", out)
	}
}

// Spec 14 test 9.
func TestForget_RetriesUnprocessedBatchItems(t *testing.T) {
	f := newFakeDB()
	_, oldES1, es2, _ := esNode(f)
	f.save(oldES1, "cluster_id", map[string]string{oldES1: "es-01", es2: "es-02"})
	f.save(es2, "pubkey", map[string]string{es2: "es-02", oldES1: "es-01"})
	f.unprocessed = 2

	if _, err := forget(t, f, node, oldES1); err != nil {
		t.Fatal(err)
	}
	if f.unprocessed != 0 {
		t.Fatal("the fake never returned unprocessed items")
	}
	for _, it := range f.items[factsTable] {
		if str(it["reader"]) == oldES1 || strings.HasSuffix(str(it["fact"]), "#"+oldES1) {
			t.Errorf("left after retry: reader=%s fact=%s", str(it["reader"]), str(it["fact"]))
		}
	}
}

// Large partitions go in batches of at most 25.
func TestForget_BatchesOf25(t *testing.T) {
	f := newFakeDB()
	_, oldES1, es2, _ := esNode(f)
	for i := 0; i < 30; i++ {
		f.save(es2, fmt.Sprintf("fact-%02d", i), map[string]string{es2: "es-02", oldES1: "es-01"})
	}
	out, err := forget(t, f, node, oldES1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "0 facts saved, 30 copies held\n") {
		t.Errorf("got %q", out)
	}
	if len(f.items[factsTable]) != 30 {
		t.Errorf("want es-02's 30 own copies left, have %d", len(f.items[factsTable]))
	}
}

// Spec 14 test 10.
func TestForget_AWSErrorAfterReportingDoneHosts(t *testing.T) {
	f := newFakeDB()
	_, oldES1, es2, _ := esNode(f)
	f.failDeleteItem = 2

	out, err := forget(t, f, node, oldES1[:7], "es-02")
	if err == nil {
		t.Fatal("want an error")
	}
	if want := "forgot es-01 " + oldES1[:7] + ": state record, 0 facts saved, 0 copies held\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
	if !f.has(stateTable, es2) {
		t.Error("es-02 deleted despite the error")
	}
}
