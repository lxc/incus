package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pkg/sftp"

	incus "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/internal/i18n"
	internalIO "github.com/lxc/incus/v6/internal/io"
	cli "github.com/lxc/incus/v6/shared/cmd"
	"github.com/lxc/incus/v6/shared/ioprogress"
	"github.com/lxc/incus/v6/shared/logger"
	"github.com/lxc/incus/v6/shared/units"
)

// sftpSetOwnerMode applies the ownership and mode to a remote path on a best effort basis.
// When the file is open, they are applied to it rather than to whatever the path leads to by then.
func sftpSetOwnerMode(sftpConn *sftp.Client, file *sftp.File, targetPath string, args incus.InstanceFileArgs) error {
	// Skip if not on UNIX.
	_, err := sftpConn.StatVFS("/")
	if err != nil {
		return nil
	}

	// Get the current stat information.
	var st os.FileInfo
	if file != nil {
		st, err = file.Stat()
	} else {
		st, err = sftpConn.Stat(targetPath)
	}

	if err != nil {
		return err
	}

	fileStat, ok := st.Sys().(*sftp.FileStat)
	if !ok {
		return fmt.Errorf("Invalid filestat data for %q", targetPath)
	}

	// Set owner.
	if args.UID >= 0 || args.GID >= 0 {
		if args.UID == -1 {
			args.UID = int64(fileStat.UID)
		}

		if args.GID == -1 {
			args.GID = int64(fileStat.GID)
		}

		if file != nil {
			err = file.Chown(int(args.UID), int(args.GID))
		} else {
			err = sftpConn.Chown(targetPath, int(args.UID), int(args.GID))
		}

		if err != nil {
			return err
		}
	}

	// Set mode.
	if args.Mode >= 0 {
		if file != nil {
			err = file.Chmod(fs.FileMode(args.Mode))
		} else {
			err = sftpConn.Chmod(targetPath, fs.FileMode(args.Mode))
		}

		if err != nil {
			return err
		}
	}

	return nil
}

func sftpCreateFile(sftpConn *sftp.Client, targetPath string, args incus.InstanceFileArgs, push bool) error {
	switch args.Type {
	case "file":
		// Don't create the target of a dangling symlink.
		flags := os.O_WRONLY | os.O_TRUNC

		fInfo, err := sftpConn.Lstat(targetPath)
		if err != nil {
			flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		}

		symlink := err == nil && fInfo.Mode()&os.ModeSymlink != 0

		file, err := sftpConn.OpenFile(targetPath, flags)
		if err != nil {
			return fmt.Errorf(i18n.G("Failed to open target file %q: %w"), targetPath, err)
		}

		defer func() { _ = file.Close() }()

		if push {
			for {
				// Read 1MB at a time.
				_, err = io.CopyN(file, args.Content, 1024*1024)
				if err != nil {
					if err == io.EOF {
						break
					}

					return err
				}
			}
		}

		// The target of a symlink keeps its ownership and mode.
		if symlink {
			return nil
		}

		err = sftpSetOwnerMode(sftpConn, file, targetPath, args)
		if err != nil {
			return err
		}

	case "directory":
		err := sftpConn.MkdirAll(targetPath)
		if err != nil {
			return err
		}

		err = sftpSetOwnerMode(sftpConn, nil, targetPath, args)
		if err != nil {
			return err
		}

	case "symlink":
		// If already a symlink, re-create it.
		fInfo, err := sftpConn.Lstat(targetPath)
		if err == nil && fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
			err = sftpConn.Remove(targetPath)
			if err != nil {
				return err
			}
		}

		dest, err := io.ReadAll(args.Content)
		if err != nil {
			return err
		}

		err = sftpConn.Symlink(string(dest), targetPath)
		if err != nil {
			return err
		}
	}

	return nil
}

// sftpRecursivePullFile pulls a remote path into targetDir.
func sftpRecursivePullFile(sftpConn *sftp.Client, p string, targetDir string, quiet bool) error {
	// Symlinks created during this transfer, which a malicious server must not be able to make us follow.
	symlinks := map[string]os.FileInfo{}

	return sftpRecursivePullEntry(sftpConn, p, targetDir, quiet, symlinks)
}

// sftpPlantedSymlink returns the symlink created during this transfer that the target refers to.
// Symlinks are compared by identity as distinct names can refer to the same file on the local file system.
func sftpPlantedSymlink(target string, symlinks map[string]os.FileInfo) (string, bool) {
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", false
	}

	for name, planted := range symlinks {
		if os.SameFile(info, planted) {
			return name, true
		}
	}

	return "", false
}

// sftpRecursivePullEntry pulls a remote path and, for directories, its content.
// Pre-existing symlinks in the target are followed like cp does, but never ones created by this transfer.
func sftpRecursivePullEntry(sftpConn *sftp.Client, p string, targetDir string, quiet bool, symlinks map[string]os.FileInfo) error {
	fInfo, err := sftpConn.Lstat(p)
	if err != nil {
		return err
	}

	var fileType string
	if fInfo.IsDir() {
		fileType = "directory"
	} else if fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
		fileType = "symlink"
	} else {
		fileType = "file"
	}

	target := filepath.Join(targetDir, filepath.Base(p))
	logger.Infof("Pulling %s from %s (%s)", target, p, fileType)

	// Never write through a symlink planted earlier in this same pull, replace it instead.
	name, planted := sftpPlantedSymlink(target, symlinks)
	if planted {
		err := os.Remove(target)
		if err != nil {
			return err
		}

		delete(symlinks, name)
	}

	if fileType == "directory" {
		err := os.Mkdir(target, fInfo.Mode())
		if err != nil {
			return err
		}

		entries, err := sftpConn.ReadDir(p)
		if err != nil {
			return err
		}

		for _, ent := range entries {
			nextP := filepath.Join(p, ent.Name())

			err := sftpRecursivePullEntry(sftpConn, nextP, target, quiet, symlinks)
			if err != nil {
				return err
			}
		}
	} else if fileType == "file" {
		src, err := sftpConn.Open(p)
		if err != nil {
			return err
		}

		defer func() { _ = src.Close() }()

		dst, err := os.Create(target)
		if err != nil {
			return err
		}

		defer func() { _ = dst.Close() }()

		err = os.Chmod(target, fInfo.Mode())
		if err != nil {
			return err
		}

		progress := cli.ProgressRenderer{
			Format: fmt.Sprintf(i18n.G("Pulling %s from %s: %%s"), p, target),
			Quiet:  quiet,
		}

		writer := &ioprogress.ProgressWriter{
			WriteCloser: dst,
			Tracker: &ioprogress.ProgressTracker{
				Handler: func(bytesReceived int64, speed int64) {
					progress.UpdateProgress(ioprogress.ProgressData{
						Text: fmt.Sprintf("%s (%s/s)",
							units.GetByteSizeString(bytesReceived, 2),
							units.GetByteSizeString(speed, 2)),
					})
				},
			},
		}

		for {
			// Read 1MB at a time.
			_, err = io.CopyN(writer, src, 1024*1024)
			if err != nil {
				if err == io.EOF {
					break
				}

				progress.Done("")
				return err
			}
		}

		err = src.Close()
		if err != nil {
			progress.Done("")
			return err
		}

		err = dst.Close()
		if err != nil {
			progress.Done("")
			return err
		}

		progress.Done("")
	} else if fileType == "symlink" {
		linkTarget, err := sftpConn.ReadLink(p)
		if err != nil {
			return err
		}

		err = os.Symlink(linkTarget, target)
		if err != nil {
			return err
		}

		linkInfo, err := os.Lstat(target)
		if err != nil {
			return err
		}

		symlinks[target] = linkInfo
	} else {
		return fmt.Errorf(i18n.G("Unknown file type '%s'"), fileType)
	}

	return nil
}

func sftpRecursivePushFile(sftpConn *sftp.Client, source string, target string, quiet bool) error {
	source = filepath.Clean(source)

	sourceDir, _ := filepath.Split(source)
	sourceLen := len(sourceDir)

	// Special handling for relative paths.
	if source == ".." {
		sourceLen = 1
	}

	sendFile := func(p string, fInfo os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf(i18n.G("Failed to walk path for %s: %s"), p, err)
		}

		// Detect unsupported files
		if !fInfo.Mode().IsRegular() && !fInfo.Mode().IsDir() && fInfo.Mode()&os.ModeSymlink != os.ModeSymlink {
			return fmt.Errorf(i18n.G("'%s' isn't a supported file type"), p)
		}

		// Prepare for file transfer
		targetPath := filepath.Join(target, filepath.ToSlash(p[sourceLen:]))
		mode, uid, gid := internalIO.GetOwnerMode(fInfo)
		args := incus.InstanceFileArgs{
			UID:  int64(uid),
			GID:  int64(gid),
			Mode: int(mode.Perm()),
		}

		var readCloser io.ReadCloser

		if fInfo.IsDir() {
			// Directory handling
			args.Type = "directory"
		} else if fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
			// Symlink handling
			symlinkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}

			args.Type = "symlink"
			args.Content = bytes.NewReader([]byte(symlinkTarget))
			readCloser = io.NopCloser(args.Content)
		} else {
			// File handling
			f, err := os.Open(p)
			if err != nil {
				return fmt.Errorf(i18n.G("Failed to open source file %q: %v"), p, err)
			}

			defer func() { _ = f.Close() }()

			args.Type = "file"
			args.Content = f
			readCloser = f
		}

		progress := cli.ProgressRenderer{
			Format: fmt.Sprintf(i18n.G("Pushing %s to %s: %%s"), p, targetPath),
			Quiet:  quiet,
		}

		if args.Type != "directory" {
			contentLength, err := args.Content.Seek(0, io.SeekEnd)
			if err != nil {
				return err
			}

			_, err = args.Content.Seek(0, io.SeekStart)
			if err != nil {
				return err
			}

			args.Content = internalIO.NewReadSeeker(&ioprogress.ProgressReader{
				ReadCloser: readCloser,
				Tracker: &ioprogress.ProgressTracker{
					Length: contentLength,
					Handler: func(percent int64, speed int64) {
						progress.UpdateProgress(ioprogress.ProgressData{
							Text: fmt.Sprintf("%d%% (%s/s)", percent,
								units.GetByteSizeString(speed, 2)),
						})
					},
				},
			}, args.Content)
		}

		logger.Infof("Pushing %s to %s (%s)", p, targetPath, args.Type)
		err = sftpCreateFile(sftpConn, targetPath, args, true)
		if err != nil {
			if args.Type != "directory" {
				progress.Done("")
			}

			return err
		}

		if args.Type != "directory" {
			progress.Done("")
		}

		return nil
	}

	return filepath.Walk(source, sendFile)
}

func sftpRecursiveMkdir(sftpConn *sftp.Client, p string, mode *os.FileMode, uid int64, gid int64) error {
	/* special case, every instance has a /, we don't need to do anything */
	if p == "/" {
		return nil
	}

	// Remove trailing "/" e.g. /A/B/C/. Otherwise we will end up with an
	// empty array entry "" which will confuse the Mkdir() loop below.
	pclean := filepath.Clean(p)
	parts := strings.Split(pclean, "/")
	i := len(parts)

	for ; i >= 1; i-- {
		cur := filepath.Join(parts[:i]...)
		fInfo, err := sftpConn.Lstat(cur)
		if err != nil {
			continue
		}

		if !fInfo.IsDir() {
			return fmt.Errorf(i18n.G("%s is not a directory"), cur)
		}

		i++
		break
	}

	for ; i <= len(parts); i++ {
		cur := filepath.Join(parts[:i]...)
		if cur == "" {
			continue
		}

		cur = "/" + cur
		cur = strings.TrimLeft(cur, "/")

		modeArg := -1
		if mode != nil {
			modeArg = int(mode.Perm())
		}

		args := incus.InstanceFileArgs{
			UID:  uid,
			GID:  gid,
			Mode: modeArg,
			Type: "directory",
		}

		logger.Infof("Creating %s (%s)", cur, args.Type)
		err := sftpCreateFile(sftpConn, cur, args, false)
		if err != nil {
			return err
		}
	}

	return nil
}
