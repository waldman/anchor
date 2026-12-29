package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/waldman/anchor/config"
)

func newTestRunner(playbookBin, secretPrefix string) Runner {
	return newTestRunnerWithKey(playbookBin, secretPrefix, "")
}

func newTestRunnerWithKey(playbookBin, secretPrefix, hostKeyPath string) Runner {
	id := ""
	if hostKeyPath != "" {
		id = testID
	}
	return newTestRunnerWithIdentity(playbookBin, secretPrefix, hostKeyPath, id)
}

const testID = "3f9a2c1e5b7d40a8c6e2f1b9d3a7c5e8f0b2d4a6c8e1f3b5d7a9c0e2f4b6d8a1"

func newTestRunnerWithIdentity(playbookBin, secretPrefix, hostKeyPath, id string) Runner {
	return New(&config.Config{
		Ansible: config.AnsibleConfig{PlaybookBin: playbookBin},
		Secrets: config.SecretsConfig{Prefix: secretPrefix},
		State:   config.StateConfig{DynamoDBTable: "fleet-state"},
		AWS:     config.AWSConfig{Region: "us-east-1"},
	}, hostKeyPath, id)
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%q not found in PATH: %v", name, err)
	}
	return path
}

// argsRecorder writes a shell script that dumps "$@" to a file and exits 0.
// Returns (scriptPath, argsFile). The test reads argsFile to inspect the
// args the runner passed to the "ansible-playbook" binary.
func argsRecorder(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	script := filepath.Join(dir, "record.sh")
	content := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\n"
	if err := os.WriteFile(script, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	return script, argsFile
}

func TestAnsibleRunner_Success(t *testing.T) {
	dir := t.TempDir()
	r := newTestRunner(mustLookPath(t, "true"), "")
	res, err := r.Apply(context.Background(), dir, "home/production/web", "web-01.example.com")
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if res.Duration < 0 {
		t.Errorf("duration should be >= 0, got %v", res.Duration)
	}
}

func TestAnsibleRunner_Failure(t *testing.T) {
	dir := t.TempDir()
	r := newTestRunner(mustLookPath(t, "false"), "")
	_, err := r.Apply(context.Background(), dir, "home/production/web", "web-01.example.com")
	if err == nil {
		t.Fatal("expected error from false, got nil")
	}
}

func TestAnsibleRunner_WorkingDir(t *testing.T) {
	// Verify the runner uses treeDir as working directory.
	// The script prints its cwd; we verify it matches treeDir.
	treeDir := t.TempDir()

	script := filepath.Join(t.TempDir(), "check-cwd.sh")
	// Script exits 0 only if $PWD == treeDir
	content := "#!/bin/sh\n[ \"$PWD\" = \"" + treeDir + "\" ]\n"
	if err := os.WriteFile(script, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}

	r := newTestRunner(script, "")
	_, err := r.Apply(context.Background(), treeDir, "home/prod/web", "host-01")
	if err != nil {
		t.Fatalf("expected cwd to be treeDir, got error: %v", err)
	}
}

func TestAnsibleRunner_NotFound(t *testing.T) {
	r := newTestRunner("/does/not/exist/ansible-playbook", "")
	_, err := r.Apply(context.Background(), t.TempDir(), "home/prod/web", "host-01")
	if err == nil {
		t.Fatal("expected error for missing binary, got nil")
	}
}

func TestAnsibleRunner_InjectsAnchorNode(t *testing.T) {
	script, argsFile := argsRecorder(t)
	r := newTestRunner(script, "")
	if _, err := r.Apply(context.Background(), t.TempDir(), "home/production/web", "host-01"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	args := string(data)
	if !strings.Contains(args, "anchor_node=home/production/web\n") {
		t.Errorf("expected anchor_node extra-var, got:\n%s", args)
	}
	if strings.Contains(args, "anchor_secret_prefix=") {
		t.Errorf("did not expect anchor_secret_prefix (empty prefix), got:\n%s", args)
	}
}

func TestAnsibleRunner_InjectsStateTableAndRegion(t *testing.T) {
	runs := map[string]func(Runner, string) error{
		"apply": func(r Runner, dir string) error {
			_, err := r.Apply(context.Background(), dir, "home/production/web", "host-01")
			return err
		},
		"dry": func(r Runner, dir string) error {
			_, err := r.Check(context.Background(), dir, "home/production/web", "host-01", io.Discard)
			return err
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			script, argsFile := argsRecorder(t)
			if err := run(newTestRunner(script, ""), t.TempDir()); err != nil {
				t.Fatalf("run: %v", err)
			}
			data, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read args: %v", err)
			}
			for _, want := range []string{"anchor_state_table=fleet-state\n", "anchor_aws_region=us-east-1\n"} {
				if !strings.Contains(string(data), want) {
					t.Errorf("expected %q, got:\n%s", want, data)
				}
			}
		})
	}
}

func TestAnsibleRunner_InjectsSecretPrefixWhenSet(t *testing.T) {
	script, argsFile := argsRecorder(t)
	r := newTestRunner(script, "anchor")
	if _, err := r.Apply(context.Background(), t.TempDir(), "home/production/web", "host-01"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	args := string(data)
	if !strings.Contains(args, "anchor_secret_prefix=anchor\n") {
		t.Errorf("expected anchor_secret_prefix extra-var, got:\n%s", args)
	}
}

func TestAnsibleRunner_PassesConfiguredAWSSettings(t *testing.T) {
	keys := config.AWSConfig{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "example/secret"}
	both := keys
	both.Profile = "fleet"
	cases := map[string]struct {
		aws  config.AWSConfig
		want string
	}{
		"keys":               {keys, "AKIDEXAMPLE|example/secret||us-east-1"},
		"profile":            {config.AWSConfig{Profile: "fleet"}, "||fleet|us-east-1"},
		"keys win":           {both, "AKIDEXAMPLE|example/secret||us-east-1"},
		"nothing set":        {config.AWSConfig{}, "|||us-east-1"},
		"key without secret": {config.AWSConfig{AccessKeyID: "AKIDEXAMPLE"}, "|||us-east-1"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, v := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_PROFILE"} {
				t.Setenv(v, "")
			}
			t.Setenv("AWS_DEFAULT_REGION", "eu-west-1") // anchor.toml wins
			t.Setenv("ANCHOR_TEST_INHERITED", "yes")
			dir := t.TempDir()
			out, script := filepath.Join(dir, "out"), filepath.Join(dir, "env.sh")
			body := `#!/bin/sh
printf '%s' "$AWS_ACCESS_KEY_ID|$AWS_SECRET_ACCESS_KEY|$AWS_PROFILE|$AWS_DEFAULT_REGION" > ` + out + `
printf '%s' "$ANCHOR_TEST_INHERITED" > ` + out + `.inherited
printf '%s' "$*" > ` + out + `.args
`
			if err := os.WriteFile(script, []byte(body), 0755); err != nil {
				t.Fatal(err)
			}
			tc.aws.Region = "us-east-1"
			r := New(&config.Config{Ansible: config.AnsibleConfig{PlaybookBin: script}, AWS: tc.aws}, "", "")
			if _, err := r.Apply(context.Background(), dir, "home/production/web", "host-01"); err != nil {
				t.Fatalf("apply: %v", err)
			}
			read := func(suffix string) string {
				data, err := os.ReadFile(out + suffix)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			if got := read(""); got != tc.want {
				t.Errorf("key|secret|profile|region = %q, want %q", got, tc.want)
			}
			if read(".inherited") != "yes" {
				t.Error("the daemon's own environment was not inherited")
			}
			if strings.Contains(read(".args"), "example/secret") {
				t.Error("the secret key must never be a command argument")
			}
		})
	}
}

// ── recap parsing ────────────────────────────────────────────────────────────

const recapChanged = `PLAY [web] *********************************************************

TASK [nginx : install] *********************************************
changed: [web-01.example.com]

PLAY RECAP *********************************************************
web-01.example.com         : ok=12   changed=3    unreachable=0    failed=0    skipped=2    rescued=0    ignored=0
`

const recapClean = `PLAY RECAP *********************************************************
web-01.example.com         : ok=12   changed=0    unreachable=0    failed=0    skipped=2    rescued=0    ignored=0
`

func TestParseRecap(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   *int
	}{
		{"changed", recapChanged, intPtr(3)},
		{"clean", recapClean, intPtr(0)},
		{"no recap (json callback)", `{"plays": [], "stats": {}}`, nil},
		{"changed= before recap ignored", "debug: changed=9\n", nil},
		{"empty", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseRecap(c.output)
			switch {
			case c.want == nil && got != nil:
				t.Errorf("got %d, want nil", *got)
			case c.want != nil && got == nil:
				t.Errorf("got nil, want %d", *c.want)
			case c.want != nil && *got != *c.want:
				t.Errorf("got %d, want %d", *got, *c.want)
			}
		})
	}
}

func intPtr(n int) *int { return &n }

// outputScript writes a script that prints output and its args, then exits with code.
func outputScript(t *testing.T, output string, code int) (string, string) {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	outFile := filepath.Join(dir, "out.txt")
	if err := os.WriteFile(outFile, []byte(output), 0644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "play.sh")
	content := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\ncat " + outFile + "\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(script, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	return script, argsFile
}

func TestAnsibleRunner_ApplyReportsChangedCount(t *testing.T) {
	script, argsFile := outputScript(t, recapChanged, 0)
	res, err := newTestRunner(script, "").Apply(context.Background(), t.TempDir(), "home/production/web", "host-01")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.ChangedCount == nil || *res.ChangedCount != 3 {
		t.Errorf("ChangedCount = %v, want 3", res.ChangedCount)
	}
	args, _ := os.ReadFile(argsFile)
	if strings.Contains(string(args), "--check") {
		t.Errorf("apply must not pass --check, got:\n%s", args)
	}
}

func TestAnsibleRunner_FailedRunStillReportsChangedCount(t *testing.T) {
	script, _ := outputScript(t, recapChanged, 2)
	res, err := newTestRunner(script, "").Apply(context.Background(), t.TempDir(), "home/production/web", "host-01")
	if err == nil {
		t.Fatal("expected error for exit 2")
	}
	if res.ChangedCount == nil || *res.ChangedCount != 3 {
		t.Errorf("ChangedCount = %v, want 3 on failed run", res.ChangedCount)
	}
}

func TestAnsibleRunner_CheckPassesCheckDiffAndStreams(t *testing.T) {
	script, argsFile := outputScript(t, recapClean, 0)
	var out strings.Builder
	res, err := newTestRunner(script, "").Check(context.Background(), t.TempDir(), "home/production/web", "host-01", &out)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "--check\n") || !strings.Contains(string(args), "--diff\n") {
		t.Errorf("expected --check and --diff, got:\n%s", args)
	}
	if !strings.Contains(out.String(), "PLAY RECAP") {
		t.Errorf("expected ansible output streamed to writer, got %q", out.String())
	}
	if res.ChangedCount == nil || *res.ChangedCount != 0 {
		t.Errorf("ChangedCount = %v, want 0", res.ChangedCount)
	}
}

// ── host key and facts table (spec 12) ──────────────────────────────────────

func TestAnsibleRunner_InjectsFactsTableAndHostKey(t *testing.T) {
	runs := map[string]func(Runner, string) error{
		"apply": func(r Runner, dir string) error {
			_, err := r.Apply(context.Background(), dir, "home/production/web", "host-01")
			return err
		},
		"dry": func(r Runner, dir string) error {
			_, err := r.Check(context.Background(), dir, "home/production/web", "host-01", io.Discard)
			return err
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			script, argsFile := argsRecorder(t)
			if err := run(newTestRunnerWithKey(script, "", "/etc/anchor/host.key"), t.TempDir()); err != nil {
				t.Fatalf("run: %v", err)
			}
			data, _ := os.ReadFile(argsFile)
			for _, want := range []string{"anchor_facts_table=fleet-state-facts\n", "anchor_host_key=/etc/anchor/host.key\n"} {
				if !strings.Contains(string(data), want) {
					t.Errorf("expected %q, got:\n%s", want, data)
				}
			}
		})
	}
}

func TestAnsibleRunner_NoHostKey_FactsTableStillPassed(t *testing.T) {
	script, argsFile := argsRecorder(t)
	if _, err := newTestRunner(script, "").Check(context.Background(), t.TempDir(), "home/production/web", "host-01", io.Discard); err != nil {
		t.Fatalf("check: %v", err)
	}
	data, _ := os.ReadFile(argsFile)
	args := string(data)
	if strings.Contains(args, "anchor_host_key") {
		t.Errorf("anchor_host_key must be absent when there is no key (a --dry on a host without one), got:\n%s", args)
	}
	if !strings.Contains(args, "anchor_facts_table=fleet-state-facts\n") {
		t.Errorf("anchor_facts_table is passed on every run, got:\n%s", args)
	}
	if strings.Contains(args, "anchor_id") {
		t.Errorf("anchor_id must be absent when there is no key, got:\n%s", args)
	}
}

// ── host identity (spec 13) ──────────────────────────────────────────────────

func TestAnsibleRunner_InjectsAnchorID(t *testing.T) {
	runs := map[string]func(Runner, string) error{
		"apply": func(r Runner, dir string) error {
			_, err := r.Apply(context.Background(), dir, "home/production/web", "host-01")
			return err
		},
		"dry": func(r Runner, dir string) error {
			_, err := r.Check(context.Background(), dir, "home/production/web", "host-01", io.Discard)
			return err
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			script, argsFile := argsRecorder(t)
			if err := run(newTestRunnerWithIdentity(script, "", "/etc/anchor/host.key", testID), t.TempDir()); err != nil {
				t.Fatalf("run: %v", err)
			}
			data, _ := os.ReadFile(argsFile)
			if want := "anchor_id=" + testID + "\n"; !strings.Contains(string(data), want) {
				t.Errorf("expected %q, got:\n%s", want, data)
			}
		})
	}
}
