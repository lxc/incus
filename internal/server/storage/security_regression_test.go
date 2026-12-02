package storage

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lxc/incus/v7/internal/migration"
	localMigration "github.com/lxc/incus/v7/internal/server/migration"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
)

func strPtr(s string) *string {
	return &s
}

// TestDependentVolumesAgainstOffer checks that a migration peer can't redefine the dependent volumes in its response (GHSA-q9fc-p923-6vp7).
func TestDependentVolumesAgainstOffer(t *testing.T) {
	offer := []*migration.DependentVolume{
		{
			Name:        strPtr("vol1"),
			Pool:        strPtr("pool1"),
			ContentType: strPtr("filesystem"),
			DeviceName:  strPtr("disk1"),
		},
	}

	err := ValidateDependentVolumesAgainstOffer(offer, offer)
	require.NoError(t, err)

	// A device that was never offered.
	err = ValidateDependentVolumesAgainstOffer(offer, []*migration.DependentVolume{
		{
			Name:        strPtr("vol2"),
			Pool:        strPtr("pool1"),
			ContentType: strPtr("filesystem"),
			DeviceName:  strPtr("disk2"),
		},
	})
	require.ErrorContains(t, err, "was not offered")

	// The offered device with a different volume name, pool or content type.
	for _, tampered := range []*migration.DependentVolume{
		{Name: strPtr("../../../root/evil"), Pool: strPtr("pool1"), ContentType: strPtr("filesystem"), DeviceName: strPtr("disk1")},
		{Name: strPtr("vol1"), Pool: strPtr("otherpool"), ContentType: strPtr("filesystem"), DeviceName: strPtr("disk1")},
		{Name: strPtr("vol1"), Pool: strPtr("pool1"), ContentType: strPtr("block"), DeviceName: strPtr("disk1")},
	} {
		err = ValidateDependentVolumesAgainstOffer(offer, []*migration.DependentVolume{tampered})
		require.ErrorContains(t, err, "doesn't match the offer")
	}
}

// TestDependentVolumeNilFields checks that a dependent volume with missing optional fields doesn't crash the daemon (GHSA-q9fc-p923-6vp7).
func TestDependentVolumeNilFields(t *testing.T) {
	require.NotPanics(t, func() {
		args := localMigration.ProtobufToDependentVolume(&migration.DependentVolume{}, localMigration.Type{}, nil)
		require.Empty(t, args.Name)
		require.Empty(t, args.Pool)
		require.Empty(t, args.DeviceName)
		require.Empty(t, args.ContentType)
	})
}

// TestStripMetadata checks that an entry with an over-long absolute path is removed and doesn't shield the others.
func TestStripMetadata(t *testing.T) {
	instPath := t.TempDir()

	root, err := os.OpenRoot(instPath)
	require.NoError(t, err)

	defer func() { _ = root.Close() }()

	// A symlink whose absolute path is longer than PATH_MAX, sorted before everything else.
	deep := strings.TrimSuffix(strings.Repeat(strings.Repeat("a", 243)+"/", 17), "/")
	require.NoError(t, root.MkdirAll(deep, 0o700))
	require.NoError(t, root.Symlink("/", filepath.Join(deep, "link")))

	// Entries to remove.
	require.NoError(t, root.Symlink("/", "rootfs"))
	require.NoError(t, root.Symlink("../other", "qemu.nvram"))
	require.NoError(t, root.Mkdir("templates", 0o700))
	require.NoError(t, root.Symlink("/etc", "templates/hosts.tpl"))

	// Entries to keep.
	require.NoError(t, root.WriteFile("metadata.yaml", nil, 0o600))
	require.NoError(t, root.Mkdir("config", 0o700))
	require.NoError(t, root.Symlink("incus-agent", "config/lxd-agent"))

	removed, err := stripMetadata(instPath)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		filepath.Join(instPath, deep, "link"),
		filepath.Join(instPath, "rootfs"),
		filepath.Join(instPath, "qemu.nvram"),
		filepath.Join(instPath, "templates/hosts.tpl"),
	}, removed)

	for _, name := range []string{filepath.Join(deep, "link"), "rootfs", "qemu.nvram", "templates/hosts.tpl"} {
		_, err = root.Lstat(name)
		require.ErrorIs(t, err, fs.ErrNotExist, name)
	}

	for _, name := range []string{deep, "templates", "metadata.yaml", "config/lxd-agent"} {
		_, err = root.Lstat(name)
		require.NoError(t, err, name)
	}

	// The guest's own root filesystem is left alone.
	require.NoError(t, root.Mkdir("rootfs", 0o700))
	require.NoError(t, root.Symlink("/", "rootfs/link"))

	removed, err = stripMetadata(instPath)
	require.NoError(t, err)
	require.Empty(t, removed)

	_, err = root.Lstat("rootfs/link")
	require.NoError(t, err)
}

// indexHeaderConn serves an index header and drops the response.
type indexHeaderConn struct {
	io.Reader
}

func (c *indexHeaderConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func (c *indexHeaderConn) Close() error {
	return nil
}

// TestMigrationIndexHeaderNilVolumeSnapshot checks that a null volume snapshot in the index header is refused.
func TestMigrationIndexHeaderNilVolumeSnapshot(t *testing.T) {
	b := &backend{}
	l := logger.AddContext(logger.Ctx{})

	conn := &indexHeaderConn{bytes.NewBufferString(`{"config": {"VolumeSnapshots": [{"Name": "snap0"}]}}`)}
	info, err := b.migrationIndexHeaderReceive(l, localMigration.IndexHeaderVersion, conn, false)
	require.NoError(t, err)
	require.Len(t, info.Config.VolumeSnapshots, 1)

	conn = &indexHeaderConn{bytes.NewBufferString(`{"config": {"VolumeSnapshots": [null]}}`)}
	_, err = b.migrationIndexHeaderReceive(l, localMigration.IndexHeaderVersion, conn, false)
	require.ErrorContains(t, err, "Bad volume snapshot definition")
}

// TestCustomVolumeLock checks that a custom volume can't be replaced while it's being read.
func TestCustomVolumeLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	// Readers share the lock, including through snapshots of the volume.
	unlockReader, err := CustomVolumeLock(ctx, "pool1", "default", "vol1", false)
	require.NoError(t, err)

	unlockSnapReader, err := CustomVolumeLock(ctx, "pool1", "default", "vol1/snap0", false)
	require.NoError(t, err)

	// Other volumes aren't affected.
	unlockOther, err := CustomVolumeLock(ctx, "pool1", "default", "vol2", true)
	require.NoError(t, err)
	unlockOther()

	unlockOther, err = CustomVolumeLock(ctx, "pool1", "project1", "vol1", true)
	require.NoError(t, err)
	unlockOther()

	// An exclusive user gives up while there are readers.
	_, err = CustomVolumeLock(ctx, "pool1", "default", "vol1", true)
	require.True(t, api.StatusErrorCheck(err, http.StatusLocked))
	require.ErrorContains(t, err, `Storage volume "vol1" is in use by another operation`)

	unlockReader()
	unlockSnapReader()

	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	// And readers give up while there is an exclusive user.
	unlockWriter, err := CustomVolumeLock(ctx, "pool1", "default", "vol1", true)
	require.NoError(t, err)

	_, err = CustomVolumeLock(ctx, "pool1", "default", "vol1/snap0", false)
	require.True(t, api.StatusErrorCheck(err, http.StatusLocked))

	unlockWriter()
}
