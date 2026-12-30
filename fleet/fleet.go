// Package fleet implements `anchor members` and `anchor forget`
// (specs/14_members_forget.md): listing a node's hosts and deleting dead ones
// from the state and facts tables.
package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// DynamoAPI is the table access these commands use; *dynamodb.Client
// satisfies it. The daemon's StateStore only writes.
type DynamoAPI interface {
	Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	BatchWriteItem(ctx context.Context, in *dynamodb.BatchWriteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}

// Tables names the state table and its facts table.
type Tables struct {
	State string
	Facts string
}

const (
	shortLen  = 7 // specs/13_host_identity.md
	batchSize = 25
	attempts  = 8
)

// retryWait is the pause before retrying unprocessed batch items.
var retryWait = func(attempt int) time.Duration {
	return time.Duration(attempt) * 100 * time.Millisecond
}

// record is a state record, as these commands read it.
type record struct {
	ID, Hostname, Node, IP, Status, Version, FirstRun, LastRun, PublicKey string
}

func s(it map[string]types.AttributeValue, name string) string {
	if v, ok := it[name].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func m(it map[string]types.AttributeValue, name string) map[string]types.AttributeValue {
	if v, ok := it[name].(*types.AttributeValueMemberM); ok {
		return v.Value
	}
	return nil
}

func decodeHost(it map[string]types.AttributeValue) record {
	return record{
		ID:        s(it, "id"),
		Hostname:  s(it, "hostname"),
		Node:      s(it, "node"),
		IP:        s(m(m(it, "networking"), "ip"), "default"),
		Status:    s(it, "status"),
		Version:   s(it, "daemon_version"),
		FirstRun:  s(it, "first_run_time"),
		LastRun:   s(it, "apply_time"),
		PublicKey: s(it, "public_key"),
	}
}

// verified reports whether h's id is the hash of its public key.
func (h record) verified() bool {
	raw, err := base64.StdEncoding.DecodeString(h.PublicKey)
	if err != nil || len(raw) == 0 {
		return false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]) == h.ID
}

// nodeHosts reads every record of node from node-index, split into those that
// pass the id check and the ids of those that do not.
func nodeHosts(ctx context.Context, api DynamoAPI, t Tables, node string) ([]record, []string, error) {
	var good []record
	var bad []string
	in := &dynamodb.QueryInput{
		TableName:                 aws.String(t.State),
		IndexName:                 aws.String("node-index"),
		KeyConditionExpression:    aws.String("#node = :node"),
		ExpressionAttributeNames:  map[string]string{"#node": "node"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":node": &types.AttributeValueMemberS{Value: node}},
	}
	for {
		out, err := api.Query(ctx, in)
		if err != nil {
			return nil, nil, fmt.Errorf("query %s node-index for %s: %w", t.State, node, err)
		}
		for _, it := range out.Items {
			h := decodeHost(it)
			if h.verified() {
				good = append(good, h)
			} else {
				bad = append(bad, h.ID)
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
	sort.Slice(good, func(i, j int) bool {
		a, b := good[i], good[j]
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		if a.FirstRun != b.FirstRun {
			return a.FirstRun < b.FirstRun
		}
		return a.ID < b.ID
	})
	return good, bad, nil
}

// ShortIDs gives each id its shortest prefix of at least 7 characters that no
// other id of the set starts with.
func ShortIDs(ids []string) map[string]string {
	short := map[string]string{}
	for _, id := range ids {
		n := shortLen
		for ; n < len(id); n++ {
			unique := true
			for _, other := range ids {
				if other != id && strings.HasPrefix(other, id[:n]) {
					unique = false
					break
				}
			}
			if unique {
				break
			}
		}
		short[id] = id[:min(n, len(id))]
	}
	return short
}

func ids(hosts []record) []string {
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = h.ID
	}
	return out
}

func minute(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

func dash(v string) string {
	if v == "" {
		return "-"
	}
	return v
}

// Members prints the hosts of node, with full ids when long.
func Members(ctx context.Context, api DynamoAPI, t Tables, node string, long bool, stdout, stderr io.Writer) error {
	hosts, bad, err := nodeHosts(ctx, api, t, node)
	if err != nil {
		return err
	}
	for _, id := range bad {
		fmt.Fprintf(stderr, "anchor: ignoring record %s in %s: its id is not the hash of its public_key\n", id, node)
	}
	if len(hosts) == 0 {
		fmt.Fprintf(stdout, "no hosts in %s\n", node)
		return nil
	}
	short := ShortIDs(ids(hosts))
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "HOSTNAME\tID\tIP\tFIRST RUN\tLAST RUN\tSTATUS\tVERSION")
	for _, h := range hosts {
		id := short[h.ID]
		if long {
			id = h.ID
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			h.Hostname, id, dash(h.IP), minute(h.FirstRun), minute(h.LastRun), dash(h.Status), dash(h.Version))
	}
	return w.Flush()
}

// target is one resolved HOST of forget: an id, and its label when it has a
// record. An empty id is a reference that matched nothing.
type target struct {
	ref, id, label string
}

func isID(ref string, minLen int) bool {
	if len(ref) < minLen || len(ref) > 64 {
		return false
	}
	for _, c := range ref {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// resolve turns every reference into a target before anything is deleted.
func resolve(ctx context.Context, api DynamoAPI, t Tables, node string, refs []string) ([]target, error) {
	var members []record
	var short map[string]string
	loaded := false
	var out []target
	for _, ref := range refs {
		if isID(ref, 64) {
			got, err := api.GetItem(ctx, &dynamodb.GetItemInput{
				TableName: aws.String(t.State),
				Key:       map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: ref}},
			})
			if err != nil {
				return nil, fmt.Errorf("get %s from %s: %w", ref, t.State, err)
			}
			label := ref[:shortLen]
			if got.Item != nil {
				label = s(got.Item, "hostname") + " " + label
			}
			out = append(out, target{ref: ref, id: ref, label: label})
			continue
		}
		if !loaded {
			var err error
			if members, _, err = nodeHosts(ctx, api, t, node); err != nil {
				return nil, err
			}
			short, loaded = ShortIDs(ids(members)), true
		}
		var matches []record
		for _, h := range members {
			if h.Hostname == ref || (isID(ref, shortLen) && strings.HasPrefix(h.ID, ref)) {
				matches = append(matches, h)
			}
		}
		switch len(matches) {
		case 0:
			out = append(out, target{ref: ref})
		case 1:
			h := matches[0]
			out = append(out, target{ref: ref, id: h.ID, label: h.Hostname + " " + short[h.ID]})
		default:
			var listed []string
			for _, h := range matches {
				listed = append(listed, fmt.Sprintf("%s (%s)", h.Hostname, short[h.ID]))
			}
			return nil, fmt.Errorf("%s matches %d members of %s: %s; pass the id of one",
				ref, len(matches), node, strings.Join(listed, ", "))
		}
	}
	return out, nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// Forget deletes each referenced host from the fleet, printing one line per
// reference. Any ambiguous reference stops it before anything is deleted.
func Forget(ctx context.Context, api DynamoAPI, t Tables, node string, refs []string, stdout io.Writer) error {
	targets, err := resolve(ctx, api, t, node, refs)
	if err != nil {
		return err
	}
	for _, tg := range targets {
		if tg.id == "" {
			fmt.Fprintf(stdout, "%s: no host in %s matches\n", tg.ref, node)
			continue
		}
		line, err := forgetOne(ctx, api, t, tg.id)
		if err != nil {
			return fmt.Errorf("forget %s: %w", tg.ref, err)
		}
		fmt.Fprintf(stdout, "forgot %s: %s\n", tg.label, line)
	}
	return nil
}

// forgetOne runs the three steps of spec 14 for id.
func forgetOne(ctx context.Context, api DynamoAPI, t Tables, id string) (string, error) {
	// 1. The state record.
	del, err := api.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName:    aws.String(t.State),
		Key:          map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: id}},
		ReturnValues: types.ReturnValueAllOld,
	})
	if err != nil {
		return "", fmt.Errorf("delete state record: %w", err)
	}
	record := "no state record"
	if len(del.Attributes) > 0 {
		record = "state record"
	}

	partition, err := factsPartition(ctx, api, t, id)
	if err != nil {
		return "", err
	}
	var own, held []map[string]types.AttributeValue
	for _, it := range partition {
		if strings.HasSuffix(s(it, "fact"), "#"+id) {
			own = append(own, it)
		} else {
			held = append(held, it)
		}
	}

	// 2. The copies it saved for others, named by the readers map of each own copy.
	var copies []map[string]types.AttributeValue
	for _, it := range own {
		for reader := range m(it, "readers") {
			if reader != id {
				copies = append(copies, factKey(reader, s(it, "fact")))
			}
		}
	}
	if err := batchDelete(ctx, api, t.Facts, copies); err != nil {
		return "", err
	}

	// 3. Its partition, own copies last.
	var keys []map[string]types.AttributeValue
	for _, it := range append(held, own...) {
		keys = append(keys, factKey(id, s(it, "fact")))
	}
	if err := batchDelete(ctx, api, t.Facts, keys); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s, %s, %s", record, plural(len(own), "fact saved", "facts saved"),
		plural(len(held), "copy held", "copies held")), nil
}

func factKey(reader, fact string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"reader": &types.AttributeValueMemberS{Value: reader},
		"fact":   &types.AttributeValueMemberS{Value: fact},
	}
}

func factsPartition(ctx context.Context, api DynamoAPI, t Tables, id string) ([]map[string]types.AttributeValue, error) {
	var items []map[string]types.AttributeValue
	in := &dynamodb.QueryInput{
		TableName:                 aws.String(t.Facts),
		KeyConditionExpression:    aws.String("#reader = :reader"),
		ExpressionAttributeNames:  map[string]string{"#reader": "reader"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":reader": &types.AttributeValueMemberS{Value: id}},
	}
	for {
		out, err := api.Query(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("query %s for %s: %w", t.Facts, id, err)
		}
		items = append(items, out.Items...)
		if len(out.LastEvaluatedKey) == 0 {
			return items, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

// batchDelete deletes keys from table 25 at a time, retrying unprocessed items.
func batchDelete(ctx context.Context, api DynamoAPI, table string, keys []map[string]types.AttributeValue) error {
	for start := 0; start < len(keys); start += batchSize {
		var reqs []types.WriteRequest
		for _, k := range keys[start:min(start+batchSize, len(keys))] {
			reqs = append(reqs, types.WriteRequest{DeleteRequest: &types.DeleteRequest{Key: k}})
		}
		for attempt := 1; len(reqs) > 0; attempt++ {
			if attempt > attempts {
				return fmt.Errorf("batch delete on %s: %d items still unprocessed after %d attempts", table, len(reqs), attempts)
			}
			if attempt > 1 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(retryWait(attempt - 1)):
				}
			}
			out, err := api.BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{
				RequestItems: map[string][]types.WriteRequest{table: reqs},
			})
			if err != nil {
				return fmt.Errorf("batch delete on %s: %w", table, err)
			}
			reqs = out.UnprocessedItems[table]
		}
	}
	return nil
}
