package drivers

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Test GetVolumeMountPath.
func TestGetVolumeMountPath(t *testing.T) {
	poolName := "testpool"

	// Test custom volume.
	path := GetVolumeMountPath(poolName, VolumeTypeCustom, "testvol")
	expected := GetPoolMountPath(poolName) + "/custom/testvol"
	assert.Equal(t, expected, path)

	// Test custom volume snapshot.
	path = GetVolumeMountPath(poolName, VolumeTypeCustom, "testvol/snap1")
	expected = GetPoolMountPath(poolName) + "/custom-snapshots/testvol/snap1"
	assert.Equal(t, expected, path)

	// Test image volume.
	path = GetVolumeMountPath(poolName, VolumeTypeImage, "fingerprint")
	expected = GetPoolMountPath(poolName) + "/images/fingerprint"
	assert.Equal(t, expected, path)

	// Test container volume.
	path = GetVolumeMountPath(poolName, VolumeTypeContainer, "testvol")
	expected = GetPoolMountPath(poolName) + "/containers/testvol"
	assert.Equal(t, expected, path)

	// Test virtual-machine volume.
	path = GetVolumeMountPath(poolName, VolumeTypeVM, "testvol")
	expected = GetPoolMountPath(poolName) + "/virtual-machines/testvol"
	assert.Equal(t, expected, path)
}

// Test BlockDiskSizeBytes on a raw file, by path and through a file descriptor that was opened for it.
func TestBlockDiskSizeBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), genericVolumeDiskFile)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Truncate(path, 1024*1024))

	size, err := BlockDiskSizeBytes(path)
	require.NoError(t, err)
	assert.Equal(t, int64(1024*1024), size)

	f, err := os.OpenFile(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	defer func() { _ = f.Close() }()

	size, err = BlockDiskSizeBytes(fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd()))
	require.NoError(t, err)
	assert.Equal(t, int64(1024*1024), size)
}
