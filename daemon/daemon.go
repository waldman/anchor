package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/waldman/anchor/config"
	"github.com/waldman/anchor/runner"
	"github.com/waldman/anchor/s3"
	"github.com/waldman/anchor/state"
)

// Version is set at release time by goreleaser (-X ldflag) from the git tag.
var Version = "dev"

const (
	triggerShaChange = "sha_change"
	triggerReconcile = "reconcile"

	// shaMarker sits at the root of current/ and names the sha of that tree.
	shaMarker = ".anchor_sha"
)

type Daemon struct {
	cfg       *config.Config
	s3        s3.Client
	runner    runner.Runner
	store     state.Store
	inspector NetworkInspector
	hostname  string
	id        string // the record's key (specs/13_host_identity.md)
	publicKey string // published in every record (specs/12_host_key.md)
	lastSHA   string // sha of the last successful run; the tree in current/
}

// NetworkInspector collects the host networking published in every record
// (specs/10_networking.md).
type NetworkInspector interface {
	Inspect() (*state.Networking, error)
}

// New builds a daemon. id and publicKey come from the host key and are written
// to every record; both are empty only for a --dry on a host without a key.
func New(cfg *config.Config, s3c s3.Client, r runner.Runner, store state.Store, inspector NetworkInspector, id, publicKey string) (*Daemon, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("get hostname: %w", err)
	}
	return &Daemon{
		cfg:       cfg,
		s3:        s3c,
		runner:    r,
		store:     store,
		inspector: inspector,
		hostname:  hostname,
		id:        id,
		publicKey: publicKey,
		lastSHA:   readLastSHA(cfg.Daemon.WorkingDir),
	}, nil
}

// readLastSHA returns the sha recorded in current/.anchor_sha, or "" when
// there is no promoted tree yet.
func readLastSHA(workingDir string) string {
	data, err := os.ReadFile(filepath.Join(workingDir, "current", shaMarker))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("cannot read last applied sha; starting without one", "error", err)
		}
		return ""
	}
	return strings.TrimSpace(string(data))
}

// RunOnce runs a single tick (see specs/03_daemon_loop.md) and returns.
// Returns an error if the run failed, or if no run happened because S3 or
// the download failed. A canary skip or an idle tick returns nil.
func (d *Daemon) RunOnce(ctx context.Context) error {
	return d.runOnce(ctx)
}

// Run runs a tick immediately, then one every poll_interval plus splay.
// Ticks are serial, so at most one run executes at any time.
// Blocks until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) {
	slog.Info("anchor starting",
		"version", Version,
		"node", d.cfg.Daemon.Node,
		"hostname", d.hostname,
		"poll_interval", d.cfg.Daemon.PollInterval,
		"reconcile", d.cfg.Daemon.Reconcile,
		"last_sha", d.lastSHA,
	)
	_ = d.runOnce(ctx)
	for {
		wait := d.cfg.Daemon.PollInterval + splay(d.cfg.Daemon.PollInterval)
		select {
		case <-time.After(wait):
			_ = d.runOnce(ctx)
		case <-ctx.Done():
			slog.Info("anchor stopping")
			return
		}
	}
}

// splay returns a random duration in [0, interval/10), so a fleet started
// together does not poll in lockstep.
func splay(interval time.Duration) time.Duration {
	limit := int64(interval / 10)
	if limit <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(limit))
}

func (d *Daemon) runOnce(ctx context.Context) error {
	sha, err := d.pollCurrent(ctx)
	if err != nil {
		slog.Error("poll failed", "error", err)
		return d.reconcileOr(ctx, err)
	}
	if sha == d.lastSHA {
		slog.Debug("no change", "sha", sha)
		return d.reconcileOr(ctx, nil)
	}

	slog.Info("new sha detected", "sha", sha, "previous", d.lastSHA)

	if !d.canaryAdmits(ctx, sha) {
		if d.canReconcile() {
			slog.Info("canary: holding at last applied sha", "sha", sha, "last_sha", d.lastSHA)
			return d.reconcile(ctx)
		}
		d.writeState(ctx, state.Record{
			Hostname: d.hostname, Node: d.cfg.Daemon.Node, SHA: sha,
			Status: "skipped", ApplyTime: time.Now().UTC(), DaemonVersion: Version,
		})
		return nil
	}

	stagingDir := filepath.Join(d.cfg.Daemon.WorkingDir, "staging", sha)
	if err := d.downloadTree(ctx, sha, stagingDir); err != nil {
		slog.Error("fetch tree failed", "sha", sha, "error", err)
		return d.reconcileOr(ctx, err)
	}
	return d.applyNew(ctx, sha, stagingDir)
}

// canReconcile reports whether a reconcile run is possible this tick.
func (d *Daemon) canReconcile() bool {
	return d.cfg.Daemon.Reconcile && d.lastSHA != ""
}

// reconcileOr reconciles if possible; otherwise it returns cause unchanged.
func (d *Daemon) reconcileOr(ctx context.Context, cause error) error {
	if d.canReconcile() {
		return d.reconcile(ctx)
	}
	return cause
}

// canaryAdmits reports whether this host should apply sha. A canary S3 error
// is a skip (safe default, specs/04_canary.md).
func (d *Daemon) canaryAdmits(ctx context.Context, sha string) bool {
	admit, err := d.checkCanary(ctx, sha)
	if err != nil {
		slog.Error("canary check error, treating as skip", "sha", sha, "error", err)
		return false
	}
	if !admit {
		slog.Info("canary: sha not for this host", "sha", sha, "hostname", d.hostname)
	}
	return admit
}

// applyNew runs a freshly downloaded tree from staging and promotes it to
// current/ only on success, so current/ always holds a known-good tree.
func (d *Daemon) applyNew(ctx context.Context, sha, stagingDir string) error {
	ctx = runContext(ctx)
	res, applyErr := d.runner.Apply(ctx, stagingDir, d.cfg.Daemon.Node, d.hostname)
	if applyErr != nil {
		os.RemoveAll(stagingDir)
		slog.Error("apply failed", "sha", sha, "trigger", triggerShaChange, "error", applyErr)
		d.writeRun(ctx, sha, triggerShaChange, res, applyErr)
		return applyErr
	}

	slog.Info("apply succeeded", "sha", sha, "trigger", triggerShaChange, "duration_s", int(res.Duration.Seconds()))
	d.writeRun(ctx, sha, triggerShaChange, res, nil)

	if err := d.promote(sha, stagingDir); err != nil {
		// The host is changed but current/ is not trustworthy: forget last_sha so
		// the next tick re-applies the sha as a sha_change run.
		slog.Error("promote tree failed", "sha", sha, "error", err)
		d.lastSHA = ""
		return err
	}
	d.lastSHA = sha
	return nil
}

// promote marks stagingDir with its sha and swaps it into current/.
func (d *Daemon) promote(sha, stagingDir string) error {
	defer os.RemoveAll(stagingDir) // no-op once renamed
	if err := os.WriteFile(filepath.Join(stagingDir, shaMarker), []byte(sha+"\n"), 0644); err != nil {
		return fmt.Errorf("write %s: %w", shaMarker, err)
	}
	currentDir := filepath.Join(d.cfg.Daemon.WorkingDir, "current")
	if err := os.RemoveAll(currentDir); err != nil {
		return fmt.Errorf("remove current: %w", err)
	}
	if err := os.Rename(stagingDir, currentDir); err != nil {
		return fmt.Errorf("activate tree: %w", err)
	}
	return nil
}

// reconcile re-applies last_sha from current/. It never changes last_sha.
func (d *Daemon) reconcile(ctx context.Context) error {
	ctx = runContext(ctx)
	currentDir := filepath.Join(d.cfg.Daemon.WorkingDir, "current")
	res, err := d.runner.Apply(ctx, currentDir, d.cfg.Daemon.Node, d.hostname)
	if err != nil {
		slog.Error("reconcile failed", "sha", d.lastSHA, "error", err)
		d.writeRun(ctx, d.lastSHA, triggerReconcile, res, err)
		return err
	}
	if res.ChangedCount != nil && *res.ChangedCount > 0 {
		slog.Warn("drift corrected", "sha", d.lastSHA, "changed_count", *res.ChangedCount)
	} else {
		slog.Info("reconcile succeeded", "sha", d.lastSHA, "duration_s", int(res.Duration.Seconds()))
	}
	d.writeRun(ctx, d.lastSHA, triggerReconcile, res, nil)
	return nil
}

// runContext detaches a run and its state write from the shutdown signal:
// an in-flight ansible-playbook is never killed (specs/03_daemon_loop.md).
func runContext(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}

// writeRun records the outcome of a run (success when runErr is nil).
func (d *Daemon) writeRun(ctx context.Context, sha, trigger string, res runner.Result, runErr error) {
	r := state.Record{
		Hostname: d.hostname, Node: d.cfg.Daemon.Node, SHA: sha,
		Status: "success", ApplyTime: time.Now().UTC(), DurationS: int(res.Duration.Seconds()),
		DaemonVersion: Version, Trigger: trigger, ChangedCount: res.ChangedCount,
	}
	if runErr != nil {
		r.Status = "failed"
		r.Error = runErr.Error()
	}
	d.writeState(ctx, r)
}

// Dry checks this host's desired state with ansible-playbook --check --diff
// and returns the process exit code: 0 in sync, 2 would change, 1 error.
// It never writes state and never touches current/ or staging/.
// See specs/09_dry_run.md.
func (d *Daemon) Dry(ctx context.Context, out io.Writer) int {
	sha, err := d.pollCurrent(ctx)
	if err != nil {
		fmt.Fprintf(out, "anchor: cannot read current: %v\n", err)
		return 1
	}

	candidate := d.lastSHA
	if sha != d.lastSHA && d.canaryAdmits(ctx, sha) {
		candidate = sha
	}
	if candidate == "" {
		fmt.Fprintln(out, "anchor: no desired state for this host (canary skips current and nothing was applied yet)")
		return 0
	}

	dryDir := filepath.Join(d.cfg.Daemon.WorkingDir, "dry", candidate)
	defer os.RemoveAll(filepath.Join(d.cfg.Daemon.WorkingDir, "dry"))
	if err := d.downloadTree(ctx, candidate, dryDir); err != nil {
		fmt.Fprintf(out, "anchor: %v\n", err)
		return 1
	}

	fmt.Fprintf(out, "anchor: checking sha %s\n", candidate)
	res, err := d.runner.Check(ctx, dryDir, d.cfg.Daemon.Node, d.hostname, out)
	switch {
	case err != nil:
		fmt.Fprintf(out, "anchor: check failed: %v\n", err)
		return 1
	case res.ChangedCount == nil:
		fmt.Fprintln(out, "anchor: no PLAY RECAP in ansible output; cannot tell whether the host is in sync")
		return 1
	case *res.ChangedCount > 0:
		fmt.Fprintf(out, "anchor: would change %d task(s)\n", *res.ChangedCount)
		return 2
	default:
		fmt.Fprintln(out, "anchor: in sync")
		return 0
	}
}

func (d *Daemon) pollCurrent(ctx context.Context) (string, error) {
	data, err := d.s3.GetObject(ctx, "current")
	if err != nil {
		return "", fmt.Errorf("read current: %w", err)
	}
	if data == nil {
		return "", fmt.Errorf("current file not found in S3")
	}
	return strings.TrimSpace(string(data)), nil
}

func (d *Daemon) checkCanary(ctx context.Context, sha string) (bool, error) {
	key := fmt.Sprintf("commits/%s/canary/%s.txt", sha, d.cfg.Daemon.Node)
	data, err := d.s3.GetObject(ctx, key)
	if err != nil {
		return false, err
	}
	if data == nil {
		return true, nil // absent → everyone applies
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if d.canaryLineMatches(line) {
			return true, nil
		}
	}
	return false, nil // not listed (or empty file)
}

// canaryLineMatches reports whether a canary line names this host: its
// hostname, or an id prefix of 7 to 64 lowercase hex characters
// (specs/04_canary.md).
func (d *Daemon) canaryLineMatches(line string) bool {
	if line == d.hostname {
		return true
	}
	return isIDPrefix(line) && d.id != "" && strings.HasPrefix(d.id, line)
}

// isIDPrefix reports whether s can be an id prefix: 7 to 64 lowercase hex
// characters (specs/13_host_identity.md).
func isIDPrefix(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// downloadTree copies commits/<sha>/ into dir, verifies the node file and
// writes the inventory. On error dir is removed.
func (d *Daemon) downloadTree(ctx context.Context, sha, dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	prefix := fmt.Sprintf("commits/%s/", sha)
	if err := d.s3.DownloadTree(ctx, prefix, dir); err != nil {
		os.RemoveAll(dir)
		return fmt.Errorf("download tree: %w", err)
	}

	playbook := filepath.Join(dir, "nodes", filepath.FromSlash(d.cfg.Daemon.Node)+".yml")
	if _, err := os.Stat(playbook); err != nil {
		os.RemoveAll(dir)
		return fmt.Errorf("node playbook not found in tree: nodes/%s.yml", d.cfg.Daemon.Node)
	}

	// Write inventory file for Ansible host_vars discovery.
	// A file inventory (vs inline "-i host,") lets Ansible resolve
	// host_vars/<hostname>/ relative to inventory_dir (the tree root).
	invPath := filepath.Join(dir, "inventory")
	if err := os.WriteFile(invPath, []byte(d.hostname+"\n"), 0644); err != nil {
		os.RemoveAll(dir)
		return fmt.Errorf("write inventory: %w", err)
	}
	return nil
}

func (d *Daemon) writeState(ctx context.Context, r state.Record) {
	n, err := d.inspector.Inspect()
	if err != nil {
		slog.Warn("cannot collect networking; record written without it", "error", err)
	}
	r.Networking = n
	r.ID = d.id
	r.PublicKey = d.publicKey
	if err := d.store.Write(ctx, r); err != nil {
		slog.Error("state write failed", "error", err)
	}
}
