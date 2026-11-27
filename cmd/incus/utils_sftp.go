package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/internal/i18n"
	internalIO "github.com/lxc/incus/v7/internal/io"
	cli "github.com/lxc/incus/v7/shared/cmd"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
)

// sftpSetOwnerMode applies the ownership and mode to a remote path on a best effort basis.
// When the file is open, they are applied to it rather than to whatever the path leads to by then.
func sftpSetOwnerMode(sftpConn *sftp.Client, file *sftp.File, targetPath string, args incus.InstanceFileArgs) error {
	// Skip if on Windows.
	p, err := sftpConn.RealPath("/")
	if err != nil || p != "/" {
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
			logger.Infof(i18n.G("Failed to set owner on %s: %v"), targetPath, err)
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
			logger.Infof(i18n.G("Failed to set mode on %s: %v"), targetPath, err)
		}
	}

	return nil
}

// sftpSetLocalAttrs applies the remote ownership, mode and timestamps to a local path on a best effort basis.
func sftpSetLocalAttrs(handler pullHandler, target string, fInfo os.FileInfo) {
	isSymlink := fInfo.Mode()&os.ModeSymlink != 0
	var err error
	fileStat, ok := fInfo.Sys().(*sftp.FileStat)

	// Set owner.
	if ok {
		// The current SFTP client is lacking support for setting stat fields without dereferencing
		// symlinks.
		if isSymlink {
			err = handler.lchown(target, int(fileStat.UID), int(fileStat.GID))
		} else {
			err = handler.chown(target, int(fileStat.UID), int(fileStat.GID))
		}

		if err != nil {
			logger.Infof(i18n.G("Failed to set owner on %s: %v"), target, err)
		}
	}

	// Set mode (symlinks don't have a mode of their own).
	if !isSymlink {
		err = handler.chmod(target, fInfo.Mode())
		if err != nil {
			logger.Infof(i18n.G("Failed to set mode on %s: %v"), target, err)
		}
	}

	// Set timestamps.
	if ok {
		if isSymlink {
			err = handler.lchtimes(target, fileStat.AccessTime(), fileStat.ModTime())
		} else {
			err = handler.chtimes(target, fileStat.AccessTime(), fileStat.ModTime())
		}

		if err != nil {
			logger.Infof(i18n.G("Failed to set timestamps on %s: %v"), target, err)
		}
	}
}

// sftpSetRemoteTimes applies the local modification time to a remote path on a best effort basis.
func sftpSetRemoteTimes(sftpConn *sftp.Client, targetPath string, fInfo os.FileInfo) {
	err := sftpConn.Chtimes(targetPath, fInfo.ModTime(), fInfo.ModTime())
	if err != nil {
		logger.Infof(i18n.G("Failed to set timestamps on %s: %v"), targetPath, err)
	}
}

// sftpPushArgs fills in the unset ownership and mode of args from the source, similar to cp.
// Without archive, only newly created files get the source permission bits, masked by the umask.
func sftpPushArgs(args *incus.InstanceFileArgs, fInfo os.FileInfo, archive bool, exists bool) {
	var mode os.FileMode
	var uid, gid int
	sftpInfo, ok := fInfo.Sys().(*sftp.FileStat)
	if ok {
		mode = fInfo.Mode()
		uid = int(sftpInfo.UID)
		gid = int(sftpInfo.GID)
	} else {
		mode, uid, gid = internalIO.GetOwnerMode(fInfo)
	}

	if !archive {
		if !exists && args.Mode == -1 {
			args.Mode = int(mode.Perm() &^ internalIO.GetUmask())
		}

		return
	}

	if args.UID == -1 {
		args.UID = int64(uid)
	}

	if args.GID == -1 {
		args.GID = int64(gid)
	}

	if args.Mode == -1 {
		args.Mode = int(mode)
	}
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

		defer logger.WarnOnError(file.Close, "Failed to close file")

		if push {
			_, err = util.SafeCopy(file, args.Content)
			if err != nil {
				return err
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
func sftpRecursivePullFile(sftpConn *sftp.Client, handler pullHandler, fInfo os.FileInfo, source string, normalizedSource string, targetDir string, quiet bool, archive bool, dereference bool, createRoot bool) error {
	// Symlinks created during this transfer, which a malicious server must not be able to make us follow.
	symlinks := map[string]os.FileInfo{}

	return sftpRecursivePullEntry(sftpConn, handler, fInfo, source, normalizedSource, targetDir, quiet, archive, dereference, createRoot, symlinks)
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
func sftpRecursivePullEntry(sftpConn *sftp.Client, handler pullHandler, fInfo os.FileInfo, source string, normalizedSource string, targetDir string, quiet bool, archive bool, dereference bool, createRoot bool, symlinks map[string]os.FileInfo) error {
	var fileType string
	if fInfo.IsDir() {
		fileType = "directory"
	} else if fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
		fileType = "symlink"
	} else {
		fileType = "file"
	}

	target := targetDir
	if createRoot {
		root := path.Base(source)
		// `cp` has a special behavior with the following paths.
		if root == "." || root == ".." {
			root = ""
		}

		target = handler.join(targetDir, root)
	}

	logger.Infof(i18n.G("Pulling %s from %s (%s)"), target, normalizedSource, fileType)

	// Never write through a symlink planted earlier in this same pull, replace it instead.
	if handler.isLocal() {
		name, planted := sftpPlantedSymlink(target, symlinks)
		if planted {
			err := handler.remove(target)
			if err != nil {
				return err
			}

			delete(symlinks, name)
		}
	}

	switch fileType {
	case "directory":
		// Keep the directory writable until its content has been pulled.
		created := true
		err := handler.mkdir(target, fInfo.Mode().Perm()|0o700)
		if err != nil {
			// If the error isn’t that the path already exists, there’s nothing we can do about it.
			if !errors.Is(err, os.ErrExist) {
				return err
			}

			created = false

			// The error is pretty wide, so we must check whether the existing path it a directory (in
			// which case we can continue) or not (in which case we must fail).
			stat, statErr := handler.stat(target)
			if statErr != nil || !stat.IsDir() {
				// Even if the stat error can contain interesting data, the actual error that led us here in
				// the first place is `err`.
				return err
			}
		}

		entries, err := sftpConn.ReadDir(normalizedSource)
		if err != nil {
			return err
		}

		for _, ent := range entries {
			nextP := path.Join(normalizedSource, ent.Name())
			stat := sftpConn.Lstat
			if dereference {
				stat = sftpConn.Stat
			}

			nextInfo, err := stat(nextP)
			if err != nil {
				return err
			}

			err = sftpRecursivePullEntry(sftpConn, handler, nextInfo, nextP, nextP, target, quiet, archive, dereference, true, symlinks)
			if err != nil {
				return err
			}
		}

		if archive {
			sftpSetLocalAttrs(handler, target, fInfo)
		} else if created {
			err = handler.chmod(target, fInfo.Mode().Perm()&^internalIO.GetUmask())
			if err != nil {
				return err
			}
		}

	case "file":
		src, err := sftpConn.Open(normalizedSource)
		if err != nil {
			return err
		}

		defer logger.WarnOnErrorExcept(src.Close, []error{os.ErrClosed}, "Failed to close source file")

		// New files get the source permissions (masked by the umask), existing ones keep theirs.
		dst, err := handler.open(target, fInfo, normalizedSource)
		if err != nil {
			return err
		}

		defer logger.WarnOnErrorExcept(dst.Close, []error{os.ErrClosed}, "Failed to close target file")

		progress := cli.ProgressRenderer{
			Format: fmt.Sprintf(i18n.G("Pulling %s from %s: %%s"), normalizedSource, target),
			Quiet:  quiet,
		}

		writer := &ioprogress.ProgressWriter{
			WriteCloser: dst,
			Tracker: &ioprogress.ProgressTracker{
				Handler: func(bytesReceived int64, speed int64) {
					progress.UpdateProgress(ioprogress.ProgressData{
						Text: fmt.Sprintf(i18n.G("%s (%s/s)"),
							units.GetByteSizeString(bytesReceived, 2),
							units.GetByteSizeString(speed, 2)),
					})
				},
			},
		}

		_, err = util.SafeCopy(writer, src)
		if err != nil {
			progress.Done("")
			return err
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

		if archive {
			sftpSetLocalAttrs(handler, target, fInfo)
		}

		progress.Done("")
	case "symlink":
		linkTarget, err := sftpConn.ReadLink(normalizedSource)
		if err != nil {
			return err
		}

		err = handler.symlink(linkTarget, target)
		if err != nil {
			return err
		}

		linkInfo, err := handler.lstat(target)
		if err != nil {
			return err
		}

		symlinks[target] = linkInfo

		if archive {
			sftpSetLocalAttrs(handler, target, fInfo)
		}

	default:
		return fmt.Errorf(i18n.G("Unknown file type '%s'"), fileType)
	}

	return nil
}

func sftpRecursivePushFile(sftpConn *sftp.Client, walkableSource string, source string, target string, args incus.InstanceFileArgs, quiet bool, archive bool, dereference bool, createRoot bool) error {
	root := ""
	if createRoot {
		root = filepath.Base(source)
		// `cp` has a special behavior with the following paths.
		if root == "." || root == ".." {
			root = ""
		}
	}

	return sftpRecursivePushEntry(sftpConn, walkableSource, path.Join(target, root), args, quiet, archive, dereference, true, map[string]struct{}{})
}

// sftpRecursivePushEntry pushes a local path and, for directories, its content.
func sftpRecursivePushEntry(sftpConn *sftp.Client, p string, targetPath string, args incus.InstanceFileArgs, quiet bool, archive bool, dereference bool, isRoot bool, ancestors map[string]struct{}) error {
	fInfo, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf(i18n.G("Failed to walk path for %s: %s"), p, err)
	}

	// Use the attributes of the dereferenced file when following symlinks.
	if dereference && fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
		fInfo, err = os.Stat(p)
		if err != nil {
			return err
		}
	}

	// Detect unsupported files
	if !fInfo.Mode().IsRegular() && !fInfo.Mode().IsDir() && fInfo.Mode()&os.ModeSymlink != os.ModeSymlink {
		return fmt.Errorf(i18n.G("'%s' isn't a supported file type"), p)
	}

	// Prepare for file transfer
	fileArgs := incus.InstanceFileArgs{
		UID:  args.UID,
		GID:  args.GID,
		Mode: -1,
	}

	// --mode only applies to the root of the transfer.
	if isRoot {
		fileArgs.Mode = args.Mode
	}

	var readCloser io.ReadCloser

	if fInfo.IsDir() {
		// Directory handling
		fileArgs.Type = "directory"
	} else if fInfo.Mode()&os.ModeSymlink == os.ModeSymlink {
		// Symlink handling
		symlinkTarget, err := os.Readlink(p)
		if err != nil {
			return err
		}

		fileArgs.Type = "symlink"
		fileArgs.Content = strings.NewReader(symlinkTarget)
		readCloser = io.NopCloser(fileArgs.Content)
	} else {
		// File handling
		f, err := os.Open(p)
		if err != nil {
			return fmt.Errorf(i18n.G("Failed to open source file %q: %v"), p, err)
		}

		defer logger.WarnOnError(f.Close, "Failed to close file")

		fileArgs.Type = "file"
		fileArgs.Content = f
		readCloser = f
	}

	progress := cli.ProgressRenderer{
		Format: fmt.Sprintf(i18n.G("Pushing %s to %s: %%s"), p, targetPath),
		Quiet:  quiet,
	}

	if fileArgs.Type != "directory" {
		contentLength, err := fileArgs.Content.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}

		_, err = fileArgs.Content.Seek(0, io.SeekStart)
		if err != nil {
			return err
		}

		fileArgs.Content = internalIO.NewReadSeeker(&ioprogress.ProgressReader{
			ReadCloser: readCloser,
			Tracker: &ioprogress.ProgressTracker{
				Length: contentLength,
				Handler: func(percent int64, speed int64) {
					progress.UpdateProgress(ioprogress.ProgressData{
						Text: fmt.Sprintf(i18n.G("%d%% (%s/s)"), percent,
							units.GetByteSizeString(speed, 2)),
					})
				},
			},
		}, fileArgs.Content)
	}

	// Existing files keep their ownership and mode unless requested otherwise.
	_, err = sftpConn.Lstat(targetPath)
	sftpPushArgs(&fileArgs, fInfo, archive, err == nil)

	logger.Infof(i18n.G("Pushing %s to %s (%s)"), p, targetPath, fileArgs.Type)
	err = sftpCreateFile(sftpConn, targetPath, fileArgs, true)
	if fileArgs.Type != "directory" {
		progress.Done("")
	}

	if err != nil {
		return err
	}

	if fInfo.IsDir() {
		// Detect symlink loops when dereferencing.
		if dereference {
			realPath, err := filepath.EvalSymlinks(p)
			if err != nil {
				return err
			}

			_, seen := ancestors[realPath]
			if seen {
				return fmt.Errorf(i18n.G("Cyclic symbolic link %q"), p)
			}

			ancestors[realPath] = struct{}{}
			defer delete(ancestors, realPath)
		}

		entries, err := os.ReadDir(p)
		if err != nil {
			return fmt.Errorf(i18n.G("Failed to walk path for %s: %s"), p, err)
		}

		for _, ent := range entries {
			err = sftpRecursivePushEntry(sftpConn, filepath.Join(p, ent.Name()), path.Join(targetPath, ent.Name()), args, quiet, archive, dereference, false, ancestors)
			if err != nil {
				return err
			}
		}
	}

	// Timestamps are set last so they're not changed by the directory content.
	if archive && fileArgs.Type != "symlink" {
		sftpSetRemoteTimes(sftpConn, targetPath, fInfo)
	}

	return nil
}

func sftpRecursiveMkdir(sftpConn *sftp.Client, p string, mode *os.FileMode, uid int64, gid int64) error {
	/* special case, every instance has a /, we don't need to do anything */
	if p == "/" {
		return nil
	}

	// Remove trailing "/" e.g. /A/B/C/. Otherwise we will end up with an
	// empty array entry "" which will confuse the Mkdir() loop below.
	pclean := path.Clean(p)
	parts := strings.Split(pclean, "/")
	i := len(parts)

	for ; i >= 1; i-- {
		cur := path.Join(parts[:i]...)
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
		cur := path.Join(parts[:i]...)
		if cur == "" {
			continue
		}

		cur = "/" + cur
		cur = strings.TrimLeft(cur, "/")

		modeArg := -1
		if mode != nil {
			modeArg = int(*mode)
		}

		args := incus.InstanceFileArgs{
			UID:  max(uid, 0),
			GID:  max(gid, 0),
			Mode: modeArg,
			Type: "directory",
		}

		logger.Infof(i18n.G("Creating %s (%s)"), cur, args.Type)
		err := sftpCreateFile(sftpConn, cur, args, false)
		if err != nil {
			return err
		}
	}

	return nil
}

// fileListEntry describes one entry of a file listing.
type fileListEntry struct {
	Name     string    `json:"name" yaml:"name"`
	Type     string    `json:"type" yaml:"type"`
	Size     int64     `json:"size" yaml:"size"`
	Mode     string    `json:"mode" yaml:"mode"`
	UID      int64     `json:"uid" yaml:"uid"`
	GID      int64     `json:"gid" yaml:"gid"`
	Modified time.Time `json:"modified" yaml:"modified"`
}

var fileListColumns = map[rune]listColumn[fileListEntry]{
	'n': {i18n.G("NAME"), i18n.G("Name"), func(entry fileListEntry) string { return entry.Name }},
	't': {i18n.G("TYPE"), i18n.G("Type"), func(entry fileListEntry) string { return entry.Type }},
	's': {i18n.G("SIZE"), i18n.G("Size"), func(entry fileListEntry) string { return units.GetByteSizeStringIEC(entry.Size, 2) }},
	'm': {i18n.G("MODE"), i18n.G("Mode"), func(entry fileListEntry) string { return entry.Mode }},
	'u': {i18n.G("UID"), i18n.G("UID"), func(entry fileListEntry) string { return strconv.FormatInt(entry.UID, 10) }},
	'g': {i18n.G("GID"), i18n.G("GID"), func(entry fileListEntry) string { return strconv.FormatInt(entry.GID, 10) }},
	'M': {i18n.G("MODIFIED"), i18n.G("Modification date"), func(entry fileListEntry) string { return entry.Modified.Local().Format(dateLayout) }},
}

// fileListEntryFromInfo converts the SFTP file info into a listing entry.
func fileListEntryFromInfo(fInfo os.FileInfo) fileListEntry {
	entry := fileListEntry{Name: fInfo.Name(), Type: "file", Size: fInfo.Size(), Modified: fInfo.ModTime()}
	if fInfo.IsDir() {
		entry.Type = "directory"
	} else if fInfo.Mode()&os.ModeSymlink != 0 {
		entry.Type = "symlink"
	}

	// Render the mode in octal with its special bits.
	mode := uint32(fInfo.Mode().Perm())
	if fInfo.Mode()&os.ModeSetuid != 0 {
		mode |= 0o4000
	}

	if fInfo.Mode()&os.ModeSetgid != 0 {
		mode |= 0o2000
	}

	if fInfo.Mode()&os.ModeSticky != 0 {
		mode |= 0o1000
	}

	entry.Mode = fmt.Sprintf("%04o", mode)

	stat, ok := fInfo.Sys().(*sftp.FileStat)
	if ok {
		entry.UID = int64(stat.UID)
		entry.GID = int64(stat.GID)
	}

	return entry
}

// sftpListFiles lists a remote path, the content of a directory or the entry itself otherwise.
func sftpListFiles(sftpConn *sftp.Client, filePath string) ([]fileListEntry, error) {
	normalizedPath, _ := normalizePath(filePath)

	fInfo, err := sftpConn.Stat(normalizedPath)
	if err != nil {
		return nil, err
	}

	var fInfos []os.FileInfo
	if fInfo.IsDir() {
		fInfos, err = sftpConn.ReadDir(normalizedPath)
		if err != nil {
			return nil, err
		}
	} else {
		// Show the symlink itself rather than its target.
		fInfo, err = sftpConn.Lstat(normalizedPath)
		if err != nil {
			return nil, err
		}

		fInfos = []os.FileInfo{fInfo}
	}

	slices.SortFunc(fInfos, func(a os.FileInfo, b os.FileInfo) int { return strings.Compare(a.Name(), b.Name()) })
	entries := make([]fileListEntry, len(fInfos))
	for i, fInfo := range fInfos {
		entries[i] = fileListEntryFromInfo(fInfo)
	}

	return entries, nil
}

// sftpShowFileInfo prints the details of a remote path, following a symlink only when dereferencing.
func sftpShowFileInfo(sftpConn *sftp.Client, filePath string, dereference bool) error {
	normalizedPath, _ := normalizePath(filePath)

	statFunc := sftpConn.Lstat
	if dereference {
		statFunc = sftpConn.Stat
	}

	fInfo, err := statFunc(normalizedPath)
	if err != nil {
		return err
	}

	entry := fileListEntryFromInfo(fInfo)

	fmt.Printf(i18n.G("Name: %s")+"\n", entry.Name)
	fmt.Printf(i18n.G("Type: %s")+"\n", entry.Type)

	if entry.Type == "symlink" {
		target, err := sftpConn.ReadLink(normalizedPath)
		if err != nil {
			return err
		}

		fmt.Printf(i18n.G("Target: %s")+"\n", target)
	}

	fmt.Printf(i18n.G("Size: %s")+"\n", units.GetByteSizeStringIEC(entry.Size, 2))
	fmt.Printf(i18n.G("Mode: %s")+"\n", entry.Mode)
	fmt.Printf(i18n.G("UID: %d")+"\n", entry.UID)
	fmt.Printf(i18n.G("GID: %d")+"\n", entry.GID)

	stat, ok := fInfo.Sys().(*sftp.FileStat)
	if ok {
		fmt.Printf(i18n.G("Accessed: %s")+"\n", time.Unix(int64(stat.Atime), 0).Local().Format(dateLayout))
	}

	fmt.Printf(i18n.G("Modified: %s")+"\n", entry.Modified.Local().Format(dateLayout))

	return nil
}
