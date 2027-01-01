test_container_oci() {
    if [ -n "${INCUS_OFFLINE:-}" ]; then
        echo "==> SKIP: Skipping OCI tests as running offline"
        return
    fi

    ensure_has_localhost_remote "${INCUS_ADDR}"
    incus network create inct$$

    incus remote add docker https://docker.io --protocol=oci
    incus launch docker:hello-world --console --ephemeral --network=inct$$

    incus launch docker:caddy caddy --network=inct$$
    incus info caddy | grep -q RUNNING

    # The OCI image labels are exposed as image properties.
    incus config get caddy image.oci.version | grep -q .

    # The image environment is exported without being copied into the instance config.
    [ "$(incus config get caddy environment.CADDY_VERSION)" = "" ]
    incus exec caddy -- printenv CADDY_VERSION | grep -q .

    # Instance config overrides the image environment.
    incus config set caddy environment.CADDY_VERSION=custom
    [ "$(incus exec caddy -- printenv CADDY_VERSION)" = "custom" ]

    # Rebuilding keeps the overrides and exports the rest from the image.
    incus stop -f caddy
    incus rebuild docker:caddy caddy
    [ "$(incus config get caddy environment.CADDY_VERSION)" = "custom" ]
    [ "$(incus config get caddy environment.XDG_CONFIG_HOME)" = "" ]
    incus start caddy
    [ "$(incus exec caddy -- printenv CADDY_VERSION)" = "custom" ]
    incus exec caddy -- printenv XDG_CONFIG_HOME | grep -q .

    # The hostname follows the instance name unless overridden.
    [ "$(incus exec caddy -- hostname)" = "caddy" ]
    incus stop -f caddy
    incus config set caddy linux.sysctl.kernel.hostname=caddy.example.net
    incus start caddy
    [ "$(incus exec caddy -- hostname)" = "caddy.example.net" ]
    [ "$(incus exec caddy -- hostname -f)" = "caddy.example.net" ]
    incus exec caddy -- grep -qxF "127.0.1.1   caddy.example.net caddy" /etc/hosts
    incus delete -f caddy

    # The entry point keys are populated from the image and follow it across rebuilds unless overridden.
    incus init docker:caddy caddy3 --network=inct$$
    [ "$(incus config get caddy3 oci.entrypoint)" != "" ]
    [ "$(incus config get caddy3 oci.uid)" = "0" ]
    entrypoint="$(incus config get caddy3 oci.entrypoint)"
    incus config set caddy3 oci.cwd=/tmp
    incus rebuild docker:hello-world caddy3
    [ "$(incus config get caddy3 oci.entrypoint)" = "/hello" ]
    [ "$(incus config get caddy3 oci.cwd)" = "/tmp" ]
    incus rebuild docker:caddy caddy3
    [ "$(incus config get caddy3 oci.entrypoint)" = "${entrypoint}" ]
    [ "$(incus config get caddy3 oci.cwd)" = "/tmp" ]
    incus delete -f caddy3

    # Starting a rebuilt instance that was never started must not take the daemon down.
    incus init docker:caddy caddy2 --network=inct$$
    incus rebuild docker:caddy caddy2
    incus start caddy2 || true
    incus list caddy2 --format csv -c n | grep -xF caddy2
    incus delete -f caddy2

    # Static addresses are checked against the network.
    incus network create incs$$ ipv4.address=192.0.2.1/24 ipv6.address=2001:db8::1/64
    incus init docker:caddy caddy4 --network=incs$$
    ! incus config device set caddy4 eth0 ipv4.address=192.0.2.1/24 || false
    ! incus config device set caddy4 eth0 ipv4.address=198.51.100.5/24 || false
    ! incus config device set caddy4 eth0 ipv6.address=2001:db8::1/64 || false
    ! incus config device set caddy4 eth0 ipv6.address=2001:db8:1::5/64 || false
    incus config device set caddy4 eth0 ipv4.address=192.0.2.10/24
    incus start caddy4
    incus exec caddy4 -- ip -4 addr show dev eth0 | grep -F 192.0.2.10/24
    incus delete -f caddy4

    # Static addresses can't be set on a running system container.
    ensure_import_testimage
    incus launch testimage c1 --network=incs$$
    ! incus config device set c1 eth0 ipv4.address=192.0.2.11/24 || false
    incus delete -f c1
    incus network delete incs$$

    incus network delete inct$$
    incus remote remove docker
}
