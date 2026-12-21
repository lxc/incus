# shellcheck disable=SC2153,SC2031 # INCUS_DIR is a harness env var; a per-command INCUS_DIR prefix is not a lost assignment.
# Regression tests for individual security fixes, one per fix or small group of fixes.
#
# Fixes without a test here, and why:
#
# Only reachable by winning a race inside the daemon, which a shell test can't do reliably:
#   "incusd/seccomp: Validate the notification before acting on mknod"
#   "incusd: Confine backup and publish walks to the volume"
#   "incusd/storage: Serialize custom volume content against access"
#   "incusd: Lock the instance during rebuild"
#   "incusd/project: Fail closed when the checked profile or instance is gone"
#   "incusd: Serialize instance rewrites on volume rename and profile update"
#   "incusd/forknet: Enter the network namespace through init's pidfd"
#   "incusd/operations: Read the run hook under the lock"
#   "incusd/instance/qemu: Copy the recorded instance state on read"
#   "incusd/instance: Re-check project limits when recording an update"
#   "incusd: Bind guest API connections to the peer's pidfd"
#
# Needs a hostile peer the suite has no stand-in for (guest agent, guest kernel, migration
# target, crafted btrfs stream or disk image, second local user):
#   "incusd/rsync: Only accept the rsync helper on the transfer socket"
#   "incusd/seccomp: Keep intercepted syscall strings NUL-terminated"
#   "shared/ws: Stop reading a websocket once a read failed"
#   "incusd/instance/qemu: Bound the agent upgrade handshake"
#   "incusd/apparmor: Bound the qemu-img output kept in memory"
#   "incusd/instance/qemu: Bound the VM console log"
#   "incusd: Only send the snapshots the source offered"
#   "incusd/storage/btrfs: Confine received subvolumes to the volume"
#
# Needs a failure injected into the daemon's own environment:
#   "incusd: Stop forkfile when its PID file can't be written"
#   "incusd/forkzfs: Exit when the mount namespace can't be unshared"
#   "incusd/instance/lxc: Don't cache a failed idmapped mount probe"
#
# Other:
#   "incus/file: Track symlinks created during a recursive pull by identity"
#     needs a case-insensitive local file system.
#   "incusd/instance/lxc: Keep instance and image environment out of the start helper"
#     the helper doesn't look anything up through PATH when the daemon runs as root.
#   "incusd/instance/qemu: Keep secrets out of the QMP log"
#     needs a running VM with a device that carries a secret.
#   "incusd/auth: Treat unknown certificates as restricted in the router"
#     covered by the TestClassify unit tests.

# Covers "incusd: Harden forkproxy unix socket handling"
test_security_regression_proxy_apparmor_paths() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work nl out rc profiles

    if [ ! -d /sys/kernel/security/apparmor ]; then
        echo "==> SKIP: the proxy helper is only confined on AppArmor systems"
        return
    fi

    work="${INCUS_DIR}/secreg-g00prx"
    rm -rf "${work}"
    mkdir -p "${work}"
    profiles="${INCUS_DIR}/security/apparmor/profiles"

    # A host symlink at the instance-side path whose target carries an extra rule.
    nl='
'
    mkdir -p "${work}/a rw,${nl}  /secreg-g00-injected/b rw,${nl}  "
    touch "${work}/a rw,${nl}  /secreg-g00-injected/b rw,${nl}  /y"
    ln -s "${work}/a rw,${nl}  /secreg-g00-injected/b rw,${nl}  /y" "${work}/app.sock"

    incus init testimage secreg-g00prx
    incus config device add secreg-g00prx web proxy bind=host listen=tcp:127.0.0.1:18081 connect="unix:${work}/app.sock"
    rc=0
    incus start secreg-g00prx || rc=1

    if grep -rqF "/secreg-g00-injected/b rw," "${profiles}"; then
        echo "FAIL: a host symlink at the instance-side socket path injected a rule in the forkproxy AppArmor profile" >&2
        incus delete -f secreg-g00prx
        rm -rf "${work}"
        false
    fi

    if [ "${rc}" != 0 ]; then
        echo "FAIL: a host symlink at the instance-side socket path blocked the proxy device" >&2
        incus delete -f secreg-g00prx
        rm -rf "${work}"
        false
    fi

    incus stop -f secreg-g00prx
    incus config device remove secreg-g00prx web

    # AppArmor metacharacters in a socket path.
    secreg_incus config device add secreg-g00prx glob proxy bind=host "listen=unix:${work}/a*b.sock" connect=tcp:127.0.0.1:18082
    rc=0
    out="$(incus start secreg-g00prx 2>&1)" || rc=1
    incus delete -f secreg-g00prx
    rm -rf "${work}"

    if [ "${rc}" = 0 ] || ! printf '%s\n' "${out}" | grep -qF "can't be used in an AppArmor profile"; then
        echo "FAIL: a proxy socket path with AppArmor metacharacters was put in the forkproxy profile" >&2
        printf '  got: %s\n' "${out}" >&2
        false
    fi
}

# Covers "incusd/storage: Match the volume content type on file, SFTP and NBD"
test_security_regression_volume_sftp_nbd_type() {
    # shellcheck disable=SC2039,3043
    local poolName out

    poolName=$(incus profile device get default root pool)

    incus storage volume create "${poolName}" secreg-g00blk --type=block size=8MiB
    incus storage volume create "${poolName}" secreg-g00fs

    # SFTP on a block volume.
    out="$(curl -s -i --max-time 5 --unix-socket "${INCUS_DIR}/unix.socket" -H "Connection: Upgrade" -H "Upgrade: sftp" "incus/1.0/storage-pools/${poolName}/volumes/custom/secreg-g00blk/sftp" 2>&1 | head -c 2000 | tr -d '\0' || true)"
    if ! printf '%s\n' "${out}" | grep -qF "Only filesystem volumes support file access"; then
        echo "FAIL: SFTP access to a block custom volume was not refused" >&2
        printf '  got: %s\n' "${out}" | head -n 3 >&2
        incus storage volume delete "${poolName}" secreg-g00blk
        incus storage volume delete "${poolName}" secreg-g00fs
        false
    fi

    # NBD on a filesystem volume holding a client-made root.img.
    head -c 1048576 /dev/zero | incus storage volume file push - "${poolName}" secreg-g00fs/root.img
    out="$(curl -s -i --max-time 5 --unix-socket "${INCUS_DIR}/unix.socket" -H "Connection: Upgrade" -H "Upgrade: nbd" "incus/1.0/storage-pools/${poolName}/volumes/custom/secreg-g00fs/nbd" 2>&1 | head -c 2000 | tr -d '\0' || true)"
    if ! printf '%s\n' "${out}" | grep -qF "Only block volumes support NBD access"; then
        echo "FAIL: NBD access to a filesystem custom volume was not refused" >&2
        printf '  got: %s\n' "${out}" | head -n 3 >&2
        incus storage volume delete "${poolName}" secreg-g00blk
        incus storage volume delete "${poolName}" secreg-g00fs
        false
    fi

    incus storage volume delete "${poolName}" secreg-g00blk
    incus storage volume delete "${poolName}" secreg-g00fs
    secreg_assert_alive
}

# Covers "incusd/storage: Reject a custom volume refresh that changes content type"
test_security_regression_volume_refresh_migration_type() {
    # shellcheck disable=SC2039,3043
    local poolName out bad

    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"
    poolName=$(incus profile device get default root pool)

    incus storage volume create "${poolName}" secreg-g00rblk --type=block size=8MiB
    incus storage volume create "${poolName}" secreg-g00rfs
    incus storage volume snapshot create "${poolName}" secreg-g00rblk snap0
    incus storage volume snapshot create "${poolName}" secreg-g00rfs snap0

    bad=""

    # Refresh of a block volume from a filesystem one through the migration path.
    out="$(incus storage volume copy "${poolName}/secreg-g00rfs" "localhost:${poolName}/secreg-g00rblk" --refresh 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -qF "cannot be refreshed from a volume of content type"; then
        bad="a block custom volume was refreshed from a filesystem volume over migration"
    fi

    # And the reverse.
    if [ -z "${bad}" ]; then
        out="$(incus storage volume copy "${poolName}/secreg-g00rblk" "localhost:${poolName}/secreg-g00rfs" --refresh 2>&1 || true)"
        if ! printf '%s\n' "${out}" | grep -qF "cannot be refreshed from a volume of content type"; then
            bad="a filesystem custom volume was refreshed from a block volume over migration"
        fi
    fi

    if [ -z "${bad}" ] && [ "$(incus storage volume get "${poolName}" secreg-g00rblk --property content_type)" != "block" ]; then
        bad="the refresh target is no longer a block volume"
    fi

    if [ -z "${bad}" ] && ! incus storage volume snapshot show "${poolName}" secreg-g00rblk snap0 >/dev/null 2>&1; then
        bad="the refused refresh deleted the target's snapshot"
    fi

    incus storage volume delete "${poolName}" secreg-g00rblk || true
    incus storage volume delete "${poolName}" secreg-g00rfs || true

    if [ -n "${bad}" ]; then
        echo "FAIL: ${bad}" >&2
        printf '  got: %s\n' "${out}" >&2
        false
    fi

    secreg_assert_alive
}

# Covers "incusd/storage: Resolve bucket backup before export"
test_security_regression_bucket_backup_export_traversal() {
    # shellcheck disable=SC2039,3043
    local incus_backend poolName loop_file_1 loop_device_1 mnt out bad

    incus_backend="$(storage_backend "$INCUS_DIR")"
    poolName="$(incus profile device get default root pool)"
    mnt=""

    # Buckets on a dir pool need a real filesystem (the suite may run on tmpfs).
    if [ "${incus_backend}" = "dir" ]; then
        configure_loop_device loop_file_1 loop_device_1
        mkfs.ext4 "${loop_device_1}"
        mnt="${TEST_DIR}/secreg-g00bkt-mnt"
        mkdir "${mnt}"
        mount "${loop_device_1}" "${mnt}"
        losetup -d "${loop_device_1}"
        mkdir "${mnt}/s3"
        incus storage create secreg-g00bkt dir source="${mnt}/s3"
        poolName="secreg-g00bkt"
    fi

    incus storage bucket create "${poolName}" secreg-g00bkt
    echo "secreg-g00-host-secret" > "${INCUS_DIR}/secreg-g00-marker"

    # A traversal backup name must not reach a file outside the backup directory.
    bad=""
    out="$(curl -s --path-as-is --unix-socket "${INCUS_DIR}/unix.socket" "incus/1.0/storage-pools/${poolName}/buckets/secreg-g00bkt/backups/..%2F..%2F..%2F..%2Fsecreg-g00-marker/export" 2>&1 || true)"
    if printf '%s\n' "${out}" | grep -qF "secreg-g00-host-secret"; then
        bad="the bucket backup export streamed a host file through a traversal backup name"
    elif ! printf '%s\n' "${out}" | grep -q '"error_code":404'; then
        bad="a traversal bucket backup name was not answered with a not found error"
    fi

    rm -f "${INCUS_DIR}/secreg-g00-marker"
    incus storage bucket delete "${poolName}" secreg-g00bkt
    if [ "${incus_backend}" = "dir" ]; then
        incus storage delete secreg-g00bkt
        [ -z "${mnt}" ] || umount "${mnt}" 2>/dev/null || true
        deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
    fi

    if [ -n "${bad}" ]; then
        echo "FAIL: ${bad}" >&2
        printf '  got: %s\n' "${out}" | head -c 300 >&2
        false
    fi

    secreg_assert_alive
}

# Covers "incusd/storage: Validate initial.mode as an octal mode"
test_security_regression_volume_initial_mode() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName=$(incus profile device get default root pool)

    rc=0
    out="$(incus storage volume create "${poolName}" secreg-g00mode initial.mode=888 2>&1)" || rc=1
    incus storage volume delete "${poolName}" secreg-g00mode 2>/dev/null || true

    if [ "${rc}" = 0 ] || ! printf '%s\n' "${out}" | grep -qF "Invalid initial.mode"; then
        echo "FAIL: a non-octal initial.mode passed the volume config validation" >&2
        printf '  got: %s\n' "${out}" >&2
        false
    fi

    # Valid modes keep working.
    incus storage volume create "${poolName}" secreg-g00mode initial.mode=0700
    incus storage volume delete "${poolName}" secreg-g00mode
}

# Covers "incusd/device: Treat a source as external ceph only without a pool"
test_security_regression_disk_ceph_source() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName out rc bad

    poolName=$(incus profile device get default root pool)
    incus init testimage secreg-g00ceph

    bad=""

    # An external ceph source without a slash.
    rc=0
    out="$(incus config device add secreg-g00ceph d1 disk source=ceph:noslash path=/mnt/d1 2>&1)" || rc=1
    if [ "${rc}" = 0 ] || ! printf '%s\n' "${out}" | grep -qF "Invalid ceph or cephfs source"; then
        bad="a ceph disk source without a slash was accepted"
    fi

    # A pool together with a special source.
    if [ -z "${bad}" ]; then
        rc=0
        out="$(incus config device add secreg-g00ceph d2 disk pool="${poolName}" source=tmpfs: path=/mnt/d2 2>&1)" || rc=1
        if [ "${rc}" = 0 ] || ! printf '%s\n' "${out}" | grep -qF 'cannot have a "pool" property set'; then
            bad="a disk with a pool and a special source was accepted"
        fi
    fi

    incus delete -f secreg-g00ceph

    if [ -n "${bad}" ]; then
        echo "FAIL: ${bad}" >&2
        printf '  got: %s\n' "${out}" >&2
        false
    fi

    secreg_assert_alive
}

# secreg_cluster_up
# Spawns a two member cluster, setting INCUS_ONE_DIR and INCUS_TWO_DIR.
secreg_cluster_up() {
    # shellcheck disable=SC2039,3043
    local INCUS_DIR prefix cert

    setup_clustering_bridge
    prefix="inc$$"

    setup_clustering_netns 1
    INCUS_ONE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_ONE_DIR}"
    spawn_incus_and_bootstrap_cluster "${prefix}1" "${prefix}" "${INCUS_ONE_DIR}"

    cert="$(sed ':a;N;$!ba;s/\n/\n\n/g' "${INCUS_ONE_DIR}/cluster.crt")"

    setup_clustering_netns 2
    INCUS_TWO_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_TWO_DIR}"
    spawn_incus_and_join_cluster "${prefix}2" "${prefix}" "${cert}" 2 1 "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"
}

# secreg_cluster_down
# Hard-kills both members, as a graceful teardown of a quorum-less cluster is too slow.
secreg_cluster_down() {
    # shellcheck disable=SC2039,3043
    local d

    for d in "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"; do
        if [ -e "${d}/incus.pid" ]; then
            kill -9 "$(cat "${d}/incus.pid")" 2>/dev/null || true
        fi

        find "${d}" -name shmounts -exec umount -l {} \; 2>/dev/null || true
        find "${d}" -name dev_incus -exec umount -l {} \; 2>/dev/null || true
        sed "\\|^${d}|d" -i "${TEST_DIR}/daemons" 2>/dev/null || true
    done

    teardown_clustering_netns || true
    teardown_clustering_bridge || true
}

# Covers "incusd: Ignore client-supplied forwarded requestor headers"
test_security_regression_cluster_forwarded_headers() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_ONE_DIR INCUS_TWO_DIR plain forged

    secreg_cluster_up

    INCUS_DIR="${INCUS_ONE_DIR}" incus project create secreg-g00fwd
    gen_cert_and_key "${TEST_DIR}/secreg-g00fwd.key" "${TEST_DIR}/secreg-g00fwd.crt" "secreg-g00fwd.local"
    INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add-certificate "${TEST_DIR}/secreg-g00fwd.crt" --restricted --projects secreg-g00fwd

    # A request relayed to the other member, without and with forged requestor headers.
    plain="$(curl -k -s --cert "${TEST_DIR}/secreg-g00fwd.crt" --key "${TEST_DIR}/secreg-g00fwd.key" "https://100.64.1.101:8443/1.0?target=node2")"
    forged="$(curl -k -s --cert "${TEST_DIR}/secreg-g00fwd.crt" --key "${TEST_DIR}/secreg-g00fwd.key" \
        -H "X-Incus-forwarded-protocol: unix" -H "X-Incus-forwarded-username: root" \
        "https://100.64.1.101:8443/1.0?target=node2")"

    secreg_cluster_down
    rm -f "${TEST_DIR}/secreg-g00fwd.crt" "${TEST_DIR}/secreg-g00fwd.key"

    if [ "$(printf '%s\n' "${plain}" | jq -r '.metadata.auth_user_method')" != "tls" ] || [ "$(printf '%s\n' "${plain}" | jq -r '.metadata.environment.server_name')" != "node2" ]; then
        echo "FAIL: the restricted certificate could not query the other cluster member" >&2
        printf '  got: %s\n' "${plain}" | head -c 600 >&2
        false
        return
    fi

    if [ "$(printf '%s\n' "${forged}" | jq -r '.metadata.auth_user_method')" != "tls" ] || [ "$(printf '%s\n' "${forged}" | jq -r '.metadata.config | length')" != "0" ]; then
        echo "FAIL: client-supplied forwarded requestor headers were trusted on the cluster hop" >&2
        printf '  got: %s\n' "$(printf '%s\n' "${forged}" | jq -c '{method: .metadata.auth_user_method, user: .metadata.auth_user_name, config: .metadata.config}')" >&2
        false
        return
    fi
}

# Covers "incusd/instance: Return a copy of the local config from Render"
test_security_regression_cluster_move_volatile_override() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_ONE_DIR INCUS_TWO_DIR out rc val

    secreg_cluster_up

    INCUS_DIR="${INCUS_ONE_DIR}" ensure_import_testimage
    INCUS_DIR="${INCUS_ONE_DIR}" incus project create secreg-g00vol \
        -c restricted=true \
        -c restricted.cluster.target=allow \
        -c features.images=false
    INCUS_DIR="${INCUS_ONE_DIR}" incus profile device add default root disk pool=data path=/ --project secreg-g00vol
    INCUS_DIR="${INCUS_ONE_DIR}" incus init testimage secreg-g00vol-c1 --project secreg-g00vol --target node1

    # A restricted volatile key is only refused when it differs from the current config.
    rc=0
    out="$(INCUS_DIR="${INCUS_ONE_DIR}" incus move secreg-g00vol-c1 --project secreg-g00vol --target node2 --config volatile.cloud-init.instance-id=secreg-g00 2>&1)" || rc=1
    val="$(INCUS_DIR="${INCUS_ONE_DIR}" incus config get secreg-g00vol-c1 volatile.cloud-init.instance-id --project secreg-g00vol 2>/dev/null || true)"

    INCUS_DIR="${INCUS_ONE_DIR}" incus delete -f secreg-g00vol-c1 --project secreg-g00vol 2>/dev/null || true
    secreg_cluster_down

    if [ "${rc}" = 0 ] || [ "${val}" = "secreg-g00" ]; then
        echo "FAIL: cross-member migration applied a restricted volatile key override in a restricted project" >&2
        printf '  move rc=%s value=%s output: %s\n' "${rc}" "${val}" "${out}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${out}" | grep -qF "is forbidden"; then
        echo "FAIL: the volatile key override was rejected but not for a restriction reason" >&2
        printf '  move output: %s\n' "${out}" >&2
        false
        return
    fi
}

# Covers "incusd: Check project restrictions after the move pool override"
test_security_regression_cluster_move_pool_override() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_ONE_DIR INCUS_TWO_DIR out rc pool

    secreg_cluster_up

    INCUS_DIR="${INCUS_ONE_DIR}" ensure_import_testimage
    INCUS_DIR="${INCUS_ONE_DIR}" incus storage create secreg-g00other dir --target node1
    INCUS_DIR="${INCUS_ONE_DIR}" incus storage create secreg-g00other dir --target node2
    INCUS_DIR="${INCUS_ONE_DIR}" incus storage create secreg-g00other dir
    INCUS_DIR="${INCUS_ONE_DIR}" incus project create secreg-g00pool \
        -c restricted=true \
        -c restricted.cluster.target=allow \
        -c restricted.storage-pools.access=data \
        -c features.images=false
    INCUS_DIR="${INCUS_ONE_DIR}" incus profile device add default root disk pool=data path=/ --project secreg-g00pool
    INCUS_DIR="${INCUS_ONE_DIR}" incus init testimage secreg-g00pool-c1 --project secreg-g00pool --target node1

    # Move to the other member and onto a pool the project can't use.
    rc=0
    out="$(INCUS_DIR="${INCUS_ONE_DIR}" incus move secreg-g00pool-c1 --project secreg-g00pool --target node2 --storage secreg-g00other 2>&1)" || rc=1
    pool="$(INCUS_DIR="${INCUS_ONE_DIR}" incus query "/1.0/instances/secreg-g00pool-c1?project=secreg-g00pool" 2>/dev/null | jq -r '.expanded_devices.root.pool' || true)"

    INCUS_DIR="${INCUS_ONE_DIR}" incus delete -f secreg-g00pool-c1 --project secreg-g00pool 2>/dev/null || true
    secreg_cluster_down

    if [ "${rc}" = 0 ] || [ "${pool}" = "secreg-g00other" ]; then
        echo "FAIL: cross-member migration put the root disk on a pool the restricted project can't access" >&2
        printf '  move rc=%s pool=%s output: %s\n' "${rc}" "${pool}" "${out}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${out}" | grep -qF "not accessible from this project"; then
        echo "FAIL: the pool override was rejected but not for a restriction reason" >&2
        printf '  move output: %s\n' "${out}" >&2
        false
        return
    fi
}

# Covers "incusd: Keep a cluster member's server certificate name in sync"
test_security_regression_cluster_server_cert_name() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_ONE_DIR INCUS_TWO_DIR fp name patch left

    secreg_cluster_up

    fp="$(cert_fingerprint "${INCUS_TWO_DIR}/server.crt")"

    # Rename the member, then remove it.
    INCUS_DIR="${INCUS_ONE_DIR}" incus cluster rename node2 node2b
    name="$(INCUS_DIR="${INCUS_ONE_DIR}" incus query "/1.0/certificates/${fp}" | jq -r '.name')"
    INCUS_DIR="${INCUS_ONE_DIR}" incus cluster remove node2b --force --yes
    left="$(INCUS_DIR="${INCUS_ONE_DIR}" incus query "/1.0/certificates?recursion=1" | jq -r '.[] | select(.type == "server") | .fingerprint' | grep -cxF "${fp}" || true)"

    # The trust API can't detach a server certificate from its member.
    patch="$(INCUS_DIR="${INCUS_ONE_DIR}" secreg_incus query -X PATCH --data '{"name":"secreg-g00"}' "/1.0/certificates/$(cert_fingerprint "${INCUS_ONE_DIR}/server.crt")" 2>&1 || true)"

    secreg_cluster_down

    if [ "${left}" != "0" ]; then
        echo "FAIL: the server certificate of a renamed cluster member stayed trusted after its removal" >&2
        printf '  certificate name after rename=%s\n' "${name}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${patch}" | grep -qF "The name of a server certificate cannot be changed"; then
        echo "FAIL: a server certificate could be renamed through the trust API" >&2
        printf '  got: %s\n' "${patch}" >&2
        false
        return
    fi
}

# secreg_pki_up
# Spawns a PKI mode daemon trusting CA-signed certificates, setting pki_dir, pki_addr
# and pki_work (holding the CA-signed client certificates c1 and c2).
secreg_pki_up() {
    # shellcheck disable=SC2039,3043
    local n

    pki_work="${TEST_DIR}/secreg-g00pki"
    rm -rf "${pki_work}"
    mkdir -p "${pki_work}"

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${pki_work}/ca.key" -out "${pki_work}/ca.crt" -days 1 -subj "/CN=secreg-g00-ca" >/dev/null 2>&1
    printf 'extendedKeyUsage=clientAuth\n' > "${pki_work}/ext"
    for n in c1 c2; do
        openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes \
            -keyout "${pki_work}/${n}.key" -out "${pki_work}/${n}.csr" -subj "/CN=secreg-g00-${n}" >/dev/null 2>&1
        openssl x509 -req -in "${pki_work}/${n}.csr" -CA "${pki_work}/ca.crt" -CAkey "${pki_work}/ca.key" -CAcreateserial \
            -out "${pki_work}/${n}.crt" -days 1 -sha384 -extfile "${pki_work}/ext" >/dev/null 2>&1
    done

    pki_dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${pki_dir}"
    spawn_incus "${pki_dir}" true
    pki_addr="$(cat "${pki_dir}/incus.addr")"
    shutdown_incus "${pki_dir}"
    cp "${pki_work}/ca.crt" "${pki_dir}/server.ca"
    respawn_incus "${pki_dir}" true
    INCUS_DIR="${pki_dir}" incus config set core.trust_ca_certificates true
}

# Covers "incusd/auth: Keep metrics certificates to metrics access"
test_security_regression_pki_metrics_certificate() {
    # shellcheck disable=SC2039,3043
    local pki_dir pki_addr pki_work instances metrics

    secreg_pki_up

    # A CA-signed certificate added for metrics only.
    INCUS_DIR="${pki_dir}" incus config trust add-certificate "${pki_work}/c1.crt" --type=metrics
    instances="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" "https://${pki_addr}/1.0/instances")"
    metrics="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" "https://${pki_addr}/1.0/metrics")"

    kill_incus "${pki_dir}"
    rm -rf "${pki_work}"

    if ! printf '%s\n' "${instances}" | grep -q '"error_code":403'; then
        echo "FAIL: a CA-signed metrics certificate was given access to the rest of the API" >&2
        printf '  got: %s\n' "${instances}" | head -c 300 >&2
        false
        return
    fi

    if printf '%s\n' "${metrics}" | grep -q '"error_code"' || ! printf '%s\n' "${metrics}" | grep -q '^incus_'; then
        echo "FAIL: the metrics certificate could not read the metrics" >&2
        printf '  got: %s\n' "${metrics}" | head -c 300 >&2
        false
        return
    fi
}

# Covers "incusd: Don't let the owner re-key a CA-trusted restricted certificate"
test_security_regression_pki_restricted_rekey() {
    # shellcheck disable=SC2039,3043
    local pki_dir pki_addr pki_work fp patch del esc restricted

    secreg_pki_up

    # A CA-signed certificate restricted to one project.
    INCUS_DIR="${pki_dir}" incus config trust add-certificate "${pki_work}/c1.crt" --restricted --projects default
    fp="$(cert_fingerprint "${pki_work}/c1.crt")"

    # Its holder replaces, then deletes, the trust entry carrying the restriction.
    patch="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" -X PATCH \
        -d "$(jq -n --arg c "$(cat "${pki_work}/c2.crt")" '{certificate: $c}')" "https://${pki_addr}/1.0/certificates/${fp}")"
    del="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" -X DELETE "https://${pki_addr}/1.0/certificates/${fp}")"
    esc="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" -X POST -d '{"name":"secreg-g00esc"}' "https://${pki_addr}/1.0/projects")"
    restricted="$(INCUS_DIR="${pki_dir}" incus query "/1.0/certificates/${fp}" 2>/dev/null | jq -r '.restricted' || true)"

    kill_incus "${pki_dir}"
    rm -rf "${pki_work}"

    if ! printf '%s\n' "${patch}" | grep -qF "Certificate cannot be changed"; then
        echo "FAIL: the holder of a CA-trusted restricted certificate replaced its trust entry" >&2
        printf '  got: %s\n' "${patch}" | head -c 300 >&2
        false
        return
    fi

    # The delete is refused either way, a restricted certificate can't edit the trust store.
    if ! printf '%s\n' "${del}" | grep -q '"error_code":403'; then
        echo "FAIL: the holder of a CA-trusted restricted certificate deleted its trust entry" >&2
        printf '  got: %s\n' "${del}" | head -c 300 >&2
        false
        return
    fi

    if ! printf '%s\n' "${esc}" | grep -q '"error_code":403' || [ "${restricted}" != "true" ]; then
        echo "FAIL: the CA-trusted certificate is no longer restricted" >&2
        printf '  got: %s\n' "${esc}" | head -c 300 >&2
        false
        return
    fi
}

# Covers "incusd: Identify CA-issued certificates by their signed body"
test_security_regression_pki_ca_fingerprint() {
    # shellcheck disable=SC2039,3043
    local pki_dir pki_addr pki_work fps fp alt auth esc projects

    secreg_pki_up

    (
        cd secreg-cert || return
        go build -tags netgo -buildvcs=false ./...
    )

    # A CA-signed certificate restricted to one project.
    INCUS_DIR="${pki_dir}" incus config trust add-certificate "${pki_work}/c1.crt" --restricted --projects default
    fp="$(cert_fingerprint "${pki_work}/c1.crt")"

    # Its holder presents a copy carrying the signed body of the trust store entry
    # under a fingerprint of its own.
    fps="$(secreg-cert/secreg-cert "${pki_work}/ca.crt" "${pki_work}/c1.crt" "${pki_work}/c1alt.crt")"
    alt="$(cert_fingerprint "${pki_work}/c1alt.crt")"

    auth="$(curl -k -s --cert "${pki_work}/c1alt.crt" --key "${pki_work}/c1.key" "https://${pki_addr}/1.0" | jq -r '.metadata.auth')"
    esc="$(curl -k -s --cert "${pki_work}/c1alt.crt" --key "${pki_work}/c1.key" -X POST \
        -d '{"name":"secreg-g00ca"}' "https://${pki_addr}/1.0/projects")"
    projects="$(INCUS_DIR="${pki_dir}" incus project list -f csv | cut -d, -f1)"

    kill_incus "${pki_dir}"
    rm -rf "${pki_work}"

    if [ "${fp}" = "${alt}" ]; then
        echo "FAIL: the re-encoded certificate kept the fingerprint of the original" >&2
        printf '  got: %s\n' "${fps}" >&2
        false
        return
    fi

    # The copy is signed by the CA, so it is trusted either way.
    if [ "${auth}" != "trusted" ]; then
        echo "FAIL: the re-encoded CA-signed certificate was not trusted" >&2
        printf '  got: %s\n' "${auth}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${esc}" | grep -q '"error_code":403'; then
        echo "FAIL: a re-encoded CA-issued certificate shed the restriction of its trust store entry" >&2
        printf '  got: %s\n' "${esc}" | head -c 300 >&2
        false
        return
    fi

    if printf '%s\n' "${projects}" | grep -qx "secreg-g00ca"; then
        echo "FAIL: a re-encoded CA-issued certificate created a project" >&2
        printf '  got: %s\n' "${projects}" | tr '\n' ' ' >&2
        false
        return
    fi
}

# secreg_device_token ISSUER
# Runs the device flow against mini-oidc by hand and prints the access token.
secreg_device_token() {
    # shellcheck disable=SC2039,3043
    local conf dev

    conf="$(curl -s "${1}/.well-known/openid-configuration")"
    dev="$(curl -s -X POST -d "client_id=device" -d "scope=openid" "$(printf '%s\n' "${conf}" | jq -r '.device_authorization_endpoint')")"
    curl -s "${1}/device?user_code=$(printf '%s\n' "${dev}" | jq -r '.user_code')" >/dev/null
    curl -s -X POST -d "grant_type=urn:ietf:params:oauth:grant-type:device_code" -d "client_id=device" \
        -d "device_code=$(printf '%s\n' "${dev}" | jq -r '.device_code')" \
        "$(printf '%s\n' "${conf}" | jq -r '.token_endpoint')" | jq -r '.access_token'
}

# secreg_jwt_sub TOKEN
# Prints the subject of a JWT.
secreg_jwt_sub() {
    printf '%s' "${1}" | python3 -c '
import base64, json, sys
p = sys.stdin.read().split(".")[1]
print(json.loads(base64.urlsafe_b64decode(p + "=" * (-len(p) % 4))).get("sub", ""))'
}

# Covers "incusd/auth/oidc: Bind JWT access tokens to the client and a subject"
test_security_regression_oidc_empty_subject() {
    # shellcheck disable=SC2039,3043
    local issuer token auth good sub

    spawn_oidc
    issuer="http://127.0.0.1:$(cat "${TEST_DIR}/oidc.port")"
    incus config set "oidc.issuer=${issuer}/"
    incus config set "oidc.client.id=device"

    # A token naming a user authenticates.
    set_oidc secreg-g00-user
    token="$(secreg_device_token "${issuer}")"
    good="$(curl -k -s -H "Authorization: Bearer ${token}" "https://${INCUS_ADDR}/1.0" | jq -r '.metadata.auth')"

    # A provider-signed token without a subject.
    set_oidc ""
    token="$(secreg_device_token "${issuer}")"
    sub="$(secreg_jwt_sub "${token}" 2>/dev/null || echo "not-a-jwt")"
    auth="$(curl -k -s -H "Authorization: Bearer ${token}" "https://${INCUS_ADDR}/1.0" | jq -r '.metadata.auth')"

    kill_oidc
    incus config unset oidc.issuer
    incus config unset oidc.client.id

    if [ "${good}" != "trusted" ]; then
        echo "FAIL: the access token of a named user was not accepted (${good})" >&2
        false
        return
    fi

    if [ -n "${sub}" ]; then
        echo "FAIL: the test could not obtain a token without a subject (${sub})" >&2
        false
        return
    fi

    if [ "${auth}" = "trusted" ]; then
        echo "FAIL: a provider-signed access token without a subject was accepted" >&2
        false
        return
    fi
}

# Covers "incusd: Validate the image fingerprint before recording it"
test_security_regression_image_remote_fingerprint() {
    # shellcheck disable=SC2039,3043
    local work port crt key ready server cert req out count stored i

    work="${TEST_DIR}/secreg-g00img"
    rm -rf "${work}"
    mkdir -p "${work}"
    crt="${work}/server.crt"
    key="${work}/server.key"
    ready="${work}/ready"
    port="$(local_tcp_port)"

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${key}" -out "${crt}" -days 1 -subj "/CN=secreg-g00img" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1

    # Hostile Incus image server: its image record names a traversal fingerprint,
    # and its export skips the client's hash check by claiming to be an OCI image.
    python3 - "${port}" "${crt}" "${key}" "${ready}" <<'PYEOF' 9>&- &
import http.server, json, socketserver, ssl, sys
port, crt, key, ready = sys.argv[1:5]
image = {"fingerprint": "../secreg-g00-fp", "filename": "secreg.tar", "size": 4, "public": False,
         "architecture": "x86_64", "type": "container", "properties": {"description": "secreg-g00"},
         "aliases": [], "auto_update": False, "cached": False,
         "created_at": "2026-01-01T00:00:00Z", "expires_at": "1970-01-01T00:00:00Z",
         "last_used_at": "1970-01-01T00:00:00Z", "uploaded_at": "2026-01-01T00:00:00Z"}

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        p = self.path.split("?")[0]
        if p.endswith("/export"):
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Disposition", "attachment; filename=secreg.tar")
            self.send_header("X-Incus-Type", "oci")
            self.send_header("Content-Length", "4")
            self.end_headers()
            self.wfile.write(b"data")
        elif p.startswith("/1.0/images/"):
            body = json.dumps({"type": "sync", "status": "Success", "status_code": 200, "metadata": image}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        else:
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

httpd = S(("127.0.0.1", int(port)), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(crt, key)
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(ready, "w").close()
httpd.serve_forever()
PYEOF
    server=$!

    i=0
    while [ ! -e "${ready}" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    cert="$(jq -Rs . < "${crt}")"
    req="{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"incus\",\"server\":\"https://127.0.0.1:${port}\",\"secret\":\"secreg\",\"fingerprint\":\"$(printf 'a%.0s' $(seq 1 64))\",\"certificate\":${cert}}}"
    out="$(secreg_incus query --wait -X POST --data "${req}" /1.0/images 2>&1 || true)"

    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true

    # The reply's fingerprint must not make it into an image record.
    count="$(incus admin sql global "SELECT COUNT(*) FROM images WHERE fingerprint LIKE '%secreg-g00-fp%'" | grep -o '[0-9][0-9]*' | head -n 1)"
    incus admin sql global "DELETE FROM images WHERE fingerprint LIKE '%secreg-g00-fp%'" >/dev/null 2>&1 || true
    stored="$(incus image list -f csv -c F | grep -cxF "$(printf 'data' | sha256sum | cut -d' ' -f1)" || true)"
    incus image delete "$(printf 'data' | sha256sum | cut -d' ' -f1)" 2>/dev/null || true
    rm -rf "${work}"

    if [ "${count}" != "0" ]; then
        echo "FAIL: a traversal fingerprint from the image server's reply was recorded as an image" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    # The data is either refused or stored under its own hash.
    if [ "${stored}" != "1" ] && ! printf '%s\n' "${out}" | grep -qF "Invalid image fingerprint"; then
        echo "FAIL: the image download did not reach the fingerprint validation" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    secreg_assert_alive
}

# Covers "incusd/storage: Check project restrictions on instance volume config"
test_security_regression_migration_volume_config() {
    if ! command -v lvm >/dev/null 2>&1; then
        echo "==> SKIP: lvm needed for a block-backed pool"
        export TEST_UNMET_REQUIREMENT="lvm needed for a block-backed pool"
        return
    fi

    # shellcheck disable=SC2039,3043
    local pool opts out rc i busy

    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"
    pool="secreg-g00lvm$$"

    # A source volume carrying formatter options that aren't the pool's default.
    incus storage create "${pool}" lvm size=1GiB volume.size=32MiB volume.block.create_options=-Lsecregg00
    incus init --empty secreg-g00mig -s "${pool}"
    opts="$(incus storage volume get "${pool}" container/secreg-g00mig block.create_options)"
    incus storage unset "${pool}" volume.block.create_options

    incus project create secreg-g00mig -c restricted=true -c features.images=false
    incus profile device add default root disk pool="${pool}" path=/ --project secreg-g00mig

    # Migrate it into the restricted project.
    rc=0
    out="$(incus copy secreg-g00mig localhost:secreg-g00mig2 --target-project secreg-g00mig --mode push 2>&1)" || rc=1

    # The source's migration operation takes a moment to wind down after a refusal.
    incus delete -f secreg-g00mig2 --project secreg-g00mig 2>/dev/null || true
    i=0
    busy=1
    while [ "${i}" -lt 30 ]; do
        if incus delete -f secreg-g00mig 2>/dev/null; then
            busy=0
            break
        fi

        sleep 1
        i=$((i + 1))
    done

    incus profile device remove default root --project secreg-g00mig || true
    incus project delete secreg-g00mig || true
    incus storage delete "${pool}" || true

    if [ "${busy}" = 1 ]; then
        echo "FAIL: the source instance stayed busy after the migration ended" >&2
        false
        return
    fi

    if [ "${opts}" != "-Lsecregg00" ]; then
        echo "FAIL: the test could not place the option on the source volume (${opts})" >&2
        false
        return
    fi

    if [ "${rc}" = 0 ]; then
        echo "FAIL: a migration into a restricted project carried block.create_options into the instance volume" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${out}" | grep -qF '"block.create_options" cannot be set in a restricted project'; then
        echo "FAIL: the migration was refused but not for the volume option" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    secreg_assert_alive
}

# Covers "incusd: Restrict image delta base to an owned fingerprint"
test_security_regression_image_delta_base() {
    if ! command -v mksquashfs >/dev/null 2>&1; then
        echo "==> SKIP: mksquashfs needed to build the images"
        export TEST_UNMET_REQUIREMENT="mksquashfs needed to build the images"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work srv build dir oldpath port crt key ready server fpbase fpnew cert req out i used have held

    work="${TEST_DIR}/secreg-g00dl"
    srv="${work}/srv"
    build="${work}/build"
    crt="${work}/s.crt"
    key="${work}/s.key"
    ready="${work}/ready"
    rm -rf "${work}"
    mkdir -p "${work}/bin" "${srv}/streams/v1" "${srv}/images" "${build}/base" "${build}/new"

    # Stand-in for xdelta3 (which the daemon needs to consider deltas) recording its arguments.
    cat > "${work}/bin/xdelta3" <<EOF
#!/bin/sh
echo "\$*" >> "${work}/xdelta3.log"
exit 1
EOF
    chmod +x "${work}/bin/xdelta3"

    dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${dir}"
    oldpath="${PATH}"
    PATH="${work}/bin:${PATH}"
    spawn_incus "${dir}" true
    PATH="${oldpath}"

    # A split image held by the default project only.
    printf 'architecture: %s\ncreation_date: 1700000000\nproperties:\n  description: secreg-g00dl\n  os: secreg\n  release: g00\n' "$(uname -m)" > "${build}/metadata.yaml"
    tar cJf "${build}/meta.tar.xz" -C "${build}" metadata.yaml
    echo base > "${build}/base/file"
    echo new > "${build}/new/file"
    mksquashfs "${build}/base" "${build}/base.squashfs" -noappend -quiet >/dev/null 2>&1
    mksquashfs "${build}/new" "${srv}/images/new.squashfs" -noappend -quiet >/dev/null 2>&1
    cp "${build}/meta.tar.xz" "${srv}/images/meta.tar.xz"
    echo "not-a-delta" > "${srv}/images/delta.vcdiff"

    INCUS_DIR="${dir}" incus image import "${build}/meta.tar.xz" "${build}/base.squashfs" --alias secreg-g00dlbase
    fpbase="$(cat "${build}/meta.tar.xz" "${build}/base.squashfs" | sha256sum | cut -d' ' -f1)"
    fpnew="$(cat "${srv}/images/meta.tar.xz" "${srv}/images/new.squashfs" | sha256sum | cut -d' ' -f1)"
    held=1
    [ -e "${dir}/images/${fpbase}.rootfs" ] || held=0
    INCUS_DIR="${dir}" incus project create secreg-g00dl

    # A catalog offering the new image as a delta over the other project's image.
    python3 - "${srv}" "${fpbase}" "${fpnew}" <<'PYEOF'
import hashlib, json, os, sys
srv, fpbase, fpnew = sys.argv[1:4]

def item(ftype, name, **extra):
    data = open(os.path.join(srv, "images", name), "rb").read()
    entry = {"ftype": ftype, "path": "images/" + name, "sha256": hashlib.sha256(data).hexdigest(), "size": len(data)}
    entry.update(extra)
    return entry

product = {
    "aliases": "secreg/g00", "arch": "amd64", "os": "secreg", "release": "g00", "release_title": "g00", "variant": "default",
    "versions": {
        "20260101_0000": {"items": {
            "incus.tar.xz": item("incus.tar.xz", "meta.tar.xz", combined_squashfs_sha256=fpbase),
            "root.squashfs": item("squashfs", "new.squashfs"),
        }},
        "20260102_0000": {"items": {
            "incus.tar.xz": item("incus.tar.xz", "meta.tar.xz", combined_squashfs_sha256=fpnew),
            "root.squashfs": item("squashfs", "new.squashfs"),
            "root.20260101_0000.vcdiff": item("squashfs.vcdiff", "delta.vcdiff", delta_base="20260101_0000"),
        }},
    },
}
name = "secreg:g00:amd64:default"
json.dump({"content_id": "images", "datatype": "image-downloads", "format": "products:1.0", "products": {name: product}},
          open(os.path.join(srv, "streams/v1/images.json"), "w"))
json.dump({"format": "index:1.0", "index": {"images": {"datatype": "image-downloads", "path": "streams/v1/images.json",
          "format": "products:1.0", "products": [name]}}}, open(os.path.join(srv, "streams/v1/index.json"), "w"))
PYEOF

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${key}" -out "${crt}" -days 1 -subj "/CN=secreg-g00dl" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1
    port="$(local_tcp_port)"

    # Static server answering HTTP and TLS on one port, logging the requested paths.
    python3 - "${srv}" "${port}" "${crt}" "${key}" "${ready}" "${work}/requests.log" <<'PYEOF' 9>&- &
import functools, http.server, socket, socketserver, ssl, sys
root, port, crt, key, ready, log = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5], sys.argv[6]
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(crt, key)

class H(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        with open(log, "a") as f:
            f.write(self.path + "\n")
        super().do_GET()

class Dual(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def get_request(self):
        sock, addr = self.socket.accept()
        try:
            peek = sock.recv(1, socket.MSG_PEEK)
        except Exception:
            peek = b''
        if peek == b'\x16':
            sock = ctx.wrap_socket(sock, server_side=True)
        return sock, addr

    def handle_error(self, request, client_address):
        pass

srv = Dual(("127.0.0.1", port), functools.partial(H, directory=root))
open(ready, "w").close()
srv.serve_forever()
PYEOF
    server=$!

    i=0
    while [ ! -e "${ready}" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    cert="$(jq -Rs . < "${crt}")"
    req="{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"simplestreams\",\"server\":\"https://127.0.0.1:${port}\",\"fingerprint\":\"${fpnew}\",\"certificate\":${cert}}}"
    out="$(INCUS_DIR="${dir}" secreg_incus query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g00dl" 2>&1 || true)"

    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true

    used=0
    if grep -qF "${fpbase}" "${work}/xdelta3.log" 2>/dev/null || grep -q 'vcdiff' "${work}/requests.log" 2>/dev/null; then
        used=1
    fi

    have=1
    INCUS_DIR="${dir}" secreg_incus image info "${fpnew}" --project secreg-g00dl >/dev/null 2>&1 || have=0

    INCUS_DIR="${dir}" secreg_incus image delete "${fpnew}" --project secreg-g00dl >/dev/null 2>&1 || true
    INCUS_DIR="${dir}" incus project delete secreg-g00dl
    kill_incus "${dir}"

    if [ "${held}" = 0 ]; then
        echo "FAIL: the test could not place the base image's rootfs file" >&2
        rm -rf "${work}"
        false
        return
    fi

    if [ "${used}" = 1 ]; then
        echo "FAIL: another project's image was used as the base of an image delta" >&2
        printf '  xdelta3: %s\n' "$(cat "${work}/xdelta3.log" 2>/dev/null)" >&2
        rm -rf "${work}"
        false
        return
    fi

    if [ "${have}" = 0 ]; then
        echo "FAIL: the full image was not pulled when no delta base is held" >&2
        printf '  got: %s\n' "${out}" >&2
        printf '  requests: %s\n' "$(tr '\n' ' ' < "${work}/requests.log" 2>/dev/null)" >&2
        rm -rf "${work}"
        false
        return
    fi

    rm -rf "${work}"
}

# Covers "incusd/device: Mount disk staging bind mounts nosuid"
test_security_regression_disk_staging_nosuid() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work line opts rc

    work="${TEST_DIR}/secreg-g00ns"
    rm -rf "${work}"
    mkdir -p "${work}/src"

    # The staging mount only exists while the container starts, so look at it from a start hook.
    cat > "${work}/hook.sh" <<EOF
#!/bin/sh
grep "/devices/secreg-g00ns/" /proc/self/mountinfo > "${work}/mounts" 2>/dev/null
exit 0
EOF
    chmod +x "${work}/hook.sh"

    incus init testimage secreg-g00ns
    incus config device add secreg-g00ns share disk source="${work}/src" path=/mnt/share
    secreg_incus config set secreg-g00ns "raw.lxc=lxc.hook.pre-start=${work}/hook.sh"
    rc=0
    incus start secreg-g00ns || rc=1

    line="$(grep -F "disk.share" "${work}/mounts" 2>/dev/null | head -n 1 || true)"
    incus delete -f secreg-g00ns
    rm -rf "${work}"

    if [ "${rc}" != 0 ] || [ -z "${line}" ]; then
        echo "FAIL: the test could not observe the disk staging mount (start rc=${rc})" >&2
        false
        return
    fi

    opts="$(printf '%s\n' "${line}" | awk '{print $6}')"
    case ",${opts}," in
        *,nosuid,*) ;;
        *)
            echo "FAIL: the staging mount of a disk device allowed setuid files" >&2
            printf '  got: %s\n' "${line}" >&2
            false
            return
            ;;
    esac
}

# secreg_vm_image WORK ALIAS
# Imports a blank VM image.
secreg_vm_image() {
    printf 'architecture: %s\ncreation_date: 1700000000\nproperties:\n  description: %s\n  os: secreg\n' "$(uname -m)" "${2}" > "${1}/metadata.yaml"
    tar cf "${1}/meta.tar" -C "${1}" metadata.yaml
    qemu-img create -f qcow2 "${1}/rootfs.img" 64M >/dev/null 2>&1
    incus image import "${1}/meta.tar" "${1}/rootfs.img" --alias "${2}" < /dev/null
}

# Covers "incusd: Take VM disk format from config on publish and NBD"
test_security_regression_vm_publish_disk_format() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1 || ! command -v qemu-img > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed for virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed for virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work poolName disk out rc leak magic f found

    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    poolName="$(incus profile device get default root pool)"
    mkdir "${work}/exp" "${work}/x"

    secreg_vm_image "${work}" secreg-g00pub
    incus init secreg-g00pub secreg-g00pubvm --vm < /dev/null

    # The instance's disk made a qcow2 file backed by a host file.
    disk="${INCUS_DIR}/storage-pools/${poolName}/virtual-machines/secreg-g00pubvm/root.img"
    found=1
    [ -f "${disk}" ] || found=0
    yes "secreg-g00-host-secret" | head -c 1048576 > "${work}/backing.raw"
    qemu-img create -f qcow2 -b "${work}/backing.raw" -F raw "${work}/evil.qcow2" >/dev/null 2>&1

    rc=1
    out=""
    leak=0
    magic=""
    if [ "${found}" = 1 ]; then
        cat "${work}/evil.qcow2" > "${disk}"
        truncate -s 4M "${disk}"

        rc=0
        out="$(incus publish secreg-g00pubvm --alias secreg-g00pubimg < /dev/null 2>&1)" || rc=1
    fi

    if [ "${rc}" = 0 ]; then
        secreg_incus image export secreg-g00pubimg "${work}/exp" >/dev/null 2>&1 || true
        for f in "${work}/exp"/*; do
            [ -f "${f}" ] || continue
            tar -xf "${f}" -C "${work}/x" 2>/dev/null || cp "${f}" "${work}/x/rootfs.img"
        done

        # Only undo the publish's own conversion.
        qemu-img convert -f qcow2 -O raw "${work}/x/rootfs.img" "${work}/x/raw.img" >/dev/null 2>&1 || true
        magic="$(head -c 3 "${work}/x/raw.img" 2>/dev/null || true)"
        if grep -a -q "secreg-g00-host-secret" "${work}/x/raw.img" 2>/dev/null; then
            leak=1
        fi
    fi

    incus image delete secreg-g00pubimg 2>/dev/null || true
    incus delete -f secreg-g00pubvm 2>/dev/null || true
    incus image delete secreg-g00pub 2>/dev/null || true
    rm -rf "${work}"

    if [ "${found}" = 0 ]; then
        echo "FAIL: the test could not find the instance's disk file" >&2
        false
        return
    fi

    if [ "${leak}" = 1 ]; then
        echo "FAIL: publishing a VM read the host file its disk content names as backing file" >&2
        false
        return
    fi

    if [ "${rc}" != 0 ]; then
        echo "FAIL: publishing a VM took the disk format from the disk's own content" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    if [ "${magic}" != "QFI" ]; then
        echo "FAIL: the published disk isn't the instance's raw disk content" >&2
        false
        return
    fi

    secreg_assert_alive
}

# Covers "incusd/device: Forbid guest root on restricted VM disk shares"
test_security_regression_vm_virtiofsd_restricted() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to run virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to run virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work share poolName out rc args

    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    share="${work}/share"
    mkdir "${share}"
    poolName="$(incus profile device get default root pool)"

    secreg_vm_image "${work}" secreg-g00vfs

    # A restricted project allowed to share one host directory, and a VM doing so without raw.idmap.
    incus project create secreg-g00vfs -c restricted=true -c features.images=false \
        -c restricted.devices.disk=allow -c restricted.devices.disk.paths="${share}"
    incus profile device add default root disk pool="${poolName}" path=/ --project secreg-g00vfs
    incus init secreg-g00vfs secreg-g00vfsvm --vm --project secreg-g00vfs < /dev/null
    incus config device add secreg-g00vfsvm share disk source="${share}" path=/mnt/share --project secreg-g00vfs

    rc=0
    out="$(incus start secreg-g00vfsvm --project secreg-g00vfs < /dev/null 2>&1)" || rc=1
    args="$(pgrep -af virtiofsd | grep -F 'secreg-g00vfs' | head -n 1 || true)"

    incus delete -f secreg-g00vfsvm --project secreg-g00vfs 2>/dev/null || true
    incus profile device remove default root --project secreg-g00vfs
    incus project delete secreg-g00vfs
    incus image delete secreg-g00vfs 2>/dev/null || true
    rm -rf "${work}"

    if [ "${rc}" != 0 ] || [ -z "${args}" ]; then
        echo "FAIL: the test could not run a VM sharing a restricted source path over virtiofs (start rc=${rc})" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${args}" | grep -q -- '--translate-uid=forbid-guest:0:' || ! printf '%s\n' "${args}" | grep -q -- '--translate-gid=forbid-guest:0:'; then
        echo "FAIL: virtiofsd for a restricted source path ran without ID translation, leaving guest root as host root" >&2
        printf '  got: %s\n' "${args}" >&2
        false
        return
    fi

    secreg_assert_alive
}

# secreg_sock METHOD PATH [CURL ARGS...]
# Issues an administrator request on the unix socket and prints the reply.
secreg_sock() {
    # shellcheck disable=SC2039,3043
    local method path
    method="${1}"
    path="${2}"
    shift 2

    curl -s --unix-socket "${INCUS_DIR}/unix.socket" -X "${method}" "$@" "incus${path}"
}

# Covers "incusd: Don't follow a symlinked exec output directory"
test_security_regression_exec_output_symlink() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local opID victimFile out rc

    # The exec output handlers followed a symlinked exec-output directory into
    # another instance's recorded output.
    incus launch testimage secreg-g01eo-b
    incus init testimage secreg-g01eo-a

    opID=$(secreg_incus query -X POST --data '{"command":["echo","secreg-secret"],"record-output":true}' /1.0/instances/secreg-g01eo-b/exec | jq -r .id)
    incus query "/1.0/operations/${opID}/wait" >/dev/null

    victimFile="$(find "${INCUS_DIR}/containers/secreg-g01eo-b/exec-output/" -name '*.stdout' | head -n1)"
    [ -n "${victimFile}" ]

    rm -rf "${INCUS_DIR}/containers/secreg-g01eo-a/exec-output"
    ln -s "${INCUS_DIR}/containers/secreg-g01eo-b/exec-output" "${INCUS_DIR}/containers/secreg-g01eo-a/exec-output"

    rc=0
    out="$(secreg_sock GET /1.0/instances/secreg-g01eo-a/logs/exec-output)"
    if printf '%s\n' "${out}" | grep -qF "$(basename "${victimFile}")"; then
        echo "FAIL: exec output listing followed a symlinked directory into another instance" >&2
        rc=1
    fi

    out="$(secreg_sock GET "/1.0/instances/secreg-g01eo-a/logs/exec-output/$(basename "${victimFile}")")"
    if printf '%s\n' "${out}" | grep -qF "secreg-secret"; then
        echo "FAIL: exec output of another instance was read through a symlinked directory" >&2
        rc=1
    fi

    secreg_sock DELETE "/1.0/instances/secreg-g01eo-a/logs/exec-output/$(basename "${victimFile}")" >/dev/null
    if [ ! -e "${victimFile}" ]; then
        echo "FAIL: exec output of another instance was deleted through a symlinked directory" >&2
        rc=1
    fi

    rm -f "${INCUS_DIR}/containers/secreg-g01eo-a/exec-output"
    incus delete -f secreg-g01eo-a secreg-g01eo-b

    return "${rc}"
}

# Covers "incusd: Only serve custom volumes on the file and SFTP endpoints"
test_security_regression_volume_file_type() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName=$(incus profile device get default root pool)

    # The file and SFTP endpoints accepted instance volume types in the URL,
    # checked access against that volume, then served the custom volume of
    # the same name.
    incus storage volume create "${poolName}" secreg-g01ft
    incus init --empty secreg-g01ft
    echo "secreg-marker" > "${INCUS_DIR}/storage-pools/${poolName}/custom/default_secreg-g01ft/marker"

    rc=0
    out="$(secreg_sock GET "/1.0/storage-pools/${poolName}/volumes/container/secreg-g01ft/files?path=/marker")"
    if printf '%s\n' "${out}" | grep -qF "secreg-marker"; then
        echo "FAIL: custom volume content was served through the container volume file endpoint" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -qF "Invalid storage volume type"; then
        echo "FAIL: unexpected reply from the container volume file endpoint" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_sock GET "/1.0/storage-pools/${poolName}/volumes/container/secreg-g01ft/sftp" -H "Upgrade: sftp" -H "Connection: Upgrade" -i --max-time 5 | head -c 400 | tr -d '\0')"
    if printf '%s\n' "${out}" | grep -q "^HTTP/1.1 101"; then
        echo "FAIL: custom volume was served through the container volume SFTP endpoint" >&2
        rc=1
    fi

    # Sanity: the custom type still works.
    out="$(secreg_sock GET "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g01ft/files?path=/marker")"
    [ "${out}" = "secreg-marker" ]

    incus delete -f secreg-g01ft
    incus storage volume delete "${poolName}" secreg-g01ft

    return "${rc}"
}

# Covers "incusd: Refuse access to the volumes holding the daemon's data"
test_security_regression_daemon_volume() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName=$(incus profile device get default root pool)

    # The custom volumes holding the daemon's backups, images and logs were
    # only protected against rename, snapshot and delete.
    incus storage volume create "${poolName}" secreg-g01dv
    incus init --empty secreg-g01dv-c
    incus config set storage.backups_volume "${poolName}/secreg-g01dv"
    echo "secreg-marker" > "${INCUS_DIR}/storage-pools/${poolName}/custom/default_secreg-g01dv/marker"

    rc=0
    out="$(secreg_sock GET "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g01dv/files?path=/marker")"
    if ! printf '%s\n' "${out}" | grep -qF "used by Incus itself"; then
        echo "FAIL: a volume holding the daemon's data could be read through the file API" >&2
        rc=1
    fi

    out="$(secreg_sock GET "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g01dv/sftp" -H "Upgrade: sftp" -H "Connection: Upgrade" -i --max-time 5 | head -c 400 | tr -d '\0')"
    if printf '%s\n' "${out}" | grep -q "^HTTP/1.1 101"; then
        echo "FAIL: a volume holding the daemon's data could be opened over SFTP" >&2
        rc=1
    fi

    out="$(secreg_api POST "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g01dv/backups" '{"name":"secreg-g01bk"}')"
    if ! printf '%s\n' "${out}" | grep -qF "used by Incus itself"; then
        echo "FAIL: a volume holding the daemon's data could be exported" >&2
        rc=1
        secreg_api DELETE "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g01dv/backups/secreg-g01bk" >/dev/null || true
    fi

    if out="$(incus storage volume copy "${poolName}/secreg-g01dv" "${poolName}/secreg-g01dv2" 2>&1)"; then
        echo "FAIL: a volume holding the daemon's data could be copied" >&2
        rc=1
        incus storage volume delete "${poolName}" secreg-g01dv2 || true
    elif ! printf '%s\n' "${out}" | grep -qF "used by Incus itself"; then
        echo "FAIL: copying a volume holding the daemon's data failed without the expected message" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if incus config device add secreg-g01dv-c vol disk pool="${poolName}" source=secreg-g01dv path=/mnt >/dev/null 2>&1; then
        echo "FAIL: a volume holding the daemon's data could be attached to an instance" >&2
        rc=1
    fi

    incus delete -f secreg-g01dv-c
    incus config unset storage.backups_volume
    incus storage volume delete "${poolName}" secreg-g01dv

    return "${rc}"
}

# Covers "incusd/project: Keep container runtime state out of restricted projects"
test_security_regression_restricted_live_migration() {
    # shellcheck disable=SC2039,3043
    local poolName out rc opID

    poolName=$(incus profile device get default root pool)

    # A restricted project could receive a container live migration, having
    # CRIU restore the supplied runtime state as root.
    incus project create secreg-g01lm -c restricted=true -c features.images=false
    incus profile device add default root disk pool="${poolName}" path=/ --project secreg-g01lm
    secreg_trust_restricted secreg-g01lm secreg-g01lm

    rc=0
    out="$(curl -k -s --cert "${INCUS_CONF}/secreg-g01lm.crt" --key "${INCUS_CONF}/secreg-g01lm.key" -X POST \
        -d '{"name":"secreg-g01lm1","type":"container","architecture":"'"$(uname -m)"'","source":{"type":"migration","mode":"push","live":true}}' "https://${INCUS_ADDR}/1.0/instances?project=secreg-g01lm")"
    if ! printf '%s\n' "${out}" | grep -qF "aren't allowed to use container live migration"; then
        echo "FAIL: a restricted project could receive a container live migration" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    opID="$(printf '%s\n' "${out}" | jq -r '.metadata.id // empty')"
    if [ -n "${opID}" ]; then
        secreg_sock DELETE "/1.0/operations/${opID}" >/dev/null || true
        secreg_sock GET "/1.0/operations/${opID}/wait?timeout=20" >/dev/null || true
    fi

    incus delete -f secreg-g01lm1 --project secreg-g01lm >/dev/null 2>&1 || true

    # Sanity: not refused once low-level container options are allowed.
    if [ "${rc}" = "0" ]; then
        incus project set secreg-g01lm restricted.containers.lowlevel=allow
        out="$(curl -k -s --cert "${INCUS_CONF}/secreg-g01lm.crt" --key "${INCUS_CONF}/secreg-g01lm.key" -X POST \
            -d '{"name":"secreg-g01lm1","type":"container","architecture":"'"$(uname -m)"'","source":{"type":"migration","mode":"push","live":true}}' "https://${INCUS_ADDR}/1.0/instances?project=secreg-g01lm")"
        if printf '%s\n' "${out}" | grep -qF "aren't allowed to use"; then
            echo "FAIL: live migration was refused with restricted.containers.lowlevel=allow" >&2
            printf '  got: %s\n' "${out}" | cut -c1-300 >&2
            rc=1
        fi

        opID="$(printf '%s\n' "${out}" | jq -r '.metadata.id // empty')"
        if [ -n "${opID}" ]; then
            secreg_sock DELETE "/1.0/operations/${opID}" >/dev/null || true
            secreg_sock GET "/1.0/operations/${opID}/wait?timeout=20" >/dev/null || true
        fi

        # The instance record may outlive the cancelled operation for a moment.
        for _ in $(seq 20); do
            incus delete -f secreg-g01lm1 --project secreg-g01lm >/dev/null 2>&1 || true
            if [ -z "$(incus list --project secreg-g01lm -f csv -c n)" ]; then
                break
            fi

            sleep 1
        done
    fi

    incus config trust remove "$(cert_fingerprint "${INCUS_CONF}/secreg-g01lm.crt")"
    rm -f "${INCUS_CONF}/secreg-g01lm.crt" "${INCUS_CONF}/secreg-g01lm.key"
    incus project delete secreg-g01lm

    return "${rc}"
}

# Covers "incusd/device: Count NICs on managed networks as VLAN interface users"
test_security_regression_macvlan_network_vlan() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local parent rc

    parent="sg01mv$$"
    parent="$(printf '%s' "${parent}" | cut -c1-11)"

    # NICs on a managed macvlan network weren't counted as users of the shared
    # VLAN interface, which was removed when the first instance stopped.
    ip link add "${parent}" type dummy
    ip link set "${parent}" up
    incus network create secreg-g01mv --type=macvlan parent="${parent}" vlan=10
    incus init testimage secreg-g01mv1
    incus init testimage secreg-g01mv2
    incus config device add secreg-g01mv1 eth0 nic network=secreg-g01mv
    incus config device add secreg-g01mv2 eth0 nic network=secreg-g01mv
    incus start secreg-g01mv1
    incus start secreg-g01mv2
    ip link show "${parent}.10" >/dev/null

    incus stop -f secreg-g01mv1

    rc=0
    if ! ip link show "${parent}.10" >/dev/null 2>&1; then
        echo "FAIL: VLAN interface of a managed macvlan network was removed while still used by another instance" >&2
        rc=1
    fi

    incus delete -f secreg-g01mv1 secreg-g01mv2
    incus network delete secreg-g01mv

    # Sanity: removed once unused.
    if [ "${rc}" = "0" ] && ip link show "${parent}.10" >/dev/null 2>&1; then
        echo "FAIL: unused VLAN interface was left behind" >&2
        rc=1
    fi

    ip link delete "${parent}.10" >/dev/null 2>&1 || true
    ip link delete "${parent}"

    return "${rc}"
}

# Covers "incusd/network: Keep long VLAN interface names unique per parent"
test_security_regression_vlan_long_parent() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local p1 p2 rc out vlanDev

    p1="$(printf 'sg01vl%s' "$$" | cut -c1-11)aaaa"
    p2="$(printf 'sg01vl%s' "$$" | cut -c1-11)bbbb"
    p1="$(printf '%-15s' "${p1}" | tr ' ' 'x')"
    p2="$(printf '%-15s' "${p2}" | tr ' ' 'y')"

    # Two long-named parents using the same VLAN ID were given the same
    # fallback interface name, so the second NIC landed on the first parent.
    ip link add "${p1}" type dummy
    ip link add "${p2}" type dummy
    ip link set "${p1}" up
    ip link set "${p2}" up
    incus init testimage secreg-g01vl1
    incus init testimage secreg-g01vl2
    incus config device add secreg-g01vl1 eth0 nic nictype=macvlan parent="${p1}" vlan=10
    incus config device add secreg-g01vl2 eth0 nic nictype=macvlan parent="${p2}" vlan=10
    incus start secreg-g01vl1
    incus start secreg-g01vl2 || true

    rc=0
    out="$(ip -o link show type vlan)"
    if ! printf '%s\n' "${out}" | grep -qF "@${p1}:" || ! printf '%s\n' "${out}" | grep -qF "@${p2}:"; then
        echo "FAIL: two long-named parents shared a single VLAN interface" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus delete -f secreg-g01vl1 secreg-g01vl2

    # An existing interface under the expected name must be that VLAN.
    if [ "${rc}" = "0" ]; then
        vlanDev="$(printf '%s\n' "${out}" | grep -F "@${p1}:" | head -n1 | cut -d: -f2 | cut -d@ -f1 | tr -d ' ')"
        ip link show "${vlanDev}" >/dev/null 2>&1 || ip link add "${vlanDev}" type dummy
        ip link show "${vlanDev}" type dummy >/dev/null
        incus init testimage secreg-g01vl1
        incus config device add secreg-g01vl1 eth0 nic nictype=macvlan parent="${p1}" vlan=10
        if incus start secreg-g01vl1 >/dev/null 2>&1; then
            echo "FAIL: a non-VLAN interface was reused as the VLAN interface" >&2
            rc=1
        fi

        incus delete -f secreg-g01vl1
        ip link delete "${vlanDev}" >/dev/null 2>&1 || true
    fi

    ip link delete "${p1}"
    ip link delete "${p2}"

    return "${rc}"
}

# secreg_authz_start
# Logs in the secreg-g01 OIDC user through the secreg-g01 remote, with the
# authorization scriptlet read from stdin.
secreg_authz_start() {
    incus config set authorization.scriptlet=-
    incus config set authorization.client.oidc=scriptlet

    # Don't let the OIDC server inherit the runner's lock descriptor.
    spawn_oidc 9>&-
    set_oidc secreg-g01
    incus config set "oidc.issuer=http://127.0.0.1:$(cat "${TEST_DIR}/oidc.port")/"
    incus config set "oidc.client.id=device"
    # shellcheck disable=SC2153
    BROWSER=curl incus remote add --accept-certificate secreg-g01 "${INCUS_ADDR}" --auth-type oidc
    [ "$(incus info secreg-g01: | grep ^auth_user_name | sed "s/.*: //g")" = "secreg-g01" ]
}

# secreg_authz_stop
secreg_authz_stop() {
    incus remote remove secreg-g01 || true
    kill_oidc || true
    incus config unset oidc.issuer
    incus config unset oidc.client.id
    incus config unset authorization.client.oidc
    incus config unset authorization.scriptlet
}

# secreg_bearer METHOD PATH [JSON]
# Issues a request as the secreg-g01 OIDC user and prints the reply.
secreg_bearer() {
    # shellcheck disable=SC2039,3043
    local token
    token="$(jq -r '.access_token' "${INCUS_CONF}/oidctokens/secreg-g01.json")"

    if [ -n "${3:-}" ]; then
        curl -k -s -H "Authorization: Bearer ${token}" -X "${1}" -d "${3}" "https://${INCUS_ADDR}${2}"
    else
        curl -k -s -H "Authorization: Bearer ${token}" -X "${1}" "https://${INCUS_ADDR}${2}"
    fi
}

# secreg_op_finish REPLY [cancel]
# Waits for (or cancels) the operation of an async reply, as an administrator.
secreg_op_finish() {
    # shellcheck disable=SC2039,3043
    local opID
    opID="$(printf '%s\n' "${1}" | jq -r 'select(.type == "async") | .metadata.id // empty' 2>/dev/null || true)"
    if [ -z "${opID}" ]; then
        return 0
    fi

    if [ "${2:-}" = "cancel" ]; then
        secreg_sock DELETE "/1.0/operations/${opID}" >/dev/null || true
    fi

    secreg_sock GET "/1.0/operations/${opID}/wait?timeout=60" >/dev/null || true
}

# Covers "incusd: Hide credentials in the server config from non-editors"
test_security_regression_server_config_secrets() {
    # shellcheck disable=SC2039,3043
    local out rc

    # Viewers holding can_view_sensitive on the server were shown the
    # credentials stored in the server configuration.
    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    return object == 'server:incus' and entitlement in ['can_view', 'can_view_sensitive']
  return True
EOF

    incus config set acme.provider.environment=SECREG=secreg-env-s3cret
    incus config set acme.eab.hmac=secreg-acme-s3cret

    rc=0
    out="$(secreg_bearer GET /1.0)"
    if [ "$(printf '%s\n' "${out}" | jq -r '.metadata.config["core.https_address"] // empty')" = "" ]; then
        echo "FAIL: the server configuration wasn't shown to a can_view_sensitive viewer" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    if printf '%s\n' "${out}" | grep -q "secreg-env-s3cret\|secreg-acme-s3cret"; then
        echo "FAIL: server configuration credentials were shown to a viewer who can't edit the server" >&2
        rc=1
    fi

    # Sanity: administrators still see them.
    [ "$(incus config get acme.eab.hmac)" = "secreg-acme-s3cret" ]

    incus config unset acme.provider.environment
    incus config unset acme.eab.hmac
    secreg_authz_stop

    return "${rc}"
}

# Covers "incusd: Require edit access on the target of a refresh"
test_security_regression_refresh_needs_edit() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName=$(incus profile device get default root pool)

    # Refreshing into an existing instance or custom volume only needed the
    # project's create entitlement, not edit access to the overwritten target.
    incus init --empty secreg-g01rf-src
    incus init --empty secreg-g01rf-victim
    incus storage volume create "${poolName}" secreg-g01rf-srcvol
    incus storage volume create "${poolName}" secreg-g01rf-victimvol
    incus storage volume create "${poolName}" secreg-g01rf-dstvol
    mkdir -p "${INCUS_DIR}/containers/secreg-g01rf-src/rootfs"
    echo marker > "${INCUS_DIR}/containers/secreg-g01rf-src/rootfs/secreg-marker"
    echo marker > "${INCUS_DIR}/storage-pools/${poolName}/custom/default_secreg-g01rf-srcvol/secreg-marker"

    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    if 'secreg-g01rf-victim' in object:
      return entitlement == 'can_view'
  return True
EOF

    rc=0
    out="$(secreg_bearer POST /1.0/instances '{"name":"secreg-g01rf-victim","source":{"type":"copy","source":"secreg-g01rf-src","refresh":true}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403' || [ -e "${INCUS_DIR}/containers/secreg-g01rf-victim/rootfs/secreg-marker" ]; then
        echo "FAIL: an instance was refreshed by a user without edit access to it" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    out="$(secreg_bearer POST "/1.0/storage-pools/${poolName}/volumes/custom" '{"name":"secreg-g01rf-victimvol","type":"custom","source":{"type":"copy","name":"secreg-g01rf-srcvol","pool":"'"${poolName}"'","refresh":true}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403' || [ -e "${INCUS_DIR}/storage-pools/${poolName}/custom/default_secreg-g01rf-victimvol/secreg-marker" ]; then
        echo "FAIL: a custom volume was refreshed by a user without edit access to it" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    # Sanity: a refresh into a target the user may edit is accepted.
    out="$(secreg_bearer POST "/1.0/storage-pools/${poolName}/volumes/custom" '{"name":"secreg-g01rf-dstvol","type":"custom","source":{"type":"copy","name":"secreg-g01rf-srcvol","pool":"'"${poolName}"'","refresh":true}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"type":"async"'; then
        echo "FAIL: a refresh into an editable volume was refused" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    secreg_authz_stop
    incus delete -f secreg-g01rf-src secreg-g01rf-victim
    incus storage volume delete "${poolName}" secreg-g01rf-srcvol
    incus storage volume delete "${poolName}" secreg-g01rf-victimvol
    incus storage volume delete "${poolName}" secreg-g01rf-dstvol

    return "${rc}"
}

# Covers "incusd: Check image access when creating or rebuilding from a local image"
test_security_regression_image_view_on_create() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local fp out rc

    fp="$(incus image info testimage | awk '/^Fingerprint:/ {print $2}')"

    # Creating or rebuilding an instance from a local image didn't check that
    # the caller may view that image.
    incus init --empty secreg-g01im2

    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    if object.startswith('image:') or object.startswith('image_alias:'):
      return False
  return True
EOF

    rc=0
    out="$(secreg_bearer POST /1.0/instances '{"name":"secreg-g01im1","source":{"type":"image","fingerprint":"'"${fp}"'"}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: an instance was created from a local image the user can't view" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    out="$(secreg_bearer POST /1.0/instances/secreg-g01im2/rebuild '{"source":{"type":"image","fingerprint":"'"${fp}"'"}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: an instance was rebuilt from a local image the user can't view" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    # Sanity: creating an empty instance is still allowed.
    out="$(secreg_bearer POST /1.0/instances '{"name":"secreg-g01im3","source":{"type":"none"}}')"
    secreg_op_finish "${out}"
    incus info secreg-g01im3 >/dev/null

    secreg_authz_stop
    incus delete -f secreg-g01im1 >/dev/null 2>&1 || true
    incus delete -f secreg-g01im2 secreg-g01im3

    return "${rc}"
}

# Covers "incusd: Require edit access on the source of a copy or publish"
# Covers "incusd: Require edit access to attach a custom volume"
# Covers "incusd: Require edit access to read the NVRAM of an instance"
test_security_regression_view_no_data() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName=$(incus profile device get default root pool)

    # View access was enough to get at the data of an instance or custom
    # volume by copying it, publishing it or attaching it to an instance,
    # and to read the NVRAM of an instance.
    incus init --empty secreg-g01vd-src
    incus init --empty secreg-g01vd-c
    incus storage volume create "${poolName}" secreg-g01vd-srcvol

    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    if 'secreg-g01vd-src' in object:
      return entitlement == 'can_view'
  return True
EOF

    rc=0
    out="$(secreg_bearer POST /1.0/instances '{"name":"secreg-g01vd-copy","source":{"type":"copy","source":"secreg-g01vd-src"}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: an instance was copied by a user without edit access to it" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    out="$(secreg_bearer POST /1.0/images '{"source":{"type":"instance","name":"secreg-g01vd-src"}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: an instance was published by a user without edit access to it" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    out="$(secreg_bearer POST "/1.0/storage-pools/${poolName}/volumes/custom" '{"name":"secreg-g01vd-copyvol","type":"custom","source":{"type":"copy","name":"secreg-g01vd-srcvol","pool":"'"${poolName}"'"}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: a custom volume was copied by a user without edit access to it" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    incus config device add secreg-g01:secreg-g01vd-c vol disk pool="${poolName}" source=secreg-g01vd-srcvol path=/mnt || true
    if incus config show secreg-g01vd-c | grep -q "secreg-g01vd-srcvol"; then
        echo "FAIL: a custom volume was attached by a user without edit access to it" >&2
        rc=1
    fi

    out="$(secreg_bearer GET /1.0/instances/secreg-g01vd-src/nvram)"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: the NVRAM of an instance was read by a user without edit access to it" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    # Sanity: an instance the user may edit can still be copied.
    out="$(secreg_bearer POST /1.0/instances '{"name":"secreg-g01vd-copy","source":{"type":"copy","source":"secreg-g01vd-c"}}')"
    secreg_op_finish "${out}"
    if ! printf '%s\n' "${out}" | grep -q '"type":"async"'; then
        echo "FAIL: the copy of an editable instance was refused" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    secreg_authz_stop
    incus delete -f secreg-g01vd-src secreg-g01vd-c
    incus delete -f secreg-g01vd-copy || true
    incus storage volume delete "${poolName}" secreg-g01vd-copyvol || true
    incus storage volume delete "${poolName}" secreg-g01vd-srcvol

    return "${rc}"
}

# Covers "incusd: Check access to profiles and volumes attached through an update"
test_security_regression_attach_needs_view() {
    # shellcheck disable=SC2039,3043
    local poolName rc

    poolName=$(incus profile device get default root pool)

    # Instance and profile updates could attach profiles and custom volumes
    # the caller isn't allowed to view.
    incus profile create secreg-g01at-priv
    incus profile create secreg-g01at-pub
    incus storage volume create "${poolName}" secreg-g01at-privvol
    incus storage volume create "${poolName}" secreg-g01at-pubvol
    incus init --empty secreg-g01at-c

    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    if 'secreg-g01at-priv' in object:
      return False
  return True
EOF

    rc=0
    incus profile add secreg-g01:secreg-g01at-c secreg-g01at-priv || true
    if incus config show secreg-g01at-c | grep -q "secreg-g01at-priv"; then
        echo "FAIL: a profile the user can't view was added to an instance" >&2
        rc=1
    fi

    incus config device add secreg-g01:secreg-g01at-c vol disk pool="${poolName}" source=secreg-g01at-privvol path=/mnt || true
    if incus config show secreg-g01at-c | grep -q "secreg-g01at-privvol"; then
        echo "FAIL: a custom volume the user can't view was attached to an instance" >&2
        rc=1
    fi

    incus profile device add secreg-g01:secreg-g01at-pub vol disk pool="${poolName}" source=secreg-g01at-privvol path=/mnt || true
    if incus profile show secreg-g01at-pub | grep -q "secreg-g01at-privvol"; then
        echo "FAIL: a custom volume the user can't view was attached to a profile" >&2
        rc=1
    fi

    secreg_bearer POST /1.0/profiles '{"name":"secreg-g01at-new","devices":{"vol":{"type":"disk","pool":"'"${poolName}"'","source":"secreg-g01at-privvol","path":"/mnt"}}}' >/dev/null || true
    if incus profile show secreg-g01at-new | grep -q "secreg-g01at-privvol"; then
        echo "FAIL: a custom volume the user can't view was attached to a new profile" >&2
        incus profile delete secreg-g01at-new
        rc=1
    fi

    # Sanity: visible profiles and volumes can still be attached.
    incus profile add secreg-g01:secreg-g01at-c secreg-g01at-pub
    incus config device add secreg-g01:secreg-g01at-c vol2 disk pool="${poolName}" source=secreg-g01at-pubvol path=/mnt2

    secreg_authz_stop
    incus delete -f secreg-g01at-c
    incus profile delete secreg-g01at-priv
    incus profile delete secreg-g01at-pub
    incus storage volume delete "${poolName}" secreg-g01at-privvol
    incus storage volume delete "${poolName}" secreg-g01at-pubvol

    return "${rc}"
}

# Covers "incusd: Require edit access to migrate a snapshot"
test_security_regression_snapshot_migration_needs_edit() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName=$(incus profile device get default root pool)

    # Migrating a snapshot only needed the snapshot management entitlement,
    # while migrating its parent needs edit access.
    incus init --empty secreg-g01sm-c
    incus snapshot create secreg-g01sm-c snap0
    incus storage volume create "${poolName}" secreg-g01sm-v
    incus storage volume snapshot create "${poolName}" secreg-g01sm-v snap0

    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    if 'secreg-g01sm' in object:
      return entitlement != 'can_edit'
  return True
EOF

    rc=0
    out="$(secreg_bearer POST /1.0/instances/secreg-g01sm-c/snapshots/snap0 '{"name":"snap0","migration":true}')"
    secreg_op_finish "${out}" cancel
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: an instance snapshot migration was started by a user without edit access" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    out="$(secreg_bearer POST "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g01sm-v/snapshots/snap0" '{"name":"snap0","migration":true}')"
    secreg_op_finish "${out}" cancel
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: a volume snapshot migration was started by a user without edit access" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    # Sanity: the user does manage snapshots.
    out="$(secreg_bearer POST /1.0/instances/secreg-g01sm-c/snapshots/snap0 '{"name":"snap1"}')"
    secreg_op_finish "${out}"
    incus info secreg-g01sm-c | grep -q snap1

    secreg_authz_stop
    incus delete -f secreg-g01sm-c
    incus storage volume delete "${poolName}" secreg-g01sm-v

    return "${rc}"
}

# Covers "incusd/images: Require edit access to rewrite an existing image on copy"
test_security_regression_image_copy_rewrite() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local fp out rc wasPublic

    fp="$(incus image info testimage | awk '/^Fingerprint:/ {print $2}')"
    wasPublic="$(incus query "/1.0/images/${fp}" | jq -r .public)"
    secreg_api PATCH "/1.0/images/${fp}" '{"public":false}' >/dev/null

    # Copying an image already present in the project rewrote its flags and
    # properties with only the project's create entitlement.
    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    if object.startswith('image:'):
      return entitlement == 'can_view'
  return True
EOF

    rc=0
    out="$(secreg_bearer POST /1.0/images '{"public":true,"properties":{"secreg":"pwned"},"source":{"type":"image","mode":"pull","server":"https://127.0.0.1:1","protocol":"incus","secret":"secreg","fingerprint":"'"${fp}"'"}}')"
    secreg_op_finish "${out}"
    out="$(incus query "/1.0/images/${fp}")"
    if [ "$(printf '%s\n' "${out}" | jq -r .public)" != "false" ] || [ "$(printf '%s\n' "${out}" | jq -r '.properties.secreg // empty')" != "" ]; then
        echo "FAIL: an existing image was made public and rewritten by a user without edit access to it" >&2
        rc=1
    fi

    secreg_authz_stop
    incus image unset-property "${fp}" secreg >/dev/null 2>&1 || true
    secreg_api PATCH "/1.0/images/${fp}" '{"public":'"${wasPublic}"'}' >/dev/null

    return "${rc}"
}

# Covers "incusd/device: Check the interface an instance hands back"
test_security_regression_physical_nic_swap() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local parent pid rc

    parent="$(printf 'sg01ph%s' "$$" | cut -c1-12)"

    # A container could rename the physical NIC it was given and leave a veth
    # under the expected name, which was then moved to the host in its place
    # when the device was detached.
    ip link add "${parent}" type dummy
    incus launch testimage secreg-g01ph
    incus config device add secreg-g01ph eth0 nic nictype=physical parent="${parent}" name=eth0
    pid="$(incus query /1.0/instances/secreg-g01ph/state | jq -r .pid)"

    nsenter -t "${pid}" -n ip link set eth0 down
    nsenter -t "${pid}" -n ip link set eth0 name secregreal0
    nsenter -t "${pid}" -n ip link add eth0 type veth peer name secregpeer0

    incus config device remove secreg-g01ph eth0 || true

    rc=0
    ip -d link show "${parent}" || true
    if ip -d link show "${parent}" 2>/dev/null | grep -q "veth"; then
        echo "FAIL: a veth left by the container was taken as the returned physical NIC" >&2
        rc=1
    fi

    incus delete -f secreg-g01ph
    ip link delete "${parent}" >/dev/null 2>&1 || true
    ip link delete secregreal0 >/dev/null 2>&1 || true
    ip link delete secregpeer0 >/dev/null 2>&1 || true

    return "${rc}"
}

# Covers "incusd/network: Check restricted.networks.zones on network zone keys"
test_security_regression_network_zone_restricted() {
    # shellcheck disable=SC2039,3043
    local out rc zone

    zone="secreg-g01.example.net"

    # The DNS zone keys of a network only checked that the zone exists, not
    # that a restricted project was given it. Bridges live in the default
    # project, so that one is restricted for the duration of the test.
    incus network zone create "${zone}"
    incus network create secreg-g01zn ipv4.address=none ipv6.address=none
    incus project set default restricted=true restricted.devices.nic=allow

    rc=0
    out="$(incus network set secreg-g01zn dns.zone.forward="${zone}" 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -qF "not allowed in project"; then
        echo "FAIL: a restricted project's network was updated to publish into a DNS zone it wasn't given" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    out="$(incus network create secreg-g01zn2 ipv4.address=none ipv6.address=none dns.zone.forward="${zone}" 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -qF "not allowed in project"; then
        echo "FAIL: a restricted project's network was created publishing into a DNS zone it wasn't given" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    incus network delete secreg-g01zn2 >/dev/null 2>&1 || true
    incus network unset secreg-g01zn dns.zone.forward >/dev/null 2>&1 || true

    # Sanity: a zone given to the project is accepted.
    incus project set default restricted.networks.zones="${zone}"
    if ! incus network set secreg-g01zn dns.zone.forward="${zone}"; then
        echo "FAIL: an allowed DNS zone was refused" >&2
        rc=1
    fi

    incus network delete secreg-g01zn
    incus project unset default restricted.networks.zones
    incus project unset default restricted
    incus project unset default restricted.devices.nic
    incus network zone delete "${zone}"

    return "${rc}"
}

# Covers "incusd: Serve the targeted member's volume on the file and SFTP endpoints"
# Covers "incusd: Migrate the requested volume on a cross-member move"
# Covers "incusd: Check the project's cluster groups on backup import"
# Covers "incusd: Check the project's cluster groups on volume and bucket placement"
test_security_regression_cluster_member_storage() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR INCUS_ONE_DIR INCUS_TWO_DIR ns1 ns2 prefix bridge cert out d sock rc custom work i

    setup_clustering_bridge
    prefix="sg1$$"
    bridge="${prefix}"

    setup_clustering_netns 1
    INCUS_ONE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_ONE_DIR}"
    ns1="${prefix}1"
    spawn_incus_and_bootstrap_cluster "${ns1}" "${bridge}" "${INCUS_ONE_DIR}"

    cert="$(sed ':a;N;$!ba;s/\n/\n\n/g' "${INCUS_ONE_DIR}/cluster.crt")"

    setup_clustering_netns 2
    INCUS_TWO_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_TWO_DIR}"
    ns2="${prefix}2"
    spawn_incus_and_join_cluster "${ns2}" "${bridge}" "${cert}" 2 1 "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"

    INCUS_DIR="${INCUS_ONE_DIR}"
    sock="${INCUS_ONE_DIR}/unix.socket"
    custom="storage-pools/data/custom"
    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    rc=0

    # The file endpoint served the local volume rather than the one on the
    # targeted member, which is the one the permission was checked on.
    incus storage volume create data secreg-g01cv --target node1
    incus storage volume create data secreg-g01cv --target node2
    echo node1 > "${INCUS_ONE_DIR}/${custom}/default_secreg-g01cv/marker"
    echo node2 > "${INCUS_TWO_DIR}/${custom}/default_secreg-g01cv/marker"

    out="$(curl -s --unix-socket "${sock}" "incus/1.0/storage-pools/data/volumes/custom/secreg-g01cv/files?path=/marker&target=node2")"
    if [ "${out}" != "node2" ]; then
        echo "FAIL: the volume file endpoint served another member's volume than the targeted one" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    # A cross-member move into another project migrated and deleted the
    # same-named volume of the target project.
    incus project create secreg-g01p1 -c features.images=false -c features.profiles=false
    incus project create secreg-g01p2 -c features.images=false -c features.profiles=false
    incus storage volume create data secreg-g01mv --target node1 --project secreg-g01p1
    incus storage volume create data secreg-g01mv --target node1 --project secreg-g01p2
    echo p1 > "${INCUS_ONE_DIR}/${custom}/secreg-g01p1_secreg-g01mv/marker"
    echo p2 > "${INCUS_ONE_DIR}/${custom}/secreg-g01p2_secreg-g01mv/marker"

    out="$(curl -s --unix-socket "${sock}" -X POST -d '{"name":"secreg-g01mv2","pool":"data","migration":true,"project":"secreg-g01p2","source":{"location":"node1"}}' \
        "incus/1.0/storage-pools/data/volumes/custom/secreg-g01mv?project=secreg-g01p1&target=node2")"
    out="$(curl -s --unix-socket "${sock}" "incus/1.0/operations/$(printf '%s\n' "${out}" | jq -r '.metadata.id')/wait?timeout=60" | jq -r '.metadata.err')"

    # The transfer goes on after the operation returns.
    i=0
    while [ ! -e "${INCUS_TWO_DIR}/${custom}/secreg-g01p2_secreg-g01mv2/marker" ] && [ "${i}" -lt 30 ]; do
        sleep 1
        i=$((i + 1))
    done

    sleep 3
    if [ "$(cat "${INCUS_ONE_DIR}/${custom}/secreg-g01p2_secreg-g01mv/marker" 2>/dev/null)" != "p2" ]; then
        echo "FAIL: a cross-member volume move took the same-named volume of the target project" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    elif [ "$(cat "${INCUS_TWO_DIR}/${custom}/secreg-g01p2_secreg-g01mv2/marker" 2>/dev/null)" != "p1" ]; then
        echo "FAIL: the requested volume wasn't moved to the target member and project" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    # Volume placement and backup import ignored restricted.cluster.groups.
    incus cluster group create secreg-g01g
    incus cluster group add node1 secreg-g01g
    # lowlevel=allow: stable-6.0 rejects an imported backup's volatile keys instead of stripping them.
    incus project create secreg-g01rp -c restricted=true -c restricted.cluster.groups=secreg-g01g -c restricted.backups=allow -c features.images=false -c restricted.containers.lowlevel=allow
    incus profile device add default root disk pool=data path=/ --project secreg-g01rp

    if incus storage volume create data secreg-g01rv --target node2 --project secreg-g01rp; then
        echo "FAIL: a restricted project created a volume on a member outside its cluster groups" >&2
        rc=1
    fi

    incus storage volume create data secreg-g01rv1 --target node1 --project secreg-g01rp

    incus storage volume create data secreg-g01in --target node2
    out="$(curl -s --unix-socket "${sock}" -X POST -d '{"name":"secreg-g01in","pool":"data","project":"secreg-g01rp"}' \
        "incus/1.0/storage-pools/data/volumes/custom/secreg-g01in?target=node2")"
    if ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: a volume on a member outside the cluster groups was moved into a restricted project" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    incus init --empty secreg-g01bi --project secreg-g01rp --target node1
    incus export secreg-g01bi "${work}/secreg-g01bi.tar.gz" --project secreg-g01rp
    incus delete secreg-g01bi --project secreg-g01rp
    if INCUS_DIR="${INCUS_TWO_DIR}" incus import "${work}/secreg-g01bi.tar.gz" --project secreg-g01rp; then
        echo "FAIL: a backup was imported on a member outside the restricted project's cluster groups" >&2
        incus list --project secreg-g01rp -c nL -f csv >&2 || true
        rc=1
        incus delete secreg-g01bi --project secreg-g01rp || true
    fi

    # Sanity: the allowed member takes the import.
    if ! incus import "${work}/secreg-g01bi.tar.gz" --project secreg-g01rp; then
        echo "FAIL: a backup import on an allowed member was refused" >&2
        rc=1
    fi

    incus delete -f secreg-g01bi --project secreg-g01rp 2>/dev/null || true
    rm -rf "${work}"

    for d in "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"; do
        if [ -e "${d}/incus.pid" ]; then
            kill -9 "$(cat "${d}/incus.pid")" 2>/dev/null || true
        fi
        find "${d}" -name shmounts -exec umount -l {} \; 2>/dev/null || true
        find "${d}" -name dev_incus -exec umount -l {} \; 2>/dev/null || true
        sed "\\|^${d}|d" -i "${TEST_DIR}/daemons" 2>/dev/null || true
    done
    teardown_clustering_netns || true
    teardown_clustering_bridge || true

    return "${rc}"
}

# secreg_bucket_pool NAME
# Buckets on a dir pool need a real filesystem (the test suite may run on tmpfs).
secreg_bucket_pool() {
    # shellcheck disable=SC2039,3043
    local lf ld mnt

    configure_loop_device lf ld
    mkfs.ext4 -q "${ld}"
    mnt="${TEST_DIR}/${1}-mnt"
    mkdir -p "${mnt}"
    mount "${ld}" "${mnt}"
    losetup -d "${ld}"
    mkdir "${mnt}/s3"
    incus storage create "${1}" dir source="${mnt}/s3"
    SECREG_G02_LOOP_FILE="${lf}"
    SECREG_G02_LOOP_DEV="${ld}"
    SECREG_G02_MNT="${mnt}"
}

# Covers "incusd/storage: Keep the full name on loaded bucket backups"
test_security_regression_bucket_backup_names() {
    # shellcheck disable=SC2039,3043
    local pool dir rc

    pool="secreg-g02bkt"
    secreg_bucket_pool "${pool}"
    incus config set core.storage_buckets_address "127.0.0.1:$(local_tcp_port)"
    dir="${INCUS_DIR}/backups/buckets/${pool}"
    rc=0

    # A backup of one bucket named after another bucket.
    incus storage bucket create "${pool}" secreg-bka
    incus storage bucket create "${pool}" secreg-bkb
    incus storage bucket create "${pool}" secreg-bkc
    secreg_incus query -X POST --wait --data '{"name":"secreg-bkb","compression_algorithm":"none"}' "/1.0/storage-pools/${pool}/buckets/secreg-bka/backups" >/dev/null
    secreg_incus query -X POST --wait --data '{"name":"secreg-bkc","compression_algorithm":"none"}' "/1.0/storage-pools/${pool}/buckets/secreg-bka/backups" >/dev/null
    secreg_incus query -X POST --wait --data '{"name":"keep","compression_algorithm":"none"}' "/1.0/storage-pools/${pool}/buckets/secreg-bkb/backups" >/dev/null
    secreg_incus query -X POST --wait --data '{"name":"keep","compression_algorithm":"none"}' "/1.0/storage-pools/${pool}/buckets/secreg-bkc/backups" >/dev/null
    [ -e "${dir}/default_secreg-bkb/keep" ]
    [ -e "${dir}/default_secreg-bkc/keep" ]

    # Deleting it must not touch the other bucket's backups.
    secreg_incus query -X DELETE --wait "/1.0/storage-pools/${pool}/buckets/secreg-bka/backups/secreg-bkb" >/dev/null 2>&1 || true
    if [ ! -e "${dir}/default_secreg-bkb/keep" ]; then
        echo "FAIL: deleting backup secreg-bka/secreg-bkb removed the backups of bucket secreg-bkb" >&2
        rc=1
    elif [ -e "${dir}/default_secreg-bka/secreg-bkb" ]; then
        echo "FAIL: deleting backup secreg-bka/secreg-bkb left its file behind" >&2
        rc=1
    fi

    # Renaming it must not move the other bucket's backups either.
    secreg_incus query -X POST --wait --data '{"name":"moved"}' "/1.0/storage-pools/${pool}/buckets/secreg-bka/backups/secreg-bkc" >/dev/null 2>&1 || true
    if [ ! -e "${dir}/default_secreg-bkc/keep" ]; then
        echo "FAIL: renaming backup secreg-bka/secreg-bkc moved the backups of bucket secreg-bkc" >&2
        rc=1
    elif [ "${rc}" = 0 ] && [ ! -e "${dir}/default_secreg-bka/moved" ]; then
        echo "FAIL: renaming backup secreg-bka/secreg-bkc did not rename its file" >&2
        rc=1
    fi

    incus storage bucket delete "${pool}" secreg-bka || true
    incus storage bucket delete "${pool}" secreg-bkb || true
    incus storage bucket delete "${pool}" secreg-bkc || true
    rm -rf "${dir}"
    incus config unset core.storage_buckets_address
    incus storage delete "${pool}"
    umount "${SECREG_G02_MNT}" 2>/dev/null || true
    deconfigure_loop_device "${SECREG_G02_LOOP_FILE}" "${SECREG_G02_LOOP_DEV}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/network: Check the client ID length when parsing leases"
test_security_regression_short_lease() {
    # shellcheck disable=SC2039,3043
    local net out rc

    net="secregg02ls"
    rc=0
    incus network create "${net}" ipv4.address=10.42.82.1/24 ipv4.nat=false ipv6.address=none

    # A lease with a short hardware address and a short client ID.
    echo "1999999999 aa:bb 10.42.82.77 secreg-short 01" >> "${INCUS_DIR}/networks/${net}/dnsmasq.leases"

    if ! out="$(secreg_incus network list-leases "${net}" 2>&1)"; then
        echo "FAIL: a lease with a short client ID broke the lease listing" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if ! secreg_incus info >/dev/null 2>&1; then
        echo "FAIL: a lease with a short client ID crashed the daemon" >&2
        return 1
    fi

    incus network delete "${net}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/db: Give every loaded instance a config map"
test_security_regression_instance_without_config() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local out rc

    rc=0
    incus init testimage secreg-g02nocfg
    incus admin sql global "DELETE FROM instances_config WHERE instance_id = (SELECT id FROM instances WHERE name = 'secreg-g02nocfg')"

    # Starting writes volatile keys into the loaded config.
    if ! out="$(secreg_incus start secreg-g02nocfg 2>&1)"; then
        echo "FAIL: an instance without config rows could not be started" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if ! secreg_incus info >/dev/null 2>&1; then
        echo "FAIL: starting an instance without config rows crashed the daemon" >&2
        return 1
    fi

    incus delete -f secreg-g02nocfg
    [ "${rc}" = 0 ]
}

# Covers "incusd: Reject template entries without a definition"
test_security_regression_image_null_template() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work f ex rc

    work="${INCUS_DIR}/secreg-g02ntpl"
    rm -rf "${work}"
    mkdir -p "${work}/ex"
    ex="${work}/ex"
    rc=0

    # An image whose metadata carries a template entry without a definition.
    incus image export testimage "${work}/base"
    f="$(find "${work}" -maxdepth 1 -name 'base*' | head -1)"
    tar xf "${f}" -C "${ex}"
    jq '.templates["/etc/secreg"] = null' "${ex}/metadata.yaml" > "${work}/metadata.yaml"
    mv "${work}/metadata.yaml" "${ex}/metadata.yaml"
    tar czf "${work}/ntpl.tar.gz" -C "${ex}" .
    rm -rf "${ex}"

    if incus image import "${work}/ntpl.tar.gz" --alias secreg-g02ntpl; then
        incus init secreg-g02ntpl secreg-g02ntpl < /dev/null
        incus start secreg-g02ntpl < /dev/null >/dev/null 2>&1 || true

        if ! secreg_incus info >/dev/null 2>&1; then
            echo "FAIL: starting an instance with a template without definition crashed the daemon" >&2
            return 1
        fi

        secreg_tpl_rejected secreg-g02ntpl "has no definition" || rc=1
        incus delete -f secreg-g02ntpl
        incus image delete secreg-g02ntpl
    fi

    rm -rf "${work}"
    [ "${rc}" = 0 ]
}

# Covers "incusd: Create the expanded config map on backup import"
test_security_regression_backup_no_expanded_config() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work d y out rc

    work="${INCUS_DIR}/secreg-g02exp"
    rm -rf "${work}"
    mkdir -p "${work}/d"
    d="${work}/d"
    rc=0

    incus init testimage secreg-g02exp
    incus export secreg-g02exp "${work}/base.tar" --instance-only --compression none
    incus delete -f secreg-g02exp

    # Drop every expanded_config block from the backup.
    tar xf "${work}/base.tar" -C "${d}"
    for y in "${d}/backup/index.yaml" "${d}/backup/container/backup.yaml"; do
        awk '
            /^ *expanded_config:/ { match($0, /^ */); ind = RLENGTH; skip = 1; next }
            skip { match($0, /^ */); if (RLENGTH > ind) { next }; skip = 0 }
            { print }
        ' "${y}" > "${y}.tmp"
        mv "${y}.tmp" "${y}"
        if grep -q expanded_config "${y}"; then
            false
        fi
    done

    tar cf "${work}/noexp.tar" -C "${d}" backup
    rm -rf "${d}"

    # A config override is written into the expanded config.
    if ! out="$(secreg_incus import "${work}/noexp.tar" -c user.secreg=1 2>&1)"; then
        echo "FAIL: importing a backup without expanded_config with a config override failed" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if ! secreg_incus info >/dev/null 2>&1; then
        echo "FAIL: importing a backup without expanded_config crashed the daemon" >&2
        return 1
    fi

    if [ "${rc}" = 0 ]; then
        [ "$(incus config get secreg-g02exp user.secreg)" = "1" ]
    fi

    incus delete -f secreg-g02exp 2>/dev/null || true
    rm -rf "${work}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/firewall: Drop unwanted frames before the bridge filter accepts"
test_security_regression_bridge_unwanted_frames() {
    if ! command -v nft >/dev/null 2>&1; then
        echo "==> SKIP: nft needed to inspect the bridge firewall"
        export TEST_UNMET_REQUIREMENT="nft needed to inspect the bridge firewall"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local net acl inst chain block droppos accpos i rc

    net="secregg02uf"
    acl="secregg02uf"
    inst="c-secreg-g02uf"
    rc=0

    incus network create "${net}" ipv4.address=10.42.83.1/24 ipv4.nat=false ipv6.address=none
    incus network acl create "${acl}"
    incus network acl rule add "${acl}" egress action=allow
    incus network acl rule add "${acl}" ingress action=allow

    incus init testimage "${inst}"
    incus config device add "${inst}" eth0 nic network="${net}" security.ipv4_filtering=true security.acls="${acl}"
    incus start "${inst}"

    for chain in "in.${inst}.eth0" "fwd.${inst}.eth0"; do
        block=""
        i=0
        while [ "${i}" -lt 50 ]; do
            block="$(nft -s list chain bridge incus "${chain}" 2>/dev/null || true)"
            if printf '%s\n' "${block}" | grep -q ' accept$'; then
                break
            fi

            sleep 0.2
            i=$((i + 1))
        done

        # Frames that are neither ARP nor IP must be dropped before anything is accepted.
        droppos="$(printf '%s\n' "${block}" | grep -n 'meta protocol != {' | head -1 | cut -d: -f1)"
        accpos="$(printf '%s\n' "${block}" | grep -n ' accept$' | head -1 | cut -d: -f1)"
        if [ -z "${droppos}" ] || [ -z "${accpos}" ] || [ "${accpos}" -lt "${droppos}" ]; then
            echo "FAIL: chain ${chain} accepts frames (line ${accpos}) before dropping the non ARP/IP ones (line ${droppos})" >&2
            printf '  chain: %s\n' "${block}" >&2
            rc=1
        fi
    done

    incus delete -f "${inst}"

    # A NIC with the whole family blocked needs the same rule.
    incus init testimage "${inst}"
    incus config device add "${inst}" eth0 nic network="${net}" security.ipv4_filtering=true ipv4.address=none
    incus start "${inst}"

    for chain in "in.${inst}.eth0" "fwd.${inst}.eth0"; do
        block=""
        i=0
        while [ "${i}" -lt 50 ]; do
            block="$(nft -s list chain bridge incus "${chain}" 2>/dev/null || true)"
            if [ -n "${block}" ]; then
                break
            fi

            sleep 0.2
            i=$((i + 1))
        done

        if ! printf '%s\n' "${block}" | grep -q 'meta protocol != {'; then
            echo "FAIL: chain ${chain} doesn't drop the non ARP/IP frames of a NIC with IPv4 blocked" >&2
            printf '  chain: %s\n' "${block}" >&2
            rc=1
        fi
    done

    incus delete -f "${inst}"
    incus network acl delete "${acl}"
    incus network delete "${net}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/project: Count stored images against limits.disk"
test_security_regression_image_disk_limit() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work f ex sz i rc fp

    work="${INCUS_DIR}/secreg-g02imgq"
    rm -rf "${work}"
    mkdir -p "${work}/ex"
    ex="${work}/ex"
    rc=0

    # Two distinct images of the same size.
    incus image export testimage "${work}/base"
    f="$(find "${work}" -maxdepth 1 -name 'base*' | head -1)"
    tar xf "${f}" -C "${ex}"
    for i in 1 2; do
        jq --arg i "${i}" '.properties.secreg = $i' "${ex}/metadata.yaml" > "${work}/metadata.yaml"
        mv "${work}/metadata.yaml" "${ex}/metadata.yaml"
        tar czf "${work}/img${i}.tar.gz" -C "${ex}" .
    done

    rm -rf "${ex}"
    sz="$(wc -c < "${work}/img1.tar.gz")"

    # The limit fits one image but not two.
    incus project create secreg-g02imgq -c features.images=true -c features.profiles=false
    incus project set secreg-g02imgq limits.disk="$((sz * 3 / 2))"
    incus image import "${work}/img1.tar.gz" --alias secreg-img1 --project secreg-g02imgq

    if secreg_incus image import "${work}/img2.tar.gz" --alias secreg-img2 --project secreg-g02imgq >/dev/null 2>&1; then
        echo "FAIL: a second image was stored past the project's limits.disk" >&2
        rc=1
    fi

    for fp in $(incus image list --project secreg-g02imgq -f csv -c f); do
        incus image delete "${fp}" --project secreg-g02imgq
    done

    incus project delete secreg-g02imgq
    rm -rf "${work}"
    [ "${rc}" = 0 ]
}

# Covers "incusd: Read the file path from the URL only"
test_security_regression_file_path_form() {
    # shellcheck disable=SC2039,3043
    local poolName work out url rc

    poolName="$(incus profile device get default root pool)"
    work="${INCUS_DIR}/secreg-g02form"
    rm -rf "${work}"
    mkdir -p "${work}"
    rc=0

    incus init --empty secreg-g02form
    incus storage volume create "${poolName}" secreg-g02form
    head -c 1048576 /dev/zero > "${work}/pad"

    # The path may only come from the URL, a multipart body must not be parsed for it.
    for url in "incus/1.0/instances/secreg-g02form/files" "incus/1.0/storage-pools/${poolName}/volumes/custom/secreg-g02form/files"; do
        out="$(curl -s --unix-socket "${INCUS_DIR}/unix.socket" -X POST -F "path=/secreg-g02form" -F "file=@${work}/pad" "${url}" 2>&1 || true)"
        if ! printf '%s\n' "${out}" | grep -q 'Missing path argument'; then
            echo "FAIL: ${url} took the file path from a multipart request body" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    done

    incus delete -f secreg-g02form
    incus storage volume delete "${poolName}" secreg-g02form
    rm -rf "${work}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd/storage: Bound a backup's block image to the volume size"
test_security_regression_backup_block_size() {
    # shellcheck disable=SC2039,3043
    local poolName work d out rc

    poolName="$(incus profile device get default root pool)"
    work="${INCUS_DIR}/secreg-g02blk"
    rm -rf "${work}"
    mkdir -p "${work}/d"
    d="${work}/d"
    rc=0

    incus storage volume create "${poolName}" secreg-g02blk --type=block size=8MiB
    incus storage volume export "${poolName}" secreg-g02blk "${work}/base.tar" --compression none
    incus storage volume delete "${poolName}" secreg-g02blk

    # Carry a block image far larger than the size the backup declares.
    tar xf "${work}/base.tar" -C "${d}"
    [ -f "${d}/backup/volume.img" ]
    truncate -s 64M "${d}/backup/volume.img"
    tar cf "${work}/big.tar" -C "${d}" backup
    rm -rf "${d}"

    if out="$(secreg_incus storage volume import "${poolName}" "${work}/big.tar" 2>&1)"; then
        echo "FAIL: a backup with a 64MiB block image was imported into an 8MiB volume" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -q 'exceeds the volume size'; then
        echo "FAIL: the oversized backup block image was refused without the expected message" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus storage volume delete "${poolName}" secreg-g02blk 2>/dev/null || true
    rm -rf "${work}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/storage: Bound a unified VM image's content to the volume size"
test_security_regression_vm_image_content_size() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to create virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to create virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work out rc

    work="${INCUS_DIR}/secreg-g02vis"
    rm -rf "${work}"
    mkdir -p "${work}/img"
    rc=0

    # A unified VM image with a small disk and 256MiB of sparse padding next to it.
    incus storage create secreg-g02vis dir
    printf 'architecture: %s\ncreation_date: 1700000000\nproperties:\n  description: secreg-g02vis\n  os: secreg\n' "$(uname -m)" > "${work}/img/metadata.yaml"
    qemu-img create -f qcow2 "${work}/img/rootfs.img" 16M >/dev/null 2>&1
    truncate -s 256M "${work}/img/pad"
    tar --sparse -cf "${work}/img.tar" -C "${work}/img" metadata.yaml rootfs.img pad

    incus image import "${work}/img.tar" --alias secreg-g02vis < /dev/null
    if out="$(secreg_incus init secreg-g02vis secreg-g02vis --vm -s secreg-g02vis -d root,size=64MiB < /dev/null 2>&1)"; then
        echo "FAIL: a VM image unpacking to 256MiB was accepted for a 64MiB volume" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -q 'Image content size'; then
        echo "FAIL: the oversized VM image was refused without the expected message" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus delete -f secreg-g02vis 2>/dev/null || true
    incus image delete secreg-g02vis
    incus storage delete secreg-g02vis
    rm -rf "${work}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# secreg_tiny_vm NAME
# Creates a stopped VM from a minimal image on its own dir pool.
secreg_tiny_vm() {
    # shellcheck disable=SC2039,3043
    local work

    work="${INCUS_DIR}/${1}-img"
    rm -rf "${work}"
    mkdir -p "${work}"
    printf 'architecture: %s\ncreation_date: 1700000000\nproperties:\n  description: %s\n  os: secreg\n' "$(uname -m)" "${1}" > "${work}/metadata.yaml"
    tar cf "${work}/meta.tar" -C "${work}" metadata.yaml
    qemu-img create -f qcow2 "${work}/rootfs.img" 16M >/dev/null 2>&1

    incus storage create "${1}" dir
    incus image import "${work}/meta.tar" "${work}/rootfs.img" --alias "${1}" < /dev/null
    incus init "${1}" "${1}" --vm -s "${1}" < /dev/null
    rm -rf "${work}"
}

secreg_tiny_vm_cleanup() {
    incus delete -f "${1}" 2>/dev/null || true
    incus image delete "${1}"
    incus storage delete "${1}"
}

# Covers "shared/uefi: Refuse a variable without data"
test_security_regression_nvram_null_data() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to create virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to create virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local vm out rc

    vm="secreg-g02nvnull"
    rc=0
    secreg_tiny_vm "${vm}"

    # The store must be readable for the test to mean anything.
    incus query "/1.0/instances/${vm}/nvram" >/dev/null

    # A boot entry is a structure, null data must be refused rather than dereferenced.
    out="$(secreg_incus query -X PUT --data '{"data":null,"attributes":["NON_VOLATILE","BOOTSERVICE_ACCESS","RUNTIME_ACCESS"]}' "/1.0/instances/${vm}/nvram/8be4df61-93ca-11d2-aa0d-00e098032b8c/Boot0042" 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -q 'Missing variable data'; then
        echo "FAIL: a UEFI variable without data was not refused" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if ! secreg_incus info >/dev/null 2>&1; then
        echo "FAIL: a UEFI variable without data crashed the daemon" >&2
        return 1
    fi

    secreg_tiny_vm_cleanup "${vm}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/instance/qemu: Only mirror known UEFI variables file names"
test_security_regression_nvram_file_name() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to run virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to run virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local vm dir out rc

    vm="secreg-g02nvname"
    rc=0
    secreg_tiny_vm "${vm}"

    # Have the variables store created, then point its link at a qemu.pid file.
    incus query "/1.0/instances/${vm}/nvram" >/dev/null
    dir="${INCUS_DIR}/storage-pools/${vm}/virtual-machines/${vm}"
    [ -L "${dir}/qemu.nvram" ]
    cp "$(readlink -f "${dir}/qemu.nvram")" "${dir}/qemu.pid"
    ln -sfn qemu.pid "${dir}/qemu.nvram"

    out="$(secreg_incus start "${vm}" 2>&1 || true)"
    incus stop -f "${vm}" 2>/dev/null || true
    if ! printf '%s\n' "${out}" | grep -q 'Unexpected UEFI variables file name'; then
        echo "FAIL: a qemu.nvram link naming qemu.pid was followed on start" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    secreg_tiny_vm_cleanup "${vm}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd/network: Keep instances from claiming other instances' DNS names"
test_security_regression_dhcp_chaddr_filter() {
    if ! command -v nft >/dev/null 2>&1; then
        echo "==> SKIP: nft needed to inspect the bridge firewall"
        export TEST_UNMET_REQUIREMENT="nft needed to inspect the bridge firewall"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local net inst chain block i rc

    net="secregg02ch"
    inst="c-secreg-g02ch"
    rc=0

    incus network create "${net}" ipv4.address=10.42.86.1/24 ipv4.nat=false ipv6.address=none
    incus init testimage "${inst}"
    incus config device add "${inst}" eth0 nic network="${net}" security.mac_filtering=true
    incus start "${inst}"

    for chain in "in.${inst}.eth0" "fwd.${inst}.eth0"; do
        block=""
        i=0
        while [ "${i}" -lt 50 ]; do
            block="$(nft -s list chain bridge incus "${chain}" 2>/dev/null || true)"
            if printf '%s\n' "${block}" | grep -q 'ether saddr != '; then
                break
            fi

            sleep 0.2
            i=$((i + 1))
        done

        # DHCP requests may only carry the NIC's own hardware address, unfragmented.
        if ! printf '%s\n' "${block}" | grep 'udp dport 67' | grep '@th,288,48' | grep -q 'drop'; then
            echo "FAIL: chain ${chain} lets a MAC filtered NIC send DHCP requests for another hardware address" >&2
            printf '  chain: %s\n' "${block}" >&2
            rc=1
        elif ! printf '%s\n' "${block}" | grep 'udp dport 67' | grep 'frag-off' | grep -q 'drop'; then
            echo "FAIL: chain ${chain} lets a MAC filtered NIC send fragmented DHCP requests" >&2
            printf '  chain: %s\n' "${block}" >&2
            rc=1
        fi
    done

    incus delete -f "${inst}"
    incus network delete "${net}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/network: Keep instances from claiming other instances' DNS names"
test_security_regression_dhcp_client_names() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local net inst out rc

    net="secregg02dn"
    inst="c-secreg-g02dn"
    rc=0

    incus network create "${net}" ipv4.address=10.42.87.1/24 ipv4.nat=false ipv6.address=none
    incus init testimage "${inst}"
    incus config device add "${inst}" eth0 nic network="${net}"
    incus start "${inst}"

    # A client the daemon knows nothing about asks for a name of its choosing.
    incus exec "${inst}" -- ip link set eth0 down
    incus exec "${inst}" -- ip link set eth0 address 00:16:3e:02:02:02
    incus exec "${inst}" -- ip link set eth0 up
    out="$(incus exec "${inst}" -- udhcpc -f -i eth0 -n -q -t5 -x hostname:secreg-g02victim 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -q 'obtained'; then
        echo "The DHCP client did not get a lease: ${out}" >&2
        rc=1
    fi

    sleep 1
    if grep -q 'secreg-g02victim' "${INCUS_DIR}/networks/${net}/dnsmasq.leases"; then
        echo "FAIL: a DHCP client was given the DNS name it asked for on a managed network" >&2
        grep 'secreg-g02victim' "${INCUS_DIR}/networks/${net}/dnsmasq.leases" >&2
        rc=1
    fi

    incus delete -f "${inst}"
    incus network delete "${net}"
    [ "${rc}" = 0 ]
}

# Covers "incusd/network: Only trust neighbor addresses within the bridge subnets"
test_security_regression_neighbor_subnet() {
    if ! command -v nft >/dev/null 2>&1; then
        echo "==> SKIP: nft needed to inspect the proxy NAT rules"
        export TEST_UNMET_REQUIREMENT="nft needed to inspect the proxy NAT rules"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local net inst mac i rc found

    net="secregg02nb"
    inst="c-secreg-g02nb"
    rc=0

    incus network create "${net}" ipv4.address=10.42.88.1/24 ipv4.nat=false ipv6.address=none
    incus init testimage "${inst}"
    incus config device add "${inst}" eth0 nic network="${net}"
    incus config device add "${inst}" web proxy listen=tcp:127.0.0.1:18088 connect=tcp:0.0.0.0:80 bind=host nat=true
    incus start "${inst}"
    mac="$(incus config get "${inst}" volatile.eth0.hwaddr)"

    # What a single forged ARP request leaves in the host's neighbor table.
    ip neigh replace 192.0.2.66 lladdr "${mac}" dev "${net}" nud permanent

    i=0
    while [ "${i}" -lt 12 ]; do
        if nft -nn list chain inet incus "prert.${inst}.web" 2>/dev/null | grep -q '192\.0\.2\.66'; then
            echo "FAIL: the NAT proxy forwards to an address outside of the bridge subnet taken from the neighbor table" >&2
            rc=1
            break
        fi

        sleep 1
        i=$((i + 1))
    done

    # An address within the subnet is still picked up.
    if [ "${rc}" = 0 ]; then
        ip neigh replace 10.42.88.66 lladdr "${mac}" dev "${net}" nud permanent
        found=0
        i=0
        while [ "${i}" -lt 20 ]; do
            if nft -nn list chain inet incus "prert.${inst}.web" 2>/dev/null | grep -q '10\.42\.88\.66'; then
                found=1
                break
            fi

            sleep 1
            i=$((i + 1))
        done

        if [ "${found}" = 0 ]; then
            echo "The NAT proxy never picked up the on-link neighbor address" >&2
            rc=1
        fi
    fi

    ip neigh del 192.0.2.66 dev "${net}" 2>/dev/null || true
    ip neigh del 10.42.88.66 dev "${net}" 2>/dev/null || true
    incus delete -f "${inst}"
    incus network delete "${net}"
    [ "${rc}" = 0 ]
}

# secreg_variant WORK NAME [PADBYTES]
# Builds WORK/NAME.tar.gz, a copy of the test image with its own fingerprint.
secreg_variant() {
    # shellcheck disable=SC2039,3043
    local work name f ex

    work="${1}"
    name="${2}"
    ex="${work}/ex-${name}"

    if [ ! -e "${work}/base.done" ]; then
        incus image export testimage "${work}/base"
        touch "${work}/base.done"
    fi

    f="$(find "${work}" -maxdepth 1 -name 'base*' ! -name base.done | head -1)"
    mkdir -p "${ex}"
    tar xf "${f}" -C "${ex}"
    jq --arg n "${name}" '.properties.secreg = $n' "${ex}/metadata.yaml" > "${work}/metadata.yaml"
    mv "${work}/metadata.yaml" "${ex}/metadata.yaml"
    if [ -n "${3:-}" ]; then
        head -c "${3}" /dev/urandom > "${ex}/rootfs/secreg-pad"
    fi

    tar czf "${work}/${name}.tar.gz" -C "${ex}" .
    rm -rf "${ex}"
}

secreg_sha() {
    sha256sum "${1}" | cut -d' ' -f1
}

# secreg_imgsrv_start WORK ADDRESS
# Starts a fake Incus image server driven by WORK/state.json, logging requests to WORK/requests.log.
secreg_imgsrv_start() {
    # shellcheck disable=SC2039,3043
    local work addr i

    work="${1}"
    addr="${2}"
    SECREG_G02_SRV_PORT="$(local_tcp_port)"
    SECREG_G02_SRV_URL="https://${addr}:${SECREG_G02_SRV_PORT}"

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${work}/s.key" -out "${work}/s.crt" -days 1 -subj "/CN=secreg-g02" \
        -addext "subjectAltName=IP:${addr}" >/dev/null 2>&1
    SECREG_G02_SRV_CERT="$(jq -Rs . < "${work}/s.crt")"
    echo '{"aliases":{},"images":{}}' > "${work}/state.json"
    : > "${work}/requests.log"

    python3 - "${addr}" "${SECREG_G02_SRV_PORT}" "${work}" <<'PYEOF' &
import http.server, json, os, socketserver, ssl, sys
addr, port, work = sys.argv[1], int(sys.argv[2]), sys.argv[3]

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _sync(self, meta):
        body = json.dumps({"type": "sync", "status": "Success", "status_code": 200, "metadata": meta}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        p = self.path.split("?")[0]
        with open(os.path.join(work, "requests.log"), "a") as f:
            f.write(p + "\n")
        with open(os.path.join(work, "state.json")) as f:
            st = json.load(f)
        parts = p.strip("/").split("/")
        if p == "/1.0":
            self._sync({"api_status": "stable", "api_version": "1.0", "auth": "untrusted",
                        "public": True, "auth_methods": ["tls"], "environment": {}})
        elif len(parts) == 4 and parts[2] == "aliases" and parts[3] in st["aliases"]:
            self._sync({"name": parts[3], "description": "", "target": st["aliases"][parts[3]], "type": "container"})
        elif len(parts) == 3 and parts[1] == "images" and parts[2] in st["images"]:
            img = st["images"][parts[2]]
            self._sync({"fingerprint": parts[2], "public": True, "architecture": st["arch"], "type": "container",
                        "size": os.path.getsize(img["file"]), "filename": "secreg.tar.gz",
                        "properties": {"description": "secreg"}, "aliases": [], "auto_update": False,
                        "cached": False, "profiles": ["default"],
                        "created_at": "2024-01-01T00:00:00Z", "uploaded_at": "2024-01-01T00:00:00Z",
                        "expires_at": "0001-01-01T00:00:00Z", "last_used_at": "0001-01-01T00:00:00Z"})
        elif len(parts) == 4 and parts[3] == "export" and parts[2] in st["images"]:
            img = st["images"][parts[2]]
            with open(img["file"], "rb") as f:
                body = f.read()
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("X-Incus-Type", "oci" if img.get("oci") else "incus")
            self.send_header("Content-Disposition", "attachment; filename=secreg.tar.gz")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        else:
            body = b'{"type":"error","error":"not found","error_code":404}'
            self.send_response(404)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

httpd = S((addr, port), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(os.path.join(work, "s.crt"), os.path.join(work, "s.key"))
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(os.path.join(work, "ready"), "w").close()
httpd.serve_forever()
PYEOF
    SECREG_G02_SRV_PID=$!

    i=0
    while [ ! -e "${work}/ready" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done
}

secreg_imgsrv_stop() {
    kill "${SECREG_G02_SRV_PID}" 2>/dev/null || true
    wait "${SECREG_G02_SRV_PID}" 2>/dev/null || true
}

# secreg_imgsrv_state WORK ALIASTARGET FINGERPRINT FILE [OCI]
# Points the "secreg" alias at ALIASTARGET and serves FILE as image FINGERPRINT.
secreg_imgsrv_state() {
    jq -n --arg t "${2}" --arg fp "${3}" --arg f "${4}" --arg arch "$(uname -m)" --argjson oci "${5:-false}" \
        '{arch: $arch, aliases: {secreg: $t}, images: {($fp): {file: $f, oci: $oci}}}' > "${1}/state.json.tmp"
    mv "${1}/state.json.tmp" "${1}/state.json"
}

# secreg_pull PROJECT KEY VALUE
# Has the daemon pull an auto-updated image from the fake server by alias or fingerprint.
secreg_pull() {
    secreg_incus query --wait -X POST --data "{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"incus\",\"server\":\"${SECREG_G02_SRV_URL}\",\"${2}\":\"${3}\",\"certificate\":${SECREG_G02_SRV_CERT}},\"auto_update\":true}" "/1.0/images?project=${1}"
}

secreg_project_cleanup() {
    # shellcheck disable=SC2039,3043
    local fp

    for fp in $(incus image list --project "${1}" -f csv -c F); do
        incus image delete "${fp}" --project "${1}" || true
    done

    incus project delete "${1}"
}

# Covers "incusd: Only reuse public images from other projects on refresh"
test_security_regression_refresh_private_reuse() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work fp1 fpp rc

    work="${TEST_DIR}/secreg-g02rr"
    rm -rf "${work}"
    mkdir -p "${work}"
    rc=0

    secreg_variant "${work}" one
    secreg_variant "${work}" private
    fp1="$(secreg_sha "${work}/one.tar.gz")"
    fpp="$(secreg_sha "${work}/private.tar.gz")"

    # The victim project holds a private image, the other one an auto-updated copy from its own server.
    incus project create secreg-g02rv -c features.images=true -c features.profiles=false
    incus project create secreg-g02ra -c features.images=true -c features.profiles=false
    incus image import "${work}/private.tar.gz" --project secreg-g02rv

    secreg_imgsrv_start "${work}" 127.0.0.1
    secreg_imgsrv_state "${work}" "${fp1}" "${fp1}" "${work}/one.tar.gz"
    secreg_pull secreg-g02ra alias secreg >/dev/null
    incus image info "${fp1}" --project secreg-g02ra >/dev/null

    # The server now answers the alias with the private image's fingerprint, without having its content.
    secreg_imgsrv_state "${work}" "${fpp}" "${fpp}" "${work}/one.tar.gz"
    incus image refresh "${fp1}" --project secreg-g02ra || true
    if incus image info "${fpp}" --project secreg-g02ra >/dev/null 2>&1; then
        echo "FAIL: an image refresh gave the project another project's private image" >&2
        rc=1
    fi

    # Same with only a prefix of that fingerprint.
    if [ "${rc}" = 0 ]; then
        secreg_imgsrv_state "${work}" "$(printf '%s' "${fpp}" | cut -c1-12)" "${fpp}" "${work}/one.tar.gz"
        incus image refresh "${fp1}" --project secreg-g02ra || true
        if incus image info "${fpp}" --project secreg-g02ra >/dev/null 2>&1; then
            echo "FAIL: an image refresh to a fingerprint prefix gave the project another project's private image" >&2
            rc=1
        fi
    fi

    secreg_imgsrv_stop
    secreg_project_cleanup secreg-g02ra
    secreg_project_cleanup secreg-g02rv
    rm -rf "${work}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd: Store downloaded images under the hash of their content"
test_security_regression_download_content_hash() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work fp1 claim rc

    work="${TEST_DIR}/secreg-g02ch"
    rm -rf "${work}"
    mkdir -p "${work}"
    rc=0

    secreg_variant "${work}" one
    fp1="$(secreg_sha "${work}/one.tar.gz")"
    claim="$(printf 'secreg-g02 claimed fingerprint' | sha256sum | cut -d' ' -f1)"

    incus project create secreg-g02ch -c features.images=true -c features.profiles=false

    # The server claims an OCI image, which skips the client's hash check, and sends other bytes.
    secreg_imgsrv_start "${work}" 127.0.0.1
    secreg_imgsrv_state "${work}" "${claim}" "${claim}" "${work}/one.tar.gz" true
    secreg_pull secreg-g02ch fingerprint "${claim}" || true

    if incus image info "${claim}" --project secreg-g02ch >/dev/null 2>&1; then
        echo "FAIL: a downloaded image was stored under the fingerprint its server claimed rather than its content hash" >&2
        rc=1
    elif ! incus image info "${fp1}" --project secreg-g02ch >/dev/null 2>&1; then
        echo "The downloaded image was not stored under its content hash either" >&2
        rc=1
    fi

    secreg_imgsrv_stop
    secreg_project_cleanup secreg-g02ch
    rm -rf "${work}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd: Remove replaced image volumes only once unreferenced"
test_security_regression_autoupdate_other_project() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work fp1 fp2 rc i

    work="${TEST_DIR}/secreg-g02au"
    rm -rf "${work}"
    mkdir -p "${work}"
    rc=0

    secreg_variant "${work}" one
    secreg_variant "${work}" two
    fp1="$(secreg_sha "${work}/one.tar.gz")"
    fp2="$(secreg_sha "${work}/two.tar.gz")"

    # Two projects hold the same image, only the first one follows its updates.
    incus project create secreg-g02aa -c features.images=true -c features.profiles=false
    incus project create secreg-g02ab -c features.images=true -c features.profiles=false -c images.auto_update_interval=0

    secreg_imgsrv_start "${work}" 127.0.0.1
    secreg_imgsrv_state "${work}" "${fp1}" "${fp1}" "${work}/one.tar.gz"
    secreg_pull secreg-g02aa alias secreg >/dev/null
    secreg_pull secreg-g02ab alias secreg >/dev/null
    incus image info "${fp1}" --project secreg-g02aa >/dev/null
    incus image info "${fp1}" --project secreg-g02ab >/dev/null

    # Publish an update and restart the daemon, which runs the auto-update task.
    secreg_imgsrv_state "${work}" "${fp2}" "${fp2}" "${work}/two.tar.gz"
    shutdown_incus "${INCUS_DIR}"
    respawn_incus "${INCUS_DIR}" true

    i=0
    while [ "${i}" -lt 60 ]; do
        if incus image info "${fp2}" --project secreg-g02aa >/dev/null 2>&1 && ! incus image info "${fp1}" --project secreg-g02aa >/dev/null 2>&1; then
            break
        fi

        sleep 2
        i=$((i + 1))
    done

    if [ "${i}" = 60 ]; then
        echo "The auto-update task never updated the first project's image" >&2
        rc=1
    elif ! incus image info "${fp1}" --project secreg-g02ab >/dev/null 2>&1; then
        echo "FAIL: one project's image update removed the same image from a project that did not update it" >&2
        rc=1
    elif [ ! -e "${INCUS_DIR}/images/${fp1}" ]; then
        echo "FAIL: one project's image update removed the image file another project still uses" >&2
        rc=1
    fi

    secreg_imgsrv_stop
    secreg_project_cleanup secreg-g02aa
    secreg_project_cleanup secreg-g02ab
    rm -rf "${work}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd/images: Apply the project disk budget on image refresh"
test_security_regression_refresh_disk_limit() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work fp1 fpbig sz rc

    work="${TEST_DIR}/secreg-g02rl"
    rm -rf "${work}"
    mkdir -p "${work}"
    rc=0

    secreg_variant "${work}" one
    secreg_variant "${work}" big 8388608
    fp1="$(secreg_sha "${work}/one.tar.gz")"
    fpbig="$(secreg_sha "${work}/big.tar.gz")"
    sz="$(wc -c < "${work}/one.tar.gz")"

    # The project's disk limit fits the image twice over, not its 8MiB larger replacement.
    incus project create secreg-g02rl -c features.images=true -c features.profiles=false
    incus project set secreg-g02rl limits.disk="$((sz * 2))"

    secreg_imgsrv_start "${work}" 127.0.0.1
    secreg_imgsrv_state "${work}" "${fp1}" "${fp1}" "${work}/one.tar.gz"
    secreg_pull secreg-g02rl alias secreg >/dev/null
    incus image info "${fp1}" --project secreg-g02rl >/dev/null

    secreg_imgsrv_state "${work}" "${fpbig}" "${fpbig}" "${work}/big.tar.gz"
    incus image refresh "${fp1}" --project secreg-g02rl || true
    if incus image info "${fpbig}" --project secreg-g02rl >/dev/null 2>&1; then
        echo "FAIL: an image refresh stored a replacement larger than the project's limits.disk" >&2
        rc=1
    elif ! incus image info "${fp1}" --project secreg-g02rl >/dev/null 2>&1; then
        echo "The refused refresh lost the original image" >&2
        rc=1
    fi

    secreg_imgsrv_stop
    secreg_project_cleanup secreg-g02rl
    rm -rf "${work}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd/images: Use the reused image's fingerprint on transfer"
test_security_regression_cluster_image_reuse() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR fp out alive have

    secreg_cluster_up

    # An image whose file only lives on the first member, in another project than the one copying it.
    INCUS_DIR="${INCUS_ONE_DIR}" incus config set cluster.images_minimal_replica 1
    INCUS_DIR="${INCUS_ONE_DIR}" ensure_import_testimage
    fp="$(INCUS_DIR="${INCUS_ONE_DIR}" incus image info testimage | awk '/^Fingerprint:/ {print $2}')"
    INCUS_DIR="${INCUS_ONE_DIR}" incus project create secreg-g02ci -c features.images=true -c features.profiles=false

    # Copy it by fingerprint, without a source server, through the second member.
    out="$(INCUS_DIR="${INCUS_TWO_DIR}" secreg_incus query --wait -X POST --data "{\"source\":{\"type\":\"image\",\"protocol\":\"incus\",\"fingerprint\":\"${fp}\"}}" "/1.0/images?project=secreg-g02ci" 2>&1 || true)"
    sleep 2

    alive=1
    INCUS_DIR="${INCUS_TWO_DIR}" secreg_incus info >/dev/null 2>&1 || alive=0
    have=1
    INCUS_DIR="${INCUS_ONE_DIR}" secreg_incus image info "${fp}" --project secreg-g02ci >/dev/null 2>&1 || have=0

    secreg_cluster_down

    if [ "${alive}" = 0 ]; then
        echo "FAIL: reusing another project's image held by another cluster member crashed the daemon" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    if [ "${have}" = 0 ]; then
        echo "FAIL: another project's image held by another cluster member could not be reused" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi
}

# Covers "incusd: Contact the image server outside of the database transaction"
test_security_regression_cluster_image_server_order() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR work out count

    work="${TEST_DIR}/secreg-g02so"
    rm -rf "${work}"
    mkdir -p "${work}"

    secreg_cluster_up

    INCUS_DIR="${INCUS_ONE_DIR}" incus project create secreg-g02so -c features.images=false \
        -c restricted=true -c restricted.images.servers=images.example.invalid

    # The members reach the host, and so the fake image server, over the clustering bridge.
    secreg_imgsrv_start "${work}" 100.64.1.1

    # No target is given, so the daemon looks up the image's architectures to place the instance.
    out="$(INCUS_DIR="${INCUS_ONE_DIR}" secreg_incus query --wait -X POST --data "{\"name\":\"secreg-g02so\",\"source\":{\"type\":\"image\",\"protocol\":\"incus\",\"server\":\"${SECREG_G02_SRV_URL}\",\"alias\":\"secreg\",\"certificate\":${SECREG_G02_SRV_CERT}}}" "/1.0/instances?project=secreg-g02so" 2>&1 || true)"
    count="$(wc -l < "${work}/requests.log")"

    secreg_imgsrv_stop
    secreg_cluster_down
    rm -rf "${work}"

    if [ "${count}" -gt 0 ]; then
        echo "FAIL: an image server outside of restricted.images.servers was contacted ${count} times on instance creation" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    if ! printf '%s\n' "${out}" | grep -qi 'image server\|restricted\|not allowed\|forbidden'; then
        echo "The instance creation was not refused for the image server restriction: ${out}" >&2
        false
        return
    fi
}

# Covers "incusd/backup: Hold stored backups and squashfs conversion to the disk budget"
test_security_regression_stored_backup_budget() {
    # shellcheck disable=SC2039,3043
    local poolName out

    poolName="$(incus profile device get default root pool)"

    # Stored backups were written without regard for the project's disk budget.
    incus project create secreg-g03bq -c features.images=false -c limits.disk=20MiB
    incus storage volume create "${poolName}" secreg-g03bq size=18MiB --project secreg-g03bq
    dd if=/dev/urandom of="${TEST_DIR}/secreg-g03bq.bin" bs=1M count=8 status=none
    incus storage volume file push "${TEST_DIR}/secreg-g03bq.bin" "${poolName}" secreg-g03bq/big --project secreg-g03bq
    rm -f "${TEST_DIR}/secreg-g03bq.bin"

    # 2MiB of budget is left, the backup needs 8MiB.
    out="$(secreg_incus query --wait -X POST --data '{"name":"b0","compression_algorithm":"none"}' "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g03bq/backups?project=secreg-g03bq" 2>&1 || true)"
    if incus query "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g03bq/backups/b0?project=secreg-g03bq" >/dev/null 2>&1; then
        echo "FAIL: a stored volume backup exceeded the project's disk budget" >&2
        incus storage volume delete "${poolName}" secreg-g03bq --project secreg-g03bq
        incus project delete secreg-g03bq
        false
    fi

    if ! printf '%s\n' "${out}" | grep -q "exceeding quota"; then
        echo "FAIL: the stored volume backup didn't fail on the disk budget" >&2
        printf '  got: %s\n' "${out}" >&2
        incus storage volume delete "${poolName}" secreg-g03bq --project secreg-g03bq
        incus project delete secreg-g03bq
        false
    fi

    # A backup that fits is still stored.
    incus storage volume file delete "${poolName}" secreg-g03bq/big --project secreg-g03bq
    secreg_incus query --wait -X POST --data '{"name":"b1","compression_algorithm":"none"}' "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g03bq/backups?project=secreg-g03bq" >/dev/null
    incus query "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g03bq/backups/b1?project=secreg-g03bq" >/dev/null

    incus storage volume delete "${poolName}" secreg-g03bq --project secreg-g03bq
    incus project delete secreg-g03bq
}

# Covers "incusd/util: Stop following redirects after ten hops"
test_security_regression_image_redirects() {
    # shellcheck disable=SC2039,3043
    local work port server i hits out

    work="${TEST_DIR}/secreg-g03redir"
    rm -rf "${work}"
    mkdir -p "${work}"
    port="$(local_tcp_port)"

    # The image download client followed redirects without limit.
    # The server redirects to itself and gives up after 40 hops.
    python3 - "${port}" "${work}/hits" "${work}/ready" 9>&- <<'EOF' &
import http.server, os, socketserver, sys, threading
threading.Timer(120, os._exit, [0]).start()
port, hitsfile, ready = sys.argv[1:4]
hits = [0]

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def reply(self):
        hits[0] += 1
        with open(hitsfile, "w") as f:
            f.write(str(hits[0]))
        if hits[0] >= 40:
            self.send_response(404)
        else:
            self.send_response(302)
            self.send_header("Location", "http://127.0.0.1:%s/r%d" % (port, hits[0]))
        self.send_header("Content-Length", "0")
        self.end_headers()

    do_GET = reply
    do_HEAD = reply

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

httpd = S(("127.0.0.1", int(port)), H)
open(ready, "w").close()
httpd.serve_forever()
EOF
    server=$!

    i=0
    while [ ! -e "${work}/ready" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    out="$(secreg_incus query --wait -X POST --data "{\"source\":{\"type\":\"url\",\"url\":\"http://127.0.0.1:${port}/\"}}" /1.0/images 2>&1 || true)"

    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true

    hits="$(cat "${work}/hits" 2>/dev/null || echo 0)"
    rm -rf "${work}"

    echo "==> image_redirects: the daemon sent ${hits} requests"
    if [ "${hits}" -gt 12 ]; then
        echo "FAIL: the daemon followed ${hits} redirects from an image server" >&2
        false
    fi

    if [ "${hits}" -lt 2 ] || ! printf '%s\n' "${out}" | grep -q "Stopped after 10 redirects"; then
        echo "FAIL: the image download didn't stop on the redirect limit" >&2
        printf '  got: %s\n' "${out}" >&2
        false
    fi
}

# Covers "incusd/device: Bound VLAN list expansion"
test_security_regression_vlan_list_expansion() {
    # shellcheck disable=SC2039,3043
    local brName vlans i out

    brName="secregvl$$"

    # Repeated ranges in vlan.tagged were expanded without limit.
    incus network create "${brName}" ipv4.address=none ipv6.address=none
    incus init --empty secreg-g03vl

    vlans="1-4094"
    i=0
    while [ "${i}" -lt 1000 ]; do
        vlans="${vlans},1-4094"
        i=$((i + 1))
    done

    if out="$(incus config device add secreg-g03vl eth0 nic network="${brName}" vlan.tagged="${vlans}" 2>&1)"; then
        echo "FAIL: a vlan.tagged list of millions of entries was accepted" >&2
        incus delete -f secreg-g03vl
        incus network delete "${brName}"
        false
    fi

    if ! printf '%s\n' "${out}" | grep -q "Too many VLAN IDs"; then
        echo "FAIL: the oversized vlan.tagged list wasn't refused for its size" >&2
        printf '  got: %s\n' "${out}" | head -c 2000 >&2
        incus delete -f secreg-g03vl
        incus network delete "${brName}"
        false
    fi

    # A regular list still works.
    incus config device add secreg-g03vl eth0 nic network="${brName}" vlan.tagged="10,20-30"

    incus delete -f secreg-g03vl
    incus network delete "${brName}"
}

# secreg_cert_cleanup NAME
secreg_cert_cleanup() {
    incus config trust remove "$(cert_fingerprint "${INCUS_CONF}/${1}.crt")" || true
    rm -f "${INCUS_CONF}/${1}.crt" "${INCUS_CONF}/${1}.key"
}

# Covers "incusd: Filter network ACL and cluster group used_by by what the caller may view"
test_security_regression_acl_used_by() {
    # shellcheck disable=SC2039,3043
    local brName poolName out rc

    ensure_has_localhost_remote "${INCUS_ADDR}"

    brName="secregau$$"
    poolName="$(incus profile device get default root pool)"
    rc=0

    # The used_by of a network ACL listed instances the caller can't view.
    incus network create "${brName}" ipv4.address=10.239.61.1/24 ipv4.nat=false ipv6.address=none
    incus network acl create secreg-g03au

    # Project using the networks and ACLs of default, hidden from the certificate.
    incus project create secreg-g03aup -c features.networks=false -c features.images=false
    incus init --empty secreg-g03au-secret --project secreg-g03aup -s "${poolName}"
    incus config device add secreg-g03au-secret eth0 nic network="${brName}" security.acls=secreg-g03au --project secreg-g03aup
    secreg_trust_restricted secreg-g03au default

    out="$(secreg_cert_get secreg-g03au "/1.0/network-acls/secreg-g03au")"
    if printf '%s\n' "${out}" | grep -q "secreg-g03au-secret"; then
        echo "FAIL: a network ACL's used_by shows an instance the certificate can't view" >&2
        rc=1
    fi

    # The ACL itself is visible, so the above isn't a blanket refusal.
    if ! printf '%s\n' "${out}" | grep -q '"name":"secreg-g03au"'; then
        echo "FAIL: the restricted certificate can't view the network ACL" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_cert_get secreg-g03au "/1.0/network-acls?recursion=1")"
    if printf '%s\n' "${out}" | grep -q "secreg-g03au-secret"; then
        echo "FAIL: the network ACL list's used_by shows an instance the certificate can't view" >&2
        rc=1
    fi

    # The administrator still sees it.
    if ! incus network acl show secreg-g03au | grep -q "/1.0/instances/secreg-g03au-secret"; then
        echo "FAIL: the administrator doesn't see the instance using the network ACL" >&2
        rc=1
    fi

    secreg_cert_cleanup secreg-g03au
    incus delete -f secreg-g03au-secret --project secreg-g03aup
    incus project delete secreg-g03aup
    incus network acl delete secreg-g03au
    incus network delete "${brName}"

    [ "${rc}" = "0" ]
}

# Covers "incusd: Judge all-projects network listings by the caller's projects"
test_security_regression_networks_all_projects() {
    # shellcheck disable=SC2039,3043
    local brA brB out rc

    ensure_has_localhost_remote "${INCUS_ADDR}"

    brA="secregna$$"
    brB="secregnb$$"
    rc=0

    # An all-projects network listing ignored the restrictions of the caller's projects.
    incus network create "${brA}" ipv4.address=10.239.62.1/24 ipv4.nat=false ipv6.address=none
    incus network create "${brB}" ipv4.address=10.239.63.1/24 ipv4.nat=false ipv6.address=none
    incus project create secreg-g03np -c restricted=true -c features.networks=false -c features.images=false -c restricted.networks.access="${brA}"
    secreg_trust_restricted secreg-g03np secreg-g03np

    # The project's own view hides the second bridge.
    out="$(secreg_cert_get secreg-g03np "/1.0/networks?project=secreg-g03np")"
    if ! printf '%s\n' "${out}" | grep -q "${brA}" || printf '%s\n' "${out}" | grep -q "${brB}"; then
        echo "FAIL: unexpected network list for the restricted project" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_cert_get secreg-g03np "/1.0/networks?all-projects=true")"
    if printf '%s\n' "${out}" | grep -q "${brB}"; then
        echo "FAIL: the all-projects network list shows a network hidden from the certificate's project" >&2
        rc=1
    fi

    if ! printf '%s\n' "${out}" | grep -q "${brA}"; then
        echo "FAIL: the all-projects network list lost the allowed network" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_cert_get secreg-g03np "/1.0/networks?all-projects=true&recursion=1")"
    if printf '%s\n' "${out}" | grep -q -e "${brB}" -e "10.239.63.1"; then
        echo "FAIL: the recursive all-projects network list shows a network hidden from the certificate's project" >&2
        rc=1
    fi

    out="$(secreg_cert_get secreg-g03np "/1.0/network-allocations?all-projects=true")"
    if printf '%s\n' "${out}" | grep -q -e "${brB}" -e "10.239.63.1"; then
        echo "FAIL: the all-projects network allocations show a network hidden from the certificate's project" >&2
        rc=1
    fi

    secreg_cert_cleanup secreg-g03np
    incus project delete secreg-g03np
    incus network delete "${brA}"
    incus network delete "${brB}"

    [ "${rc}" = "0" ]
}

# Covers "incusd/storage: Remove a bucket's backups with the bucket"
test_security_regression_bucket_backups_removed() {
    # shellcheck disable=SC2039,3043
    local incus_backend poolName loop_file_1 loop_device_1 mnt dir out rc

    incus_backend="$(storage_backend "$INCUS_DIR")"
    poolName="$(incus profile device get default root pool)"
    mnt=""
    rc=0

    # Buckets on a dir pool need a real filesystem (the suite may run on tmpfs).
    if [ "${incus_backend}" = "dir" ]; then
        configure_loop_device loop_file_1 loop_device_1
        mkfs.ext4 "${loop_device_1}"
        mnt="${TEST_DIR}/secreg-g03bb-mnt"
        mkdir "${mnt}"
        mount "${loop_device_1}" "${mnt}"
        losetup -d "${loop_device_1}"
        mkdir "${mnt}/s3"
        incus storage create secreg-g03bb dir source="${mnt}/s3"
        poolName="secreg-g03bb"
    fi

    # Deleting a bucket left its stored backups behind.
    incus config set core.storage_buckets_address "127.0.0.1:$(local_tcp_port)"
    incus storage bucket create "${poolName}" secreg-g03bkt
    out="$(secreg_incus query --wait -X POST --data '{"name":"b0"}' "/1.0/storage-pools/${poolName}/buckets/secreg-g03bkt/backups" 2>&1 || true)"

    dir="${INCUS_DIR}/backups/buckets/${poolName}/default_secreg-g03bkt"
    if [ ! -e "${dir}/b0" ]; then
        echo "FAIL: the stored bucket backup isn't where it is expected" >&2
        printf '  got: %s\n' "${out}" >&2
        find "${INCUS_DIR}/backups" >&2 || true
        rc=1
    fi

    incus storage bucket delete "${poolName}" secreg-g03bkt || rc=1
    incus config unset core.storage_buckets_address

    if [ -e "${dir}" ]; then
        echo "FAIL: a deleted bucket left its stored backups behind" >&2
        rm -rf "${dir}"
        rc=1
    fi

    if [ "${incus_backend}" = "dir" ]; then
        incus storage delete secreg-g03bb
        [ -z "${mnt}" ] || umount "${mnt}" 2>/dev/null || true
        deconfigure_loop_device "${loop_file_1}" "${loop_device_1}"
    fi

    [ "${rc}" = "0" ]
}

# Covers "incusd: Name automatic volume snapshots from the volume's own snapshots"
test_security_regression_volume_snapshot_index() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    poolName="$(incus profile device get default root pool)"
    rc=0

    # Automatic snapshot names counted the snapshots of same-named volumes of other projects.
    incus project create secreg-g03sa -c features.images=false -c features.profiles=false
    incus project create secreg-g03sb -c features.images=false -c features.profiles=false
    incus storage volume create "${poolName}" secreg-g03sv --project secreg-g03sa
    incus storage volume create "${poolName}" secreg-g03sv --project secreg-g03sb

    incus storage volume snapshot create "${poolName}" secreg-g03sv --project secreg-g03sa
    incus storage volume snapshot create "${poolName}" secreg-g03sv --project secreg-g03sa
    incus storage volume snapshot create "${poolName}" secreg-g03sv --project secreg-g03sa

    incus storage volume snapshot create "${poolName}" secreg-g03sv --project secreg-g03sb
    out="$(incus query "/1.0/storage-pools/${poolName}/volumes/custom/secreg-g03sv/snapshots?project=secreg-g03sb")"
    if ! printf '%s\n' "${out}" | grep -q "/snapshots/snap0"; then
        echo "FAIL: a volume's first automatic snapshot was named after another project's snapshots" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus storage volume delete "${poolName}" secreg-g03sv --project secreg-g03sa
    incus storage volume delete "${poolName}" secreg-g03sv --project secreg-g03sb
    incus project delete secreg-g03sa
    incus project delete secreg-g03sb

    [ "${rc}" = "0" ]
}

# Covers "incusd/device/nic_bridged: Only count running instances of other projects as conflicts"
test_security_regression_nic_conflict_stopped() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local brName rc

    brName="secregnc$$"
    rc=0

    # A never started instance of another project blocked instances reusing its MAC or address.
    incus network create "${brName}" ipv4.address=10.239.64.1/24 ipv4.nat=false ipv6.address=none
    incus project create secreg-g03nc -c features.images=false -c features.profiles=false -c features.networks=false

    incus init testimage secreg-g03nc-squat --project secreg-g03nc
    incus config device add secreg-g03nc-squat eth0 nic network="${brName}" hwaddr=10:66:6a:03:03:03 ipv4.address=10.239.64.50 --project secreg-g03nc

    incus init testimage secreg-g03nc-victim
    if ! incus config device add secreg-g03nc-victim eth0 nic network="${brName}" hwaddr=10:66:6a:03:03:03 ipv4.address=10.239.64.50 || ! incus start secreg-g03nc-victim; then
        echo "FAIL: a stopped instance of another project blocked an instance reusing its MAC and address" >&2
        rc=1
    fi

    # A running instance still holds its addresses.
    if [ "${rc}" = "0" ]; then
        incus stop -f secreg-g03nc-victim
        incus start secreg-g03nc-squat --project secreg-g03nc
        if incus start secreg-g03nc-victim; then
            echo "FAIL: an instance started with the MAC and address of a running instance" >&2
            rc=1
        fi
    fi

    incus delete -f secreg-g03nc-victim
    incus delete -f secreg-g03nc-squat --project secreg-g03nc
    incus project delete secreg-g03nc
    incus network delete "${brName}"

    [ "${rc}" = "0" ]
}

# Covers "incusd/instance/lxc: Give exec a real file for every unused stream"
test_security_regression_exec_unused_streams() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local rc

    rc=0

    # Without websockets or recording, the command's output went to the forkexec log on the host.
    incus launch testimage secreg-g03ex
    secreg_incus query --wait -X POST --data '{"command":["sh","-c","echo SECREG-G03-OUT; echo SECREG-G03-ERR >&2"],"wait-for-websocket":false,"record-output":false,"interactive":false}' /1.0/instances/secreg-g03ex/exec >/dev/null

    if grep -r -q -e "SECREG-G03-OUT" -e "SECREG-G03-ERR" "${INCUS_DIR}/logs/secreg-g03ex/"; then
        echo "FAIL: the output of an exec without streams was written to the instance's host log files" >&2
        grep -r -l -e "SECREG-G03-OUT" -e "SECREG-G03-ERR" "${INCUS_DIR}/logs/secreg-g03ex/" >&2 || true
        rc=1
    fi

    incus delete -f secreg-g03ex

    [ "${rc}" = "0" ]
}

# secreg_project_networks PROJECT VALUE
secreg_project_networks() {
    incus admin sql global "DELETE FROM projects_config WHERE key='features.networks' AND project_id=(SELECT id FROM projects WHERE name='${1}')"
    incus admin sql global "INSERT INTO projects_config (project_id, key, value) VALUES ((SELECT id FROM projects WHERE name='${1}'), 'features.networks', '${2}')"
}

# Covers "incusd/network/acl: Resolve the ACL project per NIC rather than per instance"
test_security_regression_acl_shared_network() {
    # shellcheck disable=SC2039,3043
    local brName poolName rc

    brName="secregas$$"
    poolName="$(incus profile device get default root pool)"
    rc=0

    # NICs on a network shared from the default project weren't counted as users of its ACLs.
    incus network create "${brName}" ipv4.address=10.239.65.1/24 ipv4.nat=false ipv6.address=none
    incus network address-set create secreg-g03set
    incus network address-set add secreg-g03set 192.0.2.9
    incus network acl create secreg-g03as
    # shellcheck disable=SC2016
    secreg_incus network acl rule add secreg-g03as ingress action=allow 'source=$secreg-g03set'
    incus project create secreg-g03asp -c features.images=false -c features.networks=false -c restricted=true -c restricted.networks.access="${brName}"

    # Projects with their own networks need OVN, so the feature is set directly in the database.
    secreg_project_networks secreg-g03asp true
    incus profile device add default root disk pool="${poolName}" path=/ --project secreg-g03asp

    incus init --empty secreg-g03as1 --project secreg-g03asp
    if ! incus config device add secreg-g03as1 eth0 nic network="${brName}" security.acls=secreg-g03as --project secreg-g03asp; then
        echo "FAIL: a NIC on a shared network couldn't use an ACL of the network's project" >&2
        rc=1
    else
        if ! incus network acl show secreg-g03as | grep -q "/1.0/instances/secreg-g03as1"; then
            echo "FAIL: a NIC on a shared network isn't listed as using its ACL" >&2
            rc=1
        fi

        if incus network acl delete secreg-g03as; then
            echo "FAIL: an ACL used by a NIC on a shared network was deleted" >&2
            rc=1
        fi

        if incus network address-set delete secreg-g03set; then
            echo "FAIL: an address set used through a NIC on a shared network was deleted" >&2
            rc=1
        fi
    fi

    incus delete -f secreg-g03as1 --project secreg-g03asp
    secreg_project_networks secreg-g03asp false
    incus profile device remove default root --project secreg-g03asp
    incus project delete secreg-g03asp
    incus network acl delete secreg-g03as 2>/dev/null || true
    incus network address-set delete secreg-g03set 2>/dev/null || true
    incus network delete "${brName}"

    [ "${rc}" = "0" ]
}

# Covers "incusd: Bound directory listings on the file API"
test_security_regression_file_listing_size() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local out rc

    rc=0

    # A directory listing was read whole into the daemon, however long the instance made it.
    incus launch testimage secreg-g03ls
    incus exec secreg-g03ls -- mkdir /big /small
    incus exec secreg-g03ls -- touch /small/secreg-g03-entry

    # 160000 names of 250 characters make for well over the 32MiB listing bound.
    # shellcheck disable=SC2016
    secreg_incus exec secreg-g03ls -- sh -c 'p=$(printf "%0240d" 0); cd /big; i=1000000000; while [ "$i" -lt 1000160000 ]; do : > "$i$p"; i=$((i + 1)); done'

    if out="$(incus query "/1.0/instances/secreg-g03ls/files?path=/big" 2>&1)"; then
        echo "FAIL: a directory listing of $(printf '%s' "${out}" | wc -c) bytes was read into the daemon" >&2
        rc=1
    else
        printf '==> file_listing_size: %s\n' "$(printf '%s' "${out}" | head -c 300)"
    fi

    # A regular directory still lists.
    if ! incus query "/1.0/instances/secreg-g03ls/files?path=/small" | grep -q "secreg-g03-entry"; then
        echo "FAIL: a small directory can't be listed" >&2
        rc=1
    fi

    incus delete -f secreg-g03ls

    [ "${rc}" = "0" ]
}

# Covers "incusd/backup: Bound the upload target's responses and stalls"
test_security_regression_backup_target_response() {
    # shellcheck disable=SC2039,3043
    local work port server i sent out rc

    work="${TEST_DIR}/secreg-g03tgt"
    rm -rf "${work}"
    mkdir -p "${work}"
    port="$(local_tcp_port)"
    rc=0

    incus init --empty secreg-g03tgt

    # The responses of a backup upload target were read without limit.
    # Fake S3 endpoint answering every request with up to 128MiB of body.
    python3 - "${port}" "${work}/sent" "${work}/ready" 9>&- <<'EOF' &
import os, socket, sys, threading
threading.Timer(120, os._exit, [0]).start()
port, sentfile, ready = sys.argv[1:4]
lock = threading.Lock()
total = [0]

def serve(conn):
    sent = 0
    try:
        conn.settimeout(30)
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = conn.recv(65536)
            if not chunk:
                break
            data += chunk
        if data.startswith(b"HEAD"):
            conn.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
        else:
            conn.sendall(b"HTTP/1.1 200 OK\r\nETag: \"secreg\"\r\nContent-Type: application/xml\r\nConnection: close\r\n\r\n")
            block = b"<a>" + b"a" * (1024 * 1024)
            while sent < 128 * 1024 * 1024:
                conn.sendall(block)
                sent += len(block)
    except Exception:
        pass
    finally:
        try:
            conn.close()
        except Exception:
            pass
        with lock:
            total[0] += sent
            with open(sentfile, "w") as f:
                f.write(str(total[0]))

s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", int(port)))
s.listen(16)
open(ready, "w").close()
while True:
    conn, _ = s.accept()
    threading.Thread(target=serve, args=(conn,), daemon=True).start()
EOF
    server=$!

    i=0
    while [ ! -e "${work}/ready" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    out="$(secreg_api POST /1.0/instances/secreg-g03tgt/backups "{\"instance_only\":true,\"target\":{\"protocol\":\"s3\",\"url\":\"http://127.0.0.1:${port}\",\"bucket_name\":\"secreg\",\"path\":\"p\",\"region\":\"us-east-1\",\"access_key\":\"a\",\"secret_key\":\"s\"}}" || true)"

    i=0
    while [ ! -e "${work}/sent" ] && [ "${i}" -lt 300 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    sleep 1
    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true

    if [ ! -e "${work}/sent" ]; then
        echo "FAIL: the backup upload target was never contacted" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    else
        sent="$(cat "${work}/sent")"
        echo "==> backup_target_response: the daemon took ${sent} bytes of response"
        if [ "${sent}" -gt 33554432 ]; then
            echo "FAIL: the daemon read ${sent} bytes of response from a backup upload target" >&2
            rc=1
        fi
    fi

    incus delete -f secreg-g03tgt
    rm -rf "${work}"

    [ "${rc}" = "0" ]
}

# Covers "incusd/images: Stream split publish files through the hash"
test_security_regression_split_publish_memory() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pid before after growth rc

    rc=0
    pid="$(cat "${INCUS_DIR}/incus.pid")"

    # Publishing in split format read the whole rootfs into memory to hash it.
    incus init testimage secreg-g03sp
    dd if=/dev/urandom of="${TEST_DIR}/secreg-g03sp.bin" bs=1M count=384 status=none
    incus file push -q "${TEST_DIR}/secreg-g03sp.bin" secreg-g03sp/root/big
    rm -f "${TEST_DIR}/secreg-g03sp.bin"

    before="$(awk '/^VmHWM:/ {print $2}' "/proc/${pid}/status")"
    incus publish secreg-g03sp --alias secreg-g03sp --format split --compression none
    after="$(awk '/^VmHWM:/ {print $2}' "/proc/${pid}/status")"

    growth=$((after - before))
    echo "==> split_publish_memory: peak memory grew by ${growth}kB"
    if [ "${growth}" -gt 196608 ]; then
        echo "FAIL: publishing a 384MiB instance in split format grew the daemon's peak memory by ${growth}kB" >&2
        rc=1
    fi

    incus image delete secreg-g03sp
    incus delete -f secreg-g03sp

    [ "${rc}" = "0" ]
}

# Covers "shared/archive: Limit xz decompression memory"
test_security_regression_xz_dictionary() {
    # shellcheck disable=SC2039,3043
    local work out rc

    work="${TEST_DIR}/secreg-g03xz"
    rm -rf "${work}"
    mkdir -p "${work}/img/rootfs"
    rc=0

    # The xz dictionary size comes from the file, and nothing limited the memory it asks for.
    cat > "${work}/img/metadata.yaml" <<EOF
architecture: $(uname -m)
creation_date: 1700000000
properties:
  description: secreg-g03xz
EOF
    echo secreg > "${work}/img/rootfs/file"
    tar -C "${work}/img" -cf "${work}/img.tar" metadata.yaml rootfs
    xz -T1 -k "${work}/img.tar"

    # A regular xz image imports.
    incus image import "${work}/img.tar.xz" --alias secreg-g03xz
    incus image delete secreg-g03xz

    # Same image with the LZMA2 dictionary size of its block header set to 1.5GiB.
    python3 - "${work}/img.tar.xz" "${work}/big.tar.xz" <<'EOF'
import struct, sys, zlib
d = bytearray(open(sys.argv[1], "rb").read())
size = (d[12] + 1) * 4
assert d[13] == 0 and d[14] == 0x21 and d[15] == 1
d[16] = 37
struct.pack_into("<I", d, 12 + size - 4, zlib.crc32(bytes(d[12:12 + size - 4])))
open(sys.argv[2], "wb").write(d)
EOF

    if out="$(incus image import "${work}/big.tar.xz" --alias secreg-g03xz 2>&1)"; then
        echo "FAIL: an xz image asking for a 1.5GiB dictionary was unpacked" >&2
        incus image delete secreg-g03xz
        rc=1
    else
        printf '==> xz_dictionary: %s\n' "${out}"
    fi

    rm -rf "${work}"

    [ "${rc}" = "0" ]
}

# Covers "incusd: Keep other projects' instances out of profile update errors"
test_security_regression_profile_update_error() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local out rc

    rc=0

    # The error of a profile update named the instances of other projects it failed on.
    incus profile create secreg-g03pe
    incus project create secreg-g03pep -c features.images=false -c features.profiles=false
    incus launch testimage secreg-g03pe-secret --project secreg-g03pep -p default -p secreg-g03pe

    # Passes validation but can't be hotplugged.
    if out="$(incus profile device add secreg-g03pe secreg-g03dev nic nictype=macvlan parent=secreg-g03-none name=eth9 2>&1)"; then
        echo "FAIL: the profile update was expected to fail on the running instance" >&2
        rc=1
    elif printf '%s\n' "${out}" | grep -q "secreg-g03pe-secret"; then
        echo "FAIL: a profile update error names an instance of another project" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -q "instance(s) in other projects"; then
        echo "FAIL: the profile update didn't fail on the other project's instance" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus delete -f secreg-g03pe-secret --project secreg-g03pep
    incus project delete secreg-g03pep
    incus profile delete secreg-g03pe

    [ "${rc}" = "0" ]
}

# Covers "incusd: Filter network integration used_by by what the caller may view"
test_security_regression_integration_used_by() {
    # shellcheck disable=SC2039,3043
    local brName out rc

    ensure_has_localhost_remote "${INCUS_ADDR}"

    brName="secregni$$"
    rc=0

    # The used_by of a network integration listed peers of networks the caller can't view.
    # Peers need OVN, so the record is written directly to the database.
    incus network create "${brName}" ipv4.address=none ipv6.address=none
    incus network integration create secreg-g03ni ovn
    incus admin sql global "INSERT INTO networks_peers (network_id, name, description, type, target_network_integration_id) VALUES ((SELECT id FROM networks WHERE name='${brName}'), 'secreg-g03peer', '', 1, (SELECT id FROM networks_integrations WHERE name='secreg-g03ni'))"

    incus project create secreg-g03nip -c restricted=true -c features.images=false
    secreg_trust_restricted secreg-g03ni secreg-g03nip

    out="$(secreg_cert_get secreg-g03ni "/1.0/network-integrations?recursion=1")"
    if printf '%s\n' "${out}" | grep -q "secreg-g03peer"; then
        echo "FAIL: the network integration list's used_by shows a peer of a network the certificate can't view" >&2
        rc=1
    fi

    # The integration itself is listed, so the above isn't a blanket refusal.
    if ! printf '%s\n' "${out}" | grep -q '"name":"secreg-g03ni"'; then
        echo "FAIL: the restricted certificate can't list the network integration" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # The administrator still sees it.
    out="$(incus query /1.0/network-integrations/secreg-g03ni)"
    if ! printf '%s\n' "${out}" | grep -q "secreg-g03peer"; then
        echo "FAIL: the administrator doesn't see the peer using the network integration" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    secreg_cert_cleanup secreg-g03ni
    incus project delete secreg-g03nip
    incus admin sql global "DELETE FROM networks_peers WHERE name='secreg-g03peer'"
    incus network integration delete secreg-g03ni
    incus network delete "${brName}"

    [ "${rc}" = "0" ]
}

# Covers "incusd/network/acl: Notify cluster members when only bridge NICs use the ACL"
# Covers "incusd: Apply profile patches on every cluster member"
# Covers "incusd: Filter network ACL and cluster group used_by by what the caller may view" (cluster group part)
test_security_regression_cluster_propagation() {
    # Needs the clustering network infrastructure (bridge + netns).
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR INCUS_ONE_DIR INCUS_TWO_DIR ns1 ns2 prefix bridge cert out rc d brName mem

    setup_clustering_bridge
    prefix="sg3$$"
    bridge="${prefix}"
    brName="secregcl$$"
    rc=0

    setup_clustering_netns 1
    INCUS_ONE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_ONE_DIR}"
    ns1="${prefix}1"
    spawn_incus_and_bootstrap_cluster "${ns1}" "${bridge}" "${INCUS_ONE_DIR}"

    cert="$(sed ':a;N;$!ba;s/\n/\n\n/g' "${INCUS_ONE_DIR}/cluster.crt")"

    setup_clustering_netns 2
    INCUS_TWO_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_TWO_DIR}"
    ns2="${prefix}2"
    spawn_incus_and_join_cluster "${ns2}" "${bridge}" "${cert}" 2 1 "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"

    INCUS_DIR="${INCUS_ONE_DIR}"

    # Run in the background so a failing command still gets to the teardown.
    (
    set -e
    ensure_import_testimage

    incus network create "${brName}" --target node1
    incus network create "${brName}" --target node2
    incus network create "${brName}" ipv4.address=none ipv6.address=none
    incus network acl create secreg-g03cl
    incus network acl rule add secreg-g03cl egress action=drop destination=192.0.2.66/32
    incus profile create secreg-g03cl

    # Running instance on the second member, using the ACL on its NIC only.
    incus init testimage secreg-g03cl-c2 --target node2 -s data -p default -p secreg-g03cl
    incus config device add secreg-g03cl-c2 eth0 nic network="${brName}" security.acls=secreg-g03cl
    incus start secreg-g03cl-c2

    # 2cf0be6352: an ACL only used by bridge NICs wasn't updated on the other members.
    incus network acl rule add secreg-g03cl egress action=drop destination=192.0.2.77/32
    sleep 2
    out="$(nsenter -n -t "$(cat "${INCUS_TWO_DIR}/incus.pid")" nft list ruleset)"
    if ! printf '%s\n' "${out}" | grep -q "192.0.2.66"; then
        echo "FAIL: the bridge NIC has no firewall rules on its cluster member" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -q "192.0.2.77"; then
        echo "FAIL: an ACL change wasn't applied to a bridge NIC on another cluster member" >&2
        rc=1
    fi

    # a2c1753ccc: a profile PATCH was only applied on the member receiving it.
    secreg_incus query -X PATCH --data '{"config":{"limits.memory":"64MiB"}}' /1.0/profiles/secreg-g03cl
    sleep 2
    mem="$(incus exec secreg-g03cl-c2 -- cat /sys/fs/cgroup/memory.max || true)"
    if [ "${mem}" != "67108864" ]; then
        echo "FAIL: a profile PATCH wasn't applied to an instance on another cluster member (memory.max=${mem})" >&2
        rc=1
    fi

    # e688045a4c: the used_by of a cluster group listed instances the caller can't view.
    incus init --empty secreg-g03cl-secret --target @default -s data
    incus project create secreg-g03clp -c restricted=true -c features.images=false
    secreg_trust_restricted secreg-g03cl secreg-g03clp
    out="$(curl -k -s --cert "${INCUS_CONF}/secreg-g03cl.crt" --key "${INCUS_CONF}/secreg-g03cl.key" "https://100.64.1.101:8443/1.0/cluster/groups/default")"
    if printf '%s\n' "${out}" | grep -q "secreg-g03cl-secret"; then
        echo "FAIL: a cluster group's used_by shows an instance the certificate can't view" >&2
        rc=1
    fi

    if ! printf '%s\n' "${out}" | grep -q '"name":"default"'; then
        echo "FAIL: the restricted certificate can't view the cluster group" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if ! incus query /1.0/cluster/groups/default | grep -q "secreg-g03cl-secret"; then
        echo "FAIL: the administrator doesn't see the instance using the cluster group" >&2
        rc=1
    fi

    exit "${rc}"
    ) 9>&- &
    wait $! || rc=1

    secreg_cert_cleanup secreg-g03cl 2>/dev/null || true
    incus delete -f secreg-g03cl-c2 secreg-g03cl-secret 2>/dev/null || true
    incus project delete secreg-g03clp 2>/dev/null || true

    # Hard-kill both members, a graceful teardown of a quorum-less cluster is too slow.
    for d in "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"; do
        if [ -e "${d}/incus.pid" ]; then
            kill -9 "$(cat "${d}/incus.pid")" 2>/dev/null || true
        fi
        find "${d}" -name shmounts -exec umount -l {} \; 2>/dev/null || true
        find "${d}" -name dev_incus -exec umount -l {} \; 2>/dev/null || true
        sed "\\|^${d}|d" -i "${TEST_DIR}/daemons" 2>/dev/null || true
    done
    teardown_clustering_netns || true
    teardown_clustering_bridge || true

    [ "${rc}" = "0" ]
}

# Covers "incusd/util: Harden template rendering"
test_security_regression_template_hardening() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pat out

    incus init testimage secreg-g04tpl

    # Tags and filters whose output is unrelated to the template's size.
    for pat in '{% lorem 1 w %}' 'snap{{ "x"|rjust:"3" }}' 'snap{{ "x"|ljust:"3" }}' 'snap{{ "x"|center:"3" }}' '{% macro m() %}x{% endmacro %}snapm'; do
        secreg_incus config set secreg-g04tpl "snapshots.pattern=${pat}"
        out="$(incus snapshot create secreg-g04tpl 2>&1)" || true
        if ! printf '%s\n' "${out}" | grep -q "is not allowed"; then
            echo "FAIL: snapshot pattern '${pat}' was rendered by the daemon" >&2
            printf '  got: %s\n' "${out}" >&2
            incus delete -f secreg-g04tpl
            return 1
        fi
    done

    # A regular pattern still works.
    secreg_incus config set secreg-g04tpl 'snapshots.pattern=ok-{{ creation_date|date:"2006" }}'
    incus snapshot create secreg-g04tpl
    incus snapshot list secreg-g04tpl --format csv | grep -q '^ok-2'

    incus delete -f secreg-g04tpl
}

# Covers "incusd/util: Harden template rendering" (output limit)
test_security_regression_template_output_limit() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local out s loop

    incus init testimage secreg-g04tpo

    # A small template looping its way past the output limit.
    s="$(head -c 100 /dev/zero | tr '\0' a)"
    loop="{% for a in \"${s}\" %}{% for b in \"${s}\" %}{% for c in \"${s}\" %}0123456789012345678901234{% endfor %}{% endfor %}{% endfor %}"
    secreg_incus config set secreg-g04tpo "snapshots.pattern=${loop}"
    out="$(incus snapshot create secreg-g04tpo 2>&1)" || true
    if ! printf '%s\n' "${out}" | grep -q "Template output is too large"; then
        echo "FAIL: a snapshot pattern rendering to 25MB was not stopped by the output limit" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        incus delete -f secreg-g04tpo
        return 1
    fi

    incus delete -f secreg-g04tpo
}

# Covers "incusd: Keep one tenant's snapshots from blocking everyone else's"
test_security_regression_snapshot_schedule_validation() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName rc sched i out

    rc=0
    poolName=$(incus profile device get default root pool)

    incus init testimage secreg-g04sv
    incus storage volume create "${poolName}" secreg-g04svvol

    # A pattern that can't be parsed fails every scheduled run.
    out="$(incus config set secreg-g04sv snapshots.pattern '{{ bad' 2>&1)" || true
    if ! printf '%s\n' "${out}" | grep -q "Invalid snapshot pattern"; then
        echo "FAIL: an instance accepted a snapshots.pattern that can't be rendered" >&2
        rc=1
    fi

    out="$(incus storage volume set "${poolName}" secreg-g04svvol snapshots.pattern '{% if %}' 2>&1)" || true
    if ! printf '%s\n' "${out}" | grep -q "Invalid snapshot pattern"; then
        echo "FAIL: a volume accepted a snapshots.pattern that can't be rendered" >&2
        rc=1
    fi

    # The number of schedule entries is bounded.
    sched="0 0 1 1 *"
    i=1
    while [ "${i}" -lt 60 ]; do
        sched="${sched}, ${i} 1 1 1 *"
        i=$((i + 1))
    done

    for i in 2 3 4 5; do
        sched="${sched}, 0 ${i} 1 1 *"
    done

    incus config set secreg-g04sv snapshots.schedule "${sched}"
    incus storage volume set "${poolName}" secreg-g04svvol snapshots.schedule "${sched}"

    out="$(incus config set secreg-g04sv snapshots.schedule "${sched}, 5 5 1 1 *" 2>&1)" || true
    if ! printf '%s\n' "${out}" | grep -q "Too many cron expressions"; then
        echo "FAIL: an instance accepted a snapshots.schedule of 65 cron expressions" >&2
        rc=1
    fi

    out="$(incus storage volume set "${poolName}" secreg-g04svvol snapshots.schedule "${sched}, 5 5 1 1 *" 2>&1)" || true
    if ! printf '%s\n' "${out}" | grep -q "Too many cron expressions"; then
        echo "FAIL: a volume accepted a snapshots.schedule of 65 cron expressions" >&2
        rc=1
    fi

    incus delete -f secreg-g04sv
    incus storage volume delete "${poolName}" secreg-g04svvol

    return "${rc}"
}

# Covers "incusd: Read the network creation request before taking the lock"
test_security_regression_network_create_lock() {
    # shellcheck disable=SC2039,3043
    local holder rc

    rc=0

    # A client announcing a body it never sends.
    python3 -c '
import socket, sys, time
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect(sys.argv[1])
s.sendall(b"POST /1.0/networks HTTP/1.1\r\nHost: incus\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
time.sleep(120)
' "${INCUS_DIR}/unix.socket" &
    holder=$!
    sleep 2

    if ! timeout 20 "$(unset -f incus; command -v incus)" --force-local network create secreg-g04net ipv4.address=none ipv6.address=none; then
        echo "FAIL: a client holding back its request body blocked network creation" >&2
        rc=1
    fi

    kill "${holder}" 2>/dev/null || true
    wait "${holder}" 2>/dev/null || true

    # The blocked request may still complete once the lock is released.
    sleep 1
    incus network delete secreg-g04net 2>/dev/null || true

    return "${rc}"
}

# Covers "incusd: Bound reads of files supplied by images and backups"
test_security_regression_instance_file_sizes() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName instDir out rc size

    rc=0
    poolName=$(incus profile device get default root pool)

    if [ "$(incus storage show "${poolName}" | awk '/^driver:/ {print $2}')" != "dir" ]; then
        echo "==> SKIP: needs the instance volume to be reachable while stopped (dir)"
        export TEST_UNMET_REQUIREMENT="dir storage backend needed"
        return
    fi

    incus init testimage secreg-g04fs
    instDir="${INCUS_DIR}/storage-pools/${poolName}/containers/secreg-g04fs"

    # A template as an image or backup could carry it, larger than the daemon should ever read whole.
    incus config template create secreg-g04fs big.tpl
    truncate -s 48M "${instDir}/templates/big.tpl"

    size="$(incus config template show secreg-g04fs big.tpl 2>/dev/null | wc -c)" || true
    out="$(incus config template show secreg-g04fs big.tpl 2>&1 | head -c 300 | tr -d '\0')" || true
    if [ "${size}" -gt 1048576 ] || ! printf '%s\n' "${out}" | grep -q "Invalid template file"; then
        echo "FAIL: the daemon served a 48MiB instance template (${size} bytes returned)" >&2
        rc=1
    fi

    # Same for the metadata file read at start.
    truncate -s 48M "${instDir}/metadata.yaml"
    incus start secreg-g04fs > /dev/null 2>&1 || true
    if ! grep -F "instance=secreg-g04fs" "${INCUS_DIR}/incus.log" | grep -qF "is too large"; then
        echo "FAIL: the daemon read a 48MiB metadata.yaml whole on instance start" >&2
        grep -F "instance=secreg-g04fs" "${INCUS_DIR}/incus.log" | tail -n3 | cut -c1-300 >&2 || true
        rc=1
    fi

    incus delete -f secreg-g04fs

    return "${rc}"
}

# Covers "incusd/instance/lxc: Only stop the DHCP helper of the instance"
test_security_regression_dhcp_pid_file() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName instDir victim rc

    rc=0
    poolName=$(incus profile device get default root pool)

    if [ "$(incus storage show "${poolName}" | awk '/^driver:/ {print $2}')" != "dir" ]; then
        echo "==> SKIP: needs the instance volume to be reachable while stopped (dir)"
        export TEST_UNMET_REQUIREMENT="dir storage backend needed"
        return
    fi

    # Stands in for another instance's DHCP helper.
    bash -c 'exec -a "[incus dhcp] secreg-g04-victim" sleep 120' &
    victim=$!
    sleep 1

    # The PID file as an image or backup would supply it.
    incus init testimage secreg-g04dhcp
    instDir="${INCUS_DIR}/storage-pools/${poolName}/containers/secreg-g04dhcp"
    mkdir -p "${instDir}/network"
    echo "${victim}" > "${instDir}/network/dhcp.pid"

    incus start secreg-g04dhcp
    incus stop -f secreg-g04dhcp
    sleep 1

    if ! kill -0 "${victim}" 2>/dev/null; then
        echo "FAIL: stopping an instance killed the process named by its planted dhcp.pid" >&2
        rc=1
    fi

    kill "${victim}" 2>/dev/null || true
    wait "${victim}" 2>/dev/null || true
    incus delete -f secreg-g04dhcp

    return "${rc}"
}

# Covers "shared/validate: Check security tag duplicates with a map"
test_security_regression_security_tags() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work start elapsed out rc

    rc=0
    work="${TEST_DIR}/secreg-g04tags"
    rm -rf "${work}"
    mkdir -p "${work}"

    incus init testimage secreg-g04tags

    # Duplicates are still refused.
    out="$(incus config set secreg-g04tags security.tags "a,b,a" 2>&1)" || true
    if ! printf '%s\n' "${out}" | grep -q "Duplicate security tag"; then
        echo "FAIL: a duplicate security tag was accepted" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # 90k unique tags, well within the request size limit.
    python3 -c '
import json
digits = "0123456789abcdefghijklmnopqrstuvwxyz"
tags = ",".join(digits[i // 46656 % 36] + digits[i // 1296 % 36] + digits[i // 36 % 36] + digits[i % 36] for i in range(90000))
print(json.dumps({"config": {"security.tags": tags}}))
' > "${work}/body.json"

    start="$(date +%s)"
    out="$(curl -s --max-time 300 --unix-socket "${INCUS_DIR}/unix.socket" -X PATCH -H "Content-Type: application/json" --data-binary "@${work}/body.json" "http://incus/1.0/instances/secreg-g04tags" | head -c 300)"
    elapsed=$(($(date +%s) - start))
    echo "security.tags update took ${elapsed}s: ${out}"

    if ! printf '%s\n' "${out}" | grep -q '"status_code":200'; then
        echo "FAIL: the security.tags update didn't go through, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif [ "${elapsed}" -gt 8 ]; then
        echo "FAIL: validating 90k security tags took ${elapsed}s (quadratic duplicate check)" >&2
        rc=1
    fi

    incus delete -f secreg-g04tags
    rm -rf "${work}"

    return "${rc}"
}

# Covers "incusd/events: Keep server-wide events to privileged viewers"
test_security_regression_server_events() {
    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local conf bin mon i rc

    rc=0
    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"

    incus project create secreg-g04ev -c features.images=false -c features.profiles=false
    secreg_trust_restricted secreg-g04ev secreg-g04ev

    # Client configuration for the restricted certificate.
    conf="${TEST_DIR}/secreg-g04ev"
    rm -rf "${conf}"
    mkdir -p "${conf}"
    cp "${INCUS_CONF}/secreg-g04ev.crt" "${conf}/client.crt"
    cp "${INCUS_CONF}/secreg-g04ev.key" "${conf}/client.key"
    INCUS_CONF="${conf}" "${bin}" remote add secreg "https://${INCUS_ADDR}" --accept-certificate

    INCUS_CONF="${conf}" "${bin}" monitor secreg: --project secreg-g04ev --type operation --format json > "${conf}/events" 2>&1 &
    mon=$!
    sleep 2

    # A server-wide operation, then one from the listener's own project.
    incus project create secreg-g04evx
    incus project rename secreg-g04evx secreg-g04evy
    incus init --empty secreg-g04evc --project secreg-g04ev

    i=0
    while ! grep -q "secreg-g04evc" "${conf}/events" && [ "${i}" -lt 50 ]; do
        sleep 0.2
        i=$((i + 1))
    done

    kill "${mon}" 2>/dev/null || true
    wait "${mon}" 2>/dev/null || true

    if ! grep -q "secreg-g04evc" "${conf}/events"; then
        echo "FAIL: the restricted listener didn't get its own project's event, test inconclusive" >&2
        cat "${conf}/events" >&2
        rc=1
    elif grep -q "Renaming project" "${conf}/events"; then
        echo "FAIL: a project restricted event listener received a server-wide event" >&2
        rc=1
    fi

    incus delete -f secreg-g04evc --project secreg-g04ev
    incus project delete secreg-g04evy
    incus config trust remove "$(cert_fingerprint "${INCUS_CONF}/secreg-g04ev.crt")"
    rm -f "${INCUS_CONF}/secreg-g04ev.crt" "${INCUS_CONF}/secreg-g04ev.key"
    incus project delete secreg-g04ev
    rm -rf "${conf}"

    return "${rc}"
}

# Covers "incusd/instance/lxc: Bound the wait for forkfile to stop"
test_security_regression_sftp_idle_snapshot() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local holder rc bin

    rc=0
    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"

    incus launch testimage secreg-g04sftp

    # An SFTP client that connects and then stays idle.
    python3 -c '
import socket, sys, time
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect(sys.argv[1])
s.sendall(b"GET /1.0/instances/secreg-g04sftp/sftp HTTP/1.1\r\nHost: incus\r\nUpgrade: sftp\r\nConnection: Upgrade\r\n\r\n")
sys.stdout.write(s.recv(4096).decode(errors="replace").split("\r\n")[0] + "\n")
sys.stdout.flush()
time.sleep(150)
' "${INCUS_DIR}/unix.socket" > "${TEST_DIR}/secreg-g04sftp.out" &
    holder=$!
    sleep 3

    if ! grep -q " 101 " "${TEST_DIR}/secreg-g04sftp.out"; then
        echo "FAIL: couldn't open the SFTP connection, test inconclusive" >&2
        cat "${TEST_DIR}/secreg-g04sftp.out" >&2
        rc=1
    elif ! timeout 100 "${bin}" --force-local snapshot create secreg-g04sftp snap0; then
        echo "FAIL: an idle SFTP client kept the instance from being snapshotted" >&2
        rc=1
    fi

    kill "${holder}" 2>/dev/null || true
    wait "${holder}" 2>/dev/null || true
    rm -f "${TEST_DIR}/secreg-g04sftp.out"

    # Let a snapshot that was held back finish.
    sleep 3
    incus delete -f secreg-g04sftp

    return "${rc}"
}

# Covers "shared/osarch: Bound the OS release file reads"
test_security_regression_os_release_size() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName instDir rc bin out f

    rc=0
    poolName=$(incus profile device get default root pool)
    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"

    if [ "$(incus storage show "${poolName}" | awk '/^driver:/ {print $2}')" != "dir" ]; then
        echo "==> SKIP: needs the instance volume to be reachable while stopped (dir)"
        export TEST_UNMET_REQUIREMENT="dir storage backend needed"
        return
    fi

    incus init testimage secreg-g04osr
    instDir="${INCUS_DIR}/storage-pools/${poolName}/containers/secreg-g04osr"

    # Sparse release files far larger than the host's memory, forkfile sees them as its own.
    for f in etc/os-release usr/lib/os-release; do
        mkdir -p "${instDir}/rootfs/$(dirname "${f}")"
        rm -f "${instDir}/rootfs/${f}"
        truncate -s 1T "${instDir}/rootfs/${f}"
    done

    echo "secreg-g04osr" > "${TEST_DIR}/secreg-g04osr"
    timeout 60 "${bin}" --force-local file push "${TEST_DIR}/secreg-g04osr" secreg-g04osr/root/secreg-g04osr > /dev/null 2>&1 || true
    out="$(timeout 60 "${bin}" --force-local file pull secreg-g04osr/root/secreg-g04osr - 2>&1)" || true
    rm -f "${TEST_DIR}/secreg-g04osr"
    if [ "${out}" != "secreg-g04osr" ]; then
        echo "FAIL: the file helper read the instance's oversized os-release file" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    incus delete -f secreg-g04osr

    return "${rc}"
}

# Covers "incusd/instancewriter: Bound the hard link map"
test_security_regression_hardlink_map() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName instDir work rc links total

    rc=0
    poolName=$(incus profile device get default root pool)
    total=24000

    if [ "$(incus storage show "${poolName}" | awk '/^driver:/ {print $2}')" != "dir" ]; then
        echo "==> SKIP: needs the instance volume to be reachable while stopped (dir)"
        export TEST_UNMET_REQUIREMENT="dir storage backend needed"
        return
    fi

    work="${TEST_DIR}/secreg-g04hl"
    rm -rf "${work}"
    mkdir -p "${work}"

    incus init testimage secreg-g04hl
    instDir="${INCUS_DIR}/storage-pools/${poolName}/containers/secreg-g04hl"

    # Hard linked files under a ~3000 character path, their names add up to over 64MiB.
    python3 -c '
import os, sys
root, total = sys.argv[1], int(sys.argv[2])
st = os.stat(root)
d = root
for i in range(12):
    d = os.path.join(d, "%02d" % i + "d" * 248)
    os.mkdir(d)
    os.chown(d, st.st_uid, st.st_gid)
for i in range(total):
    f = os.path.join(d, "f%05d" % i)
    open(f, "w").close()
    os.chown(f, st.st_uid, st.st_gid)
    os.link(f, os.path.join(d, "l%05d" % i))
' "${instDir}/rootfs" "${total}"

    incus export secreg-g04hl "${work}/export.tar.gz" --instance-only
    links="$(tar -tvzf "${work}/export.tar.gz" | grep -c '^h')" || true
    echo "hard link entries in the export: ${links}"

    if [ "${links}" -ge "${total}" ]; then
        echo "FAIL: the export tracked every hard link without a memory bound (${links} link entries)" >&2
        rc=1
    elif [ "${links}" -lt 10000 ]; then
        echo "FAIL: hard links weren't preserved in the export (${links} link entries)" >&2
        rc=1
    fi

    incus delete -f secreg-g04hl
    rm -rf "${work}"

    return "${rc}"
}

# Covers "incusd: Fail a volume migration on an unexpected control message"
test_security_regression_volume_migration_control() {
    # shellcheck disable=SC2039,3043
    local pool out opID control fs rc status holder i

    rc=0
    pool="$(incus profile device get default root pool)"

    # A push-mode receive, with the suite acting as the source.
    out="$(secreg_incus query -X POST --data '{"name":"secreg-g04mig","type":"custom","content_type":"filesystem","source":{"type":"migration","mode":"push"}}' "/1.0/storage-pools/${pool}/volumes/custom")"
    opID="$(printf '%s\n' "${out}" | jq -r '.id')"
    control="$(printf '%s\n' "${out}" | jq -r '.metadata.control')"
    fs="$(printf '%s\n' "${out}" | jq -r '.metadata.fs')"

    # Offer an rsync transfer, then send control messages that aren't failures.
    python3 -c '
import base64, os, socket, struct, sys, time

def connect(path, url):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.connect(path)
    key = base64.b64encode(os.urandom(16)).decode()
    s.sendall(("GET %s HTTP/1.1\r\nHost: incus\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n" % (url, key)).encode())
    buf = b""
    while b"\r\n\r\n" not in buf:
        data = s.recv(1)
        if not data:
            raise Exception("Connection closed during handshake")
        buf += data
    if b" 101 " not in buf.split(b"\r\n")[0]:
        raise Exception("Upgrade refused: %r" % buf)
    return s

def send(s, payload):
    mask = os.urandom(4)
    body = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    s.sendall(struct.pack("!BB", 0x82, 0x80 | len(payload)) + mask + body)

sock, op, control, fs = sys.argv[1:5]
url = "/1.0/operations/%s/websocket?secret=" % op
c = connect(sock, url + control)
f = connect(sock, url + fs)

# MigrationHeader{fs: RSYNC, rsyncFeatures: {xattrs, delete, compress, bidirectional}}
send(c, bytes([0x08, 0x00, 0x42, 0x08, 0x08, 0x01, 0x10, 0x01, 0x18, 0x01, 0x20, 0x01]))
time.sleep(2)

# MigrationControl{success: true}
try:
    for i in range(20):
        send(c, bytes([0x08, 0x01]))
        time.sleep(0.2)
except Exception:
    pass

time.sleep(2)
open(sys.argv[5], "w").close()
time.sleep(10)
' "${INCUS_DIR}/unix.socket" "${opID}" "${control}" "${fs}" "${TEST_DIR}/secreg-g04mig.ready" &
    holder=$!

    i=0
    while [ ! -e "${TEST_DIR}/secreg-g04mig.ready" ] && [ "${i}" -lt 150 ] && kill -0 "${holder}" 2>/dev/null; do
        sleep 0.1
        i=$((i + 1))
    done

    # The source's connections are still open at this point.
    status="$(curl -s --unix-socket "${INCUS_DIR}/unix.socket" "incus/1.0/operations/${opID}" | jq -r '.metadata.status + ": " + .metadata.err')"

    kill "${holder}" 2>/dev/null || true
    wait "${holder}" 2>/dev/null || true
    rm -f "${TEST_DIR}/secreg-g04mig.ready"

    if ! printf '%s\n' "${status}" | grep -qF "Unexpected message from migration source"; then
        echo "FAIL: the volume migration sink kept going after unexpected control messages" >&2
        printf '  got: %s\n' "${status}" >&2
        rc=1
    fi

    curl -s --unix-socket "${INCUS_DIR}/unix.socket" "incus/1.0/operations/${opID}/wait?timeout=20" > /dev/null || true
    incus storage volume delete "${pool}" secreg-g04mig 2>/dev/null || true

    return "${rc}"
}

# Covers "client: Bound the messages read on ping-only websockets"
test_security_regression_client_event_size() {
    # shellcheck disable=SC2039,3043
    local port work crt key ready conf bin server mon i out size rc

    rc=0
    port="$(local_tcp_port)"
    work="${TEST_DIR}/secreg-g04evs"
    rm -rf "${work}"
    mkdir -p "${work}/conf"
    crt="${work}/server.crt"
    key="${work}/server.key"
    ready="${work}/ready"
    conf="${work}/conf"

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${key}" -out "${crt}" -days 1 -subj "/CN=secreg-g04" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1

    # A server sending a small event, then a 24MiB one, on its events websocket.
    python3 - "${port}" "${crt}" "${key}" "${ready}" <<'EOF' &
import base64, hashlib, http.server, json, ssl, struct, sys, time
port, crt, key, ready = sys.argv[1:5]

def event(msg):
    return json.dumps({"type": "logging", "timestamp": "2026-01-01T00:00:00Z",
                       "metadata": {"message": msg, "level": "info", "context": {}}}).encode()

def frame(payload):
    return struct.pack("!BBQ", 0x81, 127, len(payload)) + payload

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        p = self.path.split("?")[0]
        if p == "/1.0/events":
            accept = base64.b64encode(hashlib.sha1((self.headers["Sec-WebSocket-Key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
            self.wfile.write(("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n" % accept).encode())
            self.close_connection = True
            try:
                self.wfile.write(frame(event("secreg-small")))
                self.wfile.flush()
                time.sleep(1)
                self.wfile.write(frame(event("A" * (24 * 1024 * 1024))))
                self.wfile.flush()
                time.sleep(5)
            except Exception:
                pass
            return

        if p == "/1.0":
            meta = {"api_status": "stable", "api_version": "1.0", "auth": "trusted",
                    "public": False, "auth_methods": ["tls"], "environment": {}}
            data = json.dumps({"type": "sync", "status": "Success", "status_code": 200, "metadata": meta}).encode()
            code = 200
        else:
            data = b'{"type":"error","error":"not found","error_code":404}'
            code = 404

        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

httpd = http.server.ThreadingHTTPServer(("127.0.0.1", int(port)), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(crt, key)
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(ready, "w").close()
httpd.serve_forever()
EOF
    server=$!

    i=0
    while [ ! -e "${ready}" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"

    out="$(INCUS_CONF="${conf}" "${bin}" remote add secreg-g04 "https://127.0.0.1:${port}" --accept-certificate 2>&1)" || {
        echo "FAIL: could not add the fake remote, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        kill "${server}" 2>/dev/null || true
        wait "${server}" 2>/dev/null || true
        rm -rf "${work}"
        return 1
    }

    INCUS_CONF="${conf}" timeout 20 "${bin}" monitor secreg-g04: --type logging --format json > "${work}/events" 2>&1 &
    mon=$!
    wait "${mon}" 2>/dev/null || true

    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true

    size="$(wc -c < "${work}/events")"
    if ! grep -q "secreg-small" "${work}/events"; then
        echo "FAIL: the client didn't receive the small event, test inconclusive" >&2
        head -c 300 "${work}/events" >&2
        rc=1
    elif [ "${size}" -gt 16777216 ]; then
        echo "FAIL: the client read a 24MiB event message from the server (${size} bytes printed)" >&2
        rc=1
    fi

    rm -rf "${work}"

    return "${rc}"
}

# Covers "incusd/instance/qemu: Bound the QMP log"
test_security_regression_bitmap_names() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to run virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to run virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work pool out rc path long

    rc=0
    pool="$(incus profile device get default root pool)"
    work="$(mktemp -d -p "${TEST_DIR}" XXX)"

    printf 'architecture: %s\ncreation_date: 1700000000\nproperties:\n  description: secreg-g04bm\n  os: secreg\n' "$(uname -m)" > "${work}/metadata.yaml"
    tar cf "${work}/meta.tar" -C "${work}" metadata.yaml
    qemu-img create -f qcow2 "${work}/rootfs.img" 64M >/dev/null 2>&1

    incus image import "${work}/meta.tar" "${work}/rootfs.img" --alias secreg-g04bm < /dev/null
    incus init secreg-g04bm secreg-g04bmvm --vm < /dev/null
    incus storage volume create "${pool}" secreg-g04bmvol --type=block size=16MiB
    incus storage volume attach "${pool}" secreg-g04bmvol secreg-g04bmvm
    incus start secreg-g04bmvm < /dev/null

    # Bitmap names end up in QMP commands and in the QMP log.
    long="$(head -c 102400 /dev/zero | tr '\0' a)"
    printf '{"name":"%s"}' "${long}" > "${work}/long.json"

    for path in "/1.0/instances/secreg-g04bmvm/bitmaps" "/1.0/storage-pools/${pool}/volumes/custom/secreg-g04bmvol/bitmaps"; do
        out="$(curl -s --unix-socket "${INCUS_DIR}/unix.socket" -X POST -H "Content-Type: application/json" --data '{"name":"a/b"}' "incus${path}" | head -c 300)"
        if ! printf '%s\n' "${out}" | grep -q "Invalid bitmap name"; then
            echo "FAIL: POST ${path} accepted an invalid bitmap name" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi

        out="$(curl -s --unix-socket "${INCUS_DIR}/unix.socket" -X POST -H "Content-Type: application/json" --data-binary "@${work}/long.json" "incus${path}" | head -c 300)"
        if ! printf '%s\n' "${out}" | grep -q "Invalid bitmap name"; then
            echo "FAIL: POST ${path} accepted a 100KiB bitmap name" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    done

    incus stop -f secreg-g04bmvm 2>/dev/null || true
    incus delete -f secreg-g04bmvm 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-g04bmvol 2>/dev/null || true
    incus image delete secreg-g04bm 2>/dev/null || true
    rm -rf "${work}"

    return "${rc}"
}

# secreg_restart TIMEOUT
# Starts the stopped daemon again and reports whether it became ready within TIMEOUT seconds.
secreg_restart() {
    respawn_incus "${INCUS_DIR}" false
    incus admin waitready --timeout="${1}"
}

# secreg_recover
# Brings back a daemon that failed to start or stopped answering.
secreg_recover() {
    # shellcheck disable=SC2039,3043
    local pid i

    pid="$(cat "${INCUS_DIR}/incus.pid")"
    kill -TERM "${pid}" 2>/dev/null || true

    i=0
    while kill -0 "${pid}" 2>/dev/null && [ "${i}" -lt 20 ]; do
        sleep 1
        i=$((i + 1))
    done

    kill -9 "${pid}" 2>/dev/null || true
    sleep 1
    respawn_incus "${INCUS_DIR}" true
}

# Covers "incusd: Start without a device monitor when none can be created"
test_security_regression_fsmonitor_limits() {
    # shellcheck disable=SC2039,3043
    local hog ready rc i

    rc=0
    ready="${TEST_DIR}/secreg-g04fsm.ready"
    rm -f "${ready}"

    shutdown_incus "${INCUS_DIR}"

    # Use up root's fanotify groups and inotify instances, as containers can.
    python3 -c '
import ctypes, sys, time
libc = ctypes.CDLL(None, use_errno=True)
n = 0
while libc.fanotify_init(0, 0) >= 0:
    n += 1
m = 0
while libc.inotify_init() >= 0:
    m += 1
open(sys.argv[1], "w").write("%d %d\n" % (n, m))
time.sleep(120)
' "${ready}" &
    hog=$!

    i=0
    while [ ! -e "${ready}" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    echo "fanotify groups and inotify instances taken: $(cat "${ready}")"

    if ! secreg_restart 40; then
        echo "FAIL: the daemon didn't start with the fanotify and inotify limits exhausted" >&2
        rc=1
    elif ! grep -q "device hotplug is unavailable" "${INCUS_DIR}/incus.log"; then
        echo "FAIL: the daemon got a device monitor despite the exhausted limits, test inconclusive" >&2
        rc=1
    fi

    kill "${hog}" 2>/dev/null || true
    wait "${hog}" 2>/dev/null || true
    rm -f "${ready}"

    # Back to a daemon with a working device monitor.
    if [ "${rc}" = 0 ]; then
        shutdown_incus "${INCUS_DIR}"
        respawn_incus "${INCUS_DIR}" true
    else
        secreg_recover
    fi

    return "${rc}"
}

# Covers "incusd/endpoints: Let the kernel pick the vsock port"
test_security_regression_vsock_ports() {
    if [ ! -e /dev/vsock ] || [ ! -e /dev/vhost-vsock ]; then
        echo "==> SKIP: vsock support needed"
        export TEST_UNMET_REQUIREMENT="vsock support needed"
        return
    fi

    # shellcheck disable=SC2039,3043
    local hog ready rc i

    rc=0
    ready="${TEST_DIR}/secreg-g04vsock.ready"
    rm -f "${ready}"

    shutdown_incus "${INCUS_DIR}"

    # Take every port the daemon used to draw from, as a guest or container can.
    python3 -c '
import resource, socket, sys, time
resource.setrlimit(resource.RLIMIT_NOFILE, (100000, 100000))
socks = []
for port in range(1024, 65536):
    s = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
    try:
        s.bind((2, port))
        socks.append(s)
    except OSError:
        s.close()
open(sys.argv[1], "w").write("%d\n" % len(socks))
time.sleep(120)
' "${ready}" &
    hog=$!

    i=0
    while [ ! -e "${ready}" ] && [ "${i}" -lt 600 ] && kill -0 "${hog}" 2>/dev/null; do
        sleep 0.1
        i=$((i + 1))
    done

    echo "vsock ports taken: $(cat "${ready}" 2>/dev/null || true)"

    if [ "$(cat "${ready}" 2>/dev/null || echo 0)" -lt 64000 ]; then
        echo "FAIL: couldn't take the vsock ports, test inconclusive" >&2
        rc=1
        respawn_incus "${INCUS_DIR}" true
    elif ! secreg_restart 40; then
        echo "FAIL: the daemon didn't start with vsock ports 1024-65535 taken" >&2
        rc=1
    fi

    kill "${hog}" 2>/dev/null || true
    wait "${hog}" 2>/dev/null || true
    rm -f "${ready}"

    if ! timeout 10 "$(unset -f incus; command -v incus)" --force-local info > /dev/null 2>&1; then
        secreg_recover
    fi

    return "${rc}"
}

# Covers "incusd/endpoints: Keep accepting on the local socket after a failed accept"
test_security_regression_accept_emfile() {
    # shellcheck disable=SC2039,3043
    local pid nfd limits rc bin

    rc=0
    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"
    pid="$(cat "${INCUS_DIR}/incus.pid")"
    limits="$(prlimit --pid "${pid}" --nofile --noheadings --output SOFT,HARD | awk '{print $1":"$2}')"
    nfd="$(find "/proc/${pid}/fd" -mindepth 1 | wc -l)"

    # Leave the daemon a few descriptors, then connect more clients than that.
    prlimit --pid "${pid}" --nofile="$((nfd + 6)):${limits#*:}"

    python3 -c '
import socket, sys, time
socks = []
for i in range(64):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(2)
    try:
        s.connect(sys.argv[1])
        socks.append(s)
    except OSError:
        s.close()
time.sleep(2)
for s in socks:
    s.close()
' "${INCUS_DIR}/unix.socket" || true

    prlimit --pid "${pid}" --nofile="${limits}"
    sleep 3

    if ! timeout 10 "${bin}" --force-local info > /dev/null 2>&1; then
        echo "FAIL: the local socket stayed dead after the daemon ran out of file descriptors" >&2
        rc=1
        secreg_recover
    fi

    return "${rc}"
}

# Covers "incusd: Don't make instance hooks wait for autostart to finish"
test_security_regression_autostart_hooks() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local poolName instDir rc start elapsed bin state

    rc=0
    poolName=$(incus profile device get default root pool)
    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"

    if [ "$(incus storage show "${poolName}" | awk '/^driver:/ {print $2}')" != "dir" ]; then
        echo "==> SKIP: needs the instance volume to be reachable while stopped (dir)"
        export TEST_UNMET_REQUIREMENT="dir storage backend needed"
        return
    fi

    # One instance that fails right after starting, started ahead of a healthy one.
    incus init testimage secreg-g04asbad -c boot.autostart=true -c boot.autostart.priority=10
    incus init testimage secreg-g04asgood -c boot.autostart=true -c boot.autostart.priority=5
    instDir="${INCUS_DIR}/storage-pools/${poolName}/containers/secreg-g04asbad"
    mv "${instDir}/rootfs/sbin/init" "${instDir}/rootfs/sbin/init.orig"

    shutdown_incus "${INCUS_DIR}"

    start="$(date +%s)"
    if ! secreg_restart 60; then
        echo "FAIL: an instance failing its autostart kept the daemon from becoming ready" >&2
        rc=1
    else
        elapsed=$(($(date +%s) - start))
        state="$(timeout 10 "${bin}" --force-local list secreg-g04asgood --format csv --columns s 2>/dev/null || true)"
        echo "daemon ready after ${elapsed}s, healthy instance is ${state}"

        if [ "${state}" != "RUNNING" ]; then
            echo "FAIL: an instance failing its autostart kept another one from starting" >&2
            rc=1
        elif [ "${elapsed}" -gt 25 ]; then
            echo "FAIL: an instance failing its autostart held the daemon startup for ${elapsed}s" >&2
            rc=1
        fi
    fi

    mv "${instDir}/rootfs/sbin/init.orig" "${instDir}/rootfs/sbin/init" 2>/dev/null || true

    # A daemon still held up by its hooks can't be trusted to delete the instances.
    if [ "${rc}" != 0 ]; then
        secreg_recover
    fi

    incus delete -f secreg-g04asbad secreg-g04asgood

    return "${rc}"
}

# Covers "incusd: Check trust token expiry for remote operations"
test_security_regression_cluster_token_expiry() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR INCUS_ONE_DIR INCUS_TWO_DIR ns1 ns2 prefix bridge cert token fresh expired

    setup_clustering_bridge
    prefix="sg4t$$"
    bridge="${prefix}"

    setup_clustering_netns 1
    INCUS_ONE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_ONE_DIR}"
    ns1="${prefix}1"
    spawn_incus_and_bootstrap_cluster "${ns1}" "${bridge}" "${INCUS_ONE_DIR}"

    cert="$(sed ':a;N;$!ba;s/\n/\n\n/g' "${INCUS_ONE_DIR}/cluster.crt")"

    setup_clustering_netns 2
    INCUS_TWO_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_TWO_DIR}"
    ns2="${prefix}2"
    spawn_incus_and_join_cluster "${ns2}" "${bridge}" "${cert}" 2 1 "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"

    INCUS_DIR="${INCUS_ONE_DIR}" incus config set core.remote_token_expiry 5S

    gen_cert_and_key "${TEST_DIR}/secreg-g04tok.key" "${TEST_DIR}/secreg-g04tok.crt" "secreg-g04tok.local"
    cert="$(sed ':a;N;$!ba;s/\n/\\n/g' "${TEST_DIR}/secreg-g04tok.crt")"

    # A token issued on one member and used in time on the other.
    token="$(INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add secreg-g04fresh | tail -n1)"
    fresh="$(curl -k -s -X POST -d "{\"trust_token\":\"${token}\",\"certificate\":\"${cert}\"}" "https://100.64.1.102:8443/1.0/certificates" || true)"
    INCUS_DIR="${INCUS_ONE_DIR}" incus config trust remove "$(cert_fingerprint "${TEST_DIR}/secreg-g04tok.crt")" || true

    # The same with an expired token.
    token="$(INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add secreg-g04expired | tail -n1)"
    sleep 7
    expired="$(curl -k -s -X POST -d "{\"trust_token\":\"${token}\",\"certificate\":\"${cert}\"}" "https://100.64.1.102:8443/1.0/certificates" || true)"

    secreg_cluster_down
    rm -f "${TEST_DIR}/secreg-g04tok.key" "${TEST_DIR}/secreg-g04tok.crt"

    if ! printf '%s\n' "${fresh}" | grep -q '"status_code":200'; then
        echo "FAIL: a valid trust token wasn't accepted on another member, test inconclusive" >&2
        printf '  got: %s\n' "${fresh}" >&2
        return 1
    fi

    if ! printf '%s\n' "${expired}" | grep -q 'Token has expired'; then
        echo "FAIL: an expired trust token was accepted by a member that didn't issue it" >&2
        printf '  got: %s\n' "${expired}" >&2
        return 1
    fi
}

# Covers "incusd/cluster: Give joined members the cluster CA symlink"
test_security_regression_cluster_pki_crl() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR INCUS_ONE_DIR INCUS_TWO_DIR ns1 ns2 prefix bridge cert pki name good1 good2 revoked1 revoked2 link

    # A CA with a valid and a revoked client certificate.
    pki="${TEST_DIR}/secreg-g04pki"
    rm -rf "${pki}"
    mkdir -p "${pki}"
    (
        set -e
        cd "${pki}"
        openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -keyout ca.key -out ca.crt -days 2 -subj "/CN=secreg-g04-ca" >/dev/null 2>&1
        for name in good revoked; do
            openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -keyout "${name}.key" -out "${name}.csr" -subj "/CN=secreg-g04-${name}" >/dev/null 2>&1
            printf 'extendedKeyUsage=clientAuth\n' > ext.cnf
            openssl x509 -req -in "${name}.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -out "${name}.crt" -days 2 -sha384 -extfile ext.cnf >/dev/null 2>&1
        done

        # In PKI mode the members' own certificate has to come from the CA too.
        printf 'extendedKeyUsage=serverAuth,clientAuth\nsubjectAltName=DNS:secreg-g04-server,IP:100.64.1.101,IP:100.64.1.102,IP:127.0.0.1\n' > ext.cnf
        for name in server1 server2; do
            openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -keyout "${name}.key" -out "${name}.csr" -subj "/CN=secreg-g04-server" >/dev/null 2>&1
            openssl x509 -req -in "${name}.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -out "${name}.crt" -days 2 -sha384 -extfile ext.cnf >/dev/null 2>&1
        done

        touch index.txt
        echo 01 > crlnumber
        printf '[ca]\ndefault_ca=ca_default\n[ca_default]\ndatabase=index.txt\ncrlnumber=crlnumber\ndefault_md=sha384\ndefault_crl_days=2\n' > ca.cnf
        openssl ca -config ca.cnf -keyfile ca.key -cert ca.crt -revoke revoked.crt >/dev/null 2>&1
        openssl ca -config ca.cnf -keyfile ca.key -cert ca.crt -gencrl -out crl.pem >/dev/null 2>&1
    )

    setup_clustering_bridge
    prefix="sg4p$$"
    bridge="${prefix}"

    # Both members get the CA and its CRL before their first start.
    setup_clustering_netns 1
    INCUS_ONE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_ONE_DIR}"
    cp "${pki}/ca.crt" "${INCUS_ONE_DIR}/server.ca"
    cp "${pki}/crl.pem" "${INCUS_ONE_DIR}/ca.crl"
    cp "${pki}/server1.crt" "${INCUS_ONE_DIR}/server.crt"
    cp "${pki}/server1.key" "${INCUS_ONE_DIR}/server.key"
    ns1="${prefix}1"
    spawn_incus_and_bootstrap_cluster "${ns1}" "${bridge}" "${INCUS_ONE_DIR}"

    cert="$(sed ':a;N;$!ba;s/\n/\n\n/g' "${INCUS_ONE_DIR}/cluster.crt")"

    setup_clustering_netns 2
    INCUS_TWO_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_TWO_DIR}"
    cp "${pki}/ca.crt" "${INCUS_TWO_DIR}/server.ca"
    cp "${pki}/crl.pem" "${INCUS_TWO_DIR}/ca.crl"
    cp "${pki}/server2.crt" "${INCUS_TWO_DIR}/server.crt"
    cp "${pki}/server2.key" "${INCUS_TWO_DIR}/server.key"
    ns2="${prefix}2"
    spawn_incus_and_join_cluster "${ns2}" "${bridge}" "${cert}" 2 1 "${INCUS_TWO_DIR}" "${INCUS_ONE_DIR}"

    # Both certificates are in the trust store, only the CRL tells them apart.
    INCUS_DIR="${INCUS_ONE_DIR}" incus config set core.trust_ca_certificates true
    INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add-certificate "${pki}/good.crt"
    INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add-certificate "${pki}/revoked.crt" || true
    sleep 2

    good1="$(curl -k -s --cert "${pki}/good.crt" --key "${pki}/good.key" "https://100.64.1.101:8443/1.0" | jq -r '.metadata.auth')"
    good2="$(curl -k -s --cert "${pki}/good.crt" --key "${pki}/good.key" "https://100.64.1.102:8443/1.0" | jq -r '.metadata.auth')"
    revoked1="$(curl -k -s --cert "${pki}/revoked.crt" --key "${pki}/revoked.key" "https://100.64.1.101:8443/1.0" | jq -r '.metadata.auth')"
    revoked2="$(curl -k -s --cert "${pki}/revoked.crt" --key "${pki}/revoked.key" "https://100.64.1.102:8443/1.0" | jq -r '.metadata.auth')"
    link="missing"
    if [ -e "${INCUS_TWO_DIR}/cluster.ca" ]; then
        link="present"
    fi

    echo "auth: good=${good1}/${good2} revoked=${revoked1}/${revoked2} cluster.ca on the joined member: ${link}"

    secreg_cluster_down
    rm -rf "${pki}"

    if [ "${good1}" != "trusted" ] || [ "${good2}" != "trusted" ] || [ "${revoked1}" != "untrusted" ]; then
        echo "FAIL: the PKI setup doesn't behave as expected on the bootstrap member, test inconclusive" >&2
        printf '  got: good=%s/%s revoked=%s/%s\n' "${good1}" "${good2}" "${revoked1}" "${revoked2}" >&2
        return 1
    fi

    if [ "${revoked2}" != "untrusted" ] || [ "${link}" != "present" ]; then
        echo "FAIL: a joined cluster member accepted a client certificate revoked by the CA" >&2
        printf '  got: auth=%s cluster.ca=%s\n' "${revoked2}" "${link}" >&2
        return 1
    fi
}

# secreg_ws_events NAME OUTFILE [QUERY]
# Opens an event stream with the NAME certificate, the caller backgrounds it.
# exec makes the caller's $! the curl process itself.
secreg_ws_events() {
    exec curl -k -s -N -i --http1.1 --max-time 60 --cert "${INCUS_CONF}/${1}.crt" --key "${INCUS_CONF}/${1}.key" \
        -H "Connection: Upgrade" -H "Upgrade: websocket" -H "Sec-WebSocket-Version: 13" \
        -H "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==" \
        "https://${INCUS_ADDR}/1.0/events${3:-}" > "${2}" 2>&1
}

# secreg_wait_exit PID SECONDS
# Succeeds if PID exits within SECONDS.
secreg_wait_exit() {
    # shellcheck disable=SC2039,3043
    local i

    i=0
    while [ "${i}" -lt "$((${2} * 5))" ]; do
        kill -0 "${1}" 2>/dev/null || return 0
        sleep 0.2
        i=$((i + 1))
    done

    return 1
}

# Covers "incusd: Close the connections of a certificate that lost trust"
test_security_regression_events_lost_trust() {
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local fp pid rc out bin

    rc=0
    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"
    out="${TEST_DIR}/secreg-g05-events.out"
    incus project create secreg-g05eva
    incus project create secreg-g05evb
    secreg_trust_restricted secreg-g05ev secreg-g05eva,secreg-g05evb
    fp="$(cert_fingerprint "${INCUS_CONF}/secreg-g05ev.crt")"

    # An event stream opened before the certificate's projects change.
    secreg_ws_events secreg-g05ev "${out}" "?project=secreg-g05evb" &
    pid=$!
    sleep 2

    if ! kill -0 "${pid}" 2>/dev/null || ! grep -q "101 Switching Protocols" "${out}"; then
        echo "FAIL: the event stream of a trusted certificate didn't stay open, test inconclusive" >&2
        cat "${out}" >&2 || true
        rc=1
    fi

    if [ "${rc}" = 0 ]; then
        # Bounded, a daemon that locks up while closing the stream would hang the whole run.
        if ! "${bin}" --force-local config trust show "${fp}" | sed -e '/^ *- secreg-g05evb$/d' | timeout 30 "${bin}" --force-local config trust edit "${fp}"; then
            echo "FAIL: the daemon didn't complete a certificate update while an event stream of that certificate was open" >&2
            kill "${pid}" 2>/dev/null || true
            return 1
        fi

        if ! secreg_wait_exit "${pid}" 10; then
            echo "FAIL: an event stream stayed open after its certificate lost the project it listens on" >&2
            rc=1
        fi
    fi

    kill "${pid}" 2>/dev/null || true
    wait "${pid}" 2>/dev/null || true

    # An event stream opened before the certificate is removed.
    if [ "${rc}" = 0 ]; then
        secreg_ws_events secreg-g05ev "${out}" "?project=secreg-g05eva" &
        pid=$!
        sleep 2

        if ! kill -0 "${pid}" 2>/dev/null || ! grep -q "101 Switching Protocols" "${out}"; then
            echo "FAIL: the second event stream didn't stay open, test inconclusive" >&2
            cat "${out}" >&2 || true
            rc=1
        fi
    fi

    if ! timeout 30 "${bin}" --force-local config trust remove "${fp}"; then
        echo "FAIL: the daemon didn't complete a certificate removal while an event stream of that certificate was open" >&2
        kill "${pid}" 2>/dev/null || true
        return 1
    fi

    if [ "${rc}" = 0 ]; then
        if ! secreg_wait_exit "${pid}" 10; then
            echo "FAIL: an event stream stayed open after its certificate was removed from the trust store" >&2
            rc=1
        fi
    fi

    kill "${pid}" 2>/dev/null || true
    wait "${pid}" 2>/dev/null || true

    rm -f "${INCUS_CONF}/secreg-g05ev.crt" "${INCUS_CONF}/secreg-g05ev.key" "${out}"
    incus project delete secreg-g05evb
    incus project delete secreg-g05eva

    [ "${rc}" = 0 ]
}

# Covers "incusd/auth/oidc: Don't accept an ID token in place of the access token"
test_security_regression_oidc_id_token() {
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local access id auth rc

    rc=0
    spawn_oidc
    incus config set "oidc.issuer=http://127.0.0.1:$(cat "${TEST_DIR}/oidc.port")/"
    incus config set "oidc.client.id=device"
    set_oidc secreg-g05-user

    BROWSER=curl incus remote add --accept-certificate secreg-g05-oidc "${INCUS_ADDR}" --auth-type oidc
    access="$(jq -r '.access_token' "${INCUS_CONF}/oidctokens/secreg-g05-oidc.json")"
    id="$(jq -r '.IDToken // .id_token // empty' "${INCUS_CONF}/oidctokens/secreg-g05-oidc.json")"

    auth="$(secreg_a01_bearer_auth "${access}")"
    if [ "${auth}" != "trusted" ]; then
        echo "FAIL: the access token was not accepted (${auth}), test inconclusive" >&2
        rc=1
    fi

    if [ -z "${id}" ] || [ "${id}" = "null" ] || [ "${id}" = "${access}" ]; then
        echo "FAIL: no distinct ID token was issued, test inconclusive" >&2
        rc=1
    fi

    # The ID token isn't an access token.
    if [ "${rc}" = 0 ]; then
        auth="$(secreg_a01_bearer_auth "${id}")"
        if [ "${auth}" = "trusted" ]; then
            echo "FAIL: an ID token was accepted in place of the access token" >&2
            rc=1
        fi
    fi

    incus remote remove secreg-g05-oidc
    kill_oidc
    incus config unset oidc.issuer
    incus config unset oidc.client.id

    [ "${rc}" = 0 ]
}

# Covers "incusd: Limit port forwarding to the instance's own addresses"
test_security_regression_port_forward_address() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local out rc

    rc=0
    incus launch testimage secreg-g05pf

    # An address the instance doesn't hold is refused before any connection attempt.
    out="$(curl -s -i --max-time 20 --unix-socket "${INCUS_DIR}/unix.socket" -X POST -H "Connection: Upgrade" -H "Upgrade: tcp" \
        -d '{"address":"192.0.2.1","port":80}' "incus/1.0/instances/secreg-g05pf/port-forward" || true)"
    if ! printf '%s\n' "${out}" | grep -q "isn't assigned to the instance"; then
        echo "FAIL: a port forward to an address the instance doesn't hold wasn't refused" >&2
        printf '  got: %s\n' "${out}" | head -n 5 >&2
        rc=1
    fi

    # Loopback is still reachable (nothing listens, so the connection itself fails).
    out="$(curl -s -i --max-time 20 --unix-socket "${INCUS_DIR}/unix.socket" -X POST -H "Connection: Upgrade" -H "Upgrade: tcp" \
        -d '{"address":"127.0.0.1","port":4321}' "incus/1.0/instances/secreg-g05pf/port-forward" || true)"
    if printf '%s\n' "${out}" | grep -q "isn't assigned to the instance"; then
        echo "FAIL: a port forward to the instance's loopback was refused" >&2
        rc=1
    fi

    incus delete -f secreg-g05pf

    [ "${rc}" = 0 ]
}

# Covers "incus/image: Check the fingerprint before using it as a file name"
test_security_regression_image_export_alias() {
    # shellcheck disable=SC2039,3043
    local port work crt key ready target victim conf bin server i out rc

    rc=0
    port="$(local_tcp_port)"
    work="${TEST_DIR}/secreg-g05-export"
    rm -rf "${work}"
    crt="${work}/server.crt"
    key="${work}/server.key"
    ready="${work}/ready"
    target="${work}/target"
    conf="${work}/conf"
    victim="${work}/secreg-g05-victim"
    mkdir -p "${target}" "${conf}"
    echo "precious" > "${victim}"

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${key}" -out "${crt}" -days 1 -subj "/CN=secreg-g05" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1

    # Image server resolving an alias to a relative path.
    python3 - "${port}" "${crt}" "${key}" "${ready}" <<'EOF' &
import http.server, ssl, sys, json
port, crt, key, ready = sys.argv[1:5]

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, code, ctype, data, extra=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def _sync(self, meta):
        self._send(200, "application/json",
                   json.dumps({"type": "sync", "status": "Success",
                               "status_code": 200, "metadata": meta}).encode())

    def do_GET(self):
        p = self.path.split("?")[0]
        if p == "/1.0":
            self._sync({"api_status": "stable", "api_version": "1.0", "auth": "untrusted",
                        "public": True, "auth_methods": ["tls"], "environment": {}})
        elif p == "/1.0/images/aliases/evil":
            self._sync({"name": "evil", "description": "", "type": "container",
                        "target": "../secreg-g05-victim"})
        elif p == "/1.0/images/aliases/link":
            self._sync({"name": "link", "description": "", "type": "container", "target": "b"})
        elif p.endswith("/export"):
            self._send(200, "application/octet-stream", b"secreg-g05 image body\n", {
                "X-Incus-Type": "incus",
                "Content-Disposition": 'inline; filename="image.tar"',
            })
        else:
            self._send(404, "application/json",
                       b'{"type":"error","error":"not found","error_code":404}')

    do_HEAD = do_GET

httpd = http.server.HTTPServer(("127.0.0.1", int(port)), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(crt, key)
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(ready, "w").close()
httpd.serve_forever()
EOF
    server=$!

    i=0
    while [ ! -e "${ready}" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"

    if ! out="$(INCUS_CONF="${conf}" "${bin}" remote add secreg-g05 "https://127.0.0.1:${port}" --protocol incus --public --accept-certificate 2>&1)"; then
        echo "FAIL: could not add the image remote, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if [ "${rc}" = 0 ]; then
        out="$(INCUS_CONF="${conf}" "${bin}" image export secreg-g05:evil "${target}" 2>&1 || true)"

        if [ "$(cat "${victim}" 2>/dev/null || true)" != "precious" ]; then
            echo "FAIL: image export used the alias target from the server as a path and clobbered a file outside the target directory" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif ! printf '%s\n' "${out}" | grep -q "Invalid image fingerprint"; then
            echo "FAIL: image export didn't reject a relative path as alias target" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi

        # A valid fingerprint naming a symlink planted in the target directory.
        ln -s "${victim}" "${target}/b"
        out="$(INCUS_CONF="${conf}" "${bin}" image export secreg-g05:link "${target}" 2>&1 || true)"

        if [ "$(cat "${victim}" 2>/dev/null || true)" != "precious" ]; then
            echo "FAIL: image export wrote through a symlink sitting at the fingerprint from the server" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    fi

    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/backup: Bound backup parsing to the project's disk budget"
test_security_regression_backup_decompression_budget() {
    # shellcheck disable=SC2039,3043
    local work pool out rc

    rc=0
    work="${TEST_DIR}/secreg-g05-bomb"
    rm -rf "${work}"
    mkdir -p "${work}/backup"
    pool="$(incus profile device get default root pool)"

    # 1GiB of zeros and no index, a few hundred kB once compressed.
    truncate -s 1G "${work}/backup/filler"
    tar -C "${work}" -czf "${work}/bomb.tar.gz" backup
    rm -rf "${work}/backup"

    incus project create secreg-g05bomb -c features.images=false -c features.profiles=false -c limits.disk=32MiB

    out="$(incus import "${work}/bomb.tar.gz" secreg-g05bombc --project secreg-g05bomb 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -q "Decompressed data exceeds the allowed size"; then
        echo "FAIL: an instance backup was decompressed past the project's disk budget" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(incus storage volume import "${pool}" "${work}/bomb.tar.gz" secreg-g05bombv --project secreg-g05bomb 2>&1 || true)"
    if ! printf '%s\n' "${out}" | grep -q "Decompressed data exceeds the allowed size"; then
        echo "FAIL: a volume backup was decompressed past the project's disk budget" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus delete -f secreg-g05bombc --project secreg-g05bomb 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-g05bombv --project secreg-g05bomb 2>/dev/null || true
    incus project delete secreg-g05bomb
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incus: Default the NBD listeners to a private unix socket"
test_security_regression_nbd_default_listener() {
    # shellcheck disable=SC2039,3043
    local pool out pid addr i rc

    rc=0
    out="${TEST_DIR}/secreg-g05-nbd.out"
    pool="$(incus profile device get default root pool)"
    incus storage volume create "${pool}" secreg-g05nbd

    # The listener is set up before any NBD session starts.
    # Run the binary itself so $! is the process to kill.
    "$(unset -f incus incus_remote 2>/dev/null; command -v incus)" --force-local storage volume nbd "${pool}" secreg-g05nbd > "${out}" 2>&1 &
    pid=$!

    addr=""
    for i in $(seq 1 50); do
        addr="$(sed -n 's|.*NBD listening on \(.*\)$|\1|p' "${out}" 2>/dev/null | head -n 1)"
        [ -n "${addr}" ] && break
        sleep 0.2
    done

    if [ -z "${addr}" ]; then
        echo "FAIL: the NBD proxy didn't announce its listener, test inconclusive" >&2
        cat "${out}" >&2 || true
        rc=1
    elif [ ! -S "${addr}" ]; then
        echo "FAIL: the NBD proxy listens on ${addr} by default rather than a private unix socket" >&2
        rc=1
    elif [ "$(dirname "${addr}")" != "${INCUS_CONF}/sockets" ] || [ "$(stat -c '%a' "${INCUS_CONF}/sockets")" != "700" ]; then
        echo "FAIL: the default NBD socket ${addr} isn't in a private directory" >&2
        rc=1
    fi

    kill "${pid}" 2>/dev/null || true
    wait "${pid}" 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-g05nbd
    rm -f "${out}"

    [ "${rc}" = 0 ]
}

# Covers "incus/webui: Keep the access token off the browser command line"
test_security_regression_webui_browser_args() {
    # shellcheck disable=SC2039,3043
    local uidir work bin webpid i arg file rc

    rc=0
    uidir="${TEST_DIR}/secreg-g05-ui"
    work="${TEST_DIR}/secreg-g05-webui"
    rm -rf "${work}"
    mkdir -p "${uidir}" "${work}"
    echo '<html>secreg-ui</html>' > "${uidir}/index.html"

    # Stand-in browser recording its command line.
    printf '#!/bin/sh\nprintf "%%s\\n" "$@" > "%s"\n' "${work}/args" > "${work}/browser"
    chmod +x "${work}/browser"

    # webui needs the daemon to serve /ui/.
    export INCUS_UI="${uidir}"
    shutdown_incus "${INCUS_DIR}"
    respawn_incus "${INCUS_DIR}" true

    bin="$(unset -f incus incus_remote 2>/dev/null; command -v incus)"
    BROWSER="${work}/browser" "${bin}" webui > "${work}/out" 2>&1 &
    webpid=$!

    i=0
    while [ ! -s "${work}/args" ] && [ "${i}" -lt 50 ]; do
        sleep 0.2
        i=$((i + 1))
    done

    arg="$(cat "${work}/args" 2>/dev/null || true)"
    file="${arg#file://}"

    if [ -z "${arg}" ]; then
        echo "FAIL: incus webui didn't start the browser, test inconclusive" >&2
        cat "${work}/out" >&2 || true
        rc=1
    elif printf '%s\n' "${arg}" | grep -q "auth_token"; then
        echo "FAIL: incus webui passed the access token on the browser command line" >&2
        rc=1
    elif [ "${file}" = "${arg}" ] || [ "$(dirname "${file}")" != "${INCUS_CONF}/webui" ]; then
        echo "FAIL: incus webui started the browser on an unexpected URL: ${arg}" >&2
        rc=1
    elif [ "$(stat -c '%a' "${file}")" != "600" ] || [ "$(stat -c '%a' "${INCUS_CONF}/webui")" != "700" ]; then
        echo "FAIL: the webui redirect file holding the access token is readable by others" >&2
        rc=1
    elif ! grep -q "auth_token=" "${file}"; then
        echo "FAIL: the webui redirect file doesn't lead to the web interface" >&2
        rc=1
    fi

    kill "${webpid}" 2>/dev/null || true
    wait "${webpid}" 2>/dev/null || true

    unset INCUS_UI
    shutdown_incus "${INCUS_DIR}"
    respawn_incus "${INCUS_DIR}" true

    rm -rf "${work}" "${uidir}" "${INCUS_CONF}/webui"

    [ "${rc}" = 0 ]
}

# Covers "incusd/instance: Reject empty and relative snapshot names"
test_security_regression_backup_snapshot_name() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work out rc

    rc=0
    work="${INCUS_DIR}/secreg-g05-snap"
    rm -rf "${work}"
    mkdir -p "${work}/x"

    incus init testimage secreg-g05snap
    incus snapshot create secreg-g05snap snap0
    incus export secreg-g05snap "${work}/base.tar" --compression none
    incus delete -f secreg-g05snap

    # The snapshot name is a path segment, list one named "..".
    tar xf "${work}/base.tar" -C "${work}/x"
    sed -i 's|^\( *\)- snap0$|\1- ..|' "${work}/x/backup/index.yaml"
    if ! grep -q '^ *- \.\.$' "${work}/x/backup/index.yaml"; then
        echo "FAIL: the backup index doesn't list its snapshot as expected, test inconclusive" >&2
        cat "${work}/x/backup/index.yaml" >&2
        rc=1
    fi

    tar cf "${work}/evil.tar" -C "${work}/x" backup

    if [ "${rc}" = 0 ]; then
        out="$(secreg_incus import "${work}/evil.tar" 2>&1 || true)"
        if ! printf '%s\n' "${out}" | grep -q "Invalid instance snapshot name"; then
            echo "FAIL: a backup listing a snapshot named '..' wasn't refused" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    fi

    incus delete -f secreg-g05snap 2>/dev/null || true
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# secreg_openfga_setup
# Logs in user secreg-g05-fga over OIDC (remote secreg-g05-fga) with OpenFGA authorization.
secreg_openfga_setup() {
    incus config set core.https_address "${INCUS_ADDR}"
    ensure_has_localhost_remote "${INCUS_ADDR}"

    spawn_oidc
    set_oidc secreg-g05-fga
    incus config set "oidc.issuer=http://127.0.0.1:$(cat "${TEST_DIR}/oidc.port")/"
    incus config set "oidc.client.id=device"
    BROWSER=curl incus remote add --accept-certificate secreg-g05-fga "${INCUS_ADDR}" --auth-type oidc

    run_openfga
    OPENFGA_STORE_ID="$(fga store create --name "test" | jq -r '.store.id')"
    incus config set "authorization.openfga.api.url=$(fga_address)"
    incus config set "authorization.openfga.api.token=$(fga_token)"
    incus config set "authorization.openfga.store.id=${OPENFGA_STORE_ID}"
    incus config set "authorization.client.oidc=openfga"
    sleep 1
}

secreg_openfga_teardown() {
    kill_oidc
    incus config unset oidc.issuer
    incus config unset oidc.client.id
    incus config unset authorization.client.oidc 2>/dev/null || true
    incus remote remove secreg-g05-fga
    shutdown_openfga
}

# secreg_fga_curl ARGS...
# Issues a request as the OIDC user.
secreg_fga_curl() {
    curl -k -s -H "Authorization: Bearer $(jq -r '.access_token' "${INCUS_CONF}/oidctokens/secreg-g05-fga.json")" "$@"
}

# Covers "incusd: Require console access to read the console log"
test_security_regression_console_log_entitlement() {
    if ! command -v openfga > /dev/null 2>&1 || ! command -v fga > /dev/null 2>&1; then
        echo "==> SKIP: Missing OpenFGA"
        export TEST_UNMET_REQUIREMENT="Missing OpenFGA"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local code rc

    rc=0
    secreg_openfga_setup
    incus launch testimage secreg-g05con

    # A viewer of the instance holds can_view but not can_access_console.
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:secreg-g05-fga viewer instance:default/secreg-g05con
    sleep 1

    code="$(secreg_fga_curl -o /dev/null -w '%{http_code}' "https://${INCUS_ADDR}/1.0/instances/secreg-g05con")"
    if [ "${code}" != "200" ]; then
        echo "FAIL: the instance viewer can't view the instance (HTTP ${code}), test inconclusive" >&2
        rc=1
    fi

    code="$(secreg_fga_curl -o /dev/null -w '%{http_code}' "https://${INCUS_ADDR}/1.0/instances/secreg-g05con/console")"
    if [ "${rc}" = 0 ] && [ "${code}" != "403" ]; then
        echo "FAIL: a user without console access could read the console log (HTTP ${code})" >&2
        rc=1
    fi

    # Console access still gives the log.
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:secreg-g05-fga can_access_console instance:default/secreg-g05con
    sleep 1
    code="$(secreg_fga_curl -o /dev/null -w '%{http_code}' "https://${INCUS_ADDR}/1.0/instances/secreg-g05con/console")"
    if [ "${rc}" = 0 ] && [ "${code}" = "403" ]; then
        echo "FAIL: a user with console access was refused the console log" >&2
        rc=1
    fi

    incus delete -f secreg-g05con
    secreg_openfga_teardown

    [ "${rc}" = 0 ]
}

# Covers "incusd: Check the alias entitlement on image upload"
test_security_regression_image_upload_alias() {
    if ! command -v openfga > /dev/null 2>&1 || ! command -v fga > /dev/null 2>&1; then
        echo "==> SKIP: Missing OpenFGA"
        export TEST_UNMET_REQUIREMENT="Missing OpenFGA"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work img out fp rc

    rc=0
    work="${TEST_DIR}/secreg-g05-alias"
    rm -rf "${work}"
    mkdir -p "${work}"
    incus image export testimage "${work}/img"
    img="$(find "${work}" -name 'img*' | head -n 1)"
    fp="$(sha256sum "${img}" | cut -d' ' -f1)"

    secreg_openfga_setup
    incus project create secreg-g05al -c features.profiles=false

    # The user may create images in the project, not aliases.
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:secreg-g05-fga can_create_images project:secreg-g05al
    sleep 1

    out="$(secreg_fga_curl -X POST -H "Content-Type: application/octet-stream" -H "X-Incus-aliases: secreg-g05-alias" \
        --data-binary "@${img}" "https://${INCUS_ADDR}/1.0/images?project=secreg-g05al")"
    if printf '%s\n' "${out}" | grep -q '"type":"async"'; then
        curl -s --unix-socket "${INCUS_DIR}/unix.socket" "incus$(printf '%s\n' "${out}" | jq -r '.operation')/wait" >/dev/null
    fi

    if incus image alias list --project secreg-g05al -f csv | grep -q "secreg-g05-alias"; then
        echo "FAIL: an image upload created an alias without can_create_image_aliases" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -q '"error_code":403'; then
        echo "FAIL: an image upload with aliases wasn't refused without can_create_image_aliases" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # The same upload without aliases goes through.
    if [ "${rc}" = 0 ]; then
        out="$(secreg_fga_curl -X POST -H "Content-Type: application/octet-stream" \
            --data-binary "@${img}" "https://${INCUS_ADDR}/1.0/images?project=secreg-g05al")"
        if printf '%s\n' "${out}" | grep -q '"type":"async"'; then
            curl -s --unix-socket "${INCUS_DIR}/unix.socket" "incus$(printf '%s\n' "${out}" | jq -r '.operation')/wait" >/dev/null
        fi

        if ! incus image list --project secreg-g05al -f csv -c F | grep -q "${fp}"; then
            echo "FAIL: an image upload without aliases was refused for a user with can_create_images" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    fi

    incus image delete "${fp}" --project secreg-g05al 2>/dev/null || true
    incus project delete secreg-g05al
    secreg_openfga_teardown
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd: Keep the CA and CRL across server certificate updates"
test_security_regression_crl_after_cert_update() {
    # shellcheck disable=SC2039,3043
    local work dir addr auth rc

    rc=0
    work="${TEST_DIR}/secreg-g05-pki"
    rm -rf "${work}"
    mkdir -p "${work}"

    # CA, one client certificate and a CRL revoking it.
    (
        set -e
        cd "${work}"
        openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -keyout ca.key -out ca.crt -days 1 -subj "/CN=secreg-g05-ca"
        openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -keyout client.key -out client.csr -subj "/CN=secreg-g05-revoked"
        printf 'extendedKeyUsage=clientAuth\n' > client.ext
        openssl x509 -req -in client.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out client.crt -days 1 -sha384 -extfile client.ext
        printf '[ca]\ndefault_ca=secreg\n[secreg]\ndatabase=%s/index.txt\ncrlnumber=%s/crlnumber\ndefault_md=sha384\ndefault_crl_days=1\n' "${work}" "${work}" > ca.cnf
        : > index.txt
        echo 01 > crlnumber
        openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes -keyout good.key -out good.csr -subj "/CN=secreg-g05-good"
        openssl x509 -req -in good.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out good.crt -days 1 -sha384 -extfile client.ext
        openssl ca -config ca.cnf -cert ca.crt -keyfile ca.key -revoke client.crt
        openssl ca -config ca.cnf -cert ca.crt -keyfile ca.key -gencrl -out crl.pem
    ) >/dev/null 2>&1
    gen_cert_and_key "${work}/server.key" "${work}/server.crt" "secreg-g05-server" >/dev/null 2>&1

    # A daemon in PKI mode trusting what the CA issued.
    dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${dir}"
    spawn_incus "${dir}" true
    addr="$(cat "${dir}/incus.addr")"
    INCUS_DIR="${dir}" incus config trust add-certificate "${work}/ca.crt"
    shutdown_incus "${dir}"
    cp "${work}/ca.crt" "${dir}/server.ca"
    cp "${work}/crl.pem" "${dir}/ca.crl"
    respawn_incus "${dir}" true

    auth="$(curl -k -s --cert "${work}/client.crt" --key "${work}/client.key" "https://${addr}/1.0" | jq -r '.metadata.auth')"
    if [ "${auth}" != "untrusted" ]; then
        echo "FAIL: the revoked certificate wasn't refused to begin with (${auth}), test inconclusive" >&2
        rc=1
    fi

    auth="$(curl -k -s --cert "${work}/good.crt" --key "${work}/good.key" "https://${addr}/1.0" | jq -r '.metadata.auth')"
    if [ "${auth}" != "trusted" ]; then
        echo "FAIL: a certificate issued by the trusted CA wasn't accepted (${auth}), test inconclusive" >&2
        rc=1
    fi

    # The revocation list survives a server certificate update.
    if [ "${rc}" = 0 ]; then
        INCUS_DIR="${dir}" incus admin update-certificate "${work}/server.crt" "${work}/server.key"
        auth="$(curl -k -s --cert "${work}/client.crt" --key "${work}/client.key" "https://${addr}/1.0" | jq -r '.metadata.auth')"
        if [ "${auth}" != "untrusted" ]; then
            echo "FAIL: a revoked client certificate was trusted again after a server certificate update" >&2
            rc=1
        fi
    fi

    kill_incus "${dir}"
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd: Re-read the certificate record after the update body"
test_security_regression_cert_update_stale_record() {
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local work fp pid i projects rc

    rc=0
    work="${TEST_DIR}/secreg-g05-certrace"
    rm -rf "${work}"
    mkdir -p "${work}"

    incus project create secreg-g05cra
    incus project create secreg-g05crb
    secreg_trust_restricted secreg-g05cr secreg-g05cra,secreg-g05crb
    fp="$(cert_fingerprint "${INCUS_CONF}/secreg-g05cr.crt")"

    # The client sends its update but holds the body back until "go" appears.
    python3 - "${INCUS_ADDR}" "${INCUS_CONF}/secreg-g05cr.crt" "${INCUS_CONF}/secreg-g05cr.key" "${fp}" "${work}" <<'EOF' &
import json, os, socket, ssl, sys, time
addr, crt, key, fp, work = sys.argv[1:6]
host, port = addr.rsplit(":", 1)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
ctx.check_hostname = False
ctx.verify_mode = ssl.CERT_NONE
ctx.load_cert_chain(crt, key)
s = ctx.wrap_socket(socket.create_connection((host, int(port)), timeout=30))
body = json.dumps({"type": "client", "name": "secreg-g05cr.crt", "restricted": True, "description": "",
                   "certificate": "", "projects": ["secreg-g05cra", "secreg-g05crb"]}).encode()
s.sendall(("PUT /1.0/certificates/%s HTTP/1.1\r\nHost: incus\r\nContent-Type: application/json\r\n"
           "Content-Length: %d\r\nConnection: close\r\n\r\n" % (fp, len(body))).encode())
time.sleep(1)
open(os.path.join(work, "sent"), "w").close()
for _ in range(300):
    if os.path.exists(os.path.join(work, "go")):
        break
    time.sleep(0.1)
s.sendall(body)
reply = b""
try:
    while True:
        data = s.recv(65536)
        if not data:
            break
        reply += data
except Exception:
    pass
with open(os.path.join(work, "reply"), "wb") as f:
    f.write(reply)
EOF
    pid=$!

    i=0
    while [ ! -e "${work}/sent" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    # The administrator takes a project away meanwhile.
    incus config trust show "${fp}" | sed -e '/^ *- secreg-g05crb$/d' | incus config trust edit "${fp}"
    projects="$(incus query "/1.0/certificates/${fp}" | jq -r '.projects | join(",")')"
    if [ "${projects}" != "secreg-g05cra" ]; then
        echo "FAIL: the administrator's update didn't apply (${projects}), test inconclusive" >&2
        rc=1
    fi

    touch "${work}/go"
    wait "${pid}" 2>/dev/null || true

    projects="$(incus query "/1.0/certificates/${fp}" | jq -r '.projects | join(",")')"
    if [ "${rc}" = 0 ] && [ "${projects}" != "secreg-g05cra" ]; then
        echo "FAIL: a restricted client holding its request body open reverted the administrator's change to its projects (${projects})" >&2
        head -c 600 "${work}/reply" >&2 || true
        rc=1
    fi

    incus config trust remove "${fp}"
    rm -f "${INCUS_CONF}/secreg-g05cr.crt" "${INCUS_CONF}/secreg-g05cr.key"
    incus project delete secreg-g05crb
    incus project delete secreg-g05cra
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/forkproxy: Bound what a proxy device holds on the host"
test_security_regression_proxy_udp_sessions() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pid port out rc srv

    rc=0
    port="$(local_tcp_port)"
    incus launch testimage secreg-g05udp
    pid="$(incus query /1.0/instances/secreg-g05udp/state | jq .pid)"

    # Two targets in the instance, each answering with its own name.
    nsenter -n -t "${pid}" -- python3 -c '
import socket, sys, threading
def serve(port, name):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("127.0.0.1", port))
    while True:
        _, addr = s.recvfrom(1024)
        s.sendto(name, addr)
threading.Thread(target=serve, args=(4001, b"one"), daemon=True).start()
serve(4002, b"two")
' &
    srv=$!
    sleep 1

    incus config device add secreg-g05udp udp proxy "listen=udp:127.0.0.1:${port}-$((port + 1))" connect=udp:127.0.0.1:4001-4002
    sleep 1

    # One client socket talking to both listen ports.
    out="$(python3 - "${port}" <<'EOF' || true
import socket, sys
port = int(sys.argv[1])
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("127.0.0.1", 0))
s.settimeout(5)
res = []
for p in (port, port + 1):
    try:
        s.sendto(b"ping", ("127.0.0.1", p))
        res.append(s.recvfrom(1024)[0].decode())
    except Exception as e:
        res.append("none")
print(" ".join(res))
EOF
)"

    if [ "${out%% *}" != "one" ]; then
        echo "FAIL: the UDP proxy didn't relay to its first target (${out}), test inconclusive" >&2
        rc=1
    elif [ "${out}" != "one two" ]; then
        echo "FAIL: a UDP client reaching two listen ports of a proxy device shared one session, replies came from '${out}'" >&2
        rc=1
    fi

    kill "${srv}" 2>/dev/null || true
    wait "${srv}" 2>/dev/null || true
    incus delete -f secreg-g05udp

    [ "${rc}" = 0 ]
}

# Covers "incusd: Bound the port forward helper"
test_security_regression_port_forward_timeout() {
    ensure_import_testimage

    if ! command -v iptables > /dev/null 2>&1; then
        echo "==> SKIP: iptables needed to leave a port unanswered"
        export TEST_UNMET_REQUIREMENT="iptables needed"
        return
    fi

    # shellcheck disable=SC2039,3043
    local pid out start elapsed rc

    rc=0
    incus launch testimage secreg-g05pft
    pid="$(incus query /1.0/instances/secreg-g05pft/state | jq .pid)"

    # A port of the instance that never answers.
    nsenter -n -t "${pid}" -- iptables -w -I INPUT -p tcp --dport 4444 -j DROP

    start="$(date +%s)"
    out="$(curl -s -i --max-time 45 --unix-socket "${INCUS_DIR}/unix.socket" -X POST -H "Connection: Upgrade" -H "Upgrade: tcp" \
        -d '{"address":"127.0.0.1","port":4444}' "incus/1.0/instances/secreg-g05pft/port-forward" || true)"
    elapsed=$(($(date +%s) - start))
    echo "==> port_forward_timeout: answered after ${elapsed}s"

    # Lets a helper still dialing fail right away.
    nsenter -n -t "${pid}" -- iptables -w -D INPUT -p tcp --dport 4444 -j DROP || true

    if [ "${elapsed}" -lt 5 ]; then
        echo "FAIL: the port forward didn't wait on the unanswered port, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif [ "${elapsed}" -ge 44 ] || ! printf '%s\n' "${out}" | grep -q "Failed"; then
        echo "FAIL: the port forward helper was still dialing an unanswered port after ${elapsed}s" >&2
        rc=1
    fi

    sleep 2
    incus delete -f secreg-g05pft

    [ "${rc}" = 0 ]
}

# Covers "incusd/apparmor: Remove the profile file without AppArmor too"
test_security_regression_apparmor_profile_leftover() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local left rc

    rc=0

    # The fix covers daemons running without AppArmor.
    export INCUS_SECURITY_APPARMOR=false
    shutdown_incus "${INCUS_DIR}"
    respawn_incus "${INCUS_DIR}" true

    incus launch testimage secreg-g05aa
    left="$(find "${INCUS_DIR}/security/apparmor/profiles" -name '*secreg-g05aa*' 2>/dev/null | head -n 1)"
    if [ -z "${left}" ]; then
        echo "FAIL: no profile file was written for the instance, test inconclusive" >&2
        rc=1
    fi

    incus delete -f secreg-g05aa
    left="$(find "${INCUS_DIR}/security/apparmor/profiles" -name '*secreg-g05aa*' 2>/dev/null | head -n 1)"
    if [ "${rc}" = 0 ] && [ -n "${left}" ]; then
        echo "FAIL: the profile file ${left} was left behind after the instance was deleted" >&2
        rm -f "${left}"
        rc=1
    fi

    unset INCUS_SECURITY_APPARMOR
    shutdown_incus "${INCUS_DIR}"
    respawn_incus "${INCUS_DIR}" true

    [ "${rc}" = 0 ]
}

# secreg_image_server WORK PORT
# Starts an incus protocol image server (PID in secreg_g05_server), which serves:
# - the image at WORK/image.tar, its first export request stalling after one byte
# - an image "f"*64 declared as 1MiB but sending up to 300MiB (count in WORK/sent)
secreg_image_server() {
    # shellcheck disable=SC2039,3043
    local i

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${1}/server.key" -out "${1}/server.crt" -days 1 -subj "/CN=secreg-g05" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1

    python3 - "${2}" "${1}" "$(uname -m)" <<'EOF' &
import hashlib, http.server, json, os, socketserver, ssl, sys, threading, time
port, work, arch = sys.argv[1:4]
image = open(os.path.join(work, "image.tar"), "rb").read()
fp = hashlib.sha256(image).hexdigest()
big = "f" * 64
lock = threading.Lock()
state = {"exports": 0}

def info(fingerprint, size):
    return {"fingerprint": fingerprint, "size": size, "architecture": arch, "public": True,
            "type": "container", "filename": "image.tar", "properties": {"description": "secreg-g05"},
            "aliases": [], "auto_update": False, "cached": False,
            "created_at": "2026-01-01T00:00:00Z", "expires_at": "0001-01-01T00:00:00Z",
            "last_used_at": "0001-01-01T00:00:00Z", "uploaded_at": "2026-01-01T00:00:00Z"}

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _sync(self, meta):
        body = json.dumps({"type": "sync", "status": "Success", "status_code": 200, "metadata": meta}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        p = self.path.split("?")[0]
        if p == "/1.0":
            self._sync({"api_status": "stable", "api_version": "1.0", "auth": "untrusted",
                        "public": True, "auth_methods": ["tls"], "environment": {}})
        elif p == "/1.0/images/" + fp:
            self._sync(info(fp, len(image)))
        elif p == "/1.0/images/" + big:
            self._sync(info(big, 1048576))
        elif p == "/1.0/images/" + fp + "/export":
            with lock:
                state["exports"] += 1
                first = state["exports"] == 1
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Disposition", 'inline; filename="image.tar"')
            self.send_header("Content-Length", str(len(image)))
            self.end_headers()
            if first:
                self.wfile.write(image[:1])
                self.wfile.flush()
                open(os.path.join(work, "stalled"), "w").close()
                time.sleep(600)
            else:
                self.wfile.write(image)
        elif p == "/1.0/images/" + big + "/export":
            # No Content-Length, the body runs until the connection closes.
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Disposition", 'inline; filename="image.tar"')
            self.end_headers()
            sent = 0
            chunk = b"\0" * (1024 * 1024)
            try:
                while sent < 300 * 1024 * 1024:
                    self.wfile.write(chunk)
                    sent += len(chunk)
            except Exception:
                pass
            with open(os.path.join(work, "sent"), "w") as f:
                f.write(str(sent))
            self.close_connection = True
        else:
            body = b'{"type":"error","error":"not found","error_code":404}'
            self.send_response(404)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    do_HEAD = do_GET

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

httpd = S(("127.0.0.1", int(port)), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(os.path.join(work, "server.crt"), os.path.join(work, "server.key"))
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(os.path.join(work, "ready"), "w").close()
httpd.serve_forever()
EOF
    secreg_g05_server=$!

    i=0
    while [ ! -e "${1}/ready" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done
}

# secreg_image_tarball WORK
# Writes a minimal unified image to WORK/image.tar and prints its fingerprint.
secreg_image_tarball() {
    mkdir -p "${1}/img/rootfs"
    printf 'architecture: %s\ncreation_date: 1767225600\nproperties:\n  description: secreg-g05\n  os: secreg\n' "$(uname -m)" > "${1}/img/metadata.yaml"
    echo "secreg-g05" > "${1}/img/rootfs/file"
    tar -C "${1}/img" -cf "${1}/image.tar" metadata.yaml rootfs
    sha256sum "${1}/image.tar" | cut -d' ' -f1
}

# Covers "incusd/images: Hold received image data to the project budget"
test_security_regression_image_pull_budget() {
    # shellcheck disable=SC2039,3043
    local work port req out sent i rc

    rc=0
    work="${TEST_DIR}/secreg-g05-imgbudget"
    rm -rf "${work}"
    mkdir -p "${work}"
    port="$(local_tcp_port)"
    secreg_image_tarball "${work}" >/dev/null
    secreg_image_server "${work}" "${port}"

    incus project create secreg-g05bud -c features.profiles=false -c limits.disk=32MiB

    # The remote declares 1MiB and sends far more.
    req="{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"incus\",\"server\":\"https://127.0.0.1:${port}\",\"fingerprint\":\"$(printf 'f%.0s' $(seq 64))\",\"certificate\":$(jq -Rs . < "${work}/server.crt")}}"
    out="$(secreg_incus query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g05bud" 2>&1 || true)"

    i=0
    while [ ! -e "${work}/sent" ] && [ "${i}" -lt 300 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    sent="$(cat "${work}/sent" 2>/dev/null || echo 0)"
    echo "==> image_pull_budget: the daemon took about ${sent} bytes: ${out}"

    if [ "${sent}" -lt 1048576 ]; then
        echo "FAIL: the image download didn't start, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif [ "${sent}" -gt 134217728 ] || ! printf '%s\n' "${out}" | grep -q "exceeds allowed budget"; then
        echo "FAIL: the daemon took ${sent} bytes of image data from a remote in a project limited to 32MiB" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    kill "${secreg_g05_server}" 2>/dev/null || true
    wait "${secreg_g05_server}" 2>/dev/null || true
    incus project delete secreg-g05bud
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/images: Don't hold the image lock during downloads"
test_security_regression_image_pull_lock() {
    # shellcheck disable=SC2039,3043
    local work port req fp bg i rc

    rc=0
    work="${TEST_DIR}/secreg-g05-imglock"
    rm -rf "${work}"
    mkdir -p "${work}"
    port="$(local_tcp_port)"
    fp="$(secreg_image_tarball "${work}")"
    secreg_image_server "${work}" "${port}"

    incus project create secreg-g05lka -c features.profiles=false
    incus project create secreg-g05lkb -c features.profiles=false

    req="{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"incus\",\"server\":\"https://127.0.0.1:${port}\",\"fingerprint\":\"${fp}\",\"certificate\":$(jq -Rs . < "${work}/server.crt")}}"

    # The first pull is left hanging by the remote.
    "$(unset -f incus incus_remote 2>/dev/null; command -v incus)" --force-local query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g05lka" >/dev/null 2>&1 &
    bg=$!

    i=0
    while [ ! -e "${work}/stalled" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    if [ ! -e "${work}/stalled" ]; then
        echo "FAIL: the first image pull never reached the remote, test inconclusive" >&2
        rc=1
    fi

    # Another project pulling the same image isn't held up by it.
    if [ "${rc}" = 0 ]; then
        timeout 20 "$(unset -f incus incus_remote 2>/dev/null; command -v incus)" --force-local query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g05lkb" >/dev/null 2>&1 || true
        if ! incus image list --project secreg-g05lkb -f csv -c F | grep -q "${fp}"; then
            echo "FAIL: a stalled image download in one project held up the same image for another project" >&2
            rc=1
        fi
    fi

    # Ends the stalled transfer.
    kill "${secreg_g05_server}" 2>/dev/null || true
    wait "${secreg_g05_server}" 2>/dev/null || true
    wait "${bg}" 2>/dev/null || true

    incus image delete "${fp}" --project secreg-g05lkb 2>/dev/null || true
    incus image delete "${fp}" --project secreg-g05lka 2>/dev/null || true

    i=0
    while ! incus project delete secreg-g05lkb 2>/dev/null && [ "${i}" -lt 30 ]; do
        incus image delete "${fp}" --project secreg-g05lkb 2>/dev/null || true
        sleep 1
        i=$((i + 1))
    done

    incus project delete secreg-g05lka
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/auth/oidc: Ignore an unverified email claim for the user name"
test_security_regression_oidc_unverified_email() {
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local work port server name i rc

    rc=0
    work="${TEST_DIR}/secreg-g05-oidc"
    rm -rf "${work}"
    mkdir -p "${work}/www/.well-known"
    port="$(local_tcp_port)"

    # Static issuer: discovery document, key set and two access tokens signed with its key.
    openssl genrsa -out "${work}/issuer.key" 2048 >/dev/null 2>&1
    python3 - "${work}" "${port}" <<'EOF'
import base64, json, subprocess, sys, time
work, port = sys.argv[1:3]
issuer = "http://127.0.0.1:%s" % port
key = work + "/issuer.key"

def b64(data):
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()

modulus = subprocess.check_output(["openssl", "rsa", "-in", key, "-noout", "-modulus"]).decode().strip().split("=")[1]
jwks = {"keys": [{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "secreg", "n": b64(bytes.fromhex(modulus)), "e": "AQAB"}]}
conf = {"issuer": issuer, "jwks_uri": issuer + "/jwks.json", "authorization_endpoint": issuer + "/authorize",
        "token_endpoint": issuer + "/token", "response_types_supported": ["code"],
        "subject_types_supported": ["public"], "id_token_signing_alg_values_supported": ["RS256"]}
json.dump(jwks, open(work + "/www/jwks.json", "w"))
json.dump(conf, open(work + "/www/.well-known/openid-configuration", "w"))

def token(name, verified):
    now = int(time.time())
    head = b64(json.dumps({"alg": "RS256", "typ": "JWT", "kid": "secreg"}).encode())
    body = b64(json.dumps({"iss": issuer, "sub": "secreg-g05-attacker", "aud": ["device"], "client_id": "device",
                           "iat": now - 10, "nbf": now - 10, "exp": now + 600, "jti": name,
                           "email": "victim@example.com", "email_verified": verified}).encode())
    data = (head + "." + body).encode()
    sig = subprocess.run(["openssl", "dgst", "-sha256", "-sign", key], input=data, stdout=subprocess.PIPE, check=True).stdout
    open(work + "/" + name, "w").write(head + "." + body + "." + b64(sig))

token("verified", True)
token("unverified", False)
EOF

    python3 -m http.server --bind 127.0.0.1 --directory "${work}/www" "${port}" >/dev/null 2>&1 &
    server=$!

    i=0
    while ! curl -s -o /dev/null "http://127.0.0.1:${port}/jwks.json" && [ "${i}" -lt 50 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    incus config set "oidc.issuer=http://127.0.0.1:${port}"
    incus config set "oidc.client.id=device"

    # A verified address names the user.
    name="$(curl -k -s -H "Authorization: Bearer $(cat "${work}/verified")" "https://${INCUS_ADDR}/1.0" | jq -r '.metadata.auth_user_name')"
    if [ "${name}" != "victim@example.com" ]; then
        echo "FAIL: a token with a verified email wasn't accepted under that address (${name}), test inconclusive" >&2
        rc=1
    fi

    # An unverified one doesn't.
    name="$(curl -k -s -H "Authorization: Bearer $(cat "${work}/unverified")" "https://${INCUS_ADDR}/1.0" | jq -r '.metadata.auth_user_name')"
    if [ "${rc}" = 0 ] && [ "${name}" != "secreg-g05-attacker" ]; then
        echo "FAIL: a user with an unverified email claim was named after that address (${name})" >&2
        rc=1
    fi

    incus config unset oidc.issuer
    incus config unset oidc.client.id
    kill "${server}" 2>/dev/null || true
    wait "${server}" 2>/dev/null || true
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd: Block remote clients during startup"
test_security_regression_startup_gate() {
    # shellcheck disable=SC2039,3043
    local pki_dir pki_addr pki_work try pid1 pid2 leaked seen after

    secreg_pki_up

    # A CA-signed certificate restricted to one project.
    INCUS_DIR="${pki_dir}" incus config trust add-certificate "${pki_work}/c1.crt" --restricted --projects default

    # Its holder keeps asking for the database while the daemon restarts.
    leaked=0
    seen=0
    for try in 1 2 3; do
        shutdown_incus "${pki_dir}"
        rm -f "${pki_work}/stop"
        : > "${pki_work}/probe1.log"
        : > "${pki_work}/probe2.log"

        secreg_sql_probe "${pki_work}" "${pki_addr}" "${pki_work}/probe1.log" &
        pid1=$!
        secreg_sql_probe "${pki_work}" "${pki_addr}" "${pki_work}/probe2.log" &
        pid2=$!

        respawn_incus "${pki_dir}" true

        touch "${pki_work}/stop"
        wait "${pid1}" || true
        wait "${pid2}" || true

        if grep -q '"status_code":200' "${pki_work}/probe1.log" "${pki_work}/probe2.log"; then
            leaked=1
            break
        fi

        if grep -q 'Daemon is starting up' "${pki_work}/probe1.log" "${pki_work}/probe2.log"; then
            seen=1
            break
        fi

        echo "==> startup window not observed on try ${try}"
    done

    # Once started, the restriction applies on any build.
    after="$(curl -k -s -m 10 --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" -X POST \
        -d '{"database":"global","query":"SELECT name FROM projects"}' "https://${pki_addr}/internal/sql")"

    if [ "${leaked}" = "1" ]; then
        grep -h '"status_code":200' "${pki_work}/probe1.log" "${pki_work}/probe2.log" | head -n 1 | cut -c1-300 >&2
    fi

    kill_incus "${pki_dir}"
    rm -rf "${pki_work}"

    if [ "${leaked}" = "1" ]; then
        echo "FAIL: a restricted CA-trusted client ran /internal/sql while the daemon was starting up" >&2
        false
        return
    fi

    if ! printf '%s\n' "${after}" | grep -q '"error_code":403'; then
        echo "ERROR: the restricted certificate isn't refused on a started daemon" >&2
        printf '  got: %s\n' "${after}" | head -c 300 >&2
        false
        return
    fi

    if [ "${seen}" != "1" ]; then
        echo "ERROR: no request reached the daemon during its startup" >&2
        false
        return
    fi
}

# secreg_sql_probe WORK ADDRESS LOG
# Queries /internal/sql with the restricted certificate until WORK/stop exists.
secreg_sql_probe() {
    while [ ! -e "${1}/stop" ]; do
        curl -k -s -m 5 --cert "${1}/c1.crt" --key "${1}/c1.key" -X POST \
            -d '{"database":"global","query":"SELECT name FROM projects"}' "https://${2}/internal/sql" >> "${3}" 2>/dev/null || true
        echo >> "${3}"
    done
}

# Covers "incusd: Lock the instance during rename"
test_security_regression_rename_lock() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pool blob pid i rc out busy

    pool="$(incus profile device get default root pool)"
    blob="${TEST_DIR}/secreg-g103blob"

    # Slow down the copy so the new instance stays locked for a while.
    incus init testimage secreg-g103rn-src < /dev/null
    dd if=/dev/urandom of="${blob}" bs=1M count=24 2> /dev/null
    incus file push -q "${blob}" secreg-g103rn-src/root/blob
    rm -f "${blob}"
    incus storage set "${pool}" rsync.bwlimit 1024

    incus copy secreg-g103rn-src secreg-g103rn-dst > /dev/null 2>&1 &
    pid=$!

    i=0
    while ! incus query /1.0/instances/secreg-g103rn-dst > /dev/null 2>&1 && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    sleep 1

    # Rename the instance while it is still being created.
    rc=0
    out="$(incus rename secreg-g103rn-dst secreg-g103rn-new 2>&1)" || rc=$?

    busy=1
    if ! kill -0 "${pid}" 2> /dev/null; then
        busy=0
    fi

    wait "${pid}" || true
    incus storage unset "${pool}" rsync.bwlimit
    incus delete -f secreg-g103rn-src secreg-g103rn-dst 2> /dev/null || true
    incus delete -f secreg-g103rn-new 2> /dev/null || true
    incus delete -f secreg-g103rn-src 2> /dev/null || true

    if [ "${busy}" != "1" ]; then
        echo "ERROR: the copy was over before the rename returned" >&2
        false
        return
    fi

    if [ "${rc}" = "0" ]; then
        echo "FAIL: an instance was renamed while its creation was still running" >&2
        false
        return
    fi

    if ! printf '%s\n' "${out}" | grep -qF "Instance is busy"; then
        echo "ERROR: the rename failed for another reason" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi
}

# secreg_blob WORK FILE
# Adds FILE to the fake registry and prints its digest.
secreg_blob() {
    # shellcheck disable=SC2039,3043
    local sha

    sha="$(sha256sum "${2}" | cut -d' ' -f1)"
    cp "${2}" "${1}/blobs/${sha}"
    echo "${sha}"
}

# secreg_image WORK LAYER DIFFID ENTRYPOINT
# Adds an image made of LAYER and a configuration using ENTRYPOINT, prints "MANIFEST CONFIG".
secreg_image() {
    # shellcheck disable=SC2039,3043
    local arch config manifest

    arch="amd64"
    if [ "$(uname -m)" = "aarch64" ]; then
        arch="arm64"
    fi

    jq -cn --arg a "${arch}" --arg d "sha256:${3}" --arg e "${4}" \
        '{architecture: $a, os: "linux", created: "2024-01-01T00:00:00Z", config: {Entrypoint: [$e]}, rootfs: {type: "layers", diff_ids: [$d]}}' > "${1}/tmp.json"
    config="$(secreg_blob "${1}" "${1}/tmp.json")"

    jq -cn --arg c "sha256:${config}" --argjson cs "$(stat -c %s "${1}/blobs/${config}")" \
        --arg l "sha256:${2}" --argjson ls "$(stat -c %s "${1}/blobs/${2}")" \
        '{schemaVersion: 2, mediaType: "application/vnd.oci.image.manifest.v1+json", config: {mediaType: "application/vnd.oci.image.config.v1+json", digest: $c, size: $cs}, layers: [{mediaType: "application/vnd.oci.image.layer.v1.tar+gzip", digest: $l, size: $ls}]}' > "${1}/tmp.json"
    manifest="$(secreg_blob "${1}" "${1}/tmp.json")"

    echo "${manifest} ${config}"
}

# secreg_oci_pull PORT NAME
# Has the daemon pull NAME from the fake registry and prints the image fingerprint.
secreg_oci_pull() {
    secreg_incus query --wait -X POST --data "{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"oci\",\"server\":\"https://127.0.0.1:${1}\",\"alias\":\"${2}\"}}" /1.0/images | jq -r '.metadata.fingerprint // empty'
}

# Covers "client/oci: Fingerprint the manifest and pin the copy to it"
test_security_regression_oci_fingerprint() {
    # shellcheck disable=SC2039,3043
    local work port srv i n l1 d1 l2 d2 ma mb mf m2 cf fpa fpb fpf flipped swapped fp

    work="${TEST_DIR}/secreg-g103oci"
    rm -rf "${work}"
    mkdir -p "${work}/blobs" "${work}/tags" "${work}/flip"

    # Two layers.
    for n in 1 2; do
        mkdir -p "${work}/rootfs${n}"
        echo "layer ${n}" > "${work}/rootfs${n}/secreg-marker"
        tar -C "${work}/rootfs${n}" -cf "${work}/l${n}.tar" .
    done

    d1="$(sha256sum "${work}/l1.tar" | cut -d' ' -f1)"
    d2="$(sha256sum "${work}/l2.tar" | cut -d' ' -f1)"
    gzip -n "${work}/l1.tar" "${work}/l2.tar"
    l1="$(secreg_blob "${work}" "${work}/l1.tar.gz")"
    l2="$(secreg_blob "${work}" "${work}/l2.tar.gz")"

    # Two images sharing their layer but not their configuration.
    ma="$(secreg_image "${work}" "${l1}" "${d1}" /bin/a | cut -d' ' -f1)"
    mb="$(secreg_image "${work}" "${l1}" "${d1}" /bin/b | cut -d' ' -f1)"
    echo "${ma}" > "${work}/tags/secreg-a"
    echo "${mb}" > "${work}/tags/secreg-b"

    # A tag moving to another image as soon as its configuration was read.
    mf="$(secreg_image "${work}" "${l1}" "${d1}" /bin/f)"
    cf="$(echo "${mf}" | cut -d' ' -f2)"
    mf="$(echo "${mf}" | cut -d' ' -f1)"
    m2="$(secreg_image "${work}" "${l2}" "${d2}" /bin/g | cut -d' ' -f1)"
    echo "${mf}" > "${work}/tags/secreg-f"
    echo "secreg-f ${m2}" > "${work}/flip/${cf}"

    port="$(local_tcp_port)"
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${work}/s.key" -out "${work}/s.crt" -days 1 -subj "/CN=secreg-g103" \
        -addext "subjectAltName=IP:127.0.0.1" > /dev/null 2>&1
    : > "${work}/requests.log"

    python3 - "${port}" "${work}" << 'PYEOF' &
import http.server, os, re, socketserver, ssl, sys
port, work = int(sys.argv[1]), sys.argv[2]

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, code, ctype, data, digest=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Docker-Distribution-API-Version", "registry/2.0")
        if digest:
            self.send_header("Docker-Content-Digest", "sha256:" + digest)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        p = self.path.split("?")[0]
        with open(os.path.join(work, "requests.log"), "a") as f:
            f.write(self.command + " " + p + "\n")
        if p in ("/v2", "/v2/"):
            return self._send(200, "application/json", b"{}")
        m = re.match(r"^/v2/([a-z0-9-]+)/(manifests|blobs)/([A-Za-z0-9:._-]+)$", p)
        if not m:
            return self._send(404, "application/json", b"{}")
        name, kind, ref = m.groups()
        ctype = "application/octet-stream"
        if kind == "manifests":
            ctype = "application/vnd.oci.image.manifest.v1+json"
            if not ref.startswith("sha256:"):
                tag = os.path.join(work, "tags", name)
                if not os.path.exists(tag):
                    return self._send(404, "application/json", b"{}")
                with open(tag) as f:
                    ref = "sha256:" + f.read().strip()
        digest = ref[7:]
        if not re.match(r"^[0-9a-f]{64}$", digest) or not os.path.exists(os.path.join(work, "blobs", digest)):
            return self._send(404, "application/json", b"{}")
        flip = os.path.join(work, "flip", digest)
        if kind == "blobs" and os.path.exists(flip):
            with open(flip) as f:
                target, new = f.read().split()
            with open(os.path.join(work, "tags", target), "w") as f:
                f.write(new + "\n")
            os.unlink(flip)
        with open(os.path.join(work, "blobs", digest), "rb") as f:
            data = f.read()
        self._send(200, ctype, data, digest)

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

httpd = S(("127.0.0.1", port), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(os.path.join(work, "s.crt"), os.path.join(work, "s.key"))
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(os.path.join(work, "ready"), "w").close()
httpd.serve_forever()
PYEOF
    srv=$!

    i=0
    while [ ! -e "${work}/ready" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    # Have the daemon's skopeo accept the registry's self-signed certificate.
    shutdown_incus "${INCUS_DIR}"
    export SSL_CERT_FILE="${work}/s.crt"
    respawn_incus "${INCUS_DIR}" true

    fpa="$(secreg_oci_pull "${port}" secreg-a || true)"
    fpb="$(secreg_oci_pull "${port}" secreg-b || true)"
    fpf="$(secreg_oci_pull "${port}" secreg-f || true)"

    flipped=1
    if [ -e "${work}/flip/${cf}" ]; then
        flipped=0
    fi

    swapped=0
    if grep -q "blobs/sha256:${l2}" "${work}/requests.log"; then
        swapped=1
    fi

    echo "==> fingerprints: a=${fpa} b=${fpb} f=${fpf}"
    cat "${work}/requests.log"

    for fp in "${fpa}" "${fpb}" "${fpf}"; do
        if [ -n "${fp}" ]; then
            incus image delete "${fp}" 2> /dev/null || true
        fi
    done

    kill "${srv}" 2> /dev/null || true
    wait "${srv}" 2> /dev/null || true
    shutdown_incus "${INCUS_DIR}"
    unset SSL_CERT_FILE
    respawn_incus "${INCUS_DIR}" true
    rm -rf "${work}"

    if [ -z "${fpa}" ] || [ "${flipped}" != "1" ]; then
        echo "ERROR: the fake registry images could not be pulled" >&2
        false
        return
    fi

    if [ "${fpa}" = "${fpb}" ]; then
        echo "FAIL: two OCI images with a different configuration share a fingerprint" >&2
        false
        return
    fi

    if [ "${swapped}" = "1" ]; then
        echo "FAIL: the OCI copy fetched another image than the one inspected" >&2
        false
        return
    fi

    if [ -z "${fpb}" ] || [ -z "${fpf}" ]; then
        echo "ERROR: an image of the fake registry could not be pulled" >&2
        false
        return
    fi
}

# Covers "incusd: Keep balancing CPUs when one instance has an invalid CPU set"
test_security_regression_cpu_balance_invalid_set() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local rc node pid cpus i

    if [ "$(nproc)" -lt 2 ]; then
        echo "==> SKIP: at least two CPUs needed to observe pinning"
        export TEST_UNMET_REQUIREMENT="at least two CPUs needed"
        return
    fi

    rc=0

    # A NUMA node the host doesn't have gives the instance an empty CPU set.
    node="$(find /sys/devices/system/node -maxdepth 1 -name 'node[0-9]*' | wc -l)"
    node=$((node + 5))

    incus launch testimage secreg-g104cpubad -c limits.cpu.nodes="${node}"
    incus launch testimage secreg-g104cpugood -c limits.cpu=1

    pid="$(incus list secreg-g104cpugood --format csv --columns p)"

    # The scheduler runs shortly after the start.
    cpus=""
    i=0
    while [ "${i}" -lt 15 ]; do
        cpus="$(awk '/^Cpus_allowed_list:/ {print $2}' "/proc/${pid}/status")"
        case "${cpus}" in
            *-* | *,* | "") ;;
            *) break ;;
        esac

        sleep 1
        i=$((i + 1))
    done

    echo "==> cpu_balance: instance limited to one CPU runs on CPUs ${cpus}"

    case "${cpus}" in
        *-* | *,* | "")
            echo "FAIL: an instance with an empty CPU set left limits.cpu=1 unapplied on another instance (CPUs ${cpus})" >&2
            rc=1
            ;;
    esac

    incus delete -f secreg-g104cpubad secreg-g104cpugood

    secreg_assert_alive

    return "${rc}"
}

# Covers "incusd: Match profile filters outside the database transaction"
test_security_regression_profile_filter_tx() {
    # shellcheck disable=SC2039,3043
    local work rc i pid slow probe count

    rc=0
    count=4
    work="$(mktemp -d -p "${TEST_DIR}" XXX)"

    # Profiles with a long description make every match of the filter expensive.
    i=0
    while [ "${i}" -lt "${count}" ]; do
        {
            printf '{"name":"secreg-g104flt%d","description":"' "${i}"
            head -c 200000 /dev/zero | tr '\0' a
            printf '"}'
        } > "${work}/profile.json"

        curl -s --unix-socket "${INCUS_DIR}/unix.socket" -X POST -d "@${work}/profile.json" http://incus/1.0/profiles > /dev/null
        i=$((i + 1))
    done

    if [ "$(incus profile list --format csv | grep -c '^secreg-g104flt')" != "${count}" ]; then
        echo "FAIL: the test could not create its profiles" >&2
        rc=1
    fi

    # description eq (?:a*){1000}
    curl -s -o /dev/null -w '%{time_total}\n' --max-time 300 --unix-socket "${INCUS_DIR}/unix.socket" \
        "http://incus/1.0/profiles?recursion=1&filter=description+eq+%28%3F%3Aa%2A%29%7B1000%7D" > "${work}/slow" 9>&- &
    pid=$!

    sleep 2

    # An unrelated request needing the database while the filter is being matched.
    probe="$(curl -s -o /dev/null -w '%{time_total}' --max-time 300 --unix-socket "${INCUS_DIR}/unix.socket" http://incus/1.0/projects)"

    wait "${pid}" || true
    slow="$(cat "${work}/slow")"

    echo "==> profile_filter_tx: filtered listing took ${slow}s, concurrent project listing took ${probe}s"

    if [ "${slow%%.*}" -lt 8 ]; then
        echo "FAIL: the test's filtered listing was too quick (${slow}s) to show anything" >&2
        rc=1
    elif [ "${probe%%.*}" -ge 4 ]; then
        echo "FAIL: a profile listing with a slow filter held the database for ${probe}s of its ${slow}s" >&2
        rc=1
    fi

    i=0
    while [ "${i}" -lt "${count}" ]; do
        incus profile delete "secreg-g104flt${i}" > /dev/null || true
        i=$((i + 1))
    done

    rm -rf "${work}"

    secreg_assert_alive

    return "${rc}"
}

# Covers "incusd: Don't hold the publish lock during the instance export"
test_security_regression_publish_lock() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local rc pool pid start elapsed running

    rc=0
    pool="$(incus profile device get default root pool)"

    if [ "$(incus storage show "${pool}" | awk '/^driver:/ {print $2}')" != "dir" ]; then
        echo "==> SKIP: needs the instance volume to be reachable while stopped (dir)"
        export TEST_UNMET_REQUIREMENT="dir storage backend needed"
        return
    fi

    incus init testimage secreg-g104pubbig
    incus init testimage secreg-g104pubsmall

    # Data that takes a while to compress.
    head -c 419430400 /dev/urandom > "${INCUS_DIR}/storage-pools/${pool}/containers/secreg-g104pubbig/rootfs/big.bin"

    incus publish secreg-g104pubbig --alias secreg-g104pubbig --compression bzip2 > /dev/null 2>&1 9>&- &
    pid=$!

    sleep 3

    start="$(date +%s)"
    incus publish secreg-g104pubsmall --alias secreg-g104pubsmall > /dev/null
    elapsed=$(($(date +%s) - start))

    running=0
    if kill -0 "${pid}" 2> /dev/null; then
        running=1
    fi

    echo "==> publish_lock: small publish took ${elapsed}s, slow publish still running: ${running}"

    if [ "${running}" = 0 ]; then
        echo "FAIL: publishing a small instance waited ${elapsed}s for an unrelated instance export to finish" >&2
        rc=1
    fi

    wait "${pid}" || true

    incus image delete secreg-g104pubbig secreg-g104pubsmall || true
    incus delete -f secreg-g104pubbig secreg-g104pubsmall

    secreg_assert_alive

    return "${rc}"
}

# Covers "incusd/forkfile: Don't spin on a closed listener"
test_security_regression_forkfile_closed_listener() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local rc client snap fpid i t1 t2 ticks

    rc=0

    incus init testimage secreg-g104ff

    # A client holding an SFTP connection to the instance open.
    python3 - "${INCUS_DIR}/unix.socket" 9>&- << 'EOF' &
import socket
import sys
import time

s = socket.socket(socket.AF_UNIX)
s.connect(sys.argv[1])
s.sendall(b"GET /1.0/instances/secreg-g104ff/sftp HTTP/1.1\r\nHost: incus\r\nUpgrade: sftp\r\nConnection: Upgrade\r\n\r\n")
time.sleep(120)
EOF
    client=$!

    fpid=""
    i=0
    while [ "${i}" -lt 20 ]; do
        if [ -s "${INCUS_DIR}/run/secreg-g104ff/forkfile.pid" ]; then
            fpid="$(cat "${INCUS_DIR}/run/secreg-g104ff/forkfile.pid")"
            break
        fi

        # Newer versions keep a process record instead.
        if [ -s "${INCUS_DIR}/run/secreg-g104ff/forkfile.yaml" ]; then
            fpid="$(sed -n 's/^pid: //p' "${INCUS_DIR}/run/secreg-g104ff/forkfile.yaml")"
            break
        fi

        sleep 0.5
        i=$((i + 1))
    done

    if [ -z "${fpid}" ] || [ ! -d "/proc/${fpid}" ]; then
        echo "FAIL: the test could not get a forkfile process started" >&2
        kill "${client}" 2> /dev/null || true
        incus delete -f secreg-g104ff
        return 1
    fi

    # Give the connection time to be accepted.
    sleep 1

    # Taking a snapshot asks forkfile to stop, which closes its listener.
    incus snapshot create secreg-g104ff snap0 > /dev/null 2>&1 9>&- &
    snap=$!

    sleep 2

    # CPU time used by forkfile while it waits for its client to go away.
    ticks=-1
    if [ -r "/proc/${fpid}/stat" ]; then
        t1="$(sed 's/^.*) //' "/proc/${fpid}/stat" | awk '{print $12 + $13}')"
        sleep 3
        if [ -r "/proc/${fpid}/stat" ]; then
            t2="$(sed 's/^.*) //' "/proc/${fpid}/stat" | awk '{print $12 + $13}')"
            ticks=$((t2 - t1))
        fi
    fi

    echo "==> forkfile_closed_listener: forkfile used ${ticks} CPU ticks in 3s while draining"

    if [ "${ticks}" -lt 0 ]; then
        echo "FAIL: the test's forkfile process went away before it could be measured" >&2
        rc=1
    elif [ "${ticks}" -ge 100 ]; then
        echo "FAIL: forkfile burned ${ticks} CPU ticks in 3s spinning on its closed listener" >&2
        rc=1
    fi

    kill "${client}" 2> /dev/null || true
    wait "${client}" 2> /dev/null || true
    wait "${snap}" || true

    incus delete -f secreg-g104ff

    secreg_assert_alive

    return "${rc}"
}

# Covers "incusd/linux: Decode escaped mount points from mountinfo"
test_security_regression_mountinfo_escape() {
    if ! command -v mkfs.btrfs > /dev/null 2>&1; then
        echo "==> SKIP: btrfs needed for a pool with its own mount"
        export TEST_UNMET_REQUIREMENT="btrfs needed for a pool with its own mount"
        return
    fi

    # shellcheck disable=SC2039,3043
    local rc pool path mounted leaked out crc drc i

    rc=0

    # A backslash in the pool name is escaped by the kernel in mountinfo.
    pool='secreg-g104\mnt'
    path="${INCUS_DIR}/storage-pools/${pool}"

    crc=0
    out="$(incus storage create "${pool}" btrfs size=256MiB 2>&1)" || crc=1
    mounted="$(grep -c 'storage-pools/secreg-g104' /proc/self/mountinfo || true)"

    if [ "${crc}" != 0 ]; then
        echo "==> mountinfo_escape: pool creation failed with ${mounted} pool mounts in place: ${out}"

        # The pool was mounted, then mounted again as the first mount went unseen.
        if [ "${mounted}" != 0 ] && printf '%s\n' "${out}" | grep -q 'Failed to mount'; then
            echo "FAIL: a pool mounted on a path holding a backslash was not seen as mounted and got mounted again" >&2
        else
            echo "FAIL: the test could not create its pool" >&2
        fi

        printf '  got: %s\n' "${out}" >&2
        rc=1
    else
        # Deleting the pool unmounts it when it is seen as mounted.
        drc=0
        out="$(incus storage delete "${pool}" 2>&1)" || drc=1
        leaked="$(grep -c 'storage-pools/secreg-g104' /proc/self/mountinfo || true)"

        echo "==> mountinfo_escape: ${mounted} pool mounts after creation, ${leaked} after deletion (delete returned ${drc}: ${out})"

        if [ "${mounted}" = 0 ]; then
            echo "FAIL: the test's pool was not mounted" >&2
            rc=1
        elif [ "${leaked}" != 0 ]; then
            echo "FAIL: a pool mounted on a path holding a backslash was not seen as mounted and stayed mounted on deletion" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif [ "${drc}" != 0 ]; then
            echo "FAIL: the pool could not be deleted" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    fi

    # Clear anything left behind.
    i=0
    while [ "${i}" -lt 10 ] && umount "${path}" 2> /dev/null; do
        i=$((i + 1))
    done

    incus storage delete "${pool}" 2> /dev/null || true
    rm -f "${INCUS_DIR}/disks/${pool}.img"

    secreg_assert_alive

    return "${rc}"
}

# Covers "incusd/instance/qemu: Bound the TCP agent probe"
test_security_regression_agent_tcp_probe() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to run virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to run virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local rc vm br addr hw work srv start elapsed out qrc

    rc=0
    vm="secreg-g104agent"
    br="secregg104br"
    addr="10.104.77.1"
    work="$(mktemp -d -p "${TEST_DIR}" XXX)"

    # A guest OS without vsock is reached over TCP at the addresses its NIC is seen with.
    incus network create "${br}" ipv4.address="${addr}/24" ipv4.nat=false ipv6.address=none
    secreg_tiny_vm "${vm}"
    incus config device add "${vm}" eth0 nic network="${br}"
    incus config set "${vm}" image.os=FreeBSD
    incus start "${vm}" < /dev/null

    # Stand in for the guest: its address is one the host itself answers on.
    hw="$(incus config get "${vm}" volatile.eth0.hwaddr)"
    ip neigh replace "${addr}" lladdr "${hw}" dev "${br}" nud permanent

    # An agent that completes the TLS handshake then never answers.
    python3 - "${addr}" "${INCUS_DIR}/virtual-machines/${vm}/agent.crt" "${INCUS_DIR}/virtual-machines/${vm}/agent.key" "${work}/log" 9>&- << 'EOF' &
import socket
import ssl
import sys
import threading
import time

ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(sys.argv[2], sys.argv[3])

srv = socket.socket()
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind((sys.argv[1], 8443))
srv.listen(16)


def note(msg):
    with open(sys.argv[4], "a") as f:
        f.write(msg + "\n")


def handle(conn):
    try:
        tls = ctx.wrap_socket(conn, server_side=True)
        data = tls.recv(4096)
        note("request " + data.split(b"\r\n")[0].decode(errors="replace"))
        time.sleep(600)
    except Exception as e:
        note("error %s" % e)


note("ready")
while True:
    conn, _ = srv.accept()
    threading.Thread(target=handle, args=(conn,), daemon=True).start()
EOF
    srv=$!

    start=0
    while [ "${start}" -lt 20 ] && [ ! -s "${work}/log" ]; do
        sleep 0.5
        start=$((start + 1))
    done

    start="$(date +%s)"
    qrc=0
    out="$(timeout 45 incus query "/1.0/instances/${vm}/state" 2>&1)" || qrc=$?
    elapsed=$(($(date +%s) - start))

    echo "==> agent_tcp_probe: state query returned ${qrc} after ${elapsed}s"
    cat "${work}/log" || true

    if ! grep -q '^request GET / ' "${work}/log"; then
        echo "FAIL: the test's agent stand-in never received the probe" >&2
        printf '  got: %s\n' "$(printf '%s' "${out}" | head -c 300)" >&2
        rc=1
    elif [ "${qrc}" = 124 ]; then
        echo "FAIL: an agent that never answers the TCP probe stalled the instance state query for over ${elapsed}s" >&2
        rc=1
    elif [ "${qrc}" != 0 ]; then
        echo "FAIL: the instance state query failed" >&2
        printf '  got: %s\n' "$(printf '%s' "${out}" | head -c 300)" >&2
        rc=1
    fi

    # Dropping the connections releases anything still waiting.
    kill "${srv}" 2> /dev/null || true
    wait "${srv}" 2> /dev/null || true

    ip neigh del "${addr}" dev "${br}" 2> /dev/null || true
    secreg_tiny_vm_cleanup "${vm}"
    incus network delete "${br}"
    rm -rf "${work}"

    secreg_assert_alive

    return "${rc}"
}

# secreg_hwm PID
# Prints the peak resident memory of PID in kB.
secreg_hwm() {
    awk '/^VmHWM:/ {print $2}' "/proc/${1}/status"
}

# secreg_oci_registry WORK PORT LAYERTAR CMDJSON
# Serves a single-layer OCI image built from LAYERTAR under any name on https://127.0.0.1:PORT.
secreg_oci_registry() {
    # shellcheck disable=SC2039,3043
    local arch i

    case "$(uname -m)" in
        x86_64) arch="amd64" ;;
        aarch64) arch="arm64" ;;
        *) arch="$(uname -m)" ;;
    esac

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${1}/server.key" -out "${1}/server.crt" -days 1 -subj "/CN=secreg-g105" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1

    python3 - "${1}" "${2}" "${3}" "${arch}" "${4}" <<'EOF' 9>&- &
import gzip, hashlib, http.server, json, os, socketserver, ssl, sys
work, port, layer, arch, cmd = sys.argv[1:6]
blobs = {}

def put(data):
    digest = "sha256:" + hashlib.sha256(data).hexdigest()
    blobs[digest] = data
    return digest

raw = open(layer, "rb").read()
gz = gzip.compress(raw, 6, mtime=0)
layer_digest = put(gz)
config = json.dumps({
    "architecture": arch, "os": "linux", "created": "2026-01-01T00:00:00Z",
    "config": {"Cmd": json.loads(cmd), "Env": ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"]},
    "rootfs": {"type": "layers", "diff_ids": ["sha256:" + hashlib.sha256(raw).hexdigest()]},
    "history": [{"created": "2026-01-01T00:00:00Z", "created_by": "secreg"}],
}).encode()
del raw
config_digest = put(config)
mtype = "application/vnd.oci.image.manifest.v1+json"
manifest = json.dumps({
    "schemaVersion": 2, "mediaType": mtype,
    "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": config_digest, "size": len(config)},
    "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": layer_digest, "size": len(gz)}],
}).encode()
manifest_digest = put(manifest)

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def _send(self, code, ctype, body, digest=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Docker-Distribution-API-Version", "registry/2.0")
        if digest:
            self.send_header("Docker-Content-Digest", digest)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_GET(self):
        parts = self.path.split("?")[0].strip("/").split("/")
        if parts == ["v2"]:
            self._send(200, "application/json", b"{}")
        elif len(parts) >= 4 and parts[-2] == "manifests":
            self._send(200, mtype, manifest, manifest_digest)
        elif len(parts) >= 4 and parts[-2] == "blobs" and parts[-1] in blobs:
            self._send(200, "application/octet-stream", blobs[parts[-1]], parts[-1])
        else:
            self._send(404, "application/json", b'{"errors":[{"code":"NAME_UNKNOWN"}]}')

    do_HEAD = do_GET

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

httpd = S(("127.0.0.1", int(port)), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(os.path.join(work, "server.crt"), os.path.join(work, "server.key"))
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(os.path.join(work, "ready"), "w").close()
httpd.serve_forever()
EOF
    secreg_registry=$!

    i=0
    while [ ! -e "${1}/ready" ] && [ "${i}" -lt 300 ]; do
        sleep 0.1
        i=$((i + 1))
    done
}

# secreg_oci_trust [CERT]
# Restarts the daemon trusting CERT for skopeo's registry connections, or with the system roots again.
secreg_oci_trust() {
    shutdown_incus "${INCUS_DIR}"

    if [ -n "${1:-}" ]; then
        export SSL_CERT_FILE="${1}"
    else
        unset SSL_CERT_FILE
    fi

    secreg_restart 60
}

# Covers "client/oci: Check the unpacked size against the image budget"
test_security_regression_oci_unpacked_budget() {
    if ! command -v skopeo > /dev/null 2>&1 || ! command -v umoci > /dev/null 2>&1; then
        echo "==> SKIP: skopeo and umoci needed for OCI images"
        export TEST_UNMET_REQUIREMENT="skopeo and umoci needed for OCI images"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work port req out fp rc

    rc=0
    work="${TEST_DIR}/secreg-g105-ocibudget"
    rm -rf "${work}"
    mkdir -p "${work}/layer"
    port="$(local_tcp_port)"

    # A layer of about 100kB that unpacks to 96MiB.
    dd if=/dev/zero of="${work}/layer/big" bs=1M count=96 status=none
    tar -C "${work}/layer" -cf "${work}/layer.tar" big
    rm -rf "${work}/layer"
    secreg_oci_registry "${work}" "${port}" "${work}/layer.tar" '["/big"]'
    rm -f "${work}/layer.tar"
    secreg_oci_trust "${work}/server.crt"

    req="{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"oci\",\"server\":\"https://127.0.0.1:${port}\",\"alias\":\"secreg\"}}"

    # Without a limit the image is pulled.
    incus project create secreg-g105ocia -c features.profiles=false
    incus project create secreg-g105ocib -c features.profiles=false -c limits.disk=32MiB

    if ! out="$(secreg_incus query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g105ocia" 2>&1)"; then
        echo "FAIL: the OCI image couldn't be pulled from the test registry, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    for fp in $(incus image list --project secreg-g105ocia -f csv -c F); do
        incus image delete "${fp}" --project secreg-g105ocia
    done

    # With a 32MiB limit it must be refused for its unpacked size.
    if [ "${rc}" = 0 ]; then
        if out="$(secreg_incus query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g105ocib" 2>&1)"; then
            echo "FAIL: an OCI image unpacking to 96MiB was unpacked and stored in a project limited to 32MiB" >&2
            rc=1
        elif ! printf '%s\n' "${out}" | grep -q "Unpacked image size exceeds allowed budget"; then
            echo "FAIL: an OCI image unpacking to 96MiB wasn't refused for its unpacked size in a project limited to 32MiB" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        else
            printf '==> g105_oci_unpacked_budget: %s\n' "${out}"
        fi
    fi

    for fp in $(incus image list --project secreg-g105ocib -f csv -c F); do
        incus image delete "${fp}" --project secreg-g105ocib || true
    done

    incus project delete secreg-g105ocia
    incus project delete secreg-g105ocib
    kill "${secreg_registry}" 2>/dev/null || true
    wait "${secreg_registry}" 2>/dev/null || true
    secreg_oci_trust
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/forknet: Ignore DHCP domain names that can't fit on one line"
test_security_regression_dhcp_domain_newline() {
    if ! command -v skopeo > /dev/null 2>&1 || ! command -v umoci > /dev/null 2>&1; then
        echo "==> SKIP: skopeo and umoci needed for OCI images"
        export TEST_UNMET_REQUIREMENT="skopeo and umoci needed for OCI images"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work port f resolv images i rc

    rc=0
    images="$(incus image list -f csv -c F)"
    work="${TEST_DIR}/secreg-g105-dhcpdom"
    rm -rf "${work}"
    mkdir -p "${work}/ex"
    port="$(local_tcp_port)"

    # An OCI image out of the test image's root filesystem.
    incus image export testimage "${work}/base"
    f="$(find "${work}" -maxdepth 1 -name 'base*' | head -1)"
    tar -xf "${f}" -C "${work}/ex"
    tar -C "${work}/ex/rootfs" -cf "${work}/layer.tar" .
    rm -rf "${work}/ex" "${f}"
    secreg_oci_registry "${work}" "${port}" "${work}/layer.tar" '["sleep","86400"]'
    rm -f "${work}/layer.tar"
    secreg_oci_trust "${work}/server.crt"

    # A DHCP server handing out a domain name that carries a second resolv.conf line.
    incus network create secreg-g105dom ipv4.address=10.105.7.1/24 ipv4.nat=false ipv6.address=none
    secreg_incus network set secreg-g105dom raw.dnsmasq 'dhcp-option-force=15,"secreg-g105.test\nnameserver 10.66.66.66"'

    incus remote add secreg-g105 "https://127.0.0.1:${port}" --protocol=oci
    incus launch secreg-g105:secreg secreg-g105dom --network secreg-g105dom < /dev/null

    # Wait for the lease to be applied.
    resolv=""
    i=0
    while [ "${i}" -lt 60 ]; do
        resolv="$(incus exec secreg-g105dom -- cat /etc/resolv.conf 2>/dev/null || true)"
        if printf '%s\n' "${resolv}" | grep -q "^nameserver 10.105.7.1"; then
            break
        fi

        sleep 0.5
        i=$((i + 1))
    done

    echo "==> g105_dhcp_domain_newline: resolv.conf is:"
    printf '%s\n' "${resolv}"

    if ! printf '%s\n' "${resolv}" | grep -q "^nameserver 10.105.7.1"; then
        echo "FAIL: the OCI container didn't get its DNS configuration over DHCP, test inconclusive" >&2
        rc=1
    elif printf '%s\n' "${resolv}" | grep -q "10.66.66.66"; then
        echo "FAIL: a DHCP domain name with a line break added a nameserver line to the container's resolv.conf" >&2
        rc=1
    fi

    incus delete -f secreg-g105dom
    incus remote remove secreg-g105
    incus network delete secreg-g105dom
    for f in $(incus image list -f csv -c F); do
        if ! printf '%s\n' "${images}" | grep -q "${f}"; then
            incus image delete "${f}"
        fi
    done

    kill "${secreg_registry}" 2>/dev/null || true
    wait "${secreg_registry}" 2>/dev/null || true
    secreg_oci_trust
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/guestapi: Bound the command line read when finding the caller"
test_security_regression_guestapi_cmdline() {
    # shellcheck disable=SC2039,3043
    local pid before after growth out rc

    rc=0
    pid="$(cat "${INCUS_DIR}/incus.pid")"

    # Reset the peak memory counter.
    echo 5 > "/proc/${pid}/clear_refs"
    before="$(secreg_hwm "${pid}")"

    # A caller with a 384MiB command line connects to the guest API socket.
    out="$(python3 - "${INCUS_DIR}/guestapi/sock" <<'EOF' 2>&1 || true
import ctypes, socket, sys
size = 384 * 1024 * 1024
libc = ctypes.CDLL(None, use_errno=True)
libc.mmap.restype = ctypes.c_void_p
libc.mmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_long]
libc.prctl.argtypes = [ctypes.c_int, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong]
addr = libc.mmap(None, size, 3, 0x22, -1, 0)
if addr in (None, ctypes.c_void_p(-1).value):
    print("mmap failed")
    sys.exit(1)

# PR_SET_MM with PR_SET_MM_ARG_START (8) and PR_SET_MM_ARG_END (9), in whichever order keeps start <= end.
if libc.prctl(35, 8, addr, 0, 0) != 0:
    if libc.prctl(35, 9, addr + size, 0, 0) != 0 or libc.prctl(35, 8, addr, 0, 0) != 0:
        print("prctl failed: %d" % ctypes.get_errno())
        sys.exit(1)
elif libc.prctl(35, 9, addr + size, 0, 0) != 0:
    print("prctl failed: %d" % ctypes.get_errno())
    sys.exit(1)

total = 0
with open("/proc/self/cmdline", "rb") as f:
    while True:
        chunk = f.read(4 * 1024 * 1024)
        if not chunk:
            break
        total += len(chunk)

print("cmdline=%d" % total)
s = socket.socket(socket.AF_UNIX)
s.settimeout(120)
s.connect(sys.argv[1])
s.sendall(b"GET /1.0 HTTP/1.1\r\nHost: incus\r\nConnection: close\r\n\r\n")
try:
    print("answer=%r" % s.recv(4096).split(b"\r\n", 1)[0])
except Exception as e:
    print("answer=%r" % e)
EOF
)"

    after="$(secreg_hwm "${pid}")"
    growth=$((after - before))
    echo "==> g105_guestapi_cmdline: ${out}"
    echo "==> g105_guestapi_cmdline: peak memory grew by ${growth}kB"

    if ! printf '%s\n' "${out}" | grep -q "^cmdline=402653184" || ! printf '%s\n' "${out}" | grep -q "^answer=b"; then
        echo "FAIL: couldn't reach the guest API with a large command line, test inconclusive" >&2
        rc=1
    elif [ "${growth}" -gt 131072 ]; then
        echo "FAIL: the daemon read the whole 384MiB command line of a guest API caller, its peak memory grew by ${growth}kB" >&2
        rc=1
    fi

    [ "${rc}" = 0 ]
}

# Covers "shared/archive: Bound the captured error output"
test_security_regression_unpack_error_output() {
    # shellcheck disable=SC2039,3043
    local work pid before after growth rc

    rc=0
    work="${TEST_DIR}/secreg-g105-tarerr"
    rm -rf "${work}"
    mkdir -p "${work}"
    pid="$(cat "${INCUS_DIR}/incus.pid")"

    # An image whose unknown PAX keywords make tar print about 270MB of warnings.
    python3 - "${work}/img.tar.gz" "$(uname -m)" <<'EOF'
import io, sys, tarfile
out, arch = sys.argv[1:3]
meta = ("architecture: %s\ncreation_date: 1767225600\nproperties:\n  description: secreg-g105\n  os: secreg\n" % arch).encode()
pax = {"S%05d" % i: "1" for i in range(60000)}
with tarfile.open(out, "w:gz", format=tarfile.PAX_FORMAT, compresslevel=1) as tf:
    ti = tarfile.TarInfo("metadata.yaml")
    ti.size = len(meta)
    tf.addfile(ti, io.BytesIO(meta))
    ti = tarfile.TarInfo("rootfs")
    ti.type = tarfile.DIRTYPE
    ti.mode = 0o755
    tf.addfile(ti)
    ti = tarfile.TarInfo("rootfs/file")
    ti.pax_headers = pax
    buf = ti.tobuf(tarfile.PAX_FORMAT)
    for i in range(80):
        tf.fileobj.write(buf)
        tf.offset += len(buf)
EOF

    incus image import "${work}/img.tar.gz" --alias secreg-g105tar

    echo 5 > "/proc/${pid}/clear_refs"
    before="$(secreg_hwm "${pid}")"
    incus init secreg-g105tar secreg-g105tar < /dev/null || true
    after="$(secreg_hwm "${pid}")"

    growth=$((after - before))
    echo "==> g105_unpack_error_output: peak memory grew by ${growth}kB"
    if [ "${growth}" -gt 131072 ]; then
        echo "FAIL: the daemon kept all of tar's warnings while unpacking an image, its peak memory grew by ${growth}kB" >&2
        rc=1
    fi

    incus delete -f secreg-g105tar 2>/dev/null || true
    incus image delete secreg-g105tar
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/rsync: Bound the captured rsync output"
test_security_regression_rsync_error_output() {
    # shellcheck disable=SC2039,3043
    local pool src dst pad out size i rc

    rc=0
    pool="secreg-g105rs"
    incus storage create "${pool}" dir
    incus storage volume create "${pool}" secreg-src
    src="${INCUS_DIR}/storage-pools/${pool}/custom/default_secreg-src"
    dst="${INCUS_DIR}/storage-pools/${pool}/custom/default_secreg-dst"

    mkdir "${src}/d"
    incus storage volume copy "${pool}/secreg-src" "${pool}/secreg-dst"

    # Nothing can be added to the target directory, so rsync complains about each of the 1000 new files.
    if ! chattr +i "${dst}/d"; then
        echo "==> SKIP: immutable directories needed"
        export TEST_UNMET_REQUIREMENT="immutable directories needed"
        incus storage volume delete "${pool}" secreg-dst
        incus storage volume delete "${pool}" secreg-src
        incus storage delete "${pool}"
        return
    fi

    pad="$(printf 'x%.0s' $(seq 200))"
    i=0
    while [ "${i}" -lt 1000 ]; do
        : > "${src}/d/${i}-${pad}"
        i=$((i + 1))
    done

    if out="$(incus storage volume copy "${pool}/secreg-src" "${pool}/secreg-dst" --refresh 2>&1)"; then
        echo "FAIL: the volume refresh into an immutable directory worked, test inconclusive" >&2
        rc=1
    else
        size="$(printf '%s' "${out}" | wc -c)"
        echo "==> g105_rsync_error_output: the refresh error is ${size} bytes long"
        printf '%s\n' "${out}" | cut -c1-600

        if ! printf '%s\n' "${out}" | grep -q "Operation not permitted"; then
            echo "FAIL: the volume refresh didn't fail on the immutable directory, test inconclusive" >&2
            rc=1
        elif [ "${size}" -gt 150000 ]; then
            echo "FAIL: all of rsync's output was kept and returned, the refresh error is ${size} bytes long" >&2
            rc=1
        fi
    fi

    chattr -i "${dst}/d"
    incus storage volume delete "${pool}" secreg-dst
    incus storage volume delete "${pool}" secreg-src
    incus storage delete "${pool}"

    [ "${rc}" = 0 ]
}

# Covers "incusd: Only cache metrics for existing projects"
test_security_regression_metrics_project_cache() {
    # shellcheck disable=SC2039,3043
    local pid before after growth out rc

    rc=0
    pid="$(cat "${INCUS_DIR}/incus.pid")"
    before="$(awk '/^VmRSS:/ {print $2}' "/proc/${pid}/status")"

    # Metrics requests for 200 projects that don't exist, each with a 1MB name.
    out="$(python3 - "${INCUS_DIR}/unix.socket" <<'EOF' 2>&1 || true
import socket, sys
for i in range(200):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(60)
    s.connect(sys.argv[1])
    name = "secreg%04d" % i + "a" * 1000000
    s.sendall(("GET /1.0/metrics?project=%s HTTP/1.1\r\nHost: incus\r\nConnection: close\r\n\r\n" % name).encode())
    data = b""
    while True:
        chunk = s.recv(65536)
        if not chunk:
            break
        data += chunk
    s.close()
    status = data.split(b"\r\n", 1)[0]
    if b" 200 " not in status + b" ":
        print("request %d: %r" % (i, status))
        sys.exit(1)
print("done")
EOF
)"

    sleep 2
    after="$(awk '/^VmRSS:/ {print $2}' "/proc/${pid}/status")"
    growth=$((after - before))
    echo "==> g105_metrics_project_cache: ${out}, memory grew by ${growth}kB"

    if [ "${out}" != "done" ]; then
        echo "FAIL: the metrics requests for missing projects didn't go through, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif [ "${growth}" -gt 102400 ]; then
        echo "FAIL: metrics requests for 200 projects that don't exist left ${growth}kB in the daemon's memory" >&2
        rc=1
    fi

    [ "${rc}" = 0 ]
}

# Covers "incusd/forkfile: Only open regular files and directories" (device nodes)
test_security_regression_file_device_node() {
    # shellcheck disable=SC2039,3043
    local lf ld maj min work rc pool vol

    ensure_import_testimage
    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    pool="$(incus profile device get default root pool)"
    rc=0

    # A loop device stands in for a host disk.
    configure_loop_device lf ld
    printf 'SECREG-HOST-DEVICE' | dd of="${ld}" conv=notrunc status=none
    maj="$(printf '%d' "0x$(stat -c '%t' "${ld}")")"
    min="$(printf '%d' "0x$(stat -c '%T' "${ld}")")"

    # A device node inside a stopped container.
    incus init testimage secreg-devnode
    mknod "${INCUS_DIR}/containers/secreg-devnode/rootfs/root/hd" b "${maj}" "${min}"

    timeout 10 incus file pull secreg-devnode/root/hd "${work}/hd.out" 2>/dev/null || true
    if grep -q SECREG-HOST-DEVICE "${work}/hd.out" 2>/dev/null; then
        echo "FAIL: a block device node in a container was read as the host device" >&2
        rc=1
    fi

    printf 'SECREG-OVERWRITE' > "${work}/w.txt"
    timeout 60 incus file push "${work}/w.txt" secreg-devnode/root/hd 2>/dev/null || true
    if [ "$(dd if="${ld}" bs=16 count=1 status=none)" = "SECREG-OVERWRITE" ]; then
        echo "FAIL: a block device node in a container was written as the host device" >&2
        rc=1
    fi

    # The same in a custom volume.
    vol="secreg-devvol"
    incus storage volume create "${pool}" "${vol}"
    mknod "${INCUS_DIR}/storage-pools/${pool}/custom/default_${vol}/hd" b "${maj}" "${min}"
    printf 'SECREG-HOST-DEVICE' | dd of="${ld}" conv=notrunc status=none

    timeout 10 incus storage volume file pull "${pool}" "${vol}/hd" "${work}/vol.out" 2>/dev/null || true
    if grep -q SECREG-HOST-DEVICE "${work}/vol.out" 2>/dev/null; then
        echo "FAIL: a block device node in a custom volume was read as the host device" >&2
        rc=1
    fi

    # Regular files still work.
    printf 'regular' > "${work}/r.txt"
    incus file push "${work}/r.txt" secreg-devnode/root/r.txt
    [ "$(incus file pull secreg-devnode/root/r.txt -)" = "regular" ]

    incus storage volume delete "${pool}" "${vol}"
    incus delete -f secreg-devnode
    deconfigure_loop_device "${lf}" "${ld}"
    rm -rf "${work}"

    secreg_assert_alive
    return "${rc}"
}

# Covers "incusd/forkfile: Only open regular files and directories" (FIFOs)
test_security_regression_file_fifo() {
    # shellcheck disable=SC2039,3043
    local work rc

    ensure_import_testimage
    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    rc=0

    incus init testimage secreg-fifo
    mkfifo "${INCUS_DIR}/containers/secreg-fifo/rootfs/root/fifo"

    # Opening the FIFO must fail instead of waiting for a writer.
    if timeout 10 incus file pull secreg-fifo/root/fifo "${work}/fifo.out" >/dev/null 2>&1; then
        echo "FAIL: a FIFO was opened by the file server" >&2
        rc=1
    elif [ "$?" = "124" ]; then
        echo "FAIL: opening a FIFO hung the file request" >&2
        rc=1
    fi

    # Release a reader left waiting on the FIFO.
    dd if=/dev/null of="${INCUS_DIR}/containers/secreg-fifo/rootfs/root/fifo" oflag=nonblock status=none 2> /dev/null || true

    incus delete -f secreg-fifo
    rm -rf "${work}"

    secreg_assert_alive
    return "${rc}"
}

# secreg_ovn_supported checks for a usable OVN deployment.
secreg_ovn_supported() {
    if ! command -v ovn-nbctl > /dev/null 2>&1 || ! command -v ovs-vsctl > /dev/null 2>&1; then
        echo "==> SKIP: OVN tools not available"
        export TEST_UNMET_REQUIREMENT="OVN tools not available"
        return 1
    fi

    if ! ovn-nbctl --timeout=10 show > /dev/null 2>&1; then
        echo "==> SKIP: OVN northbound database not available"
        export TEST_UNMET_REQUIREMENT="OVN northbound database not available"
        return 1
    fi

    return 0
}

# secreg_ovn_uplink creates the uplink bridge used by the OVN tests.
secreg_ovn_uplink() {
    incus network create secreg-up \
        ipv4.address=10.210.0.1/24 ipv4.nat=true ipv6.address=none \
        ipv4.dhcp.ranges=10.210.0.10-10.210.0.50 \
        ipv4.ovn.ranges=10.210.0.100-10.210.0.102 \
        ipv4.routes=10.210.0.101/32,10.210.1.0/24
}

# Covers "incusd/network/ovn: Validate pinned uplink addresses against the ranges"
test_security_regression_ovn_uplink_address() {
    # shellcheck disable=SC2039,3043
    local rc

    if ! secreg_ovn_supported; then
        return
    fi

    rc=0
    secreg_ovn_uplink

    # The uplink's own address can't be claimed by a network.
    if incus network create secreg-ovn1 --type=ovn network=secreg-up volatile.network.ipv4.address=10.210.0.1; then
        echo "FAIL: an OVN network was created with the uplink gateway as its address" >&2
        incus network delete secreg-ovn1 || true
        rc=1
    fi

    # An address from the ranges is fine, but only once.
    incus network create secreg-ovn1 --type=ovn network=secreg-up volatile.network.ipv4.address=10.210.0.102
    if incus network create secreg-ovn2 --type=ovn network=secreg-up volatile.network.ipv4.address=10.210.0.102; then
        echo "FAIL: two OVN networks were created with the same uplink address" >&2
        incus network delete secreg-ovn2 || true
        rc=1
    fi

    # The same applies to an update.
    if incus network set secreg-ovn1 volatile.network.ipv4.address=10.210.0.1; then
        echo "FAIL: an OVN network was moved to the uplink gateway address" >&2
        rc=1
    fi

    incus network delete secreg-ovn1
    incus network delete secreg-up

    secreg_assert_alive
    return "${rc}"
}

# Covers "incusd/network/ovn: Only remove VLAN interfaces the network created"
test_security_regression_ovn_external_interface_removal() {
    # shellcheck disable=SC2039,3043
    local rc

    if ! secreg_ovn_supported; then
        return
    fi

    rc=0
    secreg_ovn_uplink

    # An existing host interface that isn't the described VLAN.
    ip link add secregd1 type dummy
    ip link add secregd2 type dummy

    # The create is refused.
    ! incus network create secreg-ovn1 --type=ovn network=secreg-up bridge.external_interfaces=secregd1/secregd2/10 || false

    # A record left behind by an interrupted create still names the interface.
    incus network create secreg-ovn1 --type=ovn network=secreg-up
    incus admin sql global "INSERT INTO networks_config (network_id, node_id, key, value) VALUES ((SELECT id FROM networks WHERE name='secreg-ovn1'), NULL, 'bridge.external_interfaces', 'secregd1/secregd2/10')"
    incus network delete secreg-ovn1

    if ! ip link show secregd1 > /dev/null 2>&1; then
        echo "FAIL: deleting an OVN network removed a host interface it didn't create" >&2
        rc=1
    fi

    ip link delete secregd1 2> /dev/null || true
    ip link delete secregd2
    incus network delete secreg-up

    secreg_assert_alive
    return "${rc}"
}

# Covers "incusd/network/ovn: Forbid host interfaces and tunnels in restricted projects"
test_security_regression_ovn_restricted_host_interfaces() {
    # shellcheck disable=SC2039,3043
    local rc

    if ! secreg_ovn_supported; then
        return
    fi

    rc=0
    secreg_ovn_uplink
    ip link add secregd1 type dummy

    incus project create secreg-ovnp -c features.networks=true -c restricted=true -c restricted.networks.uplinks=secreg-up

    if incus network create secreg-ovn1 --project secreg-ovnp --type=ovn network=secreg-up bridge.external_interfaces=secregd1; then
        echo "FAIL: a restricted project attached a host interface to its OVN network" >&2
        incus network delete secreg-ovn1 --project secreg-ovnp || true
        rc=1
    fi

    if incus network create secreg-ovn1 --project secreg-ovnp --type=ovn network=secreg-up tunnel.t1.protocol=vxlan tunnel.t1.id=100 tunnel.t1.local=127.0.0.1 tunnel.t1.remote=127.0.0.2; then
        echo "FAIL: a restricted project attached a tunnel to its OVN network" >&2
        incus network delete secreg-ovn1 --project secreg-ovnp || true
        rc=1
    fi

    # Plain networks are still allowed.
    incus network create secreg-ovn1 --project secreg-ovnp --type=ovn network=secreg-up
    incus network delete secreg-ovn1 --project secreg-ovnp

    incus project delete secreg-ovnp
    ip link delete secregd1
    incus network delete secreg-up

    secreg_assert_alive
    return "${rc}"
}

# Covers "incusd/network/ovn: Keep a forward whose address an instance NIC still uses"
test_security_regression_ovn_forward_nic_address() {
    # shellcheck disable=SC2039,3043
    local rc

    if ! secreg_ovn_supported; then
        return
    fi

    ensure_import_testimage
    rc=0
    secreg_ovn_uplink

    incus network create secreg-ovn1 --type=ovn network=secreg-up ipv4.address=10.211.0.1/24 ipv4.nat=true ipv6.address=none
    incus network forward create secreg-ovn1 10.210.1.10

    incus init testimage secreg-ovnc
    incus config device add secreg-ovnc eth0 nic network=secreg-ovn1 name=eth0 ipv4.address=10.211.0.10 ipv4.address.external=10.210.1.10

    if incus network forward delete secreg-ovn1 10.210.1.10; then
        echo "FAIL: a forward used as the external address of an instance NIC was deleted" >&2
        rc=1
    fi

    # It can go once the NIC is gone.
    incus delete -f secreg-ovnc
    incus network forward delete secreg-ovn1 10.210.1.10 2> /dev/null || [ "${rc}" = 1 ]

    incus network delete secreg-ovn1
    incus network delete secreg-up

    secreg_assert_alive
    return "${rc}"
}

# Covers "incusd/network/ovn: Skip addresses in use by forwards when allocating uplink IPs"
test_security_regression_ovn_uplink_allocation() {
    # shellcheck disable=SC2039,3043
    local rc addr

    if ! secreg_ovn_supported; then
        return
    fi

    rc=0
    secreg_ovn_uplink

    # The first network takes .100, its forward takes .101.
    incus network create secreg-ovn1 --type=ovn network=secreg-up
    [ "$(incus network get secreg-ovn1 volatile.network.ipv4.address)" = "10.210.0.100" ]
    incus network forward create secreg-ovn1 10.210.0.101

    incus network create secreg-ovn2 --type=ovn network=secreg-up
    addr="$(incus network get secreg-ovn2 volatile.network.ipv4.address)"
    if [ "${addr}" = "10.210.0.101" ]; then
        echo "FAIL: an OVN network was given the address of another network's forward" >&2
        rc=1
    fi

    incus network delete secreg-ovn2
    incus network forward delete secreg-ovn1 10.210.0.101
    incus network delete secreg-ovn1
    incus network delete secreg-up

    secreg_assert_alive
    return "${rc}"
}

test_security_regression_vm_disk_format_startup() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1 || ! command -v qemu-img > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed for virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed for virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work poolName disk datafile out rc found

    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    poolName="$(incus profile device get default root pool)"
    datafile="${work}/secreg-g00sd-host-file.raw"

    secreg_vm_image "${work}" secreg-g00sd
    incus init secreg-g00sd secreg-g00sdvm --vm < /dev/null

    disk="${INCUS_DIR}/storage-pools/${poolName}/virtual-machines/secreg-g00sdvm/root.img"
    found=1
    [ -f "${disk}" ] || found=0

    # A qcow2 header in the raw volume's own content, naming a path outside the volume.
    qemu-img create -f qcow2 -o "data_file=${datafile},data_file_raw=on" "${work}/evil.qcow2" 64M >/dev/null 2>&1
    rm -f "${datafile}"

    rc=0
    out=""
    if [ "${found}" = 1 ]; then
        cat "${work}/evil.qcow2" > "${disk}"
        truncate -s 4M "${disk}"

        out="$(incus start secreg-g00sdvm < /dev/null 2>&1)" || true
    fi

    incus delete -f secreg-g00sdvm 2>/dev/null || true
    incus image delete secreg-g00sd 2>/dev/null || true

    if [ "${found}" = 0 ]; then
        echo "FAIL: the test could not find the instance's disk file" >&2
        rc=1
    fi

    # Starting the instance must not follow the data file the disk's own content names.
    if printf '%s\n' "${out}" | grep -qF "${datafile}"; then
        echo "FAIL: starting a VM took the disk format from the disk's own content" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    if [ -e "${datafile}" ]; then
        echo "FAIL: starting a VM created the data file named in the disk's own content" >&2
        rc=1
    fi

    rm -rf "${work}"

    secreg_assert_alive
    return "${rc}"
}

test_security_regression_mac_filter_ingress() {
    if ! command -v nft > /dev/null 2>&1 || ! command -v bridge > /dev/null 2>&1; then
        echo "==> SKIP: nft and bridge needed to inspect MAC filtering"
        export TEST_UNMET_REQUIREMENT="nft and bridge needed to inspect MAC filtering"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local net a b c amac bmac bhost chain fdb i rc spoofed

    net="secregg02mf"
    a="c-secreg-g02mfa"
    b="c-secreg-g02mfb"
    c="c-secreg-g02mfc"
    rc=0

    incus network create "${net}" ipv4.address=10.42.84.1/24 ipv4.nat=false ipv6.address=none

    for i in "${a}" "${b}"; do
        incus init testimage "${i}"
        incus config device add "${i}" eth0 nic network="${net}" security.mac_filtering=true
        incus start "${i}"
    done

    amac="$(incus config get "${a}" volatile.eth0.hwaddr)"
    bmac="$(incus config get "${b}" volatile.eth0.hwaddr)"
    bhost="$(incus config get "${b}" volatile.eth0.host_name)"

    # The filter has to sit at the device's own ingress, which the bridge records a frame's
    # source after, not before.
    chain=""
    i=0
    while [ "${i}" -lt 50 ]; do
        chain="$(nft -s list chain netdev incus "srcmac.${a}.eth0" 2>/dev/null || true)"
        if [ -n "${chain}" ]; then
            break
        fi

        sleep 0.2
        i=$((i + 1))
    done

    if ! printf '%s\n' "${chain}" | grep -q "hook ingress"; then
        echo "FAIL: no ingress chain filtering the source MAC of ${a}" >&2
        printf '  chain: %s\n' "${chain}" >&2
        rc=1
    fi

    if ! printf '%s\n' "${chain}" | grep -q "ether saddr != ${amac} drop"; then
        echo "FAIL: the ingress chain of ${a} doesn't drop foreign source MACs" >&2
        printf '  chain: %s\n' "${chain}" >&2
        rc=1
    fi

    # IP filtering implies MAC filtering, so it needs the same chain.
    incus init testimage "${c}"
    incus config device add "${c}" eth0 nic network="${net}" security.ipv4_filtering=true ipv4.address=10.42.84.50
    incus start "${c}"

    chain=""
    i=0
    while [ "${i}" -lt 50 ]; do
        chain="$(nft -s list chain netdev incus "srcmac.${c}.eth0" 2>/dev/null || true)"
        if [ -n "${chain}" ]; then
            break
        fi

        sleep 0.2
        i=$((i + 1))
    done

    if ! printf '%s\n' "${chain}" | grep -q "hook ingress"; then
        echo "FAIL: no ingress chain filtering the source MAC of ${c}, which only sets IP filtering" >&2
        printf '  chain: %s\n' "${chain}" >&2
        rc=1
    fi

    incus delete -f "${c}"

    # Let the bridge record B, then have A claim B's address and send traffic.
    incus exec "${b}" -- ping -c 2 -W 2 10.42.84.1 >/dev/null 2>&1 || true

    spoofed=0
    if incus exec "${a}" -- ip link set eth0 address "${bmac}" >/dev/null 2>&1; then
        spoofed=1
        incus exec "${a}" -- ping -c 3 -W 2 10.42.84.1 >/dev/null 2>&1 || true
    fi

    if [ "${spoofed}" = 1 ]; then
        fdb="$(bridge fdb show br "${net}" 2>/dev/null | grep -i "^${bmac} " || true)"
        if [ -n "${fdb}" ] && ! printf '%s\n' "${fdb}" | grep -q "dev ${bhost}"; then
            echo "FAIL: a spoofed source MAC moved the bridge's record of ${b}" >&2
            printf '  fdb: %s\n' "${fdb}" >&2
            rc=1
        fi
    fi

    incus delete -f "${a}"
    incus delete -f "${b}"
    incus network delete "${net}"

    secreg_assert_alive
    return "${rc}"
}

test_security_regression_zfs_import_mountpoint() {
    # /dev/zfs can exist with no usable module, so check the tools actually work.
    if ! zpool list > /dev/null 2>&1; then
        echo "==> SKIP: working zfs needed for optimized ZFS imports"
        export TEST_UNMET_REQUIREMENT="working zfs needed for optimized ZFS imports"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work target pool src out rc mounted content

    work="$(mktemp -d -p "${TEST_DIR}" XXX)"
    target="${work}/host-target"
    pool="secreg-g00zm"
    src="secregg00zmsrc"
    rc=0

    mkdir "${target}"
    echo "secreg-g00zm-original" > "${target}/marker"

    incus storage create "${pool}" zfs size=1GiB

    # A real optimized export, for its index.yaml.
    incus storage volume create "${pool}" good --type=block size=32MiB
    incus storage volume export "${pool}" good "${work}/good.tar.gz" --optimized-storage
    incus storage volume delete "${pool}" good

    # The attacker's stream: a filesystem dataset carrying a mount point on the host.
    truncate -s 256M "${work}/src.img"
    zpool create -O compression=off -O mountpoint=none "${src}" "${work}/src.img"
    zfs create -o "mountpoint=${work}/srcmnt" "${src}/payload"
    echo "secreg-g00zm-attacker" > "${work}/srcmnt/marker"
    zfs set -u "mountpoint=${target}" "${src}/payload"
    zfs snapshot "${src}/payload@s"
    zfs send -p "${src}/payload@s" > "${work}/evil.bin"
    zpool export "${src}"

    # Repack the export with the crafted stream in place of the volume's own.
    mkdir "${work}/x"
    tar -xzf "${work}/good.tar.gz" -C "${work}/x"
    cp "${work}/evil.bin" "${work}/x/backup/volume.bin"
    tar -czf "${work}/evil.tar.gz" -C "${work}/x" backup

    out="$(incus storage volume import "${pool}" "${work}/evil.tar.gz" evil 2>&1)" || true

    mounted=0
    if mount | grep -qF " ${target} "; then
        mounted=1
        umount "${target}" 2>/dev/null || true
    fi

    content="$(cat "${target}/marker" 2>/dev/null || true)"

    incus storage volume delete "${pool}" evil 2>/dev/null || true
    incus storage delete "${pool}" 2>/dev/null || true
    zpool destroy "${src}" 2>/dev/null || true
    rm -rf "${work}"

    if [ "${mounted}" = 1 ]; then
        echo "FAIL: an optimized ZFS import mounted the stream's dataset over a host path" >&2
        rc=1
    fi

    if [ "${content}" != "secreg-g00zm-original" ]; then
        echo "FAIL: an optimized ZFS import hid or replaced a host path" >&2
        printf '  got: %s\n' "${content}" >&2
        rc=1
    fi

    # The declared content type was block, so a filesystem stream has to be refused.
    if ! printf '%s\n' "${out}" | grep -qi "not a volume"; then
        echo "FAIL: an optimized ZFS import accepted a filesystem stream as block content" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    secreg_assert_alive
    return "${rc}"
}

# Covers "incusd/storage: Check bucket access against the project holding the bucket"
test_security_regression_bucket_inherited_keys() {
    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local pool rc out keys list

    pool="secreg-g05ibk"
    rc=0
    secreg_bucket_pool "${pool}"
    incus config set core.storage_buckets_address "127.0.0.1:$(local_tcp_port)"

    # A project inheriting the default project's buckets, and a bucket of the default project.
    incus project create secreg-g05ib -c features.storage.buckets=false
    incus storage bucket create "${pool}" secreg-g05ibbkt
    secreg_trust_restricted secreg-g05ib secreg-g05ib

    # Seeing the inherited bucket is intended, receiving its S3 keys is not.
    out="$(curl -k -s --cert "${INCUS_CONF}/secreg-g05ib.crt" --key "${INCUS_CONF}/secreg-g05ib.key" \
        "https://${INCUS_ADDR}/1.0/storage-pools/${pool}/buckets/secreg-g05ibbkt?project=secreg-g05ib&recursion=1")"
    if ! printf '%s\n' "${out}" | grep -q 'secreg-g05ibbkt'; then
        echo "FAIL: the inheriting project could not see the default project's bucket, test inconclusive" >&2
        printf '  got: %s\n' "${out}" | cut -c1-300 >&2
        rc=1
    fi

    keys="$(printf '%s\n' "${out}" | jq -r '.metadata.keys | length' 2>/dev/null || echo unknown)"
    if [ "${keys}" != "0" ]; then
        echo "FAIL: a restricted certificate received the S3 keys of an inherited bucket (keys: ${keys})" >&2
        printf '  got: %s\n' "${out}" | cut -c1-400 >&2
        rc=1
    fi

    # The bucket list answers the same way.
    list="$(curl -k -s --cert "${INCUS_CONF}/secreg-g05ib.crt" --key "${INCUS_CONF}/secreg-g05ib.key" \
        "https://${INCUS_ADDR}/1.0/storage-pools/${pool}/buckets?project=secreg-g05ib&recursion=2")"
    keys="$(printf '%s\n' "${list}" | jq -r '[.metadata[].keys | length] | add // 0' 2>/dev/null || echo unknown)"
    if [ "${keys}" != "0" ]; then
        echo "FAIL: a recursive bucket list gave a restricted certificate the S3 keys of inherited buckets (keys: ${keys})" >&2
        printf '  got: %s\n' "${list}" | cut -c1-400 >&2
        rc=1
    fi

    # The dedicated keys endpoint stays refused, as it always was.
    secreg_cert_forbidden secreg-g05ib "/1.0/storage-pools/${pool}/buckets/secreg-g05ibbkt/keys?project=secreg-g05ib" || rc=1

    incus config trust remove "$(cert_fingerprint "${INCUS_CONF}/secreg-g05ib.crt")"
    rm -f "${INCUS_CONF}/secreg-g05ib.crt" "${INCUS_CONF}/secreg-g05ib.key"
    incus project delete secreg-g05ib
    incus storage bucket delete "${pool}" secreg-g05ibbkt
    incus config unset core.storage_buckets_address
    incus storage delete "${pool}"
    umount "${SECREG_G02_MNT}" 2>/dev/null || true
    deconfigure_loop_device "${SECREG_G02_LOOP_FILE}" "${SECREG_G02_LOOP_DEV}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/instance: Only render regular files as templates"
test_security_regression_template_device_node() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local work ex f lf ld maj min rc out

    work="${INCUS_DIR}/secreg-g05tdn"
    rm -rf "${work}"
    mkdir -p "${work}/ex"
    ex="${work}/ex"
    rc=0

    # A loop device stands in for a host disk.
    configure_loop_device lf ld
    printf 'SECREG-TEMPLATE-DEVICE' | dd of="${ld}" conv=notrunc status=none
    maj="$(printf '%d' "0x$(stat -c '%t' "${ld}")")"
    min="$(printf '%d' "0x$(stat -c '%T' "${ld}")")"

    # An image whose template file is a block device node rather than a regular file.
    incus image export testimage "${work}/base"
    f="$(find "${work}" -maxdepth 1 -name 'base*' | head -1)"
    tar xf "${f}" -C "${ex}"
    jq '.templates["/secreg-rendered"] = {"when":["create"],"create_only":false,"template":"secreg.tpl","properties":{}}' \
        "${ex}/metadata.yaml" > "${work}/metadata.yaml"
    mv "${work}/metadata.yaml" "${ex}/metadata.yaml"
    mkdir -p "${ex}/templates"
    mknod "${ex}/templates/secreg.tpl" b "${maj}" "${min}"
    tar cf "${work}/tdn.tar" -C "${ex}" .
    rm -rf "${ex}"

    if incus image import "${work}/tdn.tar" --alias secreg-g05tdn; then
        out="$(incus init secreg-g05tdn secreg-g05tdn 2>&1 < /dev/null)" || true

        if [ -e "${INCUS_DIR}/containers/secreg-g05tdn/rootfs/secreg-rendered" ] &&
            grep -q SECREG-TEMPLATE-DEVICE "${INCUS_DIR}/containers/secreg-g05tdn/rootfs/secreg-rendered" 2>/dev/null; then
            echo "FAIL: a block device node used as a template was read as the host device" >&2
            rc=1
        fi

        if ! secreg_incus info >/dev/null 2>&1; then
            echo "FAIL: a block device node used as a template crashed the daemon" >&2
            rc=1
        fi

        incus delete -f secreg-g05tdn 2>/dev/null || true
        incus image delete secreg-g05tdn 2>/dev/null || true
    fi

    deconfigure_loop_device "${lf}" "${ld}"
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/storage: Only refresh dependent volumes owned by the instance"
test_security_regression_dependent_disk_refresh() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pool custom out rc refreshed i busy

    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"
    pool="secreg-drf"
    custom="${INCUS_DIR}/storage-pools/${pool}/custom"
    rc=0

    # A project with its own volumes stands in for the target server.
    incus storage create "${pool}" dir
    incus project create secreg-drf -c features.images=false -c features.storage.volumes=true
    incus profile device add default root disk path=/ pool="${pool}" --project secreg-drf

    incus init testimage secreg-drf-src -s "${pool}"
    incus copy secreg-drf-src localhost:secreg-drf-dst --target-project secreg-drf

    # The source gains a dependent disk named like an unrelated volume of the target.
    incus storage volume create "${pool}" secreg-drf-vol
    incus config device add secreg-drf-src data disk pool="${pool}" source=secreg-drf-vol path=/mnt/secreg dependent=true
    echo source > "${custom}/default_secreg-drf-vol/marker"
    incus storage volume create "${pool}" secreg-drf-vol --project secreg-drf
    echo unrelated-target > "${custom}/secreg-drf_secreg-drf-vol/marker"

    refreshed=0
    out="$(incus copy secreg-drf-src localhost:secreg-drf-dst --target-project secreg-drf --refresh 2>&1)" && refreshed=1
    if [ "$(cat "${custom}/secreg-drf_secreg-drf-vol/marker" 2>/dev/null)" != "unrelated-target" ]; then
        echo "FAIL: a refresh overwrote an unrelated target volume named like a new dependent volume of the source" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif [ "${refreshed}" = 1 ]; then
        echo "FAIL: a refresh accepted an unrelated target volume as a new dependent volume" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif ! { printf '%s\n' "${out}"; cat "${INCUS_DIR}/incus.log"; } | grep -qF "already exists and isn't a dependent volume of the instance"; then
        # The client may report the source side of the failure instead.
        echo "FAIL: the refresh was refused but not for the existing target volume" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # With the name free, the refresh brings the new dependent volume along.
    if [ "${rc}" = 0 ]; then
        incus storage volume delete "${pool}" secreg-drf-vol --project secreg-drf

        # The source's migration operation takes a moment to wind down after a refusal.
        refreshed=0
        i=0
        while [ "${i}" -lt 10 ]; do
            out="$(incus copy secreg-drf-src localhost:secreg-drf-dst --target-project secreg-drf --refresh 2>&1)" && refreshed=1
            if [ "${refreshed}" = 1 ]; then
                break
            fi

            sleep 1
            i=$((i + 1))
        done

        if [ "${refreshed}" = 0 ]; then
            echo "FAIL: a refresh could not bring along a new dependent volume of the source" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif [ "$(cat "${custom}/secreg-drf_secreg-drf-vol/marker" 2>/dev/null)" != "source" ]; then
            echo "FAIL: a refresh did not transfer the new dependent volume of the source" >&2
            rc=1
        fi
    fi

    # The volume now belongs to the target instance, so later refreshes update it.
    if [ "${rc}" = 0 ]; then
        echo source-updated > "${custom}/default_secreg-drf-vol/marker"
        if ! out="$(incus copy secreg-drf-src localhost:secreg-drf-dst --target-project secreg-drf --refresh 2>&1)"; then
            echo "FAIL: a refresh of an instance with its own dependent volume failed" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif [ "$(cat "${custom}/secreg-drf_secreg-drf-vol/marker" 2>/dev/null)" != "source-updated" ]; then
            echo "FAIL: a refresh did not update the instance's own dependent volume" >&2
            rc=1
        fi
    fi

    # A refresh can't point the dependent disk at another existing volume of the target either.
    if [ "${rc}" = 0 ]; then
        incus storage volume create "${pool}" secreg-drf-other --project secreg-drf
        echo unrelated-target > "${custom}/secreg-drf_secreg-drf-other/marker"

        refreshed=0
        out="$(incus copy secreg-drf-src localhost:secreg-drf-dst --target-project secreg-drf --refresh -d data,source=secreg-drf-other 2>&1)" && refreshed=1
        if [ "$(cat "${custom}/secreg-drf_secreg-drf-other/marker" 2>/dev/null)" != "unrelated-target" ]; then
            echo "FAIL: a refresh overwrote an existing target volume its dependent disk was pointed at" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif [ "${refreshed}" = 1 ]; then
            echo "FAIL: a refresh moved a dependent disk to an existing target volume" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif ! printf '%s\n' "${out}" | grep -qF "Refresh can't move a dependent disk to existing volume"; then
            echo "FAIL: the refresh was refused but not for the re-pointed dependent disk" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi
    fi

    # Dependent volumes go away with their instance, the others are left behind.
    incus delete -f secreg-drf-dst --project secreg-drf 2>/dev/null || true
    i=0
    busy=1
    while [ "${i}" -lt 30 ]; do
        if incus delete -f secreg-drf-src 2>/dev/null; then
            busy=0
            break
        fi

        sleep 1
        i=$((i + 1))
    done

    incus storage volume delete "${pool}" secreg-drf-vol 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-drf-vol --project secreg-drf 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-drf-other --project secreg-drf 2>/dev/null || true
    incus profile device remove default root --project secreg-drf || true
    incus project delete secreg-drf || true
    incus storage delete "${pool}" || true

    if [ "${busy}" = 1 ]; then
        echo "FAIL: the source instance stayed busy after the refreshes ended" >&2
        rc=1
    fi

    secreg_assert_alive
    return "${rc}"
}

# Covers the backup import part of "incusd/profiles: Check project restrictions before validating a new profile"
test_security_regression_backup_import_order() {
    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pool work out rc imported

    pool="$(incus profile device get default root pool)"
    work="${INCUS_DIR}/secreg-bio"
    rm -rf "${work}"
    mkdir -p "${work}"
    rc=0

    incus init testimage secreg-bio
    incus export secreg-bio "${work}/backup.tar" --instance-only --compression none
    incus delete -f secreg-bio

    # Restricted projects only get disks backed by a pool.
    incus project create secreg-bio -c features.images=false -c restricted=true
    incus profile device add default root disk path=/ pool="${pool}" --project secreg-bio

    # A device override adds a host path disk, the refusal must not tell whether that path exists.
    imported=0
    out="$(secreg_incus import "${work}/backup.tar" --project secreg-bio -d hostdir,type=disk -d "hostdir,source=${work}/src" -d hostdir,path=/mnt/secreg 2>&1)" && imported=1
    incus delete -f secreg-bio --project secreg-bio 2>/dev/null || true
    if [ "${imported}" = 1 ]; then
        echo "FAIL: a backup import added a host path disk to an instance of a restricted project" >&2
        rc=1
    elif printf '%s\n' "${out}" | grep -qF "Missing source path"; then
        echo "FAIL: a backup import validated a host path before checking the project restrictions" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -qF "Attaching disks not backed by a pool is forbidden"; then
        echo "FAIL: the backup import was refused but not for the project restrictions" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # An existing path gets the very same answer.
    mkdir "${work}/src"
    imported=0
    out="$(secreg_incus import "${work}/backup.tar" --project secreg-bio -d hostdir,type=disk -d "hostdir,source=${work}/src" -d hostdir,path=/mnt/secreg 2>&1)" && imported=1
    incus delete -f secreg-bio --project secreg-bio 2>/dev/null || true
    if [ "${imported}" = 1 ] || ! printf '%s\n' "${out}" | grep -qF "Attaching disks not backed by a pool is forbidden"; then
        echo "FAIL: a backup import with an existing host path disk was not refused for the project restrictions" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # Sanity: the same import is fine outside of restricted projects.
    if ! out="$(secreg_incus import "${work}/backup.tar" -d hostdir,type=disk -d "hostdir,source=${work}/src" -d hostdir,path=/mnt/secreg 2>&1)"; then
        echo "FAIL: the backup could not be imported with a device override into an unrestricted project" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif [ "$(incus config device get secreg-bio hostdir source)" != "${work}/src" ]; then
        echo "FAIL: the device override was not applied to the imported instance" >&2
        rc=1
    fi

    incus delete -f secreg-bio 2>/dev/null || true
    incus profile device remove default root --project secreg-bio || true
    incus project delete secreg-bio || true
    rm -rf "${work}"

    secreg_assert_alive
    return "${rc}"
}

# Covers the snapshot restore part of "incusd/profiles: Validate changed OVN NICs of instances on other cluster members"
test_security_regression_snapshot_restore_route() {
    # shellcheck disable=SC2039,3043
    local rc out restored

    if ! secreg_ovn_supported; then
        return
    fi

    ensure_import_testimage
    rc=0
    secreg_ovn_uplink

    incus network create secreg-ovn1 --type=ovn network=secreg-up ipv4.address=10.211.0.1/24 ipv4.nat=true ipv6.address=none

    # A snapshot remembers an external route the instance has since given up.
    incus init testimage secreg-ovnr1
    incus config device add secreg-ovnr1 eth0 nic network=secreg-ovn1 name=eth0 ipv4.routes.external=10.210.1.64/26
    incus snapshot create secreg-ovnr1 snap0
    incus config device unset secreg-ovnr1 eth0 ipv4.routes.external

    # Another instance now holds that route.
    incus init testimage secreg-ovnr2
    incus config device add secreg-ovnr2 eth0 nic network=secreg-ovn1 name=eth0 ipv4.routes.external=10.210.1.64/26

    restored=0
    out="$(incus snapshot restore secreg-ovnr1 snap0 2>&1)" && restored=1
    if [ "${restored}" = 1 ] || [ "$(incus config device get secreg-ovnr1 eth0 ipv4.routes.external)" = "10.210.1.64/26" ]; then
        echo "FAIL: a snapshot restore brought back an external route held by another instance" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -qF 'External subnet "10.210.1.64/26" overlaps with another network or NIC'; then
        echo "FAIL: the snapshot restore was refused but not for the external route" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # The restore goes through once the route is free again.
    incus delete -f secreg-ovnr2
    if [ "${rc}" = 0 ]; then
        if ! out="$(incus snapshot restore secreg-ovnr1 snap0 2>&1)"; then
            echo "FAIL: a snapshot with a free external route could not be restored" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif [ "$(incus config device get secreg-ovnr1 eth0 ipv4.routes.external)" != "10.210.1.64/26" ]; then
            echo "FAIL: the restored snapshot is missing its external route" >&2
            rc=1
        fi
    fi

    incus delete -f secreg-ovnr1
    incus network delete secreg-ovn1
    incus network delete secreg-up

    secreg_assert_alive
    return "${rc}"
}

# secreg_compressors DIR WANT
# Waits for WANT stand-in compressors, leaves extra ones time to show up and prints how many run.
secreg_compressors() {
    # shellcheck disable=SC2039,3043
    local i

    i=0
    while [ "$(find "${1}" -type f | wc -l)" -lt "${2}" ] && [ "${i}" -lt 300 ]; do
        sleep 0.2
        i=$((i + 1))
    done

    sleep 5
    find "${1}" -type f | wc -l
}

# Covers "incusd: Limit running compressors and drop stalled direct exports"
test_security_regression_compressor_limit() {
    # shellcheck disable=SC2039,3043
    local work dir oldpath slots count rc i pid pids

    work="${TEST_DIR}/secreg-cmp"
    rm -rf "${work}"
    mkdir -p "${work}/bin" "${work}/run" "${work}/out"
    rc=0

    # Stand-in for lzma which records that it runs and holds its slot until released.
    cat > "${work}/bin/lzma" << EOF
#!/bin/sh
: > "${work}/run/\$\$"
while [ ! -e "${work}/release" ]; do
    sleep 0.2
done
exec cat
EOF
    chmod +x "${work}/bin/lzma"

    dir="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${dir}"
    oldpath="${PATH}"
    PATH="${work}/bin:${PATH}"
    spawn_incus "${dir}" true
    PATH="${oldpath}"

    # The daemon runs at most max(4, CPUs / 2) compressors, all but one of them for a single project.
    slots=$(($(nproc) / 2))
    if [ "${slots}" -lt 4 ]; then
        slots=4
    fi

    INCUS_DIR="${dir}" incus storage create secreg-cmp dir
    INCUS_DIR="${dir}" incus project create secreg-cmp -c features.storage.volumes=true

    # More exports than there are slots, all from the default project.
    pids=""
    i=0
    while [ "${i}" -le "${slots}" ]; do
        INCUS_DIR="${dir}" incus storage volume create secreg-cmp "v${i}"
        INCUS_DIR="${dir}" secreg_incus storage volume export secreg-cmp "v${i}" "${work}/out/v${i}.tar" --compression lzma > "${work}/out/v${i}.log" 2>&1 &
        pids="${pids} $!"
        i=$((i + 1))
    done

    count="$(secreg_compressors "${work}/run" "$((slots - 1))")"
    echo "==> compressor_limit: ${count} compressors running for one project (${slots} slots)"
    if [ "${count}" -gt "$((slots - 1))" ]; then
        echo "FAIL: a single project ran ${count} compressors at once, leaving no slot to other projects" >&2
        rc=1
    elif [ "${count}" -lt "$((slots - 1))" ]; then
        echo "FAIL: only ${count} of the expected $((slots - 1)) compressors started" >&2
        rc=1
    fi

    # Another project gets the remaining slot, and no more than that.
    if [ "${rc}" = 0 ]; then
        for i in 0 1; do
            INCUS_DIR="${dir}" incus storage volume create secreg-cmp "w${i}" --project secreg-cmp
            INCUS_DIR="${dir}" secreg_incus storage volume export secreg-cmp "w${i}" "${work}/out/w${i}.tar" --project secreg-cmp --compression lzma > "${work}/out/w${i}.log" 2>&1 &
            pids="${pids} $!"
        done

        count="$(secreg_compressors "${work}/run" "${slots}")"
        echo "==> compressor_limit: ${count} compressors running for two projects (${slots} slots)"
        if [ "${count}" -gt "${slots}" ]; then
            echo "FAIL: ${count} compressors ran at once on a server with ${slots} slots" >&2
            rc=1
        elif [ "${count}" -lt "${slots}" ]; then
            echo "FAIL: a second project did not get the slot left by the first one" >&2
            rc=1
        fi
    fi

    # Queued exports complete once slots free up.
    : > "${work}/release"
    for pid in ${pids}; do
        if ! wait "${pid}"; then
            echo "FAIL: an export waiting for a compressor slot failed" >&2
            rc=1
        fi
    done

    if [ "${rc}" != 0 ]; then
        cat "${work}"/out/*.log >&2 || true
    fi

    i=0
    while [ "${i}" -le "${slots}" ]; do
        INCUS_DIR="${dir}" incus storage volume delete secreg-cmp "v${i}" || true
        i=$((i + 1))
    done

    INCUS_DIR="${dir}" incus storage volume delete secreg-cmp w0 --project secreg-cmp 2>/dev/null || true
    INCUS_DIR="${dir}" incus storage volume delete secreg-cmp w1 --project secreg-cmp 2>/dev/null || true
    INCUS_DIR="${dir}" incus project delete secreg-cmp || true
    INCUS_DIR="${dir}" incus storage delete secreg-cmp || true
    kill_incus "${dir}"
    rm -rf "${work}"

    return "${rc}"
}

# Covers "incusd/instances: Add discarding dirty bitmaps as a repair action" and the
# metadata image size limit of "incusd/mirror: Limit the files seeded into a VM's run path"
test_security_regression_discard_bitmaps_repair() {
    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to run virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to run virtual machines"
        return
    fi

    # shellcheck disable=SC2039,3043
    local vm dir img out rc started

    vm="secreg-dbm"
    rc=0
    secreg_tiny_vm "${vm}"
    dir="${INCUS_DIR}/storage-pools/${vm}/virtual-machines/${vm}/image_metadata"

    # A first run leaves the metadata image of the root disk behind.
    incus start "${vm}" < /dev/null
    incus stop -f "${vm}"

    # Grow it past anything the dirty bitmaps of such a disk can take.
    mkdir -p "${dir}"
    img="$(find "${dir}" -maxdepth 1 -name '*.qcow2' | head -n1)"
    if [ -z "${img}" ]; then
        img="${dir}/root.qcow2"
    fi

    head -c 67108864 /dev/zero | tr '\0' x >> "${img}"

    started=0
    out="$(secreg_incus start "${vm}" 2>&1 < /dev/null)" && started=1
    if [ "${started}" = 1 ]; then
        echo "FAIL: a virtual machine loaded an oversized saved metadata image" >&2
        rc=1
    elif ! printf '%s\n' "${out}" | grep -F "larger than expected" | grep -qF "discard-bitmaps"; then
        echo "FAIL: an oversized metadata image was not refused with a pointer to the discard-bitmaps repair action" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus stop -f "${vm}" 2>/dev/null || true

    # The repair action drops the images and lets the instance start again.
    if [ "${rc}" = 0 ]; then
        if ! out="$(secreg_incus low-level repair "${vm}" discard-bitmaps 2>&1)"; then
            echo "FAIL: the discard-bitmaps repair action failed" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif [ -e "${img}" ]; then
            echo "FAIL: the discard-bitmaps repair action left the saved metadata image behind" >&2
            rc=1
        elif ! out="$(secreg_incus start "${vm}" 2>&1 < /dev/null)"; then
            echo "FAIL: the virtual machine did not start after its dirty bitmaps were discarded" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        elif secreg_incus low-level repair "${vm}" discard-bitmaps > /dev/null 2>&1; then
            echo "FAIL: the dirty bitmaps of a running virtual machine were discarded" >&2
            rc=1
        fi
    fi

    secreg_tiny_vm_cleanup "${vm}"
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# secreg_index_header_err SIZE
# Sends an index header frame of SIZE bytes to a push-mode migration target and prints the operation error.
secreg_index_header_err() {
    # shellcheck disable=SC2039,3043
    local out opID control fs

    out="$(secreg_incus query -X POST --data "{\"name\":\"secreg-g07idx\",\"architecture\":\"$(uname -m)\",\"source\":{\"type\":\"migration\",\"mode\":\"push\"}}" /1.0/instances)"
    opID="$(printf '%s\n' "${out}" | jq -r '.id')"
    control="$(printf '%s\n' "${out}" | jq -r '.metadata.control')"
    fs="$(printf '%s\n' "${out}" | jq -r '.metadata.fs')"

    if [ "${control}" = "null" ] || [ "${fs}" = "null" ]; then
        echo "FAIL: the push migration operation did not return its secrets" >&2
        printf '  got: %s\n' "${out}" >&2
        return 1
    fi

    secreg-ws/secreg-ws "wss://${INCUS_ADDR}/1.0/operations/${opID}/websocket" "index=${1}" "${control}" "${fs}" >&2 || true
    curl -s --unix-socket "${INCUS_DIR}/unix.socket" "incus/1.0/operations/${opID}/wait" | jq -r '.metadata.err'
    incus delete -f secreg-g07idx >/dev/null 2>&1 || true
}

# Covers "incusd/storage: Limit the size of migration header frames"
test_security_regression_migration_header_size() {
    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"

    # shellcheck disable=SC2039,3043
    local err rc

    rc=0

    # The index header sent on the filesystem websocket was read into memory without a bound.
    (
        cd secreg-ws || return
        go build -tags netgo -buildvcs=false ./...
    )

    # A small frame reaches the index header parser, so the offer does negotiate it.
    err="$(secreg_index_header_err 16)"
    if printf '%s\n' "${err}" | grep -qF "exceeds the maximum size"; then
        echo "FAIL: a small migration index header was refused as oversized" >&2
        printf '  got: %s\n' "${err}" >&2
        rc=1
    elif ! printf '%s\n' "${err}" | grep -qF "migration index header"; then
        echo "FAIL: the migration target did not read an index header, test inconclusive" >&2
        printf '  got: %s\n' "${err}" >&2
        rc=1
    fi

    # One frame past the protocol maximum.
    if [ "${rc}" = 0 ]; then
        err="$(secreg_index_header_err $((40 * 1024 * 1024)))"
        if ! printf '%s\n' "${err}" | grep -F "migration index header" | grep -qF "exceeds the maximum size"; then
            echo "FAIL: an oversized migration index header was not refused" >&2
            printf '  got: %s\n' "${err}" >&2
            rc=1
        fi
    fi

    rm -f secreg-ws/secreg-ws
    secreg_assert_alive
    [ "${rc}" = 0 ]
}

# Covers "incusd: Filter the used_by of projects, address sets and network peers"
test_security_regression_used_by_filter() {
    # shellcheck disable=SC2039,3043
    local poolName out rc

    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"

    poolName="$(incus profile device get default root pool)"
    rc=0

    # The used_by of address sets and projects listed entities the caller can't view.
    incus network address-set create secreg-g07set
    incus network address-set add secreg-g07set 192.0.2.9
    incus network acl create secreg-g07hidacl
    incus network acl rule add secreg-g07hidacl ingress action=allow "source=\\\$secreg-g07set"

    incus project create secreg-g07ubp -c features.images=false
    incus profile create secreg-g07hidprof --project secreg-g07ubp
    incus init --empty secreg-g07hidinst --project secreg-g07ubp -s "${poolName}"

    # The user may view the address set and the project, not what uses them.
    cat << EOF | secreg_authz_start
def authorize(details, object, entitlement):
  if details.Username == 'secreg-g01':
    return entitlement == 'can_view' and object in ['server:incus', 'project:secreg-g07ubp', 'network_address_set:default/secreg-g07set']
  return True
EOF

    out="$(secreg_bearer GET /1.0/network-address-sets/secreg-g07set)"
    if printf '%s\n' "${out}" | grep -q "secreg-g07hid"; then
        echo "FAIL: an address set's used_by shows a network ACL the user can't view" >&2
        rc=1
    fi

    # The address set itself is visible, so the above isn't a blanket refusal.
    if ! printf '%s\n' "${out}" | grep -q '"name":"secreg-g07set"'; then
        echo "FAIL: the user can't view the address set, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_bearer GET "/1.0/network-address-sets?recursion=1")"
    if printf '%s\n' "${out}" | grep -q "secreg-g07hid"; then
        echo "FAIL: the address set list's used_by shows a network ACL the user can't view" >&2
        rc=1
    fi

    if ! printf '%s\n' "${out}" | grep -q '"name":"secreg-g07set"'; then
        echo "FAIL: the user can't list the address set, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_bearer GET /1.0/projects/secreg-g07ubp)"
    if printf '%s\n' "${out}" | grep -q "secreg-g07hid"; then
        echo "FAIL: a project's used_by shows entities the user can't view" >&2
        rc=1
    fi

    if ! printf '%s\n' "${out}" | grep -q '"name":"secreg-g07ubp"'; then
        echo "FAIL: the user can't view the project, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(secreg_bearer GET "/1.0/projects?recursion=1")"
    if printf '%s\n' "${out}" | grep -q "secreg-g07hid"; then
        echo "FAIL: the project list's used_by shows entities the user can't view" >&2
        rc=1
    fi

    if ! printf '%s\n' "${out}" | grep -q '"name":"secreg-g07ubp"'; then
        echo "FAIL: the user can't list the project, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    # The administrator still sees them.
    out="$(incus query /1.0/network-address-sets/secreg-g07set)"
    if ! printf '%s\n' "${out}" | grep -q "/1.0/network-acls/secreg-g07hidacl"; then
        echo "FAIL: the administrator doesn't see the network ACL using the address set" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    out="$(incus query /1.0/projects/secreg-g07ubp)"
    if ! printf '%s\n' "${out}" | grep -q "/1.0/instances/secreg-g07hidinst" || ! printf '%s\n' "${out}" | grep -q "/1.0/profiles/secreg-g07hidprof"; then
        echo "FAIL: the administrator doesn't see the instance and profile using the project" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    secreg_authz_stop
    incus delete -f secreg-g07hidinst --project secreg-g07ubp
    incus profile delete secreg-g07hidprof --project secreg-g07ubp
    incus project delete secreg-g07ubp
    incus network acl delete secreg-g07hidacl
    incus network address-set delete secreg-g07set

    [ "${rc}" = "0" ]
}

# Covers "client/oci: Limit the size of the image copied from the registry"
test_security_regression_oci_staged_budget() {
    if ! command -v skopeo > /dev/null 2>&1 || ! command -v umoci > /dev/null 2>&1; then
        echo "==> SKIP: skopeo and umoci needed for OCI images"
        export TEST_UNMET_REQUIREMENT="skopeo and umoci needed for OCI images"
        return
    fi

    # shellcheck disable=SC2039,3043
    local work port req out rc arch i registry sent

    rc=0
    work="${TEST_DIR}/secreg-g108-ocistaged"
    rm -rf "${work}"
    mkdir -p "${work}"
    port="$(local_tcp_port)"

    case "$(uname -m)" in
        x86_64) arch="amd64" ;;
        aarch64) arch="arm64" ;;
        *) arch="$(uname -m)" ;;
    esac

    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
        -keyout "${work}/server.key" -out "${work}/server.crt" -days 1 -subj "/CN=secreg-g108" \
        -addext "subjectAltName=IP:127.0.0.1" >/dev/null 2>&1

    # A registry declaring a 1kB layer and sending 256MiB for it, at about 80MiB/s.
    # The data is random as skopeo compresses what isn't already.
    python3 - "${work}" "${port}" "${arch}" <<'EOF' 9>&- &
import hashlib, http.server, json, os, socketserver, ssl, sys, time
work, port, arch = sys.argv[1:4]
blobs = {}

def put(data):
    digest = "sha256:" + hashlib.sha256(data).hexdigest()
    blobs[digest] = data
    return digest

layer_digest = "sha256:" + hashlib.sha256(b"secreg").hexdigest()
config = json.dumps({
    "architecture": arch, "os": "linux", "created": "2026-01-01T00:00:00Z",
    "config": {"Cmd": ["/big"]},
    "rootfs": {"type": "layers", "diff_ids": [layer_digest]},
    "history": [{"created": "2026-01-01T00:00:00Z", "created_by": "secreg"}],
}).encode()
config_digest = put(config)
mtype = "application/vnd.oci.image.manifest.v1+json"
manifest = json.dumps({
    "schemaVersion": 2, "mediaType": mtype,
    "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": config_digest, "size": len(config)},
    "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": layer_digest, "size": 1024}],
}).encode()
manifest_digest = put(manifest)
total = 256 * 1024 * 1024
chunk = os.urandom(4 * 1024 * 1024)

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def _send(self, code, ctype, body, digest=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Docker-Distribution-API-Version", "registry/2.0")
        if digest:
            self.send_header("Docker-Content-Digest", digest)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def _big(self):
        self.send_response(200)
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(total))
        self.send_header("Docker-Distribution-API-Version", "registry/2.0")
        self.end_headers()
        if self.command == "HEAD":
            return
        sent = 0
        try:
            while sent < total:
                self.wfile.write(chunk)
                sent += len(chunk)
                time.sleep(0.05)
        except OSError:
            pass
        with open(os.path.join(work, "sent"), "w") as f:
            f.write(str(sent))

    def do_GET(self):
        parts = self.path.split("?")[0].strip("/").split("/")
        if parts == ["v2"]:
            self._send(200, "application/json", b"{}")
        elif len(parts) >= 4 and parts[-2] == "manifests":
            self._send(200, mtype, manifest, manifest_digest)
        elif len(parts) >= 4 and parts[-2] == "blobs" and parts[-1] == layer_digest:
            self._big()
        elif len(parts) >= 4 and parts[-2] == "blobs" and parts[-1] in blobs:
            self._send(200, "application/octet-stream", blobs[parts[-1]], parts[-1])
        else:
            self._send(404, "application/json", b'{"errors":[{"code":"NAME_UNKNOWN"}]}')

    do_HEAD = do_GET

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

httpd = S(("127.0.0.1", int(port)), H)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(os.path.join(work, "server.crt"), os.path.join(work, "server.key"))
httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
open(os.path.join(work, "ready"), "w").close()
httpd.serve_forever()
EOF
    registry=$!

    i=0
    while [ ! -e "${work}/ready" ] && [ "${i}" -lt 300 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    secreg_oci_trust "${work}/server.crt"

    req="{\"source\":{\"type\":\"image\",\"mode\":\"pull\",\"protocol\":\"oci\",\"server\":\"https://127.0.0.1:${port}\",\"alias\":\"secreg\"}}"

    incus project create secreg-g108ocia -c features.profiles=false
    incus project create secreg-g108ocib -c features.profiles=false -c limits.disk=32MiB

    # Without a limit the whole layer is fetched before the pull fails.
    if out="$(secreg_incus query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g108ocia" 2>&1)"; then
        echo "FAIL: an OCI image with a mismatched layer was accepted, test inconclusive" >&2
        rc=1
    fi

    # The registry records what it sent once the connection is done.
    i=0
    while [ ! -s "${work}/sent" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done

    sent="$(cat "${work}/sent" 2>/dev/null || echo 0)"
    if [ "${sent}" -lt $((256 * 1024 * 1024)) ]; then
        echo "FAIL: the test registry's layer wasn't fetched without a limit, test inconclusive" >&2
        printf '  got: %s (%s bytes sent)\n' "${out}" "${sent}" >&2
        rc=1
    fi

    rm -f "${work}/sent"

    # With a 32MiB limit the copy must stop well before the end of the layer.
    if [ "${rc}" = 0 ]; then
        if out="$(secreg_incus query --wait -X POST --data "${req}" "/1.0/images?project=secreg-g108ocib" 2>&1)"; then
            echo "FAIL: an OCI image with a mismatched layer was accepted in a project limited to 32MiB" >&2
            rc=1
        elif ! printf '%s\n' "${out}" | grep -q "OCI image exceeds the allowed size"; then
            echo "FAIL: a project limited to 32MiB had an OCI layer of 256MiB copied to the host" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi

        # Give the registry a moment to notice the closed connection.
        i=0
        while [ ! -s "${work}/sent" ] && [ "${i}" -lt 100 ]; do
            sleep 0.1
            i=$((i + 1))
        done

        sent="$(cat "${work}/sent" 2>/dev/null || echo $((256 * 1024 * 1024)))"
        if [ "${sent}" -ge $((128 * 1024 * 1024)) ]; then
            echo "FAIL: ${sent} bytes of an OCI layer were fetched for a project limited to 32MiB" >&2
            rc=1
        fi
    fi

    incus project delete secreg-g108ocia
    incus project delete secreg-g108ocib
    kill "${registry}" 2>/dev/null || true
    wait "${registry}" 2>/dev/null || true
    secreg_oci_trust
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/storage: Check the config of dependent volumes received through migration"
test_security_regression_dependent_volume_config() {
    if ! command -v lvcreate > /dev/null 2>&1; then
        echo "==> SKIP: LVM needed for volumes taking block.create_options"
        export TEST_UNMET_REQUIREMENT="LVM needed for volumes taking block.create_options"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pool out rc

    # shellcheck disable=SC2153
    ensure_has_localhost_remote "${INCUS_ADDR}"
    pool="secreg-dvc"
    rc=0

    # A restricted project with its own volumes stands in for the target server (pull mode is refused there).
    incus storage create "${pool}" lvm size=2GiB volume.size=64MiB
    incus project create secreg-dvc -c features.images=false -c features.storage.volumes=true
    incus profile device add default root disk path=/ pool="${pool}" --project secreg-dvc
    incus project set secreg-dvc restricted=true

    incus init testimage secreg-dvc-src -s "${pool}"
    incus storage volume create "${pool}" secreg-dvc-vol
    incus config device add secreg-dvc-src data disk pool="${pool}" source=secreg-dvc-vol path=/mnt/secreg dependent=true

    # An instance with a plain dependent volume can be received.
    if ! out="$(incus copy secreg-dvc-src localhost:secreg-dvc-ok --target-project secreg-dvc --mode push 2>&1)"; then
        echo "FAIL: an instance with a dependent volume couldn't be copied to a restricted project, test inconclusive" >&2
        printf '  got: %s\n' "${out}" >&2
        rc=1
    fi

    incus delete -f secreg-dvc-ok --project secreg-dvc 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-dvc-vol --project secreg-dvc 2>/dev/null || true

    # The source's volume config must go through the restrictions of the target project.
    incus storage volume set "${pool}" secreg-dvc-vol block.create_options="-L secreg"

    if [ "${rc}" = 0 ]; then
        if out="$(incus copy secreg-dvc-src localhost:secreg-dvc-dst --target-project secreg-dvc --mode push 2>&1)"; then
            echo "FAIL: a restricted project received a dependent volume with block.create_options set" >&2
            rc=1
        elif ! printf '%s\n' "${out}" | grep -qF '"block.create_options" cannot be set in a restricted project'; then
            echo "FAIL: the copy was refused but not for the dependent volume's config" >&2
            printf '  got: %s\n' "${out}" >&2
            rc=1
        fi

        if [ "$(incus storage volume get "${pool}" secreg-dvc-vol block.create_options --project secreg-dvc 2>/dev/null)" != "" ]; then
            echo "FAIL: a volume of a restricted project has block.create_options set" >&2
            rc=1
        fi
    fi

    incus delete -f secreg-dvc-dst --project secreg-dvc 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-dvc-vol --project secreg-dvc 2>/dev/null || true
    incus delete -f secreg-dvc-src
    incus storage volume delete "${pool}" secreg-dvc-vol 2>/dev/null || true
    incus project set secreg-dvc restricted=false
    incus profile device remove default root --project secreg-dvc
    incus project delete secreg-dvc
    incus storage delete "${pool}"

    [ "${rc}" = 0 ]
}

# secreg_tls_peer <work> <port> <cert name> [<cert name after the first /1.0>]
# Generates a CA and certificates (a and b self-signed, l from the CA) in <work> if
# missing, then starts a minimal API server logging its requests to <work>/requests.
secreg_tls_peer() {
    # shellcheck disable=SC2039,3043
    local work port i n

    work="${1}"
    port="${2}"

    if [ ! -e "${work}/ca.crt" ]; then
        printf 'subjectAltName=DNS:secreg.test,IP:127.0.0.1\n' > "${work}/ext"
        openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
            -keyout "${work}/ca.key" -out "${work}/ca.crt" -days 1 -subj "/CN=secreg-peer-ca" >/dev/null 2>&1
        for n in a b; do
            openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -sha384 -nodes \
                -keyout "${work}/${n}.key" -out "${work}/${n}.crt" -days 1 -subj "/CN=secreg.test" \
                -addext "subjectAltName=DNS:secreg.test,IP:127.0.0.1" >/dev/null 2>&1
        done

        openssl req -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes \
            -keyout "${work}/l.key" -out "${work}/l.csr" -subj "/CN=secreg.test" >/dev/null 2>&1
        openssl x509 -req -in "${work}/l.csr" -CA "${work}/ca.crt" -CAkey "${work}/ca.key" -CAcreateserial \
            -out "${work}/l.crt" -days 1 -sha384 -extfile "${work}/ext" >/dev/null 2>&1
    fi

    rm -f "${work}/ready" "${work}/requests"
    touch "${work}/requests"

    python3 - "${work}" "${port}" "${3}" "${4:-${3}}" <<'PYEOF' &
import http.server
import json
import os
import socketserver
import ssl
import sys

work, port, first, second = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
state = {"name": first}

def ctx(name):
    c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    c.load_cert_chain(os.path.join(work, name + ".crt"), os.path.join(work, name + ".key"))
    return c

class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _reply(self, metadata):
        body = json.dumps({"type": "sync", "status": "Success", "status_code": 200, "metadata": metadata}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _handle(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        with open(os.path.join(work, "requests"), "a") as f:
            f.write("%s %s %s %s\n" % (state["name"], self.command, self.path, body.decode(errors="replace")))

        path = self.path.split("?")[0]
        if path == "/1.0":
            self._reply({"api_extensions": [], "api_status": "stable", "api_version": "1.0", "auth": "untrusted", "public": False, "auth_methods": ["tls"], "environment": {}})
            state["name"] = second
        elif path == "/1.0/images":
            images = []
            for i, alias in enumerate(["secreg-plain", "victim;touch${IFS}pwned;one", "victim;touch${IFS}pwned;two"]):
                images.append({"fingerprint": "%064x" % (i + 1), "public": True, "aliases": [{"name": alias, "description": ""}], "properties": {}, "architecture": "x86_64", "type": "container"})

            self._reply(images)
        else:
            self._reply({})

    do_GET = _handle
    do_POST = _handle

class S(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def get_request(self):
        sock, addr = self.socket.accept()
        return ctx(state["name"]).wrap_socket(sock, server_side=True), addr

    def handle_error(self, request, client_address):
        pass

httpd = S(("127.0.0.1", port), H)
open(os.path.join(work, "ready"), "w").close()
httpd.serve_forever()
PYEOF
    secreg_peer_pid=$!

    i=0
    while [ ! -e "${work}/ready" ] && [ "${i}" -lt 100 ]; do
        sleep 0.1
        i=$((i + 1))
    done
}

# secreg_tls_peer_stop
secreg_tls_peer_stop() {
    kill "${secreg_peer_pid}" 2> /dev/null || true
    wait "${secreg_peer_pid}" 2> /dev/null || true
}

# Covers "shared/tls: Only trust the pinned server certificate"
test_security_regression_pinned_server_cert() {
    # shellcheck disable=SC2039,3043
    local work port secreg_peer_pid rc

    work="${TEST_DIR}/secreg-pin"
    rm -rf "${work}"
    mkdir -p "${work}/conf/servercerts"
    port="$(local_tcp_port)"
    rc=0

    # The server presents a certificate from a system CA, the client pinned another one.
    secreg_tls_peer "${work}" "${port}" l
    cp "${work}/a.crt" "${work}/conf/servercerts/secreg.crt"
    printf 'default-remote: local\nremotes:\n  secreg:\n    addr: https://127.0.0.1:%s\n    protocol: incus\n    public: true\n' "${port}" > "${work}/conf/config.yml"

    SSL_CERT_FILE="${work}/ca.crt" INCUS_CONF="${work}/conf" incus image list secreg: > "${work}/out" 2>&1 || true
    if grep -q "GET /1.0" "${work}/requests"; then
        echo "FAIL: a CA-signed certificate was accepted in place of the pinned one" >&2
        rc=1
    fi

    secreg_tls_peer_stop

    # The pinned certificate itself still works.
    secreg_tls_peer "${work}" "${port}" a
    INCUS_CONF="${work}/conf" incus image list secreg: > "${work}/out" 2>&1 || true
    if ! grep -q "GET /1.0/images" "${work}/requests"; then
        echo "FAIL: the pinned certificate was refused" >&2
        cat "${work}/out" >&2
        rc=1
    fi

    secreg_tls_peer_stop
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incus/remote: Always check the server certificate against the token"
test_security_regression_remote_token_fingerprint() {
    # shellcheck disable=SC2039,3043
    local work port secreg_peer_pid rc token fp

    work="${TEST_DIR}/secreg-tok"
    rm -rf "${work}"
    mkdir -p "${work}/conf"
    port="$(local_tcp_port)"
    rc=0

    # A token for certificate a used against a CA-valid server presenting another one.
    secreg_tls_peer "${work}" "${port}" l
    fp="$(cert_fingerprint "${work}/a.crt")"
    token="$(printf '{"client_name":"secreg","fingerprint":"%s","addresses":["127.0.0.1:%s"],"secret":"secreg-token-secret","expires_at":"0001-01-01T00:00:00Z"}' "${fp}" "${port}" | base64 -w0)"

    SSL_CERT_FILE="${work}/ca.crt" INCUS_CONF="${work}/conf" incus remote add secreg "${token}" > "${work}/out" 2>&1 < /dev/null || true
    if grep -q "POST /1.0/certificates" "${work}/requests"; then
        echo "FAIL: the token was sent to a server with a different certificate" >&2
        rc=1
    fi

    secreg_tls_peer_stop

    # The matching server still gets it.
    rm -rf "${work}/conf"
    mkdir -p "${work}/conf"
    secreg_tls_peer "${work}" "${port}" a
    INCUS_CONF="${work}/conf" incus remote add secreg "${token}" > "${work}/out" 2>&1 < /dev/null || true
    if ! grep -q "POST /1.0/certificates" "${work}/requests"; then
        echo "FAIL: the token wasn't sent to the server it was issued for" >&2
        cat "${work}/out" >&2
        rc=1
    fi

    secreg_tls_peer_stop
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# secreg_migrate_token <work> <port> <log>
# Runs incus-migrate against the peer, approving its certificate and providing a token.
secreg_migrate_token() {
    # shellcheck disable=SC2039,3043
    local work port token pid prompt i

    work="${1}"
    port="${2}"
    token="$(printf '{"client_name":"secreg","fingerprint":"%s","addresses":["127.0.0.1:%s"],"secret":"secreg-token-secret","expires_at":"0001-01-01T00:00:00Z"}' "$(cert_fingerprint "${work}/a.crt")" "${port}" | base64 -w0)"

    rm -f "${work}/in" "${3}"
    mkfifo "${work}/in"
    exec 8<> "${work}/in"
    INCUS_DIR="${work}/none" incus-migrate < "${work}/in" > "${3}" 2>&1 &
    pid=$!

    # The prompts don't share a reader, so only answer once asked.
    for prompt in "server URL:https://127.0.0.1:${port}" "ok (y/n):y" "authentication mechanism:1" "certificate token:${token}"; do
        i=0
        while ! grep -qF "${prompt%%:*}" "${3}" && kill -0 "${pid}" 2> /dev/null && [ "${i}" -lt 300 ]; do
            sleep 0.1
            i=$((i + 1))
        done

        echo "${prompt#*:}" >&8
    done

    i=0
    while kill -0 "${pid}" 2> /dev/null && [ "${i}" -lt 100 ]; do
        if grep -q "POST /1.0/certificates" "${work}/requests" || grep -qF "What would you like to create" "${3}"; then
            break
        fi

        sleep 0.1
        i=$((i + 1))
    done

    kill "${pid}" 2> /dev/null || true
    wait "${pid}" 2> /dev/null || true
    exec 8>&-
}

# Covers "incus-migrate: Only talk to the approved server certificate"
test_security_regression_migrate_approved_cert() {
    # shellcheck disable=SC2039,3043
    local work port secreg_peer_pid rc

    if ! command -v incus-migrate > /dev/null 2>&1; then
        echo "==> SKIP: incus-migrate not available"
        export TEST_UNMET_REQUIREMENT="incus-migrate not available"
        return
    fi

    work="${TEST_DIR}/secreg-mig"
    rm -rf "${work}"
    mkdir -p "${work}"
    port="$(local_tcp_port)"
    rc=0

    # The server swaps its certificate once the first one got approved.
    secreg_tls_peer "${work}" "${port}" a b
    secreg_migrate_token "${work}" "${port}" "${work}/out"
    if grep -q "POST /1.0/certificates" "${work}/requests"; then
        echo "FAIL: the token was sent to a certificate that was never approved" >&2
        rc=1
    fi

    secreg_tls_peer_stop

    # A server keeping its certificate still gets it.
    secreg_tls_peer "${work}" "${port}" a
    secreg_migrate_token "${work}" "${port}" "${work}/out"
    if ! grep -q "POST /1.0/certificates" "${work}/requests"; then
        echo "FAIL: the token wasn't sent to the approved server" >&2
        cat "${work}/out" >&2
        rc=1
    fi

    secreg_tls_peer_stop
    rm -rf "${work}"

    [ "${rc}" = 0 ]
}

# Covers "incusd/util: Reject CA signed certificates when the CRL isn't current"
test_security_regression_pki_expired_crl() {
    # shellcheck disable=SC2039,3043
    local pki_dir pki_addr pki_work stale current

    secreg_pki_up

    (
        cd "${pki_work}"
        touch index.txt
        echo 01 > crlnumber
        printf '[ca]\ndefault_ca=ca_default\n[ca_default]\ndatabase=index.txt\ncrlnumber=crlnumber\ndefault_md=sha384\ndefault_crl_days=1\n' > ca.cnf
        openssl ca -config ca.cnf -keyfile ca.key -cert ca.crt -gencrl -crlsec 1 -out stale.pem >/dev/null 2>&1
        openssl ca -config ca.cnf -keyfile ca.key -cert ca.crt -gencrl -out current.pem >/dev/null 2>&1
    )

    # A revocation list that's past its next update says nothing about the certificate.
    sleep 2
    shutdown_incus "${pki_dir}"
    cp "${pki_work}/stale.pem" "${pki_dir}/ca.crl"
    respawn_incus "${pki_dir}" true
    stale="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" "https://${pki_addr}/1.0" | jq -r '.metadata.auth')"

    shutdown_incus "${pki_dir}"
    cp "${pki_work}/current.pem" "${pki_dir}/ca.crl"
    respawn_incus "${pki_dir}" true
    current="$(curl -k -s --cert "${pki_work}/c1.crt" --key "${pki_work}/c1.key" "https://${pki_addr}/1.0" | jq -r '.metadata.auth')"

    kill_incus "${pki_dir}"
    rm -rf "${pki_work}"

    if [ "${stale}" = "trusted" ]; then
        echo "FAIL: a CA-signed certificate was trusted on an expired revocation list" >&2
        false
        return
    fi

    if [ "${current}" != "trusted" ]; then
        echo "FAIL: a CA-signed certificate was refused on a current revocation list" >&2
        printf '  got: %s\n' "${current}" >&2
        false
        return
    fi
}

# Covers "incus: Filter shell syntax out of completions"
test_security_regression_completion_syntax() {
    # shellcheck disable=SC2039,3043
    local work port secreg_peer_pid out

    work="${TEST_DIR}/secreg-cmp"
    rm -rf "${work}"
    mkdir -p "${work}/conf/servercerts"
    port="$(local_tcp_port)"

    # A public image server offering aliases carrying shell syntax.
    secreg_tls_peer "${work}" "${port}" a
    cp "${work}/a.crt" "${work}/conf/servercerts/secreg.crt"
    printf 'default-remote: local\nremotes:\n  secreg:\n    addr: https://127.0.0.1:%s\n    protocol: incus\n    public: true\n' "${port}" > "${work}/conf/config.yml"

    # The wrapper appends flags, which would get completed instead.
    out="$(INCUS_CONF="${work}/conf" "$(unset -f incus; command -v incus)" __complete image copy secreg: 2> /dev/null || true)"

    secreg_tls_peer_stop
    rm -rf "${work}"

    if ! printf '%s\n' "${out}" | grep -qxF "secreg:secreg-plain"; then
        echo "FAIL: the image aliases weren't offered as completions" >&2
        printf '  got: %s\n' "${out}" >&2
        false
        return
    fi

    if printf '%s\n' "${out}" | grep -qF "victim;"; then
        echo "FAIL: an alias carrying shell syntax was offered as a completion" >&2
        false
        return
    fi
}

# Covers "incusd/cluster: Keep the original requestor when relaying to a further member"
test_security_regression_cluster_second_relay() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_DIR INCUS_ONE_DIR INCUS_TWO_DIR INCUS_THREE_DIR cert fp body bad control i res

    secreg_cluster_up

    cert="$(sed ':a;N;$!ba;s/\n/\n\n/g' "${INCUS_ONE_DIR}/cluster.crt")"
    setup_clustering_netns 3
    INCUS_THREE_DIR="$(mktemp -d -p "${TEST_DIR}" XXX)"
    chmod +x "${INCUS_THREE_DIR}"
    spawn_incus_and_join_cluster "inc$$3" "inc$$" "${cert}" 3 1 "${INCUS_THREE_DIR}" "${INCUS_ONE_DIR}"

    # Source on the third member, its copy in another project on the second.
    INCUS_DIR="${INCUS_ONE_DIR}" ensure_import_testimage
    INCUS_DIR="${INCUS_ONE_DIR}" incus project create secreg-g06tgt -c features.images=false -c features.profiles=false
    INCUS_DIR="${INCUS_ONE_DIR}" incus init testimage secreg-g06src --target node3
    INCUS_DIR="${INCUS_ONE_DIR}" incus copy secreg-g06src secreg-g06dst --target-project secreg-g06tgt --target node2

    # Two restricted clients, the first one isn't allowed to edit the source.
    for i in a b; do
        gen_cert_and_key "${TEST_DIR}/secreg-g06${i}.key" "${TEST_DIR}/secreg-g06${i}.crt" "secreg-g06${i}.local"
        INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add-certificate "${TEST_DIR}/secreg-g06${i}.crt" --restricted --projects default,secreg-g06tgt
    done

    fp="$(openssl x509 -in "${TEST_DIR}/secreg-g06a.crt" -outform der | sha256sum | cut -d' ' -f1)"
    cat << EOF2 | INCUS_DIR="${INCUS_ONE_DIR}" incus config set authorization.scriptlet=-
def authorize(details, object, entitlement):
  if details.Username == "${fp}" and entitlement == "can_edit" and "secreg-g06src" in object:
    return False
  return True
EOF2
    INCUS_DIR="${INCUS_ONE_DIR}" incus config set authorization.client.tls-restricted=scriptlet

    body="{\"name\":\"secreg-g06dst\",\"type\":\"container\",\"architecture\":\"$(uname -m)\",\"source\":{\"type\":\"copy\",\"source\":\"secreg-g06src\",\"project\":\"default\",\"refresh\":true}}"

    # Refresh through a member, returns "ok" if it went through.
    secreg_g06_refresh() {
        # shellcheck disable=SC2039,3043
        local out op

        out="$(curl -k -s --cert "${TEST_DIR}/secreg-g06${1}.crt" --key "${TEST_DIR}/secreg-g06${1}.key" -X POST -d "${body}" "https://100.64.1.10${2}:8443/1.0/instances?project=secreg-g06tgt&target=node2")"
        op="$(printf '%s\n' "${out}" | jq -r '.operation // empty')"
        if [ -z "${op}" ]; then
            printf '%s\n' "${out}" | jq -r '.error' >&2
            echo denied
            return
        fi

        out="$(curl -k -s --cert "${TEST_DIR}/secreg-g06${1}.crt" --key "${TEST_DIR}/secreg-g06${1}.key" "https://100.64.1.10${2}:8443${op}/wait?timeout=120")"
        if [ "$(printf '%s\n' "${out}" | jq -r '.metadata.status')" = "Success" ]; then
            echo ok
            return
        fi

        printf '%s\n' "${out}" | jq -r '.metadata.err // .error' >&2
        echo denied
    }

    # Directly, then through one and two more members.
    bad=""
    for i in 2 1 3; do
        res="$(secreg_g06_refresh a "${i}")"
        if [ "${res}" != "denied" ]; then
            bad="${bad} node${i}"
        fi
    done

    control="$(secreg_g06_refresh b 1)"

    INCUS_DIR="${INCUS_ONE_DIR}" incus config unset authorization.client.tls-restricted || true
    INCUS_DIR="${INCUS_ONE_DIR}" incus config unset authorization.scriptlet || true
    INCUS_DIR="${INCUS_ONE_DIR}" incus delete -f secreg-g06dst --project secreg-g06tgt 2>/dev/null || true
    INCUS_DIR="${INCUS_ONE_DIR}" incus delete -f secreg-g06src 2>/dev/null || true

    if [ -e "${INCUS_THREE_DIR}/incus.pid" ]; then
        kill -9 "$(cat "${INCUS_THREE_DIR}/incus.pid")" 2>/dev/null || true
    fi

    find "${INCUS_THREE_DIR}" -name shmounts -exec umount -l {} \; 2>/dev/null || true
    find "${INCUS_THREE_DIR}" -name dev_incus -exec umount -l {} \; 2>/dev/null || true
    sed "\\|^${INCUS_THREE_DIR}|d" -i "${TEST_DIR}/daemons" 2>/dev/null || true
    secreg_cluster_down
    rm -f "${TEST_DIR}"/secreg-g06?.crt "${TEST_DIR}"/secreg-g06?.key

    if [ "${control}" != "ok" ]; then
        echo "FAIL: a client allowed to edit the source couldn't refresh from it, test inconclusive" >&2
        false
        return
    fi

    if [ -n "${bad}" ]; then
        echo "FAIL: a client not allowed to edit the source refreshed from it through:${bad}" >&2
        false
        return
    fi
}

# Covers "incusd: Only accept the cluster joiner client type on the local socket"
test_security_regression_joiner_client_type() {
    # shellcheck disable=SC2039,3043
    local brName poolName plain joiner

    ensure_has_localhost_remote "${INCUS_ADDR}"

    brName="secregjn$$"
    poolName="$(incus profile device get default root pool)"

    incus network create "${brName}" ipv4.address=10.239.55.1/24 ipv4.nat=false ipv6.address=none
    incus project create secreg-jn -c restricted=true -c features.networks=false -c features.images=false
    incus profile device add default root disk pool="${poolName}" path=/ --project secreg-jn
    secreg_trust_restricted secreg-jn secreg-jn

    incus init --empty secreg-jn-secret
    incus config device add secreg-jn-secret eth1 nic network="${brName}" ipv4.address=10.239.55.50
    incus init --empty secreg-jn-own --project secreg-jn
    incus config device add secreg-jn-own eth0 nic network="${brName}" ipv4.address=10.239.55.60 --project secreg-jn

    # A dynamic lease held by something outside of the project.
    echo "$(($(date +%s) + 3600)) 10:66:6a:5e:c0:01 10.239.55.77 secreg-jn-dyn *" >> "${INCUS_DIR}/networks/${brName}/dnsmasq.leases"

    # The leases of the project, as a regular client and claiming to be a joining cluster member.
    plain="$(curl -k -s --cert "${INCUS_CONF}/secreg-jn.crt" --key "${INCUS_CONF}/secreg-jn.key" "https://${INCUS_ADDR}/1.0/networks/${brName}/leases?project=secreg-jn")"
    joiner="$(curl -k -s -A incus-cluster-joiner --cert "${INCUS_CONF}/secreg-jn.crt" --key "${INCUS_CONF}/secreg-jn.key" "https://${INCUS_ADDR}/1.0/networks/${brName}/leases?project=secreg-jn")"

    incus delete secreg-jn-own --project secreg-jn
    incus delete secreg-jn-secret
    incus config trust remove "$(cert_fingerprint "${INCUS_CONF}/secreg-jn.crt")"
    rm -f "${INCUS_CONF}/secreg-jn.crt" "${INCUS_CONF}/secreg-jn.key"
    incus project delete secreg-jn
    incus network delete "${brName}"

    if ! printf '%s\n' "${plain}" | grep -q "10.239.55.60" || printf '%s\n' "${plain}" | grep -q "10.239.55.77"; then
        echo "FAIL: the leases of a restricted project aren't its own, test inconclusive" >&2
        printf '  got: %s\n' "${plain}" >&2
        false
        return
    fi

    if printf '%s\n' "${joiner}" | grep -q "10.239.55.77"; then
        echo "FAIL: a client claiming the cluster joiner type got another project's leases" >&2
        printf '  got: %s\n' "${joiner}" >&2
        false
        return
    fi
}

# Covers "incusd: Check edit access ahead of a clustered refresh"
test_security_regression_cluster_refresh_edit() {
    if ! command -v iptables >/dev/null 2>&1; then
        echo "==> SKIP: iptables needed for the clustering bridge"
        export TEST_UNMET_REQUIREMENT="iptables needed for the clustering bridge"
        return
    fi

    # shellcheck disable=SC2039,3043
    local INCUS_ONE_DIR INCUS_TWO_DIR fp denied control i

    secreg_cluster_up

    # Two restricted clients with an instance each, the first one isn't allowed to edit its own.
    for i in a b; do
        INCUS_DIR="${INCUS_ONE_DIR}" incus init --empty "secreg-rfv${i}" --target node1
        gen_cert_and_key "${TEST_DIR}/secreg-rf${i}.key" "${TEST_DIR}/secreg-rf${i}.crt" "secreg-rf${i}.local"
        INCUS_DIR="${INCUS_ONE_DIR}" incus config trust add-certificate "${TEST_DIR}/secreg-rf${i}.crt" --restricted --projects default
    done

    fp="$(openssl x509 -in "${TEST_DIR}/secreg-rfa.crt" -outform der | sha256sum | cut -d' ' -f1)"
    cat << EOF2 | INCUS_DIR="${INCUS_ONE_DIR}" incus config set authorization.scriptlet=-
def authorize(details, object, entitlement):
  if details.Username == "${fp}" and entitlement == "can_edit" and "secreg-rfva" in object:
    return False
  return True
EOF2
    INCUS_DIR="${INCUS_ONE_DIR}" incus config set authorization.client.tls-restricted=scriptlet

    # A migration refresh of the existing instance, sent to the member holding it.
    secreg_rf_refresh() {
        curl -k -s --cert "${TEST_DIR}/secreg-rf${1}.crt" --key "${TEST_DIR}/secreg-rf${1}.key" -X POST -d "{\"name\":\"secreg-rfv${1}\",\"type\":\"container\",\"architecture\":\"$(uname -m)\",\"source\":{\"type\":\"migration\",\"mode\":\"push\",\"refresh\":true}}" "https://100.64.1.101:8443/1.0/instances"
    }

    denied="$(secreg_rf_refresh a)"
    control="$(secreg_rf_refresh b)"

    secreg_cluster_down
    rm -f "${TEST_DIR}"/secreg-rf?.crt "${TEST_DIR}"/secreg-rf?.key

    if [ "$(printf '%s\n' "${control}" | jq -r '.status_code')" != "100" ]; then
        echo "FAIL: a client allowed to edit the instance couldn't start a refresh, test inconclusive" >&2
        printf '  got: %s\n' "${control}" >&2
        false
        return
    fi

    if [ "$(printf '%s\n' "${denied}" | jq -r '.error_code')" != "403" ]; then
        echo "FAIL: a client not allowed to edit an instance could start a migration refresh of it" >&2
        printf '  got: %s\n' "${denied}" >&2
        false
        return
    fi
}

# Covers "incusd: Check access to the profiles and volumes attached by an instance move"
test_security_regression_move_attached_access() {
    # shellcheck disable=SC2039,3043
    local poolName fp i res bad control extra

    ensure_has_localhost_remote "${INCUS_ADDR}"

    poolName="$(incus profile device get default root pool)"

    incus project create secreg-mvt -c features.images=false
    incus profile device add default root disk pool="${poolName}" path=/ --project secreg-mvt
    incus profile create secreg-mvhid --project secreg-mvt
    incus storage volume create "${poolName}" secreg-mvvol --project secreg-mvt
    incus profile create secreg-mvsame --project secreg-mvt
    incus profile create secreg-mvsame

    for i in a b; do
        incus init --empty "secreg-mv${i}"
    done

    for i in c d; do
        incus init --empty "secreg-mv${i}" -p default -p secreg-mvsame
    done

    # Two restricted clients, the first one can't see the profile and the volume.
    for i in a b; do
        gen_cert_and_key "${TEST_DIR}/secreg-mv${i}.key" "${TEST_DIR}/secreg-mv${i}.crt" "secreg-mv${i}.local"
        incus config trust add-certificate "${TEST_DIR}/secreg-mv${i}.crt" --restricted --projects default,secreg-mvt
    done

    fp="$(openssl x509 -in "${TEST_DIR}/secreg-mva.crt" -outform der | sha256sum | cut -d' ' -f1)"
    cat << EOF2 | incus config set authorization.scriptlet=-
def authorize(details, object, entitlement):
  if details.Username == "${fp}" and "secreg-mvt" in object and ("secreg-mvhid" in object or "secreg-mvvol" in object or "secreg-mvsame" in object):
    return False
  return True
EOF2
    incus config set authorization.client.tls-restricted=scriptlet

    # Move an instance to the other project, returns "ok" if it went through.
    secreg_mv_move() {
        # shellcheck disable=SC2039,3043
        local out op

        out="$(curl -k -s --cert "${TEST_DIR}/secreg-mv${1}.crt" --key "${TEST_DIR}/secreg-mv${1}.key" -X POST -d "{\"name\":\"${2}\",\"project\":\"secreg-mvt\",\"migration\":true${3}}" "https://${INCUS_ADDR}/1.0/instances/${2}")"
        op="$(printf '%s\n' "${out}" | jq -r '.operation // empty')"
        if [ -z "${op}" ]; then
            printf '%s\n' "${out}" | jq -r '.error' >&2
            echo denied
            return
        fi

        out="$(curl -k -s --cert "${TEST_DIR}/secreg-mv${1}.crt" --key "${TEST_DIR}/secreg-mv${1}.key" "https://${INCUS_ADDR}${op}/wait?timeout=120")"
        if [ "$(printf '%s\n' "${out}" | jq -r '.metadata.status')" = "Success" ]; then
            echo ok
            return
        fi

        printf '%s\n' "${out}" | jq -r '.metadata.err // .error' >&2
        echo denied
    }

    # A profile of the same name in the target project.
    bad=""
    res="$(secreg_mv_move a secreg-mvc "")"
    if [ "${res}" != "denied" ]; then
        bad="${bad} same-name-profile"
    fi

    # Profiles and devices set by the move itself.
    extra=""
    if incus query /1.0 | jq -e '.api_extensions | index("instance_move_config")' > /dev/null; then
        res="$(secreg_mv_move a secreg-mva ',"profiles":["default","secreg-mvhid"]')"
        if [ "${res}" != "denied" ]; then
            bad="${bad} profile"
        fi

        extra=",\"devices\":{\"vol\":{\"type\":\"disk\",\"pool\":\"${poolName}\",\"source\":\"secreg-mvvol\",\"path\":\"/mnt\"}}"
        res="$(secreg_mv_move a secreg-mvb "${extra}")"
        if [ "${res}" != "denied" ]; then
            bad="${bad} volume"
        fi

        extra=",\"profiles\":[\"default\",\"secreg-mvsame\",\"secreg-mvhid\"]${extra}"
    fi

    control="$(secreg_mv_move b secreg-mvd "${extra}")"

    incus config unset authorization.client.tls-restricted
    incus config unset authorization.scriptlet
    for i in a b c d; do
        incus delete -f "secreg-mv${i}" 2>/dev/null || true
        incus delete -f "secreg-mv${i}" --project secreg-mvt 2>/dev/null || true
        incus config trust remove "$(cert_fingerprint "${TEST_DIR}/secreg-mv${i}.crt")" 2>/dev/null || true
    done

    rm -f "${TEST_DIR}"/secreg-mv?.crt "${TEST_DIR}"/secreg-mv?.key
    incus storage volume delete "${poolName}" secreg-mvvol --project secreg-mvt
    incus profile delete secreg-mvhid --project secreg-mvt
    incus profile delete secreg-mvsame --project secreg-mvt
    incus profile delete secreg-mvsame
    incus project delete secreg-mvt

    if [ "${control}" != "ok" ]; then
        echo "FAIL: a client allowed to see the profile and volume couldn't move with them, test inconclusive" >&2
        false
        return
    fi

    if [ -n "${bad}" ]; then
        echo "FAIL: a client attached something it can't see through an instance move:${bad}" >&2
        false
        return
    fi
}

# Covers "incusd: Only accept changes from the server's own pages in browsers"
test_security_regression_fetch_site_none() {
    # shellcheck disable=SC2039,3043
    local view denied control

    secreg_fs_req() {
        # shellcheck disable=SC2039,3043
        local site

        site="${1}"
        shift
        curl -s --unix-socket "${INCUS_DIR}/unix.socket" -o /dev/null -w "%{http_code}" -H "Sec-Fetch-Site: ${site}" -H "Content-Type: text/plain" "$@"
    }

    # A browser request that didn't come from one of the server's pages.
    view="$(secreg_fs_req none incus/1.0/projects)"
    denied="$(secreg_fs_req none -X POST -d '{"name":"secreg-fsbad"}' incus/1.0/projects)"
    control="$(secreg_fs_req same-origin -X POST -d '{"name":"secreg-fsok"}' incus/1.0/projects)"

    incus project delete secreg-fsok 2>/dev/null || true

    if [ "${view}" != "200" ] || [ "${control#20}" = "${control}" ]; then
        echo "FAIL: regular browser requests were refused (${view}, ${control}), test inconclusive" >&2
        incus project delete secreg-fsbad 2>/dev/null || true
        false
        return
    fi

    if [ "${denied}" != "403" ] || incus project delete secreg-fsbad 2>/dev/null; then
        echo "FAIL: a browser request from outside of the server's pages made a change (${denied})" >&2
        false
        return
    fi
}

# Covers "incusd/forksyscall: Run sched_setscheduler from within the caller's PID namespace"
# and "incusd/forksyscall: Don't block on the target of an intercepted setxattr"
test_security_regression_intercept_helpers() {
    # shellcheck disable=SC2039,3043
    local work hostpid leaked rc

    ensure_import_testimage

    if [ "$(awk '/^Seccomp:/ {print $2}' "/proc/self/status")" -ne "0" ]; then
        echo "==> SKIP: syscall interception (seccomp filtering is externally enabled)"
        return
    fi

    work="$(mktemp -d -p "${TEST_DIR}" secreg-ich.XXXXXX)"
    cat > "${work}/sys.c" << 'CEOF'
#include <sched.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/xattr.h>

int main(int argc, char **argv)
{
    struct sched_param param = { .sched_priority = 1 };

    if (argc != 3)
        return 2;

    if (strcmp(argv[1], "sched") == 0)
        return sched_setscheduler(atoi(argv[2]), SCHED_FIFO, &param) ? 1 : 0;

    if (strcmp(argv[1], "get") == 0) {
        printf("%d\n", sched_getscheduler(atoi(argv[2])));
        return 0;
    }

    if (strcmp(argv[1], "xattr") == 0)
        return setxattr(argv[2], "trusted.overlay.opaque", "y", 1, 0) ? 1 : 0;

    return 2;
}
CEOF
    cc -static -o "${work}/secreg-sys" "${work}/sys.c"

    incus init testimage secreg-ich
    incus config set secreg-ich security.syscalls.intercept.sched_setscheduler=true security.syscalls.intercept.setxattr=true
    incus start secreg-ich
    incus file push "${work}/secreg-sys" secreg-ich/root/secreg-sys --mode 0755

    # A process outside of the instance, addressed by its host PID.
    sleep 600 &
    hostpid=$!

    incus exec secreg-ich -- /root/secreg-sys sched "${hostpid}" || true
    if chrt -p "${hostpid}" | grep -q SCHED_FIFO; then
        echo "FAIL: an instance changed the scheduling of a host process" >&2
        kill -9 "${hostpid}" 2>/dev/null || true
        incus delete -f secreg-ich
        false
        return
    fi

    kill -9 "${hostpid}" 2>/dev/null || true

    # The same call on one of the instance's own processes.
    if ! incus exec secreg-ich -- /root/secreg-sys sched 1 || [ "$(incus exec secreg-ich -- /root/secreg-sys get 1)" != "1" ]; then
        echo "FAIL: intercepted sched_setscheduler didn't work within the instance, test inconclusive" >&2
        incus delete -f secreg-ich
        false
        return
    fi

    # An intercepted setxattr on a directory, then on a FIFO nobody writes to.
    incus exec secreg-ich -- mkdir /root/secreg-dir
    if ! incus exec secreg-ich -- /root/secreg-sys xattr /root/secreg-dir; then
        echo "FAIL: intercepted setxattr didn't work on a directory, test inconclusive" >&2
        incus delete -f secreg-ich
        false
        return
    fi

    incus exec secreg-ich -- mkfifo /root/secreg-fifo
    rc=0
    timeout 60 incus exec secreg-ich -- /root/secreg-sys xattr /root/secreg-fifo || rc=$?

    leaked="$(pgrep -f 'forksyscall setxattr' || true)"
    if [ -n "${leaked}" ]; then
        # shellcheck disable=SC2086
        kill -9 ${leaked} 2>/dev/null || true
    fi

    incus delete -f secreg-ich

    if [ "${rc}" = "124" ] || [ -n "${leaked}" ]; then
        echo "FAIL: an intercepted setxattr on a FIFO left a helper behind (rc=${rc}, pids=${leaked})" >&2
        false
        return
    fi
}

# Covers "incusd/forksyscall: Confine the intercepted mount.fuse like its caller"
test_security_regression_mount_fuse_confinement() {
    # shellcheck disable=SC2039,3043
    local work execpid hostpid initpid label_helper label_init

    ensure_import_testimage

    if [ "$(awk '/^Seccomp:/ {print $2}' "/proc/self/status")" -ne "0" ]; then
        echo "==> SKIP: syscall interception (seccomp filtering is externally enabled)"
        return
    fi

    work="$(mktemp -d -p "${TEST_DIR}" secreg-fusens.XXXXXX)"

    # GHSA-9m59-v4c5-g8vx: the instance's own mount.fuse was left in the
    # daemon's network, IPC, UTS and cgroup namespaces, in its cgroup, with
    # its resource limits and outside of the instance's AppArmor profile.
    incus launch testimage secreg-fusens -c security.syscalls.intercept.mount=true -c security.syscalls.intercept.mount.fuse=ext4=secreg

    cat > "${work}/report" << 'EOF'
#!/bin/sh
for ns in cgroup ipc mnt net pid user uts; do
    echo "ns-${ns} $(readlink "/proc/self/ns/${ns}")"
done

echo "cgroup $(cat /proc/self/cgroup)"
echo "label $(cat /proc/self/attr/current 2>/dev/null)"
echo "nofile $(ulimit -n)"
echo "oom $(cat /proc/self/oom_score_adj)"
grep CapBnd /proc/self/status
EOF
    cat > "${work}/mount.fuse" << 'EOF'
#!/bin/sh
/secreg-report > /secreg-helper.tmp
mv /secreg-helper.tmp /secreg-helper
exec sleep 61717
EOF
    incus file push --mode 0755 "${work}/report" secreg-fusens/secreg-report
    incus file push --mode 0755 "${work}/mount.fuse" secreg-fusens/sbin/mount.fuse

    incus exec secreg-fusens -- sh -c 'ulimit -n 512; /secreg-report > /secreg-caller; mount -t ext4 none /mnt' < /dev/null > /dev/null 2>&1 &
    execpid=$!

    # Sanity: the instance's helper ran.
    for _ in $(seq 30); do
        incus exec secreg-fusens -- test -s /secreg-helper && break
        sleep 1
    done

    incus exec secreg-fusens -- test -s /secreg-helper

    # The AppArmor label only shows from outside of the instance.
    hostpid="$(pgrep -f 'sleep 61717' | head -n1)"
    initpid="$(incus query /1.0/instances/secreg-fusens/state | jq -r .pid)"
    label_helper="$(cat "/proc/${hostpid}/attr/current" 2>/dev/null || true)"
    label_init="$(cat "/proc/${initpid}/attr/current" 2>/dev/null || true)"
    kill -9 "${hostpid}"
    wait "${execpid}" || true

    if [ "${label_helper}" != "${label_init}" ]; then
        echo "FAIL: the instance's mount.fuse runs as \"${label_helper}\" rather than \"${label_init}\"" >&2
        incus delete -f secreg-fusens
        false
        return
    fi

    if ! incus exec secreg-fusens -- cmp /secreg-caller /secreg-helper; then
        echo "FAIL: the instance's mount.fuse isn't confined like its caller" >&2
        incus exec secreg-fusens -- cat /secreg-caller /secreg-helper >&2
        incus delete -f secreg-fusens
        false
        return
    fi

    incus delete -f secreg-fusens
    rm -rf "${work}"
}

# Covers "incusd/project: Fix restricted.containers.interception=full"
test_security_regression_restricted_interception_full() {
    # shellcheck disable=SC2039,3043
    local poolName

    ensure_import_testimage
    poolName=$(incus profile device get default root pool)

    incus project create secreg-icf -c restricted=true -c features.images=false
    incus init testimage secreg-icf1 --project secreg-icf --no-profiles -s "${poolName}" < /dev/null

    # Nothing by default.
    ! incus config set secreg-icf1 security.syscalls.intercept.mknod=true --project secreg-icf || false

    # The usual set, without kernel file systems.
    incus project set secreg-icf restricted.containers.interception=allow
    incus config set secreg-icf1 security.syscalls.intercept.mknod=true --project secreg-icf
    ! incus config set secreg-icf1 security.syscalls.intercept.mount.allowed=ext4 --project secreg-icf || false

    # Everything.
    incus project set secreg-icf restricted.containers.interception=full
    incus config set secreg-icf1 security.syscalls.intercept.mount=true security.syscalls.intercept.mount.allowed=ext4 --project secreg-icf

    incus delete secreg-icf1 --project secreg-icf
    incus project delete secreg-icf
}

# Covers "incusd/storage: Validate custom volume snapshot names"
test_security_regression_volume_snapshot_dotdot() {
    # shellcheck disable=SC2039,3043
    local poolName snapDir volDir

    if [ "$(storage_backend "${INCUS_DIR}")" != "dir" ]; then
        echo "==> SKIP: custom volume snapshot paths are only checked on dir"
        return
    fi

    poolName=$(incus profile device get default root pool)
    snapDir="${INCUS_DIR}/storage-pools/${poolName}/custom-snapshots"
    volDir="${INCUS_DIR}/storage-pools/${poolName}/custom"

    # GHSA-fvh3-qwvv-2wm6: a snapshot name of ".." pointed at the directory
    # holding every custom volume snapshot of the pool.
    incus storage volume create "${poolName}" secreg-vic
    echo secret > "${volDir}/default_secreg-vic/secret"
    incus storage volume snapshot create "${poolName}" secreg-vic snap0
    incus storage volume create "${poolName}" secreg-atk

    # Restoring it copied all of them into the volume.
    ! incus query -X PUT -d '{\"restore\": \"..\"}' "/1.0/storage-pools/${poolName}/volumes/custom/secreg-atk" || false
    if [ -n "$(ls -A "${volDir}/default_secreg-atk")" ]; then
        echo "FAIL: restoring \"..\" copied other volumes' snapshots" >&2
        false
    fi

    # Using it as the scheduled snapshot name replaced all of them.
    incus storage volume set "${poolName}" secreg-atk snapshots.pattern=.. snapshots.schedule="* * * * *"
    incus storage volume set "${poolName}" secreg-vic snapshots.pattern=auto snapshots.schedule="* * * * *"

    # Wait for the scheduler to have gone through the volumes.
    for _ in $(seq 150); do
        [ -e "${snapDir}/default_secreg-vic/auto" ] && break
        [ -e "${snapDir}/default_secreg-vic/snap0" ] || break
        sleep 1
    done

    sleep 5

    if [ ! -e "${snapDir}/default_secreg-vic/snap0/secret" ] || [ "$(incus query "/1.0/storage-pools/${poolName}/volumes/custom/secreg-atk/snapshots" | jq -r length)" != "0" ]; then
        echo "FAIL: a scheduled snapshot named \"..\" was created" >&2
        false
    fi

    # Sanity: the scheduler ran.
    [ -e "${snapDir}/default_secreg-vic/auto" ]

    incus storage volume delete "${poolName}" secreg-atk
    incus storage volume delete "${poolName}" secreg-vic
}

# Covers "incusd/operations: Check the requestor on operations without resources"
test_security_regression_operation_no_resources() {
    # shellcheck disable=SC2039,3043
    local port srvpid crt key base opA opB code failed

    ensure_has_localhost_remote "${INCUS_ADDR}"

    crt="${TEST_DIR}/secreg-opres.crt"
    key="${TEST_DIR}/secreg-opres.key"
    base="https://${INCUS_ADDR}"
    failed=0

    incus project create secreg-opres-a
    incus project create secreg-opres-b
    gen_cert_and_key "${key}" "${crt}" "secreg-opres.local"
    incus config trust add-certificate "${crt}" --restricted --projects secreg-opres-b

    # A server that accepts connections and never answers keeps the downloads running.
    port="$(local_tcp_port)"
    python3 -c 'import socket,sys,time
s=socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", int(sys.argv[1])))
s.listen(16)
c=[]
while True:
    c.append(s.accept())' "${port}" &
    srvpid=$!
    sleep 1

    # An image download has no resources.
    opA="$(secreg_incus query -X POST --data "{\"source\":{\"type\":\"url\",\"url\":\"http://127.0.0.1:${port}/a\"}}" "/1.0/images?project=secreg-opres-a" | jq -r .id)"
    opB="$(curl -k -s --cert "${crt}" --key "${key}" -X POST -d "{\"source\":{\"type\":\"url\",\"url\":\"http://127.0.0.1:${port}/b\"}}" "${base}/1.0/images?project=secreg-opres-b" | jq -r .metadata.id)"

    # The other project's operation can't be viewed, waited on or cancelled.
    code="$(curl -k -s -o /dev/null -w '%{http_code}' --cert "${crt}" --key "${key}" "${base}/1.0/operations/${opA}?project=secreg-opres-a")"
    if [ "${code}" = "200" ]; then
        echo "FAIL: an operation of another project could be viewed" >&2
        failed=1
    fi

    code="$(curl -k -s -o /dev/null -w '%{http_code}' --cert "${crt}" --key "${key}" "${base}/1.0/operations/${opA}/wait?timeout=0")"
    if [ "${code}" = "200" ]; then
        echo "FAIL: an operation of another project could be waited on" >&2
        failed=1
    fi

    code="$(curl -k -s -o /dev/null -w '%{http_code}' --cert "${crt}" --key "${key}" -X DELETE "${base}/1.0/operations/${opA}?project=secreg-opres-a")"
    if [ "${code}" = "200" ] || [ "$(secreg_incus query "/1.0/operations/${opA}" | jq -r .status)" != "Running" ]; then
        echo "FAIL: an operation of another project could be cancelled" >&2
        failed=1
    fi

    # The requestor can still follow its own operation.
    code="$(curl -k -s -o /dev/null -w '%{http_code}' --cert "${crt}" --key "${key}" "${base}/1.0/operations/${opB}?project=secreg-opres-b")"
    if [ "${code}" != "200" ]; then
        echo "FAIL: the requestor could not view its own operation (${code})" >&2
        failed=1
    fi

    # Ending the server fails both downloads.
    kill "${srvpid}" 2>/dev/null || true
    wait "${srvpid}" 2>/dev/null || true
    secreg_incus query "/1.0/operations/${opA}/wait?timeout=30" >/dev/null 2>&1 || true
    secreg_incus query "/1.0/operations/${opB}/wait?timeout=30" >/dev/null 2>&1 || true

    incus config trust remove "$(cert_fingerprint "${crt}")"
    rm -f "${crt}" "${key}"
    incus project delete secreg-opres-a
    incus project delete secreg-opres-b

    [ "${failed}" = "0" ]
}

# Covers "incusd: Check access to profiles and volumes attached through a backup import"
test_security_regression_backup_import_attached() {
    if ! command -v openfga > /dev/null 2>&1 || ! command -v fga > /dev/null 2>&1; then
        echo "==> SKIP: Missing OpenFGA"
        export TEST_UNMET_REQUIREMENT="Missing OpenFGA"
        return
    fi

    ensure_import_testimage

    # shellcheck disable=SC2039,3043
    local pool tarball op status failed name

    pool="$(incus profile device get default root pool)"
    tarball="${TEST_DIR}/secreg-bia.tar.gz"
    failed=0

    incus storage volume create "${pool}" secreg-bia-v1
    incus storage volume create "${pool}" secreg-bia-v2

    incus init testimage secreg-bia-src
    incus export secreg-bia-src "${tarball}" --instance-only
    incus delete secreg-bia-src

    # The user may create instances but has no access to the volumes.
    secreg_openfga_setup
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:secreg-g05-fga can_create_instances project:default
    fga tuple write --store-id "${OPENFGA_STORE_ID}" user:secreg-g05-fga can_view profile:default/default

    # secreg_bia_import NAME [DEVICES]: imports the backup as the user, prints the final status.
    secreg_bia_import() {
        op="$(secreg_fga_curl -X POST -H 'Content-Type: application/octet-stream' -H "X-Incus-name: ${1}" -H "X-Incus-devices: ${2:-}" \
            --data-binary "@${tarball}" "https://${INCUS_ADDR}/1.0/instances" | jq -r .metadata.id)"
        secreg_incus query "/1.0/operations/${op}/wait?timeout=120" | jq -r .status
    }

    # A plain import works.
    status="$(secreg_bia_import secreg-bia-ok)"
    if [ "${status}" != "Success" ]; then
        echo "FAIL: the user could not import a backup (${status})" >&2
        failed=1
    fi

    # A volume the user has no access to can't be attached through the import.
    status="$(secreg_bia_import secreg-bia-att "d,type=disk d,pool=${pool} d,source=secreg-bia-v1 d,path=/mnt/d")"
    if [ "${status}" = "Success" ] || incus info secreg-bia-att >/dev/null 2>&1; then
        echo "FAIL: a volume was attached through a backup import without access to it" >&2
        failed=1
    fi

    # The same goes for a dependent disk, which would have the volume deleted with the instance.
    status="$(secreg_bia_import secreg-bia-dep "d,type=disk d,pool=${pool} d,source=secreg-bia-v2 d,path=/mnt/d d,dependent=true")"
    if [ "${status}" = "Success" ]; then
        echo "FAIL: a volume was attached as a dependent disk through a backup import without access to it" >&2
        failed=1
    fi

    for name in secreg-bia-ok secreg-bia-att secreg-bia-dep; do
        incus delete -f "${name}" 2>/dev/null || true
    done

    if ! incus storage volume show "${pool}" secreg-bia-v2 >/dev/null 2>&1; then
        echo "FAIL: a volume was deleted through a backup import without access to it" >&2
        failed=1
    fi

    secreg_openfga_teardown

    incus storage volume delete "${pool}" secreg-bia-v1 2>/dev/null || true
    incus storage volume delete "${pool}" secreg-bia-v2 2>/dev/null || true
    rm -f "${tarball}"

    [ "${failed}" = "0" ]
}

test_security_regression_nic_vlan_restricted() {
    # shellcheck disable=SC2039,3043
    local brName poolName mac

    ensure_import_testimage

    brName="secregnv$$"
    poolName="$(incus profile device get default root pool)"

    # GHSA pending: the address conflict check skips NICs on another VLAN and
    # compared the raw vlan option. A restricted project could set the default
    # VLAN explicitly, or join it as a tagged VLAN, and reuse the addresses of
    # a running instance from another project on the same bridge.
    incus network create "${brName}" ipv4.address=10.239.52.1/24 ipv4.nat=false ipv6.address=none
    incus init testimage secreg-nv-victim
    incus config device add secreg-nv-victim nv0 nic network="${brName}" name=nv0
    incus start secreg-nv-victim
    mac="$(incus config get secreg-nv-victim volatile.nv0.hwaddr)"

    incus project create secreg-nv -c restricted=true -c features.images=false
    incus profile device add default root disk pool="${poolName}" path=/ --project secreg-nv
    incus init --empty secreg-nv1 --project secreg-nv

    # The addresses of the running instance can't be reused.
    secreg_expect_fail "already defined on another NIC" incus config device add secreg-nv1 eth0 nic network="${brName}" hwaddr="${mac}" --project secreg-nv

    # A restricted project can't pick its VLANs.
    secreg_expect_fail "on network devices is forbidden" incus config device add secreg-nv1 eth0 nic network="${brName}" hwaddr="${mac}" vlan=1 --project secreg-nv
    secreg_expect_fail "on network devices is forbidden" incus config device add secreg-nv1 eth0 nic network="${brName}" hwaddr="${mac}" vlan=none vlan.tagged=1 --project secreg-nv
    secreg_expect_fail "on network devices is forbidden" incus init --empty secreg-nv2 --project secreg-nv --network "${brName}" -d eth0,vlan=1

    # Unless it is allowed all network devices.
    incus project set secreg-nv restricted.devices.nic=allow
    incus config device add secreg-nv1 eth0 nic network="${brName}" vlan=5 --project secreg-nv
    incus config device remove secreg-nv1 eth0 --project secreg-nv
    incus project unset secreg-nv restricted.devices.nic

    # NICs without VLANs keep working.
    incus config device add secreg-nv1 eth0 nic network="${brName}" --project secreg-nv

    incus delete secreg-nv1 --project secreg-nv
    incus project delete secreg-nv
    incus delete -f secreg-nv-victim
    incus network delete "${brName}"
}
