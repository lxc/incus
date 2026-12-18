test_storage_volume_attach() {
    # Check that we have a big enough range for this test
    if [ ! -e /etc/subuid ] && [ ! -e /etc/subgid ]; then
        UIDs=1000000000
        GIDs=1000000000
        UID_BASE=1000000
        GID_BASE=1000000
    else
        UIDs=0
        GIDs=0
        UID_BASE=0
        GID_BASE=0
        LARGEST_UIDs=0
        LARGEST_GIDs=0

        # shellcheck disable=SC2013
        for entry in $(grep ^root: /etc/subuid); do
            COUNT=$(echo "${entry}" | cut -d: -f3)
            UIDs=$((UIDs + COUNT))

            if [ "${COUNT}" -gt "${LARGEST_UIDs}" ]; then
                LARGEST_UIDs=${COUNT}
                UID_BASE=$(echo "${entry}" | cut -d: -f2)
            fi
        done

        # shellcheck disable=SC2013
        for entry in $(grep ^root: /etc/subgid); do
            COUNT=$(echo "${entry}" | cut -d: -f3)
            GIDs=$((GIDs + COUNT))

            if [ "${COUNT}" -gt "${LARGEST_GIDs}" ]; then
                LARGEST_GIDs=${COUNT}
                GID_BASE=$(echo "${entry}" | cut -d: -f2)
            fi
        done
    fi

    ensure_import_testimage

    # create storage volume
    incus storage volume create "incustest-$(basename "${INCUS_DIR}")" testvolume

    # create containers
    incus launch testimage c1 -c security.privileged=true
    incus launch testimage c2

    # Attach to a single privileged container
    incus storage volume attach "incustest-$(basename "${INCUS_DIR}")" testvolume c1 testvolume testvolume
    PATH_TO_CHECK="${INCUS_DIR}/storage-pools/incustest-$(basename "${INCUS_DIR}")/custom/default_testvolume"
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "0:0" ]

    # make container unprivileged
    incus config set c1 security.privileged false
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "0:0" ]

    if [ "${UIDs}" -lt 500000 ] || [ "${GIDs}" -lt 500000 ]; then
        echo "==> SKIP: The storage volume attach test requires at least 500000 uids and gids"
        incus rm -f c1 c2
        incus storage volume delete "incustest-$(basename "${INCUS_DIR}")" testvolume
        return
    fi

    # restart
    incus restart --force c1
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "${UID_BASE}:${GID_BASE}" ]

    # give container isolated id mapping
    incus config set c1 security.idmap.isolated true
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "${UID_BASE}:${GID_BASE}" ]

    # restart
    incus restart --force c1

    # get new isolated base ids
    ISOLATED_UID_BASE="$(incus exec c1 -- cat /proc/self/uid_map | awk '{print $2}')"
    ISOLATED_GID_BASE="$(incus exec c1 -- cat /proc/self/gid_map | awk '{print $2}')"
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "${ISOLATED_UID_BASE}:${ISOLATED_GID_BASE}" ]

    ! incus storage volume attach "incustest-$(basename "${INCUS_DIR}")" testvolume c2 testvolume testvolume || false

    # a container of the same name in another project can't take over the volume
    incus project create attach-shift -c features.images=false -c features.profiles=false -c features.storage.volumes=false
    incus launch testimage c1 --project attach-shift
    ! incus storage volume attach "incustest-$(basename "${INCUS_DIR}")" testvolume c1 testvolume testvolume --project attach-shift || false
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "${ISOLATED_UID_BASE}:${ISOLATED_GID_BASE}" ]
    incus delete -f c1 --project attach-shift
    incus project delete attach-shift

    # give container standard mapping
    incus config set c1 security.idmap.isolated false
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "${ISOLATED_UID_BASE}:${ISOLATED_GID_BASE}" ]

    # restart
    incus restart --force c1
    [ "$(stat -c %u:%g "${PATH_TO_CHECK}")" = "${UID_BASE}:${GID_BASE}" ]

    # attach second container
    incus storage volume attach "incustest-$(basename "${INCUS_DIR}")" testvolume c2 testvolume testvolume

    # check that setting perms on the root of the custom volume persists after a reboot.
    incus exec c2 -- stat -c '%a' /testvolume | grep 711
    incus exec c2 -- chmod 0700 /testvolume
    incus exec c2 -- stat -c '%a' /testvolume | grep 700
    incus restart --force c2
    incus exec c2 -- stat -c '%a' /testvolume | grep 700

    # delete containers
    incus delete -f c1
    incus delete -f c2
    incus storage volume delete "incustest-$(basename "${INCUS_DIR}")" testvolume

    # Starting a container must not trip over another one sharing the volume that is still being created.
    incus storage volume create "incustest-$(basename "${INCUS_DIR}")" testvolume-creating
    incus init testimage c3
    incus init testimage c4
    incus storage volume attach "incustest-$(basename "${INCUS_DIR}")" testvolume-creating c3 testvolume /testvolume
    incus storage volume attach "incustest-$(basename "${INCUS_DIR}")" testvolume-creating c4 testvolume /testvolume

    # Drop c4's idmap the way it looks before its creation sets one.
    incus admin sql global "DELETE FROM instances_config WHERE key IN ('volatile.idmap.next', 'volatile.idmap.current', 'volatile.last_state.idmap') AND instance_id = (SELECT id FROM instances WHERE name = 'c4' AND project_id = (SELECT id FROM projects WHERE name = 'default'))"
    incus start c3
    incus exec c3 -- stat /testvolume

    incus delete -f c3
    incus delete -f c4
    incus storage volume delete "incustest-$(basename "${INCUS_DIR}")" testvolume-creating

    # Test attaching with --create to an existing container.
    incus launch testimage c1
    incus storage volume attach --create "incustest-$(basename "${INCUS_DIR}")" testvolume-create c1 testvolume-create /testvolume-create
    incus exec c1 -- stat /testvolume-create
    incus delete -f c1
    incus storage volume delete "incustest-$(basename "${INCUS_DIR}")" testvolume-create
}
