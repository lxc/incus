test_incus_user() {
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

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

    kill -9 "${USER_PID}"
}
