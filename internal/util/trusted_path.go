package util

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	internalIO "github.com/lxc/incus/v7/internal/io"
)

// ErrUntrustedPath is returned when a path can't be resolved without trusting unprivileged users.
var ErrUntrustedPath = errors.New("Untrusted path")

// ErrPathEscapes is returned when a path leads above the root it is resolved from.
var ErrPathEscapes = errors.New("path escapes from parent")

// trustedDir is a directory opened during a trusted path walk.
type trustedDir struct {
	dir     *os.Root
	trusted bool
}

// OpenTrustedDir opens the directory at path below root, creating what's missing as uid and gid.
//
// The path is walked one component at a time and symlinks are only followed for as long as
// all the directories walked are owned by uid and can't be written to by anyone else.
func OpenTrustedDir(root *os.Root, path string, uid int, gid int) (*os.Root, error) {
	dir, _, err := openTrusted(root, path, uid, gid, false)

	return dir, err
}

// OpenTrustedParent opens the directory holding the file at path below root and returns it with the file name.
//
// The path is resolved as with OpenTrustedDir, the file itself must be missing or a regular file.
func OpenTrustedParent(root *os.Root, path string, uid int, gid int) (*os.Root, string, error) {
	return openTrusted(root, path, uid, gid, true)
}

func openTrusted(root *os.Root, path string, uid int, gid int, file bool) (*os.Root, string, error) {
	split := func(path string) []string {
		return strings.FieldsFunc(filepath.ToSlash(path), func(r rune) bool { return r == '/' })
	}

	base, err := root.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}

	// Keep the directories leading to the current one open to resolve "..".
	// There is no owner information on Windows, so no symlink is followed there.
	dirs := []trustedDir{{dir: base, trusted: runtime.GOOS != "windows"}}
	defer func() {
		for _, entry := range dirs {
			_ = entry.dir.Close()
		}
	}()

	pop := func(keep int) {
		for len(dirs) > keep {
			_ = dirs[len(dirs)-1].dir.Close()
			dirs = dirs[:len(dirs)-1]
		}
	}

	links := 0
	pending := split(path)
	for len(pending) > 0 {
		cur := dirs[len(dirs)-1]
		name := pending[0]
		pending = pending[1:]

		if name == "." {
			continue
		}

		if name == ".." {
			if len(dirs) == 1 {
				return nil, "", ErrPathEscapes
			}

			pop(len(dirs) - 1)

			continue
		}

		fi, err := cur.dir.Lstat(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, "", err
		}

		if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			if !cur.trusted {
				return nil, "", fmt.Errorf("%w: Symlink %q is in a directory writable by unprivileged users", ErrUntrustedPath, name)
			}

			links++
			if links > 40 {
				return nil, "", fmt.Errorf("%w: Too many levels of symlinks", ErrUntrustedPath)
			}

			dest, err := cur.dir.Readlink(name)
			if err != nil {
				return nil, "", err
			}

			// Absolute symlinks restart from the root.
			if filepath.IsAbs(dest) || strings.HasPrefix(dest, "/") {
				pop(1)
			}

			pending = append(split(dest), pending...)

			continue
		}

		// The last component is the file itself.
		if file && len(pending) == 0 {
			if err == nil && !fi.Mode().IsRegular() {
				return nil, "", fmt.Errorf("%w: %q isn't a regular file", ErrUntrustedPath, name)
			}

			dirs = dirs[:len(dirs)-1]

			return cur.dir, name, nil
		}

		if err != nil {
			// Create the missing directory, then have it go through the same checks as any other.
			err = cur.dir.Mkdir(name, 0o755)
			if err == nil && (uid != 0 || gid != 0) {
				err = cur.dir.Lchown(name, uid, gid)
			}

			if err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, "", err
			}

			pending = append([]string{name}, pending...)

			continue
		}

		if !fi.IsDir() {
			return nil, "", fmt.Errorf("%w: %q isn't a directory", ErrUntrustedPath, name)
		}

		next, err := cur.dir.OpenRoot(name)
		if err != nil {
			return nil, "", err
		}

		// Make sure that what got opened is what was checked.
		nextInfo, err := next.Stat(".")
		if err != nil || !os.SameFile(fi, nextInfo) {
			_ = next.Close()

			return nil, "", fmt.Errorf("%w: %q was replaced while being opened", ErrUntrustedPath, name)
		}

		mode, owner, _ := internalIO.GetOwnerMode(nextInfo)
		dirs = append(dirs, trustedDir{dir: next, trusted: cur.trusted && owner == uid && mode.Perm()&0o022 == 0})
	}

	if file {
		return nil, "", fmt.Errorf("%w: Not the path of a file", ErrUntrustedPath)
	}

	last := dirs[len(dirs)-1]
	dirs = dirs[:len(dirs)-1]

	return last.dir, "", nil
}
