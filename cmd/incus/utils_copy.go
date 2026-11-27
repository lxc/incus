package main

import (
	"errors"
	"fmt"
	"os"
	posixpath "path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/internal/i18n"
	internalIO "github.com/lxc/incus/v7/internal/io"
)

// fileCopiable abstracts commands that pull files.
type fileCopiable struct {
	flagArchive       bool
	flagRecursive     bool
	flagNoDereference bool
	flagFollow        bool
	flagDereference   bool

	forceMultiple bool
}

// preCheck performs flag validation.
func (f *fileCopiable) preCheck() error {
	// --archive/-a implies --recursive/-r, like cp.
	if f.flagArchive {
		f.flagRecursive = true
	}

	// --no-dereference/-P, --follow/-H, and --dereference/-L are mutually exclusive.
	found := 0
	if f.flagNoDereference {
		found++
	}

	if f.flagFollow {
		found++
	}

	if f.flagDereference {
		found++
	}

	if found > 1 {
		return errors.New(i18n.G("--no-dereference/-P, --follow/-H, and --dereference/-L are mutually exclusive"))
	}

	return nil
}

// pullable abstracts commands that pull files.
type pullable struct {
	fileCopiable
}

// preCheck performs flag validation.
func (p *pullable) preCheck(target string) error {
	err := p.fileCopiable.preCheck()
	if err != nil {
		return err
	}

	// Using stdout as a target implicitly sets -H if -L is not set, but fails if -P is set.
	if isStdout(target) {
		if p.flagDereference {
			return nil
		}

		if p.flagNoDereference {
			return errors.New(i18n.G("--no-dereference/-P cannot be used together with stdout as a target"))
		}

		p.flagFollow = true
	}

	return nil
}

// statFile returns the proper stat struct for the given flags, along with the normalized file name.
func (p *pullable) statFile(sftpConn *sftp.Client, path string) (os.FileInfo, string, error) {
	normalizedPath, _ := normalizePath(path)
	srcLstat, err := sftpConn.Lstat(normalizedPath)
	if err != nil {
		return nil, "", err
	}

	isSymlink := srcLstat.Mode()&os.ModeSymlink != 0
	srcStat := srcLstat
	var errSymlink error
	if isSymlink {
		// We defer dereferencing error handling, as chances are we aren’t even interested in the
		// symlink target.
		srcStat, errSymlink = sftpConn.Stat(normalizedPath)
	}

	directoryRequested := strings.HasSuffix(path, "/")
	if errSymlink == nil {
		// Let’s be extra careful and check that explicit requests for directories actually point to
		// directories.
		if directoryRequested && !srcStat.IsDir() {
			return nil, "", fmt.Errorf(i18n.G("%s is not a directory"), normalizedPath)
		}

		// Here, we perform a special handling if -P is used on a directory symlink.
		if srcStat.IsDir() && !p.flagRecursive && (!isSymlink || !p.flagNoDereference) {
			return nil, "", errors.New(i18n.G("--recursive/-r is required when pulling directories"))
		}
	}

	// Under a few conditions, return the file the link points to and not the link itself.
	if p.flagDereference || !p.flagRecursive && !p.flagNoDereference || isSymlink && p.flagFollow || directoryRequested {
		if errSymlink != nil {
			return nil, "", errSymlink
		}

		return srcStat, normalizedPath, nil
	}

	return srcLstat, normalizedPath, nil
}

// pushable abstracts commands that push files.
type pushable struct {
	fileCopiable

	forceProject string
}

// statFile returns the proper stat struct for the given flags, along with the walkable file name.
func (p *pushable) statFile(path string) (os.FileInfo, string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}

	srcLstat, err := os.Lstat(absPath)
	if err != nil {
		return nil, "", err
	}

	isSymlink := srcLstat.Mode()&os.ModeSymlink != 0
	srcStat := srcLstat
	var errSymlink error
	if isSymlink {
		// We defer dereferencing error handling, as chances are we aren’t even interested in the
		// symlink target.
		srcStat, errSymlink = os.Stat(absPath)
	}

	if errSymlink == nil {
		// Here, we perform a special handling if -P is used on a directory symlink.
		if srcStat.IsDir() && !p.flagRecursive && (!isSymlink || !p.flagNoDereference) {
			return nil, "", errors.New(i18n.G("--recursive/-r is required when pushing directories"))
		}
	}

	// Under a few conditions, return the file the link points to and not the link itself.
	if p.flagDereference || !p.flagRecursive && !p.flagNoDereference || isSymlink && p.flagFollow || strings.HasSuffix(path, "/") {
		if errSymlink != nil {
			return nil, "", err
		}

		// This is a bit of a hack, but as we are using `filepath.Walk`, we need to point to an actual
		// directory to be able to walk it, hence the early dereferencing.
		if isSymlink && srcStat.IsDir() {
			target, err := os.Readlink(absPath)
			if err != nil {
				return nil, "", err
			}

			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(absPath), target)
			}

			absPath = target
		}

		return srcStat, absPath, nil
	}

	return srcLstat, absPath, nil
}

type pullHandler interface {
	chmod(string, os.FileMode) error
	chown(string, int, int) error
	chtimes(string, time.Time, time.Time) error
	dir(string) string
	err() error
	isLocal() bool
	join(...string) string
	lchown(string, int, int) error
	lchtimes(string, time.Time, time.Time) error
	lstat(string) (os.FileInfo, error)
	mkdir(string, os.FileMode) error
	mkdirAll(string, os.FileMode) error
	open(string, os.FileInfo, string) (*os.File, error)
	remove(string) error
	setSource(string)
	stat(string) (os.FileInfo, error)
	symlink(string, string) error
}

type pullHandlerLocal struct{}

func (h *pullHandlerLocal) chmod(path string, perm os.FileMode) error {
	return os.Chmod(path, perm)
}

func (h *pullHandlerLocal) chown(path string, uid int, gid int) error {
	return os.Chown(path, uid, gid)
}

func (h *pullHandlerLocal) chtimes(path string, atime time.Time, mtime time.Time) error {
	return os.Chtimes(path, atime, mtime)
}

func (h *pullHandlerLocal) dir(p string) string {
	return filepath.Dir(p)
}

func (h *pullHandlerLocal) err() error {
	return nil
}

func (h *pullHandlerLocal) isLocal() bool {
	return true
}

func (h *pullHandlerLocal) join(elem ...string) string {
	return filepath.Join(elem...)
}

func (h *pullHandlerLocal) lchown(path string, uid int, gid int) error {
	return os.Lchown(path, uid, gid)
}

func (h *pullHandlerLocal) lchtimes(path string, atime time.Time, mtime time.Time) error {
	return internalIO.Lchtimes(path, atime, mtime)
}

func (h *pullHandlerLocal) lstat(path string) (os.FileInfo, error) {
	return os.Lstat(path)
}

func (h *pullHandlerLocal) mkdir(path string, perm os.FileMode) error {
	return os.Mkdir(path, perm)
}

func (h *pullHandlerLocal) mkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}

func (h *pullHandlerLocal) open(path string, fi os.FileInfo, initialPath string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
}

func (h *pullHandlerLocal) remove(path string) error {
	return os.Remove(path)
}

func (h *pullHandlerLocal) setSource(string) {}

func (h *pullHandlerLocal) stat(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

func (h *pullHandlerLocal) symlink(oldPath string, newPath string) error {
	return os.Symlink(oldPath, newPath)
}

type pullHandlerSFTP struct {
	conn *sftp.Client
	push func(pushFile, string) error
	e    chan error
	src  string
	dst  string
	uid  int
	gid  int
}

func newPullHandlerSFTP(conn *sftp.Client, dst string, uid int, gid int, push func(pushFile, string) error) *pullHandlerSFTP {
	handler := &pullHandlerSFTP{conn: conn, push: push, e: make(chan error), dst: dst, uid: uid, gid: gid}
	go func() { handler.e <- nil }()
	return handler
}

func (h *pullHandlerSFTP) chmod(path string, perm os.FileMode) error {
	err := h.conn.Chmod(path, perm)
	if err != nil {
		return fmt.Errorf(i18n.G("Failed setting mode %s on %s in %s: %w"), perm, path, h.dst, err)
	}

	return nil
}

func (h *pullHandlerSFTP) chown(path string, uid int, gid int) error {
	// An explicit owner takes precedence over the source one.
	if h.uid >= 0 {
		uid = h.uid
	}

	if h.gid >= 0 {
		gid = h.gid
	}

	err := h.conn.Chown(path, uid, gid)
	if err != nil {
		return fmt.Errorf(i18n.G("Failed setting owner %d/%d on %s in %s: %w"), uid, gid, path, h.dst, err)
	}

	return nil
}

func (h *pullHandlerSFTP) chtimes(path string, atime time.Time, mtime time.Time) error {
	err := h.conn.Chtimes(path, atime, mtime)
	if err != nil {
		return fmt.Errorf(i18n.G("Failed setting access and modification times on %s in %s: %w"), path, h.dst, err)
	}

	return nil
}

func (h *pullHandlerSFTP) dir(p string) string {
	return posixpath.Dir(p)
}

func (h *pullHandlerSFTP) err() error {
	err := <-h.e
	go func() { h.e <- nil }()
	return err
}

func (h *pullHandlerSFTP) isLocal() bool {
	return false
}

func (h *pullHandlerSFTP) join(elem ...string) string {
	return posixpath.Join(elem...)
}

func (h *pullHandlerSFTP) lchown(path string, uid int, gid int) error {
	return errors.New("Unimplemented function: lchown")
}

func (h *pullHandlerSFTP) lchtimes(path string, atime time.Time, mtime time.Time) error {
	return errors.New("Unimplemented function: lchtimes")
}

func (h *pullHandlerSFTP) lstat(path string) (os.FileInfo, error) {
	path, _ = normalizePath(path)
	fi, err := h.conn.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf(i18n.G("Failed getting information on %s in %s: %w"), path, h.dst, err)
	}

	return fi, nil
}

func (h *pullHandlerSFTP) mkdir(path string, perm os.FileMode) error {
	err := h.conn.Mkdir(path)
	if err != nil {
		// The SFTP error doesn't tell an existing path apart.
		_, statErr := h.conn.Lstat(path)
		if statErr == nil {
			err = os.ErrExist
		}

		return fmt.Errorf(i18n.G("Failed creating directory %s in %s: %w"), path, h.dst, err)
	}

	// Apply the requested owner first as changing it can reset mode bits.
	if h.uid >= 0 || h.gid >= 0 {
		err = sftpSetOwnerMode(h.conn, nil, path, incus.InstanceFileArgs{UID: int64(h.uid), GID: int64(h.gid), Mode: -1})
		if err != nil {
			return err
		}
	}

	return h.chmod(path, perm)
}

func (h *pullHandlerSFTP) mkdirAll(path string, perm os.FileMode) error {
	err := sftpRecursiveMkdir(h.conn, path, &perm, int64(h.uid), int64(h.gid))
	if err != nil {
		return fmt.Errorf(i18n.G("Failed creating directory %s in %s: %w"), path, h.dst, err)
	}

	return nil
}

func (h *pullHandlerSFTP) open(path string, fi os.FileInfo, initialPath string) (*os.File, error) {
	err := <-h.e
	if err != nil {
		go func() { h.e <- nil }()
		return nil, err
	}

	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	go func() {
		f := &pushFileSFTP{path, r, fi, h.src, initialPath}
		err := h.push(f, path)
		if err != nil {
			err = fmt.Errorf(i18n.G("Failed pushing %s to %s in %s: %w"), f, path, h.dst, err)
		}

		// Unblock the writer if the push failed before reading everything.
		_ = r.Close()

		h.e <- err
	}()
	return w, nil
}

func (h *pullHandlerSFTP) remove(path string) error {
	err := h.conn.Remove(path)
	if err != nil {
		return fmt.Errorf(i18n.G("Failed removing %s in %s: %w"), path, h.dst, err)
	}

	return nil
}

func (h *pullHandlerSFTP) setSource(location string) {
	h.src = location
}

func (h *pullHandlerSFTP) stat(path string) (os.FileInfo, error) {
	path, _ = normalizePath(path)
	fi, err := h.conn.Stat(path)
	if err != nil {
		return nil, fmt.Errorf(i18n.G("Failed getting information on %s in %s: %w"), path, h.dst, err)
	}

	return fi, nil
}

func (h *pullHandlerSFTP) symlink(oldPath string, newPath string) error {
	err := h.conn.Symlink(oldPath, newPath)
	if err != nil {
		return fmt.Errorf(i18n.G("Failed linking %s to %s in %s: %w"), oldPath, newPath, h.dst, err)
	}

	return nil
}

type pushFile interface {
	filename() string
	isStdin() bool
	open() (*os.File, error)
	stat() (os.FileInfo, error)
	statProperFile(*pushable) (os.FileInfo, string, error)
	String() string
}

type pushFileLocal struct {
	path string
}

func (f *pushFileLocal) filename() string {
	return f.path
}

func (f *pushFileLocal) isStdin() bool {
	return isStdin(f.path)
}

func (f *pushFileLocal) open() (*os.File, error) {
	return os.Open(f.path)
}

func (f *pushFileLocal) stat() (os.FileInfo, error) {
	return os.Stat(f.path)
}

func (f *pushFileLocal) statProperFile(pusher *pushable) (os.FileInfo, string, error) {
	return pusher.statFile(f.path)
}

// String returns a string representation of the path.
func (f *pushFileLocal) String() string {
	return f.path
}

type pushFileSFTP struct {
	path        string
	f           *os.File
	fi          os.FileInfo
	location    string
	initialPath string
}

func (f *pushFileSFTP) filename() string {
	return f.path
}

func (f *pushFileSFTP) isStdin() bool {
	return false
}

func (f *pushFileSFTP) open() (*os.File, error) {
	return f.f, nil
}

func (f *pushFileSFTP) stat() (os.FileInfo, error) {
	return f.fi, nil
}

func (f *pushFileSFTP) statProperFile(*pushable) (os.FileInfo, string, error) {
	return f.fi, f.path, nil
}

// String returns a string representation of the path.
func (f *pushFileSFTP) String() string {
	return fmt.Sprintf(i18n.G("%s from %s"), f.initialPath, f.location)
}
