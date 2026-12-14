// Package runner executes untrusted lab commands inside hardened, disposable
// Docker containers.
package runner

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	// WorkspaceDir is where the repository is placed inside the sandbox.
	WorkspaceDir = "/tmp/workspace"
	// SandboxUser is the unprivileged uid:gid lab commands run as ("nobody" on Alpine).
	SandboxUser = "65534:65534"

	sandboxUID       = 65534
	sandboxGID       = 65534
	defaultImage     = "alpine:3.20"
	defaultPidsLimit = 256
	defaultNanoCPUs  = 1_000_000_000
)

// keepAliveCmd keeps the sandbox running between execs.
var keepAliveCmd = []string{"/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"}

type Options struct {
	Image string
	// CopyDir is copied into WorkspaceDir before the first command runs.
	CopyDir string
	// Memory is the hard memory limit in bytes; swap is disabled.
	Memory int64
	// NanoCPUs limits CPU time (1e9 == one CPU). Defaults to one CPU.
	NanoCPUs int64
	// PidsLimit caps processes/threads (fork-bomb protection). Defaults to 256.
	PidsLimit int64
	// NetworkMode defaults to "none".
	NetworkMode string
}

// Runner creates sandboxes on a Docker daemon.
type Runner struct {
	cli *client.Client
}

func New() (*Runner, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Runner{cli: cli}, nil
}

func (r *Runner) Close() error {
	return r.cli.Close()
}

// Sandbox is one running container. All commands of a run execute in the
// same sandbox, so build artefacts from one command are visible to the next.
type Sandbox struct {
	cli *client.Client
	id  string
}

// Start creates and starts a locked-down container and copies opts.CopyDir
// into WorkspaceDir. The caller must Close the sandbox.
func (r *Runner) Start(ctx context.Context, opts Options) (*Sandbox, error) {
	opts = withDefaults(opts)
	if err := r.ensureImage(ctx, opts.Image); err != nil {
		return nil, fmt.Errorf("prepare image: %w", err)
	}

	pids := opts.PidsLimit
	created, err := r.cli.ContainerCreate(ctx, &container.Config{
		Image:           opts.Image,
		Cmd:             keepAliveCmd,
		User:            SandboxUser,
		Env:             []string{"HOME=" + WorkspaceDir, "CI=true"},
		NetworkDisabled: opts.NetworkMode == "none",
	}, &container.HostConfig{
		NetworkMode:    container.NetworkMode(opts.NetworkMode),
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		Privileged:     false,
		ReadonlyRootfs: false, // the workspace must be writable; non-root user + dropped caps protect the rest
		Init:           boolPtr(true),
		Resources: container.Resources{
			Memory:     opts.Memory,
			MemorySwap: opts.Memory, // equal to Memory: no swap
			NanoCPUs:   opts.NanoCPUs,
			PidsLimit:  &pids,
		},
	}, nil, nil, "")
	if err != nil {
		return nil, err
	}
	sandbox := &Sandbox{cli: r.cli, id: created.ID}

	// Always upload: even without a repository this creates WorkspaceDir
	// owned by the sandbox user, which every exec uses as its cwd.
	archive := tarDirectory(opts.CopyDir, path.Base(WorkspaceDir))
	err = r.cli.CopyToContainer(ctx, created.ID, path.Dir(WorkspaceDir), archive, container.CopyToContainerOptions{})
	_ = archive.Close()
	if err != nil {
		_ = sandbox.Close()
		return nil, fmt.Errorf("copy workspace: %w", err)
	}

	if err := r.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		_ = sandbox.Close()
		return nil, err
	}
	return sandbox, nil
}

// ID returns the container id.
func (s *Sandbox) ID() string { return s.id }

// Exec runs command with /bin/sh -c in WorkspaceDir, streaming combined
// stdout/stderr to onOutput, and returns the exit code. When ctx ends the
// command's output stream is cut and ctx.Err() is returned; Close kills it.
func (s *Sandbox) Exec(ctx context.Context, command string, onOutput func(string)) (int, error) {
	created, err := s.cli.ContainerExecCreate(ctx, s.id, container.ExecOptions{
		Cmd:          []string{"/bin/sh", "-c", command},
		User:         SandboxUser,
		WorkingDir:   WorkspaceDir,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return 0, err
	}
	attach, err := s.cli.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return 0, err
	}
	defer attach.Close()

	copyDone := make(chan error, 1)
	go func() {
		writer := outputFunc(onOutput)
		_, copyErr := stdcopy.StdCopy(writer, writer, attach.Reader)
		copyDone <- copyErr
	}()

	select {
	case <-ctx.Done():
		attach.Close()
		<-copyDone
		return 0, ctx.Err()
	case copyErr := <-copyDone:
		if copyErr != nil && !errors.Is(copyErr, io.EOF) {
			return 0, fmt.Errorf("read output: %w", copyErr)
		}
	}

	// The stream has ended; the exec may need a moment to report its exit code.
	for {
		inspect, err := s.cli.ContainerExecInspect(ctx, created.ID)
		if err != nil {
			return 0, err
		}
		if !inspect.Running {
			return inspect.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Close force-removes the container, killing anything still running in it.
func (s *Sandbox) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.cli.ContainerRemove(ctx, s.id, container.RemoveOptions{Force: true, RemoveVolumes: true})
}

func (r *Runner) ensureImage(ctx context.Context, ref string) error {
	if _, err := r.cli.ImageInspect(ctx, ref); err == nil {
		return nil
	}
	reader, err := r.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return err
	}
	defer reader.Close()
	_, err = io.Copy(io.Discard, reader)
	return err
}

func withDefaults(opts Options) Options {
	if opts.Image == "" {
		opts.Image = defaultImage
	}
	if opts.NetworkMode == "" {
		opts.NetworkMode = "none"
	}
	if opts.PidsLimit <= 0 {
		opts.PidsLimit = defaultPidsLimit
	}
	if opts.NanoCPUs <= 0 {
		opts.NanoCPUs = defaultNanoCPUs
	}
	return opts
}

func boolPtr(value bool) *bool { return &value }

type outputFunc func(string)

func (f outputFunc) Write(p []byte) (int, error) {
	if f != nil && len(p) > 0 {
		f(string(p))
	}
	return len(p), nil
}

// tarDirectory streams root as a tar archive whose entries live under
// prefix and are owned by the sandbox user. An empty root yields only the
// prefix directory. The .git directory, symlinks
// and special files are skipped.
func tarDirectory(root, prefix string) io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		writer.CloseWithError(writeTar(writer, root, prefix))
	}()
	return reader
}

func writeTar(out io.Writer, root, prefix string) error {
	tw := tar.NewWriter(out)
	writeHeader := func(name string, info os.FileInfo) error {
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		header.Uid, header.Gid = sandboxUID, sandboxGID
		header.Uname, header.Gname = "", ""
		return tw.WriteHeader(header)
	}

	if root == "" {
		// Empty workspace: just the directory itself.
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir, Name: prefix + "/", Mode: 0o755,
			Uid: sandboxUID, Gid: sandboxGID, ModTime: time.Now(),
		}); err != nil {
			return err
		}
		return tw.Close()
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return err
	}
	if err := writeHeader(prefix+"/", rootInfo); err != nil {
		return err
	}

	err = filepath.WalkDir(root, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		name := path.Join(prefix, filepath.ToSlash(rel))
		if info.IsDir() {
			return writeHeader(name+"/", info)
		}
		if err := writeHeader(name, info); err != nil {
			return err
		}
		file, err := os.Open(current)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(tw, file)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}
