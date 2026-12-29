package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/waldman/anchor/config"
	"github.com/waldman/anchor/runner"
	"github.com/waldman/anchor/state"
)

// ── mocks ────────────────────────────────────────────────────────────────────

type mockS3 struct {
	objects map[string][]byte // nil value = 404
	err     error             // if set, all calls return this error
}

func (m *mockS3) GetObject(_ context.Context, key string) ([]byte, error) {
	if m.err != nil {
		return nil, m.err
	}
	v, ok := m.objects[key]
	if !ok {
		return nil, nil // 404
	}
	return v, nil
}

func (m *mockS3) DownloadTree(_ context.Context, prefix, destDir string) error {
	if m.err != nil {
		return m.err
	}
	for key, data := range m.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		rel := strings.TrimPrefix(key, prefix)
		if rel == "" {
			continue
		}
		path := filepath.Join(destDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(path, data, 0644); err != nil {
			return err
		}
	}
	return nil
}

type mockRunner struct {
	err      error
	duration time.Duration
	changed  *int
	calls    int      // Apply calls
	checks   int      // Check calls
	dirs     []string // treeDir of every Apply/Check call, in order
}

func (m *mockRunner) Apply(_ context.Context, treeDir, _, _ string) (runner.Result, error) {
	m.calls++
	m.dirs = append(m.dirs, treeDir)
	return runner.Result{Duration: m.duration, ChangedCount: m.changed}, m.err
}

func (m *mockRunner) Check(_ context.Context, treeDir, _, _ string, out io.Writer) (runner.Result, error) {
	m.checks++
	m.dirs = append(m.dirs, treeDir)
	fmt.Fprintln(out, "check output")
	return runner.Result{Duration: m.duration, ChangedCount: m.changed}, m.err
}

func (m *mockRunner) lastDir() string {
	if len(m.dirs) == 0 {
		return ""
	}
	return m.dirs[len(m.dirs)-1]
}

type mockStore struct {
	records []state.Record
}

func (m *mockStore) Write(_ context.Context, r state.Record) error {
	m.records = append(m.records, r)
	return nil
}

type mockInspector struct {
	n     *state.Networking
	err   error
	calls int
}

func (m *mockInspector) Inspect() (*state.Networking, error) {
	m.calls++
	return m.n, m.err
}

var testNetworking = &state.Networking{
	IP:      map[string]string{"default": "10.0.1.15", "eth0": "10.0.1.15"},
	Prefix:  map[string]int{"default": 24, "eth0": 24},
	Network: map[string]string{"default": "10.0.1.0/24", "eth0": "10.0.1.0/24"},
}

// ── helpers ──────────────────────────────────────────────────────────────────

const testNode = "home/production/web"
const testSHA = "abc1234def5678"
const testPublicKey = "q3V0bXlwdWJsaWNrZXlpc3RoaXJ0eXR3b2J5dGVzIT0="
const testID = "3f9a2c1e5b7d40a8c6e2f1b9d3a7c5e8f0b2d4a6c8e1f3b5d7a9c0e2f4b6d8a1"

// newTestDaemon builds a daemon with reconcile disabled (pre-reconcile behaviour).
func newTestDaemon(t *testing.T, s3c *mockS3, r runner.Runner, store *mockStore) *Daemon {
	t.Helper()
	return newDaemon(t, s3c, r, store, t.TempDir(), false)
}

func newDaemon(t *testing.T, s3c *mockS3, r runner.Runner, store *mockStore, workDir string, reconcile bool) *Daemon {
	t.Helper()
	cfg := &config.Config{
		Daemon: config.DaemonConfig{
			Node:         testNode,
			PollInterval: time.Minute,
			WorkingDir:   workDir,
			Reconcile:    reconcile,
		},
		Ansible: config.AnsibleConfig{PlaybookBin: "ansible-playbook"},
	}
	d, err := New(cfg, s3c, r, store, &mockInspector{n: testNetworking}, testID, testPublicKey)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// s3WithTree builds a mock S3 that has `current` pointing to sha and a valid tree for node.
func s3WithTree(sha, node string, extra map[string][]byte) *mockS3 {
	objects := map[string][]byte{
		"current": []byte(sha),
		fmt.Sprintf("commits/%s/nodes/%s.yml", sha, node): []byte("---"),
	}
	for k, v := range extra {
		objects[k] = v
	}
	return &mockS3{objects: objects}
}

// ── tests ─────────────────────────────────────────────────────────────────────

func TestRunOnce_NoChange(t *testing.T) {
	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, nil)

	d := newTestDaemon(t, s3c, runner, store)
	d.lastSHA = testSHA // already on this sha

	d.runOnce(context.Background())

	if runner.calls != 0 {
		t.Errorf("runner called %d times, want 0", runner.calls)
	}
	if len(store.records) != 0 {
		t.Errorf("state written %d times, want 0", len(store.records))
	}
}

func TestRunOnce_ApplySuccess(t *testing.T) {
	store := &mockStore{}
	runner := &mockRunner{duration: 2 * time.Second}
	s3c := s3WithTree(testSHA, testNode, nil)

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 1 {
		t.Fatalf("runner called %d times, want 1", runner.calls)
	}
	if len(store.records) != 1 {
		t.Fatalf("state written %d times, want 1", len(store.records))
	}
	r := store.records[0]
	if r.Status != "success" {
		t.Errorf("status = %q, want success", r.Status)
	}
	if r.SHA != testSHA {
		t.Errorf("sha = %q, want %q", r.SHA, testSHA)
	}
	if d.lastSHA != testSHA {
		t.Errorf("lastSHA = %q, want %q after success", d.lastSHA, testSHA)
	}
}

func TestRunOnce_ApplyFailed(t *testing.T) {
	store := &mockStore{}
	runner := &mockRunner{err: fmt.Errorf("playbook error")}
	s3c := s3WithTree(testSHA, testNode, nil)

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 1 {
		t.Fatalf("runner called %d times, want 1", runner.calls)
	}
	if len(store.records) != 1 {
		t.Fatalf("state written %d times, want 1", len(store.records))
	}
	r := store.records[0]
	if r.Status != "failed" {
		t.Errorf("status = %q, want failed", r.Status)
	}
	if d.lastSHA == testSHA {
		t.Errorf("lastSHA should not be updated after failed apply")
	}
	if r.Error == "" {
		t.Errorf("error field should be set on failed apply")
	}
}

func TestRunOnce_CanaryAbsent_AllApply(t *testing.T) {
	// No canary.txt → everyone applies
	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, nil)

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 1 {
		t.Errorf("runner called %d times, want 1 (no canary = apply)", runner.calls)
	}
}

func TestRunOnce_CanaryHostnameMatch_Applies(t *testing.T) {
	hostname, _ := os.Hostname()
	canaryContent := fmt.Sprintf("# comment\n%s\nother-host.example.com\n", hostname)
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)

	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, map[string][]byte{
		canaryKey: []byte(canaryContent),
	})

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 1 {
		t.Errorf("runner called %d times, want 1 (hostname listed in canary)", runner.calls)
	}
	if store.records[0].Status != "success" {
		t.Errorf("status = %q, want success", store.records[0].Status)
	}
}

func TestRunOnce_CanaryHostnameNotListed_Skips(t *testing.T) {
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)

	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, map[string][]byte{
		canaryKey: []byte("other-host-01.example.com\nother-host-02.example.com\n"),
	})

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 0 {
		t.Errorf("runner called %d times, want 0 (hostname not in canary)", runner.calls)
	}
	if len(store.records) != 1 {
		t.Fatalf("state written %d times, want 1", len(store.records))
	}
	if store.records[0].Status != "skipped" {
		t.Errorf("status = %q, want skipped", store.records[0].Status)
	}
}

func TestRunOnce_CanaryEmpty_AllSkip(t *testing.T) {
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)

	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, map[string][]byte{
		canaryKey: []byte(""),
	})

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 0 {
		t.Errorf("runner called %d times, want 0 (empty canary = no one applies)", runner.calls)
	}
	if store.records[0].Status != "skipped" {
		t.Errorf("status = %q, want skipped", store.records[0].Status)
	}
}

func TestRunOnce_CanaryCommentsAndBlanks_Ignored(t *testing.T) {
	hostname, _ := os.Hostname()
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)
	content := fmt.Sprintf("\n# this is a comment\n\n%s\n\n", hostname)

	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, map[string][]byte{
		canaryKey: []byte(content),
	})

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 1 {
		t.Errorf("runner called %d times, want 1 (hostname in canary, blanks+comments ignored)", runner.calls)
	}
}

func TestRunOnce_CanaryPartialMatch_Rejected(t *testing.T) {
	// "web-01" should not match "web-01.example.com" — exact match only
	hostname, _ := os.Hostname()
	shortName := strings.Split(hostname, ".")[0]
	if shortName == hostname {
		t.Skip("hostname has no dot — partial match test not applicable")
	}

	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)
	store := &mockStore{}
	runner := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, map[string][]byte{
		canaryKey: []byte(shortName + "\n"), // short name only, not FQDN
	})

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if runner.calls != 0 {
		t.Errorf("runner called %d times, want 0 (partial hostname must not match)", runner.calls)
	}
}

func TestRunOnce_S3PollError(t *testing.T) {
	store := &mockStore{}
	runner := &mockRunner{}
	s3c := &mockS3{err: fmt.Errorf("connection refused")}

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background()) // must not panic

	if runner.calls != 0 {
		t.Errorf("runner called %d times, want 0 on S3 error", runner.calls)
	}
}

func TestRunOnce_CurrentNotFound(t *testing.T) {
	store := &mockStore{}
	runner := &mockRunner{}
	s3c := &mockS3{objects: map[string][]byte{}} // no "current" key

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background()) // must not panic

	if runner.calls != 0 {
		t.Errorf("runner called %d times, want 0 when current missing", runner.calls)
	}
}

func TestRunOnce_StateRecordFields(t *testing.T) {
	store := &mockStore{}
	runner := &mockRunner{duration: 5 * time.Second}
	s3c := s3WithTree(testSHA, testNode, nil)

	d := newTestDaemon(t, s3c, runner, store)
	d.runOnce(context.Background())

	if len(store.records) == 0 {
		t.Fatal("no state records written")
	}
	r := store.records[0]
	if r.Hostname == "" {
		t.Error("hostname should not be empty")
	}
	if r.Node != testNode {
		t.Errorf("node = %q, want %q", r.Node, testNode)
	}
	if r.DaemonVersion != Version {
		t.Errorf("daemon_version = %q, want %q", r.DaemonVersion, Version)
	}
	if r.ApplyTime.IsZero() {
		t.Error("apply_time should not be zero")
	}
}

// ── reconcile / promotion (specs/03_daemon_loop.md) ──────────────────────────

const testSHA2 = "fff9999eee8888"

func intPtr(n int) *int { return &n }

// flipTo adds a valid tree for sha to the mock S3 and points current at it.
func (m *mockS3) flipTo(sha string) {
	m.objects["current"] = []byte(sha)
	m.objects[fmt.Sprintf("commits/%s/nodes/%s.yml", sha, testNode)] = []byte("---")
}

func readAnchorSHA(t *testing.T, workDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workDir, "current", ".anchor_sha"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func TestRunOnce_SuccessAppliesFromStagingAndPromotes(t *testing.T) {
	workDir := t.TempDir()
	r := &mockRunner{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), r, &mockStore{}, workDir, true)

	if err := d.runOnce(context.Background()); err != nil {
		t.Fatalf("runOnce: %v", err)
	}

	if want := filepath.Join(workDir, "staging", testSHA); r.lastDir() != want {
		t.Errorf("apply ran in %q, want %q", r.lastDir(), want)
	}
	if got := readAnchorSHA(t, workDir); got != testSHA {
		t.Errorf("current/.anchor_sha = %q, want %q", got, testSHA)
	}
	if _, err := os.Stat(filepath.Join(workDir, "current", "nodes", testNode+".yml")); err != nil {
		t.Errorf("promoted tree missing node file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "staging", testSHA)); !os.IsNotExist(err) {
		t.Errorf("staging/<sha> should be gone after promotion")
	}
}

func TestRunOnce_ShaChangeRecordHasTriggerAndChangedCount(t *testing.T) {
	store := &mockStore{}
	r := &mockRunner{changed: intPtr(4)}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), r, store, t.TempDir(), true)
	d.runOnce(context.Background())

	rec := store.records[0]
	if rec.Trigger != "sha_change" {
		t.Errorf("trigger = %q, want sha_change", rec.Trigger)
	}
	if rec.ChangedCount == nil || *rec.ChangedCount != 4 {
		t.Errorf("changed_count = %v, want 4", rec.ChangedCount)
	}
}

func TestRunOnce_Reconcile_SameSHA_RerunsCurrentTree(t *testing.T) {
	workDir := t.TempDir()
	store := &mockStore{}
	r := &mockRunner{changed: intPtr(0)}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), r, store, workDir, true)
	d.runOnce(context.Background()) // sha_change

	r.changed = intPtr(1) // someone deleted a managed file
	if err := d.runOnce(context.Background()); err != nil {
		t.Fatalf("reconcile runOnce: %v", err)
	}

	if r.calls != 2 {
		t.Fatalf("runner called %d times, want 2", r.calls)
	}
	if want := filepath.Join(workDir, "current"); r.lastDir() != want {
		t.Errorf("reconcile ran in %q, want %q", r.lastDir(), want)
	}
	rec := store.records[len(store.records)-1]
	if rec.Trigger != "reconcile" || rec.SHA != testSHA || rec.Status != "success" {
		t.Errorf("record = %+v, want success/reconcile on %s", rec, testSHA)
	}
	if rec.ChangedCount == nil || *rec.ChangedCount != 1 {
		t.Errorf("changed_count = %v, want 1 (drift)", rec.ChangedCount)
	}
}

func TestRunOnce_ReconcileDisabled_NoRunOnSameSHA(t *testing.T) {
	store := &mockStore{}
	r := &mockRunner{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), r, store, t.TempDir(), false)
	d.runOnce(context.Background())
	d.runOnce(context.Background())

	if r.calls != 1 {
		t.Errorf("runner called %d times, want 1 (no reconcile)", r.calls)
	}
	if len(store.records) != 1 {
		t.Errorf("state written %d times, want 1", len(store.records))
	}
}

func TestRunOnce_ReconcileFailure_KeepsLastSHA(t *testing.T) {
	workDir := t.TempDir()
	store := &mockStore{}
	r := &mockRunner{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), r, store, workDir, true)
	d.runOnce(context.Background())

	r.err = fmt.Errorf("task failed")
	if err := d.runOnce(context.Background()); err == nil {
		t.Error("failed reconcile should return an error")
	}

	rec := store.records[len(store.records)-1]
	if rec.Status != "failed" || rec.Trigger != "reconcile" {
		t.Errorf("record = %+v, want failed/reconcile", rec)
	}
	if d.lastSHA != testSHA || readAnchorSHA(t, workDir) != testSHA {
		t.Errorf("lastSHA = %q, .anchor_sha = %q; want both %q", d.lastSHA, readAnchorSHA(t, workDir), testSHA)
	}
}

func TestRunOnce_FailedNewSHA_NeverReachesCurrent(t *testing.T) {
	workDir := t.TempDir()
	store := &mockStore{}
	r := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, nil)
	d := newDaemon(t, s3c, r, store, workDir, true)
	d.runOnce(context.Background()) // A applied

	s3c.flipTo(testSHA2)
	r.err = fmt.Errorf("playbook error")
	d.runOnce(context.Background()) // B fails

	if want := filepath.Join(workDir, "staging", testSHA2); r.lastDir() != want {
		t.Errorf("B applied in %q, want %q", r.lastDir(), want)
	}
	rec := store.records[len(store.records)-1]
	if rec.Status != "failed" || rec.Trigger != "sha_change" || rec.SHA != testSHA2 {
		t.Errorf("record = %+v, want failed/sha_change on B", rec)
	}
	if got := readAnchorSHA(t, workDir); got != testSHA {
		t.Errorf("current/.anchor_sha = %q, want %q (failed tree must not be promoted)", got, testSHA)
	}
	if d.lastSHA != testSHA {
		t.Errorf("lastSHA = %q, want %q", d.lastSHA, testSHA)
	}
	if _, err := os.Stat(filepath.Join(workDir, "staging", testSHA2)); !os.IsNotExist(err) {
		t.Error("failed staging tree should be deleted")
	}

	r.err = nil
	d.runOnce(context.Background()) // B retried as sha_change, not a reconcile of A
	rec = store.records[len(store.records)-1]
	if rec.Trigger != "sha_change" || rec.SHA != testSHA2 || rec.Status != "success" {
		t.Errorf("retry record = %+v, want success/sha_change on B", rec)
	}
}

func TestNew_LoadsLastSHAFromDisk(t *testing.T) {
	workDir := t.TempDir()
	s3c := s3WithTree(testSHA, testNode, nil)
	d1 := newDaemon(t, s3c, &mockRunner{}, &mockStore{}, workDir, true)
	d1.runOnce(context.Background())

	// restart: a new daemon on the same working dir
	store := &mockStore{}
	d2 := newDaemon(t, s3c, &mockRunner{}, store, workDir, true)
	if d2.lastSHA != testSHA {
		t.Fatalf("lastSHA after restart = %q, want %q", d2.lastSHA, testSHA)
	}
	d2.runOnce(context.Background())
	if store.records[0].Trigger != "reconcile" {
		t.Errorf("first tick after restart: trigger = %q, want reconcile", store.records[0].Trigger)
	}
}

func TestNew_NoTreeOnDisk_EmptyLastSHA(t *testing.T) {
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), &mockRunner{}, &mockStore{}, t.TempDir(), true)
	if d.lastSHA != "" {
		t.Errorf("lastSHA = %q, want empty on a fresh working dir", d.lastSHA)
	}
}

func TestRunOnce_CanarySkip_ReconcilesLastSHA(t *testing.T) {
	workDir := t.TempDir()
	store := &mockStore{}
	r := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, nil)
	d := newDaemon(t, s3c, r, store, workDir, true)
	d.runOnce(context.Background()) // A applied

	s3c.flipTo(testSHA2)
	s3c.objects[fmt.Sprintf("commits/%s/canary/%s.txt", testSHA2, testNode)] = []byte("other-host.example.com\n")
	d.runOnce(context.Background())

	if want := filepath.Join(workDir, "current"); r.lastDir() != want {
		t.Errorf("ran in %q, want %q (reconcile A)", r.lastDir(), want)
	}
	rec := store.records[len(store.records)-1]
	if rec.Status != "success" || rec.Trigger != "reconcile" || rec.SHA != testSHA {
		t.Errorf("record = %+v, want success/reconcile on A", rec)
	}
	for _, rr := range store.records {
		if rr.Status == "skipped" {
			t.Error("no skipped record expected when reconcile runs")
		}
	}
}

func TestRunOnce_S3Error_ReconcilesLastSHA(t *testing.T) {
	workDir := t.TempDir()
	store := &mockStore{}
	r := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, nil)
	d := newDaemon(t, s3c, r, store, workDir, true)
	d.runOnce(context.Background())

	s3c.err = fmt.Errorf("connection refused")
	if err := d.runOnce(context.Background()); err != nil {
		t.Errorf("successful reconcile after S3 error should return nil, got %v", err)
	}
	if r.calls != 2 || r.lastDir() != filepath.Join(workDir, "current") {
		t.Errorf("expected a reconcile run in current/, calls=%d dir=%q", r.calls, r.lastDir())
	}
}

func TestRunOnce_DownloadFailure_ReconcilesLastSHA(t *testing.T) {
	workDir := t.TempDir()
	store := &mockStore{}
	r := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, nil)
	d := newDaemon(t, s3c, r, store, workDir, true)
	d.runOnce(context.Background())

	s3c.objects["current"] = []byte(testSHA2) // B has no tree: node file missing
	d.runOnce(context.Background())

	rec := store.records[len(store.records)-1]
	if rec.Trigger != "reconcile" || rec.SHA != testSHA {
		t.Errorf("record = %+v, want reconcile on A", rec)
	}
	if _, err := os.Stat(filepath.Join(workDir, "staging", testSHA2)); !os.IsNotExist(err) {
		t.Error("staging for the failed download should be deleted")
	}
}

// ── concurrency and splay ────────────────────────────────────────────────────

type slowRunner struct {
	active, maxActive, calls atomic.Int32
}

func (s *slowRunner) Apply(_ context.Context, _, _, _ string) (runner.Result, error) {
	n := s.active.Add(1)
	for {
		m := s.maxActive.Load()
		if n <= m || s.maxActive.CompareAndSwap(m, n) {
			break
		}
	}
	s.calls.Add(1)
	time.Sleep(5 * time.Millisecond)
	s.active.Add(-1)
	return runner.Result{ChangedCount: intPtr(0)}, nil
}

func (s *slowRunner) Check(context.Context, string, string, string, io.Writer) (runner.Result, error) {
	return runner.Result{}, nil
}

func TestRun_NeverOverlapsRuns(t *testing.T) {
	r := &slowRunner{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), r, &mockStore{}, t.TempDir(), true)
	d.cfg.Daemon.PollInterval = time.Millisecond // ticks fire faster than a run takes

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	d.Run(ctx)

	if r.calls.Load() < 2 {
		t.Fatalf("expected several runs, got %d", r.calls.Load())
	}
	if r.maxActive.Load() != 1 {
		t.Errorf("max concurrent runs = %d, want 1", r.maxActive.Load())
	}
}

func TestSplay_WithinTenPercent(t *testing.T) {
	interval := 10 * time.Minute
	for i := 0; i < 1000; i++ {
		if s := splay(interval); s < 0 || s >= interval/10 {
			t.Fatalf("splay = %v, want [0, %v)", s, interval/10)
		}
	}
	if s := splay(5 * time.Nanosecond); s != 0 {
		t.Errorf("splay of a tiny interval = %v, want 0", s)
	}
}

// ── --dry (specs/09_dry_run.md) ──────────────────────────────────────────────

func dryDaemon(t *testing.T, s3c *mockS3, r *mockRunner, store *mockStore) (*Daemon, string) {
	t.Helper()
	workDir := t.TempDir()
	return newDaemon(t, s3c, r, store, workDir, true), workDir
}

func TestDry_ExitCodes(t *testing.T) {
	cases := []struct {
		name    string
		changed *int
		err     error
		want    int
	}{
		{"in sync", intPtr(0), nil, 0},
		{"would change", intPtr(2), nil, 2},
		{"check failed", intPtr(0), fmt.Errorf("exit 2"), 1},
		{"no recap", nil, nil, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &mockRunner{changed: c.changed, err: c.err}
			store := &mockStore{}
			d, workDir := dryDaemon(t, s3WithTree(testSHA, testNode, nil), r, store)

			var out strings.Builder
			if got := d.Dry(context.Background(), &out); got != c.want {
				t.Errorf("exit = %d, want %d", got, c.want)
			}
			if r.checks != 1 || r.calls != 0 {
				t.Errorf("checks=%d applies=%d, want 1 and 0", r.checks, r.calls)
			}
			if len(store.records) != 0 {
				t.Errorf("dry wrote %d state records, want 0", len(store.records))
			}
			if want := filepath.Join(workDir, "dry", testSHA); r.lastDir() != want {
				t.Errorf("check ran in %q, want %q", r.lastDir(), want)
			}
			if _, err := os.Stat(filepath.Join(workDir, "dry")); !os.IsNotExist(err) {
				t.Error("dry scratch dir should be removed")
			}
			if _, err := os.Stat(filepath.Join(workDir, "current")); !os.IsNotExist(err) {
				t.Error("dry must not create current/")
			}
			if !strings.Contains(out.String(), "check output") {
				t.Errorf("ansible output not streamed: %q", out.String())
			}
		})
	}
}

func TestDry_ChecksLastSHAWhenCanarySkips(t *testing.T) {
	r := &mockRunner{changed: intPtr(0)}
	s3c := s3WithTree(testSHA, testNode, nil)
	d, workDir := dryDaemon(t, s3c, r, &mockStore{})
	d.runOnce(context.Background()) // A applied

	s3c.flipTo(testSHA2)
	s3c.objects[fmt.Sprintf("commits/%s/canary/%s.txt", testSHA2, testNode)] = []byte("other-host.example.com\n")
	d.Dry(context.Background(), io.Discard)

	if want := filepath.Join(workDir, "dry", testSHA); r.lastDir() != want {
		t.Errorf("check ran in %q, want %q (last_sha)", r.lastDir(), want)
	}
	if readAnchorSHA(t, workDir) != testSHA {
		t.Error("dry must not touch current/.anchor_sha")
	}
}

func TestDry_ChecksNewSHAWhenCanaryAdmits(t *testing.T) {
	r := &mockRunner{changed: intPtr(0)}
	s3c := s3WithTree(testSHA, testNode, nil)
	d, workDir := dryDaemon(t, s3c, r, &mockStore{})
	d.runOnce(context.Background()) // A applied

	s3c.flipTo(testSHA2)
	d.Dry(context.Background(), io.Discard)

	if want := filepath.Join(workDir, "dry", testSHA2); r.lastDir() != want {
		t.Errorf("check ran in %q, want %q (new sha)", r.lastDir(), want)
	}
	if d.lastSHA != testSHA {
		t.Errorf("dry changed lastSHA to %q", d.lastSHA)
	}
}

func TestDry_NoDesiredState(t *testing.T) {
	r := &mockRunner{}
	s3c := s3WithTree(testSHA, testNode, map[string][]byte{
		fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode): []byte(""),
	})
	d, _ := dryDaemon(t, s3c, r, &mockStore{})

	var out strings.Builder
	if got := d.Dry(context.Background(), &out); got != 0 {
		t.Errorf("exit = %d, want 0", got)
	}
	if r.checks != 0 {
		t.Errorf("check ran %d times, want 0", r.checks)
	}
	if !strings.Contains(out.String(), "no desired state") {
		t.Errorf("expected explanation, got %q", out.String())
	}
}

func TestDry_S3Error(t *testing.T) {
	r := &mockRunner{}
	d, _ := dryDaemon(t, &mockS3{err: fmt.Errorf("connection refused")}, r, &mockStore{})
	if got := d.Dry(context.Background(), io.Discard); got != 1 {
		t.Errorf("exit = %d, want 1", got)
	}
	if r.checks != 0 {
		t.Error("no check expected when current is unreadable")
	}
}

// ── shutdown (specs/03_daemon_loop.md § Shutdown) ────────────────────────────

// signalDuringRunRunner simulates SIGTERM arriving mid-run: it cancels the
// daemon's context while "ansible" is running and records whether the run's
// own context was cancelled with it.
type signalDuringRunRunner struct {
	cancel    context.CancelFunc
	runCtxErr error
	calls     int
}

func (s *signalDuringRunRunner) Apply(ctx context.Context, _, _, _ string) (runner.Result, error) {
	s.calls++
	s.cancel() // shutdown signal arrives
	time.Sleep(5 * time.Millisecond)
	s.runCtxErr = ctx.Err()
	if s.runCtxErr != nil {
		return runner.Result{}, s.runCtxErr // a real CommandContext child would be killed here
	}
	return runner.Result{ChangedCount: intPtr(0)}, nil
}

func (s *signalDuringRunRunner) Check(context.Context, string, string, string, io.Writer) (runner.Result, error) {
	return runner.Result{}, nil
}

type ctxStore struct {
	writeCtxErrs []error
	records      []state.Record
}

func (c *ctxStore) Write(ctx context.Context, r state.Record) error {
	c.writeCtxErrs = append(c.writeCtxErrs, ctx.Err())
	c.records = append(c.records, r)
	return nil
}

func TestShutdown_InFlightRunFinishesAndIsRecorded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(d *Daemon) // prepare a sha_change or a reconcile tick
	}{
		{"sha_change", func(d *Daemon) {}},
		{"reconcile", func(d *Daemon) {
			// apply once with a plain runner so the next tick reconciles
			r := d.runner
			d.runner = &mockRunner{}
			d.runOnce(context.Background())
			d.runner = r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &signalDuringRunRunner{cancel: cancel}
			store := &ctxStore{}
			cfg := &config.Config{Daemon: config.DaemonConfig{
				Node: testNode, PollInterval: time.Minute, WorkingDir: t.TempDir(), Reconcile: true,
			}}
			d, err := New(cfg, s3WithTree(testSHA, testNode, nil), r, store, &mockInspector{}, testID, testPublicKey)
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(d)
			store.records, store.writeCtxErrs = nil, nil

			if err := d.runOnce(ctx); err != nil {
				t.Errorf("runOnce: %v", err)
			}
			if r.runCtxErr != nil {
				t.Errorf("run context was cancelled by the shutdown signal: %v", r.runCtxErr)
			}
			if len(store.records) != 1 || store.records[0].Status != "success" {
				t.Fatalf("records = %+v, want one success", store.records)
			}
			if store.writeCtxErrs[0] != nil {
				t.Errorf("state write got a cancelled context: %v", store.writeCtxErrs[0])
			}
		})
	}
}

// ── networking (spec 10) ──────────────────────────────────────────────────────

func TestNetworking_OnEveryRecord(t *testing.T) {
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)
	cases := map[string]struct {
		s3c    *mockS3
		runner *mockRunner
		status string
	}{
		"success": {s3WithTree(testSHA, testNode, nil), &mockRunner{}, "success"},
		"failed":  {s3WithTree(testSHA, testNode, nil), &mockRunner{err: fmt.Errorf("boom")}, "failed"},
		"skipped": {s3WithTree(testSHA, testNode, map[string][]byte{canaryKey: []byte("")}), &mockRunner{}, "skipped"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &mockStore{}
			d := newTestDaemon(t, tc.s3c, tc.runner, store)
			insp := &mockInspector{n: testNetworking}
			d.inspector = insp

			d.runOnce(context.Background())

			if len(store.records) != 1 || store.records[0].Status != tc.status {
				t.Fatalf("records = %+v, want one %s", store.records, tc.status)
			}
			if store.records[0].Networking != testNetworking {
				t.Errorf("networking = %+v, want the inspector's value", store.records[0].Networking)
			}
			if insp.calls != 1 {
				t.Errorf("inspector called %d times, want 1 (fresh per write)", insp.calls)
			}
		})
	}
}

func TestNetworking_CollectedFreshOnEachWrite(t *testing.T) {
	store := &mockStore{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), &mockRunner{}, store, t.TempDir(), true)
	insp := &mockInspector{n: testNetworking}
	d.inspector = insp

	d.runOnce(context.Background()) // sha_change
	d.runOnce(context.Background()) // reconcile

	if len(store.records) != 2 || insp.calls != 2 {
		t.Errorf("records = %d, inspector calls = %d; want 2 and 2", len(store.records), insp.calls)
	}
}

func TestNetworking_InspectError_RecordWrittenWithout(t *testing.T) {
	store := &mockStore{}
	d := newTestDaemon(t, s3WithTree(testSHA, testNode, nil), &mockRunner{}, store)
	d.inspector = &mockInspector{err: fmt.Errorf("netlink exploded")}

	if err := d.runOnce(context.Background()); err != nil {
		t.Fatalf("runOnce = %v; a collection error must not fail the run", err)
	}
	if len(store.records) != 1 || store.records[0].Status != "success" {
		t.Fatalf("records = %+v, want one success", store.records)
	}
	if store.records[0].Networking != nil {
		t.Errorf("networking = %+v, want nil after a collection error", store.records[0].Networking)
	}
	if d.lastSHA != testSHA {
		t.Errorf("lastSHA = %q; the run must still promote", d.lastSHA)
	}
}

// ── public key (spec 12) ──────────────────────────────────────────────────────

func TestPublicKey_OnEveryRecord(t *testing.T) {
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)
	cases := map[string]struct {
		s3c    *mockS3
		runner *mockRunner
		status string
	}{
		"success": {s3WithTree(testSHA, testNode, nil), &mockRunner{}, "success"},
		"failed":  {s3WithTree(testSHA, testNode, nil), &mockRunner{err: fmt.Errorf("boom")}, "failed"},
		"skipped": {s3WithTree(testSHA, testNode, map[string][]byte{canaryKey: []byte("")}), &mockRunner{}, "skipped"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &mockStore{}
			d := newTestDaemon(t, tc.s3c, tc.runner, store)

			d.runOnce(context.Background())

			if len(store.records) != 1 || store.records[0].Status != tc.status {
				t.Fatalf("records = %+v, want one %s", store.records, tc.status)
			}
			if store.records[0].PublicKey != testPublicKey {
				t.Errorf("public_key = %q, want %q", store.records[0].PublicKey, testPublicKey)
			}
		})
	}
}

func TestPublicKey_OnReconcileRecord(t *testing.T) {
	store := &mockStore{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), &mockRunner{}, store, t.TempDir(), true)

	d.runOnce(context.Background()) // sha_change
	d.runOnce(context.Background()) // reconcile

	if len(store.records) != 2 {
		t.Fatalf("records = %d, want 2", len(store.records))
	}
	if store.records[1].Trigger != "reconcile" || store.records[1].PublicKey != testPublicKey {
		t.Errorf("reconcile record = %+v, want trigger=reconcile with the public key", store.records[1])
	}
}

// ── host identity (spec 13) ───────────────────────────────────────────────────

func TestID_OnEveryRecord(t *testing.T) {
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)
	cases := map[string]struct {
		s3c    *mockS3
		runner *mockRunner
		status string
	}{
		"success": {s3WithTree(testSHA, testNode, nil), &mockRunner{}, "success"},
		"failed":  {s3WithTree(testSHA, testNode, nil), &mockRunner{err: fmt.Errorf("boom")}, "failed"},
		"skipped": {s3WithTree(testSHA, testNode, map[string][]byte{canaryKey: []byte("")}), &mockRunner{}, "skipped"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &mockStore{}
			d := newTestDaemon(t, tc.s3c, tc.runner, store)

			d.runOnce(context.Background())

			if len(store.records) != 1 || store.records[0].Status != tc.status {
				t.Fatalf("records = %+v, want one %s", store.records, tc.status)
			}
			if store.records[0].ID != testID {
				t.Errorf("id = %q, want %q", store.records[0].ID, testID)
			}
		})
	}
}

func TestID_OnReconcileRecord(t *testing.T) {
	store := &mockStore{}
	d := newDaemon(t, s3WithTree(testSHA, testNode, nil), &mockRunner{}, store, t.TempDir(), true)

	d.runOnce(context.Background()) // sha_change
	d.runOnce(context.Background()) // reconcile

	if len(store.records) != 2 {
		t.Fatalf("records = %d, want 2", len(store.records))
	}
	if store.records[1].Trigger != "reconcile" || store.records[1].ID != testID {
		t.Errorf("reconcile record = %+v, want trigger=reconcile with the id", store.records[1])
	}
}

// canaryRun runs one tick with the given canary file and reports whether the
// host applied.
func canaryRun(t *testing.T, canary string) bool {
	t.Helper()
	canaryKey := fmt.Sprintf("commits/%s/canary/%s.txt", testSHA, testNode)
	r := &mockRunner{}
	d := newTestDaemon(t, s3WithTree(testSHA, testNode, map[string][]byte{canaryKey: []byte(canary)}), r, &mockStore{})
	d.runOnce(context.Background())
	return r.calls == 1
}

func TestCanary_ByID(t *testing.T) {
	otherID := "8be0d47" + testID[7:]
	cases := []struct {
		name   string
		canary string
		admit  bool
	}{
		{"full id", testID + "\n", true},
		{"7-character prefix", testID[:7] + "\n", true},
		{"longer prefix", testID[:12] + "\n", true},
		{"prefix with whitespace", "  " + testID[:7] + "  \n", true},
		{"listed among other hosts", "other-host.example.com\n" + otherID[:7] + "\n" + testID[:9] + "\n", true},
		{"6 characters is too short", testID[:6] + "\n", false},
		{"another host's id", otherID + "\n", false},
		{"another host's prefix", otherID[:7] + "\n", false},
		{"uppercase is not an id", strings.ToUpper(testID[:7]) + "\n", false},
		{"id with a suffix", testID + "0\n", false},
		{"not a prefix", testID[1:8] + "\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canaryRun(t, tc.canary); got != tc.admit {
				t.Errorf("canary %q: applied = %v, want %v", tc.canary, got, tc.admit)
			}
		})
	}
}

func TestCanary_HostnameStillMatches(t *testing.T) {
	hostname, _ := os.Hostname()
	if !canaryRun(t, hostname+"\n") {
		t.Error("a canary line with this host's hostname must still apply")
	}
}
