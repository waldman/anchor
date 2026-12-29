package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/waldman/anchor/config"
)

// Runner executes ansible-playbook on the local machine.
type Runner interface {
	// Apply runs ansible-playbook for node within treeDir. The error is
	// non-nil on a non-zero exit code; Result is filled either way.
	Apply(ctx context.Context, treeDir, node, hostname string) (Result, error)

	// Check runs the same invocation with --check --diff, also streaming
	// Ansible's output to out. Used by --dry (specs/09_dry_run.md).
	Check(ctx context.Context, treeDir, node, hostname string, out io.Writer) (Result, error)
}

// Result is what a run reports besides success or failure.
type Result struct {
	Duration     time.Duration
	ChangedCount *int // nil when the recap could not be read
}

type ansibleRunner struct {
	playbookBin  string
	secretPrefix string
	stateTable   string
	factsTable   string
	hostKeyPath  string
	id           string
	awsRegion    string
	awsEnv       []string
}

// New builds a Runner. The extra-vars it passes to ansible-playbook come from
// cfg; see specs/05_runner.md. hostKeyPath is passed as anchor_host_key; empty
// when the host has no key (a --dry before the first start, spec 12). id is
// passed as anchor_id (spec 13); empty exactly when hostKeyPath is.
func New(cfg *config.Config, hostKeyPath, id string) Runner {
	return &ansibleRunner{
		playbookBin:  cfg.Ansible.PlaybookBin,
		secretPrefix: cfg.Secrets.Prefix,
		stateTable:   cfg.State.DynamoDBTable,
		factsTable:   cfg.FactsTable(),
		hostKeyPath:  hostKeyPath,
		id:           id,
		awsRegion:    cfg.AWS.Region,
		awsEnv:       awsEnv(cfg.AWS),
	}
}

// awsEnv hands the region and credentials configured in anchor.toml to
// ansible-playbook, with the same priority as config.BuildAWSConfig. They go in
// the environment because command arguments are visible to every user on the host.
func awsEnv(c config.AWSConfig) []string {
	env := []string{"AWS_DEFAULT_REGION=" + c.Region}
	if c.AccessKeyID != "" && c.SecretAccessKey != "" {
		return append(env, "AWS_ACCESS_KEY_ID="+c.AccessKeyID, "AWS_SECRET_ACCESS_KEY="+c.SecretAccessKey)
	}
	if c.Profile != "" {
		return append(env, "AWS_PROFILE="+c.Profile)
	}
	return env
}

func (r *ansibleRunner) Apply(ctx context.Context, treeDir, node, _ string) (Result, error) {
	return r.run(ctx, treeDir, node, nil, nil)
}

func (r *ansibleRunner) Check(ctx context.Context, treeDir, node, _ string, out io.Writer) (Result, error) {
	return r.run(ctx, treeDir, node, []string{"--check", "--diff"}, out)
}

// run executes ansible-playbook with extraArgs; when stream is non-nil the
// output is copied to it as well as captured.
func (r *ansibleRunner) run(ctx context.Context, treeDir, node string, extraArgs []string, stream io.Writer) (Result, error) {
	playbook := filepath.Join("nodes", filepath.FromSlash(node)+".yml")

	args := []string{
		"-i", "inventory",
		"-e", "ansible_connection=local",
		"-e", "anchor_node=" + node,
		"-e", "anchor_state_table=" + r.stateTable,
		"-e", "anchor_aws_region=" + r.awsRegion,
	}
	if r.secretPrefix != "" {
		args = append(args, "-e", "anchor_secret_prefix="+r.secretPrefix)
	}
	if r.hostKeyPath != "" {
		args = append(args, "-e", "anchor_host_key="+r.hostKeyPath)
	}
	if r.id != "" {
		args = append(args, "-e", "anchor_id="+r.id)
	}
	args = append(args, "-e", "anchor_facts_table="+r.factsTable)
	args = append(args, extraArgs...)
	args = append(args, playbook)

	cmd := exec.CommandContext(ctx, r.playbookBin, args...)
	cmd.Dir = treeDir
	cmd.Env = append(os.Environ(), r.awsEnv...)

	var captured bytes.Buffer
	var w io.Writer = &captured
	if stream != nil {
		w = io.MultiWriter(&captured, stream)
	}
	cmd.Stdout = w
	cmd.Stderr = w

	start := time.Now()
	err := cmd.Run()
	res := Result{Duration: time.Since(start), ChangedCount: parseRecap(captured.String())}

	if res.ChangedCount == nil {
		slog.Warn("no PLAY RECAP found in ansible-playbook output; changed_count unknown", "node", node)
	}

	if err != nil {
		slog.Error("ansible-playbook failed",
			"node", node,
			"duration_s", int(res.Duration.Seconds()),
			"output", captured.String(),
			"error", err,
		)
		return res, fmt.Errorf("ansible-playbook: %w", err)
	}

	slog.Info("ansible-playbook succeeded",
		"node", node,
		"duration_s", int(res.Duration.Seconds()),
		"changed_count", changedForLog(res.ChangedCount),
	)
	return res, nil
}

var recapHostLine = regexp.MustCompile(`(?m)^\S.*?:\s+ok=\d+\s+changed=(\d+)`)

// parseRecap returns the changed=N count from the PLAY RECAP block, summed
// over host lines (the inventory holds one host), or nil if there is no recap.
func parseRecap(output string) *int {
	idx := strings.LastIndex(output, "PLAY RECAP")
	if idx < 0 {
		return nil
	}
	matches := recapHostLine.FindAllStringSubmatch(output[idx:], -1)
	if len(matches) == 0 {
		return nil
	}
	total := 0
	for _, m := range matches {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return nil
		}
		total += n
	}
	return &total
}

func changedForLog(n *int) any {
	if n == nil {
		return "unknown"
	}
	return *n
}
