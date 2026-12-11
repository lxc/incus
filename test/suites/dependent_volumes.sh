test_dependent_volumes() {
    ensure_import_testimage

    # shellcheck disable=2039,3043
    local storage_pool storage_volume
    storage_pool="incustest-$(basename "${INCUS_DIR}")"
    storage_volume="${storage_pool}-vol1"
    storage_volume2="${storage_pool}-vol2"

    incus init testimage c1
    incus storage volume create "${storage_pool}" "${storage_volume}"

    # Verify that setting a disk as dependent also marks the volume as dependent
    incus storage volume attach "${storage_pool}" "${storage_volume}" c1 vol1 /mnt/disk
    incus config device set c1 vol1 dependent=true
    incus storage volume get "${storage_pool}" "${storage_volume}" dependent | grep -Fx 'true'

    # Verify that removing the dependent flag from a disk also unmarks the volume as dependent
    incus config device unset c1 vol1 dependent
    ! incus storage volume get "${storage_pool}" "${storage_volume}" dependent | grep . || false
    incus storage volume detach "${storage_pool}" "${storage_volume}" c1

    # Attaching a volume with snapshots as dependent is not allowed
    incus storage volume snapshot create "${storage_pool}" "${storage_volume}" snap0
    incus storage volume attach "${storage_pool}" "${storage_volume}" c1 vol1 /mnt/disk
    ! incus config device set c1 vol1 dependent=true || false
    incus storage volume detach "${storage_pool}" "${storage_volume}" c1
    incus storage volume snapshot rm "${storage_pool}" "${storage_volume}" snap0

    # Create a blank snapshot on the volume if the instance already has a snapshot
    incus snapshot create c1 snap-test --expiry 1d
    incus storage volume attach "${storage_pool}" "${storage_volume}" c1 vol1 /mnt/disk
    incus config device set c1 vol1 dependent=true
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq 'length == 1')" = "true" ]
    snap_name=$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq -r '.[0].name')
    [ "${snap_name}" = "${storage_volume}/snap-test" ]

    # The instance snapshot expiry isn't copied onto the volume snapshot
    incus query "/1.0/storage-pools/${storage_pool}/volumes/custom/${storage_volume}/snapshots/snap-test" | jq -r .expires_at | grep -q '^0001-01-01'

    # Creating snapshots on an instance creates snapshots on dependent volumes
    incus snapshot create c1 snap-test2
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq 'length == 2')" = "true" ]
    snap_name=$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq -r '.[1].name')
    [ "${snap_name}" = "${storage_volume}/snap-test2" ]

    # Creating snapshots on a dependent volume is not allowed
    ! incus storage volume snapshot create "${storage_pool}" "${storage_volume}" || false

    # Deleting snapshots on a dependent volume is not allowed
    ! incus storage volume snapshot delete "${storage_pool}" "${storage_volume}" snap-test2 || false

    # Renaming snapshots on a dependent volume is not allowed
    ! incus storage volume snapshot rename "${storage_pool}" "${storage_volume}" snap-test2 snap-test3 || false

    # Renaming an instance snapshot renames the volume snapshot
    incus snapshot rename c1 snap-test2 snap-test3
    snap_name=$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq -r '.[1].name')
    [ "${snap_name}" = "${storage_volume}/snap-test3" ]
    incus snapshot rename c1 snap-test3 snap-test2

    vol_id="(SELECT id FROM storage_volumes WHERE name='${storage_volume}' AND type=2)"

    # Expired dependent volume snapshots are left for their instance snapshot to remove
    incus admin sql global "UPDATE storage_volumes_snapshots SET expiry_date='$(date --rfc-3339=seconds -u -d "1 hour ago")' WHERE name='snap-test2' AND storage_volume_id=${vol_id}" | grep -qxF "Rows affected: 1"
    sleep 75
    incus storage volume snapshot show "${storage_pool}" "${storage_volume}" snap-test2

    # A missing dependent volume snapshot doesn't block deleting the instance snapshot
    incus admin sql global "UPDATE storage_volumes_config SET value='false' WHERE key='dependent' AND storage_volume_id=${vol_id}" | grep -qxF "Rows affected: 1"
    incus storage volume snapshot delete "${storage_pool}" "${storage_volume}" snap-test2
    incus admin sql global "UPDATE storage_volumes_config SET value='true' WHERE key='dependent' AND storage_volume_id=${vol_id}" | grep -qxF "Rows affected: 1"
    incus snapshot delete c1 snap-test2
    incus snapshot create c1 snap-test2

    # Deleting an instance snapshot deletes the volume snapshot
    incus snapshot delete c1 snap-test2
    incus snapshot delete c1 snap-test
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq 'length == 0')" = "true" ]

    # Attaching a dependent volume to another instance is not allowed
    incus init testimage c2
    ! incus storage volume attach "${storage_pool}" "${storage_volume}" c2 vol1 /mnt/disk || false

    # Disallow creating volumes with the 'dependent' flag
    ! incus storage volume create "${storage_pool}" "${storage_volume2}" dependent=true || false

    # Adding a volume as dependent using 'incus config device add' should also mark the volume as dependent
    incus storage volume create "${storage_pool}" "${storage_volume2}"
    incus config device add c1 vol2 disk pool="${storage_pool}" source="${storage_volume2}" dependent=true path=/extra
    incus storage volume get "${storage_pool}" "${storage_volume2}" dependent | grep -Fx 'true'

    # Renaming and moving a dependent volume updates the instance device
    incus storage volume rename "${storage_pool}" "${storage_volume2}" "${storage_volume2}-renamed"
    incus config device get c1 vol2 source | grep -Fx "${storage_volume2}-renamed"
    incus storage create "${storage_pool}-move" dir
    incus storage volume move "${storage_pool}/${storage_volume2}-renamed" "${storage_pool}-move/${storage_volume2}"
    incus config device get c1 vol2 pool | grep -Fx "${storage_pool}-move"
    incus storage volume move "${storage_pool}-move/${storage_volume2}" "${storage_pool}/${storage_volume2}"
    incus config device get c1 vol2 pool | grep -Fx "${storage_pool}"
    incus config device get c1 vol2 source | grep -Fx "${storage_volume2}"
    incus storage volume get "${storage_pool}" "${storage_volume2}" dependent | grep -Fx 'true'
    incus storage delete "${storage_pool}-move"

    # Snapshots on the instance and dependent volumes must survive export and import.
    incus snapshot create c1 snap-export
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq 'length == 1')" = "true" ]
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume2}" --format json | jq 'length == 1')" = "true" ]

    # Export the instance and dependent volumes.
    incus export c1 "${INCUS_DIR}/c1.tar.gz"
    incus delete -f c1

    # Import the instance from tarball.
    incus import "${INCUS_DIR}/c1.tar.gz"
    [ "$(incus query /1.0/instances/c1/snapshots | jq 'length == 1')" = "true" ]
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume}" --format json | jq 'length == 1')" = "true" ]
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume2}" --format json | jq 'length == 1')" = "true" ]
    incus storage volume get "${storage_pool}" "${storage_volume}" dependent | grep -Fx 'true'
    incus storage volume get "${storage_pool}" "${storage_volume2}" dependent | grep -Fx 'true'
    incus snapshot delete c1 snap-export

    # Detaching the volume removes the 'dependent' flag
    incus storage volume detach "${storage_pool}" "${storage_volume2}" c1
    ! incus storage volume get "${storage_pool}" "${storage_volume2}" dependent | grep . || false

    # Deleting an instance deletes the volume
    incus delete --force c1
    [ "$(incus storage volume ls "${storage_pool}" "${storage_volume}" --format json | jq 'length == 0')" = "true" ]

    # Copying from an instance snapshot takes the dependent volumes from that snapshot
    storage_volume4="${storage_pool}-vol4"
    storage_volume5="${storage_pool}-vol5"
    incus launch testimage c4
    incus storage volume create "${storage_pool}" "${storage_volume4}"
    incus config device add c4 vol4 disk pool="${storage_pool}" source="${storage_volume4}" path=/mnt dependent=true
    incus exec c4 -- touch /mnt/before
    incus snapshot create c4 snap0
    incus exec c4 -- touch /mnt/after
    incus copy c4/snap0 c5 --device "vol4,source=${storage_volume5}"
    incus start c5
    incus exec c5 -- test -e /mnt/before
    ! incus exec c5 -- test -e /mnt/after || false
    incus delete --force c4 c5

    # Dependent volumes work in a project using the default project's storage volumes
    storage_volume3="${storage_pool}-vol3"
    incus project create depvols -c features.storage.volumes=false -c features.images=false -c features.profiles=false
    incus init testimage c3 --project depvols
    incus storage volume create "${storage_pool}" "${storage_volume3}" --project depvols
    incus config device add c3 vol3 disk pool="${storage_pool}" source="${storage_volume3}" path=/mnt dependent=true --project depvols
    incus snapshot create c3 snap0 --project depvols
    [ "$(incus storage volume snapshot ls "${storage_pool}" "${storage_volume3}" --format json | jq 'length == 1')" = "true" ]
    incus delete --force c3 --project depvols
    [ "$(incus storage volume ls "${storage_pool}" "${storage_volume3}" --format json | jq 'length == 0')" = "true" ]
    incus project delete depvols

    # Copying an instance from a snapshot takes the dependent volume from the matching snapshot
    storage_volume4="${storage_pool}-vol4"
    incus init testimage c4
    incus storage volume create "${storage_pool}" "${storage_volume4}"
    incus config device add c4 vol4 disk pool="${storage_pool}" source="${storage_volume4}" path=/mnt/vol4 dependent=true
    incus start c4
    incus exec c4 -- sh -c 'echo before > /root/f; echo before > /mnt/vol4/f'
    incus snapshot create c4 snap-copy
    incus exec c4 -- sh -c 'echo after > /root/f; echo after > /mnt/vol4/f'
    incus copy c4/snap-copy c5 -d vol4,source="${storage_volume4}-copy"
    incus start c5
    [ "$(incus exec c5 -- cat /root/f)" = "before" ]
    [ "$(incus exec c5 -- cat /mnt/vol4/f)" = "before" ]

    # Refreshing from the instance keeps the copy's own volume and brings in the snapshot
    incus stop --force c5
    incus copy c4 c5 --refresh
    incus start c5
    [ "$(incus exec c5 -- cat /root/f)" = "after" ]
    [ "$(incus exec c5 -- cat /mnt/vol4/f)" = "after" ]
    incus config device get c5 vol4 source | grep -Fx "${storage_volume4}-copy"

    # The copied snapshot refers to the copied volume and restores it
    incus stop --force c5
    incus snapshot restore c5 snap-copy
    incus start c5
    [ "$(incus exec c5 -- cat /root/f)" = "before" ]
    [ "$(incus exec c5 -- cat /mnt/vol4/f)" = "before" ]
    incus delete --force c5
    [ "$(incus storage volume ls "${storage_pool}" "${storage_volume4}-copy" --format json | jq 'length == 0')" = "true" ]

    # Same when copying across pools
    incus storage create "${storage_pool}-dir" dir
    incus copy c4/snap-copy c6 -s "${storage_pool}-dir" -d vol4,pool="${storage_pool}-dir" -d vol4,source="${storage_volume4}-copy"
    incus start c6
    [ "$(incus exec c6 -- cat /root/f)" = "before" ]
    [ "$(incus exec c6 -- cat /mnt/vol4/f)" = "before" ]
    incus stop --force c6
    incus copy c4 c6 --refresh
    incus start c6
    [ "$(incus exec c6 -- cat /root/f)" = "after" ]
    [ "$(incus exec c6 -- cat /mnt/vol4/f)" = "after" ]
    incus config device get c6 vol4 pool | grep -Fx "${storage_pool}-dir"
    incus delete --force c6
    [ "$(incus storage volume ls "${storage_pool}-dir" "${storage_volume4}-copy" --format json | jq 'length == 0')" = "true" ]
    incus storage delete "${storage_pool}-dir"
    incus delete --force c4

    # Cleanup
    rm "${INCUS_DIR}/c1.tar.gz"
    incus storage volume delete "${storage_pool}" "${storage_volume2}"
    incus delete --force c2
}
