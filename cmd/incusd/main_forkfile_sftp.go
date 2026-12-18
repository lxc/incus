package main

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"syscall"

	"github.com/pkg/sftp"
	"golang.org/x/sys/unix"
)

// forkfileHandlers serves the local file system over SFTP, only ever opening regular files and directories.
type forkfileHandlers struct {
	mu sync.Mutex

	// The open files by path, the server hands the requests made on a handle over by path.
	files map[string][]*forkfileFile
}

// forkfileFile is a file opened by a SFTP client.
type forkfileFile struct {
	*os.File

	handlers *forkfileHandlers
	path     string
}

// Close closes the file and forgets about it.
func (f *forkfileFile) Close() error {
	h := f.handlers

	h.mu.Lock()
	h.files[f.path] = slices.DeleteFunc(h.files[f.path], func(e *forkfileFile) bool { return e == f })
	if len(h.files[f.path]) == 0 {
		delete(h.files, f.path)
	}

	h.mu.Unlock()

	return f.File.Close()
}

// forkfileSFTPHandlers returns the handlers for the SFTP request server.
func forkfileSFTPHandlers() sftp.Handlers {
	h := &forkfileHandlers{files: map[string][]*forkfileFile{}}

	return sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h}
}

// open opens a file and keeps track of it.
func (h *forkfileHandlers) open(r *sftp.Request, flag int, mode os.FileMode) (*forkfileFile, error) {
	f, err := forkfileOpen(r.Filepath, flag, mode)
	if err != nil {
		return nil, err
	}

	file := &forkfileFile{File: f, handlers: h, path: r.Filepath}

	h.mu.Lock()
	h.files[r.Filepath] = append(h.files[r.Filepath], file)
	h.mu.Unlock()

	return file, nil
}

// opened returns the file last opened at the path, if still open.
func (h *forkfileHandlers) opened(path string) *forkfileFile {
	h.mu.Lock()
	defer h.mu.Unlock()

	files := h.files[path]
	if len(files) == 0 {
		return nil
	}

	return files[len(files)-1]
}

// forkfileOpen opens a regular file or a directory (older clients open those), refusing anything else.
func forkfileOpen(path string, flag int, mode os.FileMode) (*os.File, error) {
	// Check ahead of the open so that device nodes don't get opened at all.
	info, err := os.Stat(path)
	if err == nil && !info.Mode().IsRegular() && !info.IsDir() {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EPERM}
	}

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	f, err := os.OpenFile(path, flag|unix.O_NONBLOCK|unix.O_NOCTTY, mode)
	if err != nil {
		return nil, err
	}

	// The path may have been replaced since the check.
	info, err = f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	if !info.Mode().IsRegular() && !info.IsDir() {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EPERM}
	}

	return f, nil
}

// forkfileOpenFlags converts the SFTP open flags.
func forkfileOpenFlags(r *sftp.Request, flag int) int {
	pflags := r.Pflags()

	// The client sends the offsets, O_APPEND conflicts with WriteAt.
	if pflags.Creat {
		flag |= os.O_CREATE
	}

	if pflags.Trunc {
		flag |= os.O_TRUNC
	}

	if pflags.Excl {
		flag |= os.O_EXCL
	}

	return flag
}

// forkfileOpenMode returns the permissions for a file being created.
func forkfileOpenMode(r *sftp.Request) os.FileMode {
	// The request doesn't carry the attribute flags, only handle the usual case of permissions alone.
	if len(r.Attrs) == 4 {
		return os.FileMode(binary.BigEndian.Uint32(r.Attrs)) & os.ModePerm
	}

	return 0o644
}

// Fileread opens a file for reading.
func (h *forkfileHandlers) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f, err := h.open(r, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}

	return f, nil
}

// Filewrite opens a file for writing.
func (h *forkfileHandlers) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	f, err := h.open(r, forkfileOpenFlags(r, os.O_WRONLY), forkfileOpenMode(r))
	if err != nil {
		return nil, err
	}

	return f, nil
}

// OpenFile opens a file for reading and writing.
func (h *forkfileHandlers) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	f, err := h.open(r, forkfileOpenFlags(r, os.O_RDWR), forkfileOpenMode(r))
	if err != nil {
		return nil, err
	}

	return f, nil
}

// setstat changes the attributes of an open file.
func (f *forkfileFile) setstat(r *sftp.Request) error {
	flags := r.AttrFlags()
	attrs := r.Attributes()

	if flags.Size {
		err := f.Truncate(int64(attrs.Size))
		if err != nil {
			return err
		}
	}

	if flags.Permissions {
		err := f.Chmod(attrs.FileMode())
		if err != nil {
			return err
		}
	}

	if flags.UidGid {
		err := f.Chown(int(attrs.UID), int(attrs.GID))
		if err != nil {
			return err
		}
	}

	if flags.Acmodtime {
		ts := []unix.Timespec{unix.NsecToTimespec(attrs.AccessTime().UnixNano()), unix.NsecToTimespec(attrs.ModTime().UnixNano())}

		err := unix.UtimesNanoAt(int(f.Fd()), "", ts, unix.AT_EMPTY_PATH)
		if err != nil {
			return err
		}
	}

	return nil
}

// Filecmd handles the requests changing the file system.
func (h *forkfileHandlers) Filecmd(r *sftp.Request) error {
	switch r.Method {
	case "Setstat":
		// The path may lead elsewhere by now, stick to the file if it's open.
		f := h.opened(r.Filepath)
		if f != nil {
			return f.setstat(r)
		}

		flags := r.AttrFlags()
		attrs := r.Attributes()

		if flags.Size {
			err := os.Truncate(r.Filepath, int64(attrs.Size))
			if err != nil {
				return err
			}
		}

		if flags.Permissions {
			err := os.Chmod(r.Filepath, attrs.FileMode())
			if err != nil {
				return err
			}
		}

		if flags.UidGid {
			err := os.Chown(r.Filepath, int(attrs.UID), int(attrs.GID))
			if err != nil {
				return err
			}
		}

		if flags.Acmodtime {
			err := os.Chtimes(r.Filepath, attrs.AccessTime(), attrs.ModTime())
			if err != nil {
				return err
			}
		}

		return nil
	case "Rename":
		return os.Rename(r.Filepath, r.Target)
	case "Rmdir", "Remove":
		return os.Remove(r.Filepath)
	case "Mkdir":
		return os.Mkdir(r.Filepath, 0o755)
	case "Link":
		return os.Link(r.Filepath, r.Target)
	case "Symlink":
		return os.Symlink(r.Filepath, r.Target)
	}

	return sftp.ErrSSHFxOpUnsupported
}

// PosixRename renames a file, replacing the target.
func (*forkfileHandlers) PosixRename(r *sftp.Request) error {
	return os.Rename(r.Filepath, r.Target)
}

// StatVFS returns the file system statistics.
func (*forkfileHandlers) StatVFS(r *sftp.Request) (*sftp.StatVFS, error) {
	stat := unix.Statfs_t{}

	err := unix.Statfs(r.Filepath, &stat)
	if err != nil {
		return nil, err
	}

	return &sftp.StatVFS{
		Bsize:   uint64(stat.Bsize),
		Frsize:  uint64(stat.Frsize),
		Blocks:  stat.Blocks,
		Bfree:   stat.Bfree,
		Bavail:  stat.Bavail,
		Files:   stat.Files,
		Ffree:   stat.Ffree,
		Favail:  stat.Ffree,
		Flag:    uint64(stat.Flags),
		Namemax: uint64(stat.Namelen),
	}, nil
}

// Filelist handles directory listings and stat requests.
func (*forkfileHandlers) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		// O_DIRECTORY fails on anything else without blocking.
		f, err := os.OpenFile(r.Filepath, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}

		return &forkfileDir{f: f}, nil
	case "Stat":
		info, err := os.Stat(r.Filepath)
		if err != nil {
			return nil, err
		}

		return forkfileInfo{info}, nil
	}

	return nil, sftp.ErrSSHFxOpUnsupported
}

// Lstat returns the details of a file without following symlinks.
func (*forkfileHandlers) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	info, err := os.Lstat(r.Filepath)
	if err != nil {
		return nil, err
	}

	return forkfileInfo{info}, nil
}

// Readlink returns the target of a symlink.
func (*forkfileHandlers) Readlink(path string) (string, error) {
	return os.Readlink(path)
}

// forkfileInfo is the listing of a single file.
type forkfileInfo []os.FileInfo

// ListAt copies the file details.
func (i forkfileInfo) ListAt(ls []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(i)) {
		return 0, io.EOF
	}

	n := copy(ls, i[offset:])
	if n < len(ls) {
		return n, io.EOF
	}

	return n, nil
}

// forkfileDir lists an open directory in order.
type forkfileDir struct {
	f *os.File
}

// ListAt returns the next entries, the server only ever reads forward.
func (d *forkfileDir) ListAt(ls []os.FileInfo, _ int64) (int, error) {
	entries, err := d.f.Readdir(len(ls))

	return copy(ls, entries), err
}

// Close closes the directory.
func (d *forkfileDir) Close() error {
	return d.f.Close()
}
