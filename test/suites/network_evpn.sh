test_network_evpn() {
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    vtep="vtep$$"
    dev="vx-${vtep}"

    # The VXLAN device needs the vnifilter option (Linux 6.0 and iproute2 6.0).
    if ! ip link add incustvx0 type vxlan external vnifilter dstport 4789 2>/dev/null; then
        echo "==> SKIP: No VXLAN VNI filter support"
        return
    fi

    ip link delete incustvx0

    # A VTEP name must leave room for the "vx-" prefix of its VXLAN device.
    ! incus network create abcdefghijklm --type=vtep local=127.0.0.1 || false

    incus network create "${vtep}" --type=vtep local=127.0.0.1 port=4790 mtu=1450
    [ "$(incus network list -f csv -c nts | grep "^${vtep},")" = "${vtep},vtep,CREATED" ]
    ip -d link show "${dev}" | grep -q "vxlan external"
    ip -d link show "${dev}" | grep -q "dstport 4790"
    ip -d link show "${dev}" | grep -q "vnifilter"
    ip link show "${vtep}" | grep -q "mtu 1450"

    # Route target AS of the VTEP: 1 to 4294967295.
    incus network set "${vtep}" evpn.route_target.asn=65000
    [ "$(incus network get "${vtep}" evpn.route_target.asn)" = "65000" ]
    ! incus network set "${vtep}" evpn.route_target.asn=0 || false
    ! incus network set "${vtep}" evpn.route_target.asn=4294967296 || false
    ! incus network set "${vtep}" vxlan.vni=100 || false

    # An evpn network needs an existing VTEP and a VNI.
    ! incus network create evpnt0 --type=evpn network=nonexistent vxlan.vni=10100 || false
    ! incus network create evpnt0 --type=evpn network="${vtep}" || false
    ! incus network create evpnt0 --type=evpn network="${vtep}" vxlan.vni=16777216 || false

    # The first VLAN on the VTEP is 2, the next one 3.
    incus network create evpnt0 --type=evpn network="${vtep}" vxlan.vni=10100
    incus network create evpnt1 --type=evpn network="${vtep}" vxlan.vni=10200 evpn.route_target=65001:200
    [ "$(incus network get evpnt0 vxlan.vlan)" = "2" ]
    [ "$(incus network get evpnt1 vxlan.vlan)" = "3" ]
    [ "$(incus network get evpnt1 evpn.route_target)" = "65001:200" ]

    # The VLAN to VNI mappings and the VNI filter on the VXLAN device.
    bridge vlan tunnelshow dev "${dev}" | grep -qE "\b2\s+10100\b"
    bridge vlan tunnelshow dev "${dev}" | grep -qE "\b3\s+10200\b"
    bridge vni show dev "${dev}" | grep -qw 10100
    bridge vni show dev "${dev}" | grep -qw 10200

    # A VNI or VLAN that the VTEP already uses is refused.
    ! incus network create evpnt2 --type=evpn network="${vtep}" vxlan.vni=10100 || false
    ! incus network create evpnt2 --type=evpn network="${vtep}" vxlan.vni=10300 vxlan.vlan=2 || false

    # Route targets: <asn>:<number>, 16 bits for the number with a 4 byte AS number.
    incus network set evpnt0 evpn.route_target=4200000000:65535
    incus network unset evpnt0 evpn.route_target
    ! incus network set evpnt0 evpn.route_target=65000 || false
    ! incus network set evpnt0 evpn.route_target=0:100 || false
    ! incus network set evpnt0 evpn.route_target=4200000000:70000 || false
    ! incus network set evpnt0 evpn.route_target=65000:4294967296 || false
    ! incus network set evpnt0 evpn.route_target.asn=65000 || false

    # A new VNI moves the mapping, the VLAN stays.
    incus network set evpnt0 vxlan.vni=10150
    [ "$(incus network get evpnt0 vxlan.vlan)" = "2" ]
    bridge vlan tunnelshow dev "${dev}" | grep -qE "\b2\s+10150\b"
    ! bridge vni show dev "${dev}" | grep -qw 10100 || false
    ! incus network set evpnt0 network=other || false

    # A bridged NIC with network= joins the VTEP's bridge in the network's VLAN.
    incus init testimage nettest -n evpnt0
    incus start nettest
    hostif="$(incus query /1.0/instances/nettest/state | jq -r '.network.eth0.host_name')"
    [ "$(ip -o link show "${hostif}" | grep -o "master [^ ]*")" = "master ${vtep}" ]
    bridge vlan show dev "${hostif}" | grep -qE "\b2\b.*PVID.*Egress Untagged"
    incus delete -f nettest

    # The VTEP can't go while evpn networks use it, and delete removes the mappings.
    ! incus network delete "${vtep}" || false
    incus network delete evpnt1
    ! bridge vlan tunnelshow dev "${dev}" | grep -qE "\b3\s+10200\b" || false
    ! bridge vni show dev "${dev}" | grep -qw 10200 || false
    incus network delete evpnt0
    ! bridge vni show dev "${dev}" | grep -qw 10150 || false
    incus network delete "${vtep}"
    ! ip link show "${dev}" || false
    ! ip link show "${vtep}" || false
}
