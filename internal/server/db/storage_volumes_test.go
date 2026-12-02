//go:build linux && cgo && !agent

package db_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/shared/api"
)

// Addresses of all nodes with matching volume name are returned.
func TestGetStorageVolumeNodes(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	nodeID1 := int64(1) // This is the default local member

	nodeID2, err := tx.CreateNode("node2", "1.2.3.4:666")
	require.NoError(t, err)

	nodeID3, err := tx.CreateNode("node3", "5.6.7.8:666")
	require.NoError(t, err)

	poolID := addPool(t, tx, "pool1")
	addVolume(t, tx, poolID, nodeID1, "volume1")
	addVolume(t, tx, poolID, nodeID2, "volume1")
	addVolume(t, tx, poolID, nodeID3, "volume2")
	addVolume(t, tx, poolID, nodeID2, "volume2")

	nodes, err := tx.GetStorageVolumeNodes(context.Background(), poolID, "default", "volume1", 1)
	require.NoError(t, err)

	assert.Equal(t, []db.NodeInfo{
		{
			ID:      nodeID1,
			Name:    "none",
			Address: "0.0.0.0",
		},
		{
			ID:      nodeID2,
			Name:    "node2",
			Address: "1.2.3.4:666",
		},
	}, nodes)
}

func addPool(t *testing.T, tx *db.ClusterTx, name string) int64 {
	stmt := `
INSERT INTO storage_pools(name, driver, description) VALUES (?, 'dir', '')
`
	result, err := tx.Tx().Exec(stmt, name)
	require.NoError(t, err)

	id, err := result.LastInsertId()
	require.NoError(t, err)

	return id
}

func addVolume(t *testing.T, tx *db.ClusterTx, poolID, nodeID int64, name string) {
	stmt := `
INSERT INTO storage_volumes(storage_pool_id, node_id, name, type, project_id, description) VALUES (?, ?, ?, 1, 1, '')
`
	_, err := tx.Tx().Exec(stmt, poolID, nodeID, name)
	require.NoError(t, err)
}

// Volumes and snapshots get their own config, however many are listed.
func TestGetStoragePoolVolumes(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	poolID := addPool(t, tx, "pool1")

	for i := range 20 {
		name := fmt.Sprintf("vol%d", i)

		_, err := tx.CreateStoragePoolVolume(ctx, "default", name, "", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"user.name": name}, 0, time.Time{})
		require.NoError(t, err)

		_, err = tx.CreateStorageVolumeSnapshot(ctx, "default", name+"/snap0", "", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"user.name": name + "/snap0"}, time.Time{}, time.Time{})
		require.NoError(t, err)
	}

	// Full listing.
	volumes, err := tx.GetStoragePoolVolumes(ctx, poolID, true)
	require.NoError(t, err)
	require.Len(t, volumes, 40)

	for _, volume := range volumes {
		assert.Equal(t, map[string]string{"user.name": volume.Name}, map[string]string(volume.Config))
	}

	// Single volume and single snapshot.
	for _, name := range []string{"vol7", "vol7/snap0"} {
		volume, err := tx.GetStoragePoolVolume(ctx, poolID, "default", db.StoragePoolVolumeTypeCustom, name, true)
		require.NoError(t, err)
		assert.Equal(t, name, volume.Name)
		assert.Equal(t, map[string]string{"user.name": name}, map[string]string(volume.Config))
	}

	// Type filter.
	volType := db.StoragePoolVolumeTypeImage
	volumes, err = tx.GetStoragePoolVolumes(ctx, poolID, true, db.StorageVolumeFilter{Type: &volType})
	require.NoError(t, err)
	assert.Empty(t, volumes)
}

// A config above the key limit is refused unless the volume already holds as many keys.
func TestStoragePoolVolumeConfigLimit(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	poolID := addPool(t, tx, "pool1")

	config := func(count int) map[string]string {
		config := make(map[string]string, count)
		for i := range count {
			config[fmt.Sprintf("user.%d", i)] = "x"
		}

		return config
	}

	_, err := tx.CreateStoragePoolVolume(ctx, "default", "big", "", db.StoragePoolVolumeTypeCustom, poolID, config(cluster.MaxConfigKeys+1), 0, time.Time{})
	require.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	volumeID, err := tx.CreateStoragePoolVolume(ctx, "default", "vol", "", db.StoragePoolVolumeTypeCustom, poolID, config(cluster.MaxConfigKeys), 0, time.Time{})
	require.NoError(t, err)

	err = tx.UpdateStoragePoolVolume(ctx, "default", "vol", db.StoragePoolVolumeTypeCustom, poolID, "", config(cluster.MaxConfigKeys+1))
	require.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	// A volume from before the limit stays updatable as long as it doesn't grow.
	for i := range 10 {
		_, err = tx.Tx().ExecContext(ctx, "INSERT INTO storage_volumes_config (storage_volume_id, key, value) VALUES (?, ?, 'x')", volumeID, fmt.Sprintf("user.old%d", i))
		require.NoError(t, err)
	}

	err = tx.UpdateStoragePoolVolume(ctx, "default", "vol", db.StoragePoolVolumeTypeCustom, poolID, "", config(cluster.MaxConfigKeys+10))
	require.NoError(t, err)

	err = tx.UpdateStoragePoolVolume(ctx, "default", "vol", db.StoragePoolVolumeTypeCustom, poolID, "", config(cluster.MaxConfigKeys+11))
	require.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	// A snapshot may hold as many keys as its volume.
	_, err = tx.CreateStorageVolumeSnapshot(ctx, "default", "vol/snap0", "", db.StoragePoolVolumeTypeCustom, poolID, config(cluster.MaxConfigKeys+10), time.Time{}, time.Time{})
	require.NoError(t, err)

	_, err = tx.CreateStorageVolumeSnapshot(ctx, "default", "vol/snap1", "", db.StoragePoolVolumeTypeCustom, poolID, config(cluster.MaxConfigKeys+11), time.Time{}, time.Time{})
	require.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))
}
