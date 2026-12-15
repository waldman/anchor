package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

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
	r := New(mustLookPath(t, "true"), "")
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
	r := New(mustLookPath(t, "false"), "")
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

	r := New(script, "")
	_, err := r.Apply(context.Background(), treeDir, "home/prod/web", "host-01")
	if err != nil {
		t.Fatalf("expected cwd to be treeDir, got error: %v", err)
	}
}

func TestAnsibleRunner_NotFound(t *testing.T) {
	r := New("/does/not/exist/ansible-playbook", "")
	_, err := r.Apply(context.Background(), t.TempDir(), "home/prod/web", "host-01")
	if err == nil {
		t.Fatal("expected error for missing binary, got nil")
	}
}

func TestAnsibleRunner_InjectsAnchorNode(t *testing.T) {
	script, argsFile := argsRecorder(t)
	r := New(script, "")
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

func TestAnsibleRunner_InjectsSecretPrefixWhenSet(t *testing.T) {
	script, argsFile := argsRecorder(t)
	r := New(script, "anchor")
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
	res, err := New(script, "").Apply(context.Background(), t.TempDir(), "home/production/web", "host-01")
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
	res, err := New(script, "").Apply(context.Background(), t.TempDir(), "home/production/web", "host-01")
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
	res, err := New(script, "").Check(context.Background(), t.TempDir(), "home/production/web", "host-01", &out)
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
