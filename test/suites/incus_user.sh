test_incus_user() {
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    devices_before="$(incus profile device show default)"

    incus-user --group nogroup &
    USER_PID="$!"
    while :; do
        [ -S "${INCUS_DIR}/unix.socket.user" ] && break
        sleep 0.5
    done

    USER_TEMPDIR="${TEST_DIR}/user"
    mkdir "${USER_TEMPDIR}"
    chown nobody:nogroup "${USER_TEMPDIR}"

    cmd=$(
        unset -f incus
        command -v incus
    )
    sudo -u nobody -Es -- env INCUS_CONF="${USER_TEMPDIR}" "${cmd}" project list

    # A home directory that isn't the user's own doesn't give access to host paths.
    useradd -M -N -g nogroup -d / -s /bin/sh incus-test-user
    USER_ID="$(id -u incus-test-user)"
    mkdir "${TEST_DIR}/user-root"
    chown incus-test-user:nogroup "${TEST_DIR}/user-root"
    sudo -u incus-test-user -Es -- env INCUS_CONF="${TEST_DIR}/user-root" "${cmd}" project list
    userdel incus-test-user

    [ "$(incus project get "user-${USER_ID}" restricted.devices.disk.paths)" = "" ]
    [ "$(incus project get "user-${USER_ID}" restricted.devices.disk)" != "allow" ]

    # Confirm that a user moved to another project isn't reset on restart.
    USER_UID="$(id -u nobody)"
    USER_FINGERPRINT="$(incus config trust list --format csv --columns nf | grep -F "incus-user-${USER_UID}" | cut -d, -f2)"
    incus project create user-moved
    incus config trust show "${USER_FINGERPRINT}" | sed -e "s/- user-${USER_UID}/- user-moved/" | incus config trust edit "${USER_FINGERPRINT}"
    incus project delete "user-${USER_UID}"

    kill -9 "${USER_PID}"
    rm -f "${INCUS_DIR}/unix.socket.user"

    incus-user --group nogroup &
    USER_PID="$!"
    while :; do
        [ -S "${INCUS_DIR}/unix.socket.user" ] && break
        sleep 0.5
    done

    sudo -u nobody -Es -- env INCUS_CONF="${USER_TEMPDIR}" "${cmd}" project list --format csv | grep -F user-moved
    [ -f "${INCUS_DIR}/users/${USER_UID}/client.key" ]

    # Initial configuration must not replace existing devices of the default profile.
    [ "$(incus profile device show default)" = "${devices_before}" ]

    kill -9 "${USER_PID}"
}
