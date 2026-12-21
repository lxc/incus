test_container_devices_disk() {
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    incus init testimage foo

    test_container_devices_disk_shift
    test_container_devices_disk_subpath
    test_container_devices_raw_mount_options
    test_container_devices_disk_ceph
    test_container_devices_disk_cephfs
    test_container_devices_disk_socket
    test_container_devices_disk_char
    test_container_devices_disk_tmpfs
    test_container_devices_disk_symlink
    test_container_devices_disk_initial_copy

    incus delete -f foo
}

test_container_devices_disk_initial_copy() {
    POOL=$(incus profile device get default root pool)

    # Populate a directory inside the container.
    incus launch testimage foo-copy
    incus exec foo-copy -- mkdir -p /opt/data/sub
    echo hello | incus file push - foo-copy/opt/data/hello
    echo nested | incus file push - foo-copy/opt/data/sub/nested
    incus exec foo-copy -- ln -s hello /opt/data/link
    incus exec foo-copy -- chown 1000:1000 /opt/data/sub/nested
    incus exec foo-copy -- chmod 4750 /opt/data/sub/nested
    incus exec foo-copy -- chown 1000:1000 /opt/data
    incus exec foo-copy -- chmod 750 /opt/data

    # Validation.
    ! incus config device add foo-copy data disk source=/tmp path=/opt/data initial.copy=true || false
    incus storage volume create "${POOL}" foo-copy

    # Can't be added to a running container.
    ! incus config device add foo-copy data disk pool="${POOL}" source=foo-copy path=/opt/data initial.copy=true || false
    incus stop -f foo-copy

    # Copy on first start.
    incus config device add foo-copy data disk pool="${POOL}" source=foo-copy path=/opt/data initial.copy=true
    incus start foo-copy
    [ "$(incus storage volume get "${POOL}" foo-copy volatile.initial.copied)" = "true" ]
    [ "$(incus exec foo-copy -- cat /opt/data/hello)" = "hello" ]
    [ "$(incus exec foo-copy -- cat /opt/data/sub/nested)" = "nested" ]
    [ "$(incus exec foo-copy -- readlink /opt/data/link)" = "hello" ]
    [ "$(incus exec foo-copy -- stat -c '%u %g %a' /opt/data)" = "1000 1000 750" ]
    [ "$(incus exec foo-copy -- stat -c '%u %g %a' /opt/data/sub/nested)" = "1000 1000 4750" ]
    [ "$(incus exec foo-copy -- stat -c '%u %g %a' /opt/data/hello)" = "0 0 644" ]

    # Updating the device on the running container is fine once copied.
    incus config device set foo-copy data readonly=true
    ! incus exec foo-copy -- touch /opt/data/readonly || false
    [ "$(incus exec foo-copy -- cat /opt/data/hello)" = "hello" ]
    incus config device unset foo-copy data readonly
    incus exec foo-copy -- touch /opt/data/writable
    incus exec foo-copy -- rm /opt/data/writable

    # Never copied again, even once emptied.
    incus exec foo-copy -- rm -rf /opt/data/hello /opt/data/sub /opt/data/link
    incus restart -f foo-copy
    [ "$(incus exec foo-copy -- ls /opt/data | grep -cv lost+found)" = "0" ]

    # Nor when attached to another container.
    incus init testimage foo-copy2
    echo other | incus file push -p - foo-copy2/opt/other/file
    incus config device add foo-copy2 data disk pool="${POOL}" source=foo-copy path=/opt/other initial.copy=true
    incus start foo-copy2
    [ "$(incus exec foo-copy2 -- ls /opt/other | grep -cv lost+found)" = "0" ]

    # A sub-path is populated when it's empty too.
    incus storage volume create "${POOL}" foo-copy-sub
    incus init testimage foo-copy3
    echo subpath | incus file push -p - foo-copy3/opt/data/file
    incus config device add foo-copy3 data disk pool="${POOL}" source=foo-copy-sub/some/sub path=/opt/data initial.copy=true
    incus start foo-copy3
    [ "$(incus exec foo-copy3 -- cat /opt/data/file)" = "subpath" ]
    [ "$(incus storage volume get "${POOL}" foo-copy-sub volatile.initial.copied)" = "true" ]

    # Ownership is translated to the container's ID map on an unmapped volume too.
    incus storage volume create "${POOL}" foo-copy-unmapped security.unmapped=true
    incus init testimage foo-copy4
    echo unmapped | incus file push -p --uid 1000 --gid 1000 - foo-copy4/opt/data/file
    incus config device add foo-copy4 data disk pool="${POOL}" source=foo-copy-unmapped path=/opt/data initial.copy=true
    incus start foo-copy4
    [ "$(incus exec foo-copy4 -- stat -c '%u %g' /opt/data/file)" = "1000 1000" ]

    # Cleanup.
    incus delete -f foo-copy foo-copy2 foo-copy3 foo-copy4
    incus storage volume delete "${POOL}" foo-copy
    incus storage volume delete "${POOL}" foo-copy-sub
    incus storage volume delete "${POOL}" foo-copy-unmapped
}

test_container_devices_disk_shift() {
    # shellcheck disable=2039,3043
    local incus_backend
    incus_backend=$(storage_backend "$INCUS_DIR")

    if [ -n "${INCUS_IDMAPPED_MOUNTS_DISABLE:-}" ]; then
        return
    fi

    if [ "${incus_backend}" = "zfs" ]; then
        # ZFS 2.2 is required for idmapped mounts support.
        zfs_version=$(zfs --version | grep -m 1 '^zfs-' | cut -d '-' -f 2)
        if [ "$(printf '%s\n' "$zfs_version" "2.2" | sort -V | head -n1)" = "$zfs_version" ]; then
            if [ "$zfs_version" != "2.2" ]; then
                echo "ZFS version is less than 2.2. Skipping idmapped mounts tests."
                return
            else
                echo "ZFS version is 2.2. Idmapped mounts are supported with ZFS."
            fi
        else
            echo "ZFS version is greater than 2.2. Idmapped mounts are supported with ZFS."
        fi
    fi

    # Test basic shifting
    mkdir -p "${TEST_DIR}/shift-source"
    touch "${TEST_DIR}/shift-source/a"
    chown 123:456 "${TEST_DIR}/shift-source/a"

    incus start foo
    incus config device add foo idmapped_mount disk source="${TEST_DIR}/shift-source" path=/mnt
    [ "$(incus exec foo -- stat /mnt/a -c '%u:%g')" = "65534:65534" ] || false
    incus config device remove foo idmapped_mount

    incus config device add foo idmapped_mount disk source="${TEST_DIR}/shift-source" path=/mnt shift=true
    [ "$(incus exec foo -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false

    incus stop foo -f
    incus start foo
    [ "$(incus exec foo -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
    incus config device remove foo idmapped_mount
    incus stop foo -f

    # Test shifted custom volumes
    POOL=$(incus profile device get default root pool)

    # Cannot set both security.shifted and security.unmapped.
    ! incus storage volume create "${POOL}" foo-shift security.shifted=true security.unmapped=true || false

    incus storage volume create "${POOL}" foo-shift security.shifted=true

    # Cannot set both security.shifted and security.unmapped.
    ! incus storage volume set "${POOL}" foo-shift security.unmapped=true || false

    incus start foo
    incus launch testimage foo-priv -c security.privileged=true
    incus launch testimage foo-isol1 -c security.idmap.isolated=true
    incus launch testimage foo-isol2 -c security.idmap.isolated=true

    incus config device add foo shifted disk pool="${POOL}" source=foo-shift path=/mnt
    incus config device add foo-priv shifted disk pool="${POOL}" source=foo-shift path=/mnt
    incus config device add foo-isol1 shifted disk pool="${POOL}" source=foo-shift path=/mnt
    incus config device add foo-isol2 shifted disk pool="${POOL}" source=foo-shift path=/mnt

    incus exec foo -- touch /mnt/a
    incus exec foo -- chown 123:456 /mnt/a

    [ "$(incus exec foo -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
    [ "$(incus exec foo-priv -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
    [ "$(incus exec foo-isol1 -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false
    [ "$(incus exec foo-isol2 -- stat /mnt/a -c '%u:%g')" = "123:456" ] || false

    incus delete -f foo-priv foo-isol1 foo-isol2
    incus config device remove foo shifted
    incus storage volume delete "${POOL}" foo-shift
    incus stop foo -f
}

test_container_devices_raw_mount_options() {
    configure_loop_device loop_file_1 loop_device_1
    # shellcheck disable=SC2154
    mkfs.vfat "${loop_device_1}"

    incus launch testimage foo-priv -c security.privileged=true

    incus config device add foo-priv loop_raw_mount_options disk source="${loop_device_1}" path=/mnt
    [ "$(incus exec foo-priv -- stat /mnt -c '%u:%g')" = "0:0" ] || false
    incus exec foo-priv -- touch /mnt/foo
    incus config device remove foo-priv loop_raw_mount_options

    incus config device add foo-priv loop_raw_mount_options disk source="${loop_device_1}" path=/mnt raw.mount.options=uid=123,gid=456,ro
    [ "$(incus exec foo-priv -- stat /mnt -c '%u:%g')" = "123:456" ] || false
    ! incus exec foo-priv -- touch /mnt/foo || false
    incus config device remove foo-priv loop_raw_mount_options

    incus stop foo-priv -f
    incus config device add foo-priv loop_raw_mount_options disk source="${loop_device_1}" path=/mnt raw.mount.options=uid=123,gid=456,ro
    incus start foo-priv
    [ "$(incus exec foo-priv -- stat /mnt -c '%u:%g')" = "123:456" ] || false
    ! incus exec foo-priv -- touch /mnt/foo || false
    incus config device remove foo-priv loop_raw_mount_options

    incus delete -f foo-priv
    # shellcheck disable=SC2154
    deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
}

test_container_devices_disk_ceph() {
    # shellcheck disable=SC2039,3043
    local INCUS_BACKEND

    INCUS_BACKEND=$(storage_backend "$INCUS_DIR")
    if ! [ "${INCUS_BACKEND}" = "ceph" ]; then
        return
    fi

    RBD_POOL_NAME=incustest-$(basename "${INCUS_DIR}")-disk
    ceph osd pool create "${RBD_POOL_NAME}" 1
    rbd create --pool "${RBD_POOL_NAME}" --size 50M my-volume
    RBD_DEVICE=$(rbd map --pool "${RBD_POOL_NAME}" my-volume)
    mkfs.ext4 -m0 "${RBD_DEVICE}"
    rbd unmap "${RBD_DEVICE}"

    incus launch testimage ceph-disk -c security.privileged=true
    incus config device add ceph-disk rbd disk source=ceph:"${RBD_POOL_NAME}"/my-volume ceph.user_name=admin ceph.cluster_name=ceph path=/ceph
    incus exec ceph-disk -- stat /ceph/lost+found
    incus restart ceph-disk --force
    incus exec ceph-disk -- stat /ceph/lost+found
    incus delete -f ceph-disk
    ceph osd pool rm "${RBD_POOL_NAME}" "${RBD_POOL_NAME}" --yes-i-really-really-mean-it
}

test_container_devices_disk_cephfs() {
    # shellcheck disable=SC2039,3043
    local INCUS_BACKEND

    INCUS_BACKEND=$(storage_backend "$INCUS_DIR")
    if [ "${INCUS_BACKEND}" != "ceph" ] || [ -z "${INCUS_CEPH_CEPHFS:-}" ]; then
        return
    fi

    incus launch testimage ceph-fs -c security.privileged=true
    incus config device add ceph-fs fs disk source=cephfs:"${INCUS_CEPH_CEPHFS}"/ ceph.user_name=admin ceph.cluster_name=ceph path=/cephfs
    incus exec ceph-fs -- stat /cephfs
    incus restart ceph-fs --force
    incus exec ceph-fs -- stat /cephfs
    incus delete -f ceph-fs
}

test_container_devices_disk_socket() {
    incus start foo
    incus config device add foo unix-socket disk source="${INCUS_DIR}/unix.socket" path=/root/incus.sock
    [ "$(incus exec foo -- stat /root/incus.sock -c '%F')" = "socket" ] || false
    incus restart -f foo
    [ "$(incus exec foo -- stat /root/incus.sock -c '%F')" = "socket" ] || false
    incus config device remove foo unix-socket
    incus stop foo -f
}

test_container_devices_disk_char() {
    incus start foo
    incus config device add foo char disk source=/dev/zero path=/root/zero
    [ "$(incus exec foo -- stat /root/zero -c '%F')" = "character special file" ] || false
    incus restart -f foo
    [ "$(incus exec foo -- stat /root/zero -c '%F')" = "character special file" ] || false
    incus config device remove foo char
    incus stop foo -f
}

test_container_devices_disk_tmpfs() {
    incus config device add foo tmp disk source=tmpfs: path=/mnt/tmp
    incus start foo
    [ "$(incus exec foo -- stat -f -c '%T' /mnt/tmp)" = "tmpfs" ] || false
    incus stop -f foo
    incus config device remove foo tmp
}

test_container_devices_disk_symlink() {
    mkdir -p "${TEST_DIR}/symlink-source"
    touch "${TEST_DIR}/symlink-source/a"

    incus start foo
    incus exec foo -- mkdir -p /mnt/real

    # A disk added to a running container gets mounted on its path.
    incus config device add foo symlink disk source="${TEST_DIR}/symlink-source" path=/mnt/real/sub
    incus exec foo -- test -e /mnt/real/sub/a
    incus config device remove foo symlink
    ! incus exec foo -- test -e /mnt/real/sub/a || false

    # Symlinks in that path aren't followed, same as when starting the container.
    incus exec foo -- ln -s /mnt/real /mnt/link
    ! incus config device add foo symlink disk source="${TEST_DIR}/symlink-source" path=/mnt/link/sub || false
    ! incus exec foo -- test -e /mnt/real/sub/a || false

    incus exec foo -- rm /mnt/link
    incus stop foo -f
}

test_container_devices_disk_subpath() {
    POOL=$(incus profile device get default root pool)

    # Create a test volume and main container
    incus storage volume create "${POOL}" foo
    incus launch testimage foo-main
    incus config device add foo-main foo disk pool="${POOL}" source=foo path=/foo

    # Create some entries
    incus exec foo-main -- mkdir /foo/path1 /foo/path2 /foo/path3
    incus exec foo-main -- ln -s /etc /foo/path4
    incus exec foo-main -- ln -s path1 /foo/path5
    echo path1 | incus file push - foo-main/foo/path1/hello
    echo path2 | incus file push - foo-main/foo/path2/hello
    echo path3 | incus file push - foo-main/foo/path3/hello

    # Create some test containers
    incus create testimage foo-path1
    incus config device add foo-path1 foo disk pool="${POOL}" source=foo/path1 path=/foo

    incus create testimage foo-path2
    incus config device add foo-path2 foo disk pool="${POOL}" source=foo/path2 path=/foo

    incus create testimage foo-path3
    incus config device add foo-path3 foo disk pool="${POOL}" source=foo/path3/hello path=/foo/hello

    incus create testimage foo-path4
    incus config device add foo-path4 foo disk pool="${POOL}" source=foo/path4 path=/foo

    incus create testimage foo-path5
    incus config device add foo-path5 foo disk pool="${POOL}" source=foo/path5 path=/foo

    incus create testimage foo-path6
    incus config device add foo-path6 foo disk pool="${POOL}" source=foo/path6 path=/foo initial.uid=123 initial.gid=456 initial.mode=0777

    # Validation
    incus start foo-path1
    incus start foo-path2
    incus start foo-path3
    ! incus start foo-path4 || false
    incus start foo-path5
    incus start foo-path6

    [ "$(incus file pull foo-path1/foo/hello -)" = "path1" ]
    [ "$(incus file pull foo-path2/foo/hello -)" = "path2" ]
    [ "$(incus file pull foo-path3/foo/hello -)" = "path3" ]
    [ "$(incus file pull foo-path5/foo/hello -)" = "path1" ]
    [ "$(incus exec foo-path6 -- stat -c \"%u %g %a\" /foo)" = "123 456 777" ]

    # Cleanup
    incus delete -f foo-main foo-path1 foo-path2 foo-path3 foo-path4 foo-path5 foo-path6
    incus storage volume delete "${POOL}" foo
}
