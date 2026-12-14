//go:build integration

package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/errdefs"
	"github.com/testcontainers/testcontainers-go"
)

func startSandbox(t *testing.T, opts Options) (*Runner, *Sandbox) {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	sandbox, err := r.Start(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sandbox.Close() })
	return r, sandbox
}

func exec(t *testing.T, sandbox *Sandbox, command string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out strings.Builder
	code, err := sandbox.Exec(ctx, command, func(chunk string) { out.WriteString(chunk) })
	if err != nil {
		t.Fatalf("exec %q: %v", command, err)
	}
	return code, out.String()
}

func TestSandboxRunsCommandsInSharedWorkspace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("repo file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, sandbox := startSandbox(t, Options{CopyDir: dir})

	if code, out := exec(t, sandbox, "cat README.md"); code != 0 || out != "repo file\n" {
		t.Fatalf("cat = %d %q", code, out)
	}
	if code, out := exec(t, sandbox, "pwd"); code != 0 || strings.TrimSpace(out) != WorkspaceDir {
		t.Fatalf("pwd = %q", out)
	}
	// State persists between commands of the same run.
	exec(t, sandbox, "echo built > artifact")
	if code, out := exec(t, sandbox, "cat artifact"); code != 0 || out != "built\n" {
		t.Fatalf("artifact = %d %q", code, out)
	}
	if code, _ := exec(t, sandbox, "test -e .git"); code == 0 {
		t.Fatal(".git must not be copied into the sandbox")
	}
	if code, out := exec(t, sandbox, "echo err >&2; exit 7"); code != 7 || out != "err\n" {
		t.Fatalf("exit = %d out=%q; want 7 with stderr captured", code, out)
	}
}

func TestSandboxIsLockedDown(t *testing.T) {
	_, sandbox := startSandbox(t, Options{PidsLimit: 64, Memory: 64 << 20})

	if _, out := exec(t, sandbox, "id -u"); strings.TrimSpace(out) != "65534" {
		t.Fatalf("uid = %q; want unprivileged 65534", out)
	}
	if _, out := exec(t, sandbox, "grep CapEff /proc/self/status"); !strings.Contains(out, "0000000000000000") {
		t.Fatalf("effective capabilities = %q; want none", out)
	}
	if _, out := exec(t, sandbox, "grep NoNewPrivs /proc/self/status"); !strings.Contains(out, "1") {
		t.Fatalf("no_new_privs = %q", out)
	}
	if code, _ := exec(t, sandbox, "wget -q -T 3 -O /dev/null http://1.1.1.1"); code == 0 {
		t.Fatal("sandbox must not have network access")
	}
	if code, _ := exec(t, sandbox, "touch /etc/pwned"); code == 0 {
		t.Fatal("unprivileged user must not write system paths")
	}
	if _, out := exec(t, sandbox, "cat /sys/fs/cgroup/pids.max 2>/dev/null || echo unknown"); !strings.Contains(out, "64") && !strings.Contains(out, "unknown") {
		t.Fatalf("pids.max = %q; want 64", out)
	}
	if _, out := exec(t, sandbox, "cat /sys/fs/cgroup/memory.max 2>/dev/null || echo unknown"); !strings.Contains(out, "67108864") && !strings.Contains(out, "unknown") {
		t.Fatalf("memory.max = %q; want 64MiB", out)
	}
}

func TestSandboxExecHonoursContext(t *testing.T) {
	_, sandbox := startSandbox(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	started := time.Now()
	_, err := sandbox.Exec(ctx, "sleep 60", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v; want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("exec took %s after its deadline", elapsed)
	}
}

func TestSandboxCloseRemovesContainer(t *testing.T) {
	r, sandbox := startSandbox(t, Options{})
	if err := sandbox.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := r.cli.ContainerInspect(context.Background(), sandbox.ID())
	if !errdefs.IsNotFound(err) {
		t.Fatalf("inspect after close err = %v; want not found", err)
	}
}
