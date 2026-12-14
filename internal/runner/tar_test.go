package runner

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestTarDirectory(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("main.go", "package main")
	mustWrite("pkg/lib.go", "package pkg")
	mustWrite(".git/config", "secret remote")
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	archive := tarDirectory(root, "workspace")
	defer archive.Close()
	reader := tar.NewReader(archive)
	var names []string
	contents := map[string]string{}
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Uid != sandboxUID || header.Gid != sandboxGID {
			t.Fatalf("%s owned by %d:%d; want sandbox user", header.Name, header.Uid, header.Gid)
		}
		names = append(names, header.Name)
		if header.Typeflag == tar.TypeReg {
			body, _ := io.ReadAll(reader)
			contents[header.Name] = string(body)
		}
	}
	sort.Strings(names)
	want := "workspace/|workspace/main.go|workspace/pkg/|workspace/pkg/lib.go"
	if got := strings.Join(names, "|"); got != want {
		t.Fatalf("entries = %s; want %s (no .git, no symlinks)", got, want)
	}
	if contents["workspace/pkg/lib.go"] != "package pkg" {
		t.Fatalf("contents = %v", contents)
	}
}

func TestWithDefaults(t *testing.T) {
	opts := withDefaults(Options{})
	if opts.Image != defaultImage || opts.NetworkMode != "none" || opts.PidsLimit != defaultPidsLimit || opts.NanoCPUs != defaultNanoCPUs {
		t.Fatalf("defaults = %+v", opts)
	}
}
