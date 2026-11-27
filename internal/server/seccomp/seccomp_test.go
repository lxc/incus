//go:build linux && cgo

package seccomp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountFlagsToOpts(t *testing.T) {
	opts := mountFlagsToOpts(knownFlags)
	if opts != "ro,nosuid,nodev,noexec,sync,remount,mand,noatime,nodiratime,bind,strictatime,lazytime" {
		t.Fatal(fmt.Errorf("Mount options parsing failed with invalid option string: %s", opts))
	}

	opts = mountFlagsToOpts(knownFlagsRecursive)
	if opts != "ro,nosuid,nodev,noexec,sync,remount,mand,noatime,nodiratime,rbind,strictatime,lazytime" {
		t.Fatal(fmt.Errorf("Mount options parsing failed with invalid option string: %s", opts))
	}
}

func TestMountSyscallSource(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// A file that exists in the root, and one that only exists outside of it.
	inside := filepath.Join(root, "disk")
	outside := filepath.Join(t.TempDir(), "host-disk")
	for _, path := range []string{inside, outside} {
		err = os.WriteFile(path, nil, 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	dotDot := strings.Repeat("../", strings.Count(root, "/")) + outside
	for name, target := range map[string]string{"link": "/disk", "absolute": outside, "relative": dotDot} {
		err = os.Symlink(target, filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, source := range []string{"/disk", "disk", "/../disk", "/link"} {
		f, err := mountSyscallSource(root, source)
		if err != nil {
			t.Fatalf("Failed to open source %q: %v", source, err)
		}

		path, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		_ = f.Close()
		if err != nil || path != inside {
			t.Fatalf("Source %q resolved to %q: %v", source, path, err)
		}
	}

	for _, source := range []string{outside, dotDot, "/absolute", "/relative", "/missing"} {
		f, err := mountSyscallSource(root, source)
		if err == nil {
			_ = f.Close()
			t.Fatalf("Source %q was found outside of the root", source)
		}
	}
}
