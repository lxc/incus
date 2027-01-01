test_network_routed() {
    if [ -n "${INCUS_OFFLINE:-}" ]; then
        echo "==> SKIP: External connectivity needed to pull test image"
        export TEST_UNMET_REQUIREMENT="external connectivity needed to pull test image"
        return
    fi

    if [ ! -e /dev/kvm ] || ! command -v "qemu-system-$(uname -m)" > /dev/null 2>&1; then
        echo "==> SKIP: QEMU and KVM needed to run virtual machines"
        export TEST_UNMET_REQUIREMENT="QEMU and KVM needed to run virtual machines"
        return
    fi

    # Set global sysctl.
    sysctl net.ipv6.conf.all.forwarding=1
    sysctl net.ipv6.conf.all.proxy_ndp=1

    # Setup dummy parent interface.
    ip link add dummy0 type dummy
    sysctl net.ipv6.conf.dummy0.proxy_ndp=1
    sysctl net.ipv6.conf.dummy0.forwarding=1
    sysctl net.ipv4.conf.dummy0.forwarding=1
    sysctl net.ipv6.conf.dummy0.accept_dad=0
    ip link set dummy0 up
    ip addr add 192.0.2.1/32 dev dummy0
    ip addr add 2001:db8::1/128 dev dummy0

    # Create VM and add routed NIC.
    incus init images:debian/13 v1 --vm -c security.nesting=true
    incus config device add v1 eth0 nic \
        nictype=routed \
        parent=dummy0 \
        name=eth0 \
        ipv4.address=192.0.2.2,192.0.2.3 \
        ipv6.address=2001:db8::2,2001:db8::3
    incus start v1
    incus wait v1 agent --timeout=90 --interval=1

    # Configure NIC in VM manually.
    incus exec v1 -- rm /etc/systemd/network/enp5s0.network
    incus exec v1 -- systemctl restart systemd-networkd
    incus exec v1 -- systemctl mask systemd-networkd
    incus exec v1 -- systemctl stop systemd-networkd
    incus exec v1 -- ip -4 a add 192.0.2.2/32 dev enp5s0
    incus exec v1 -- ip -6 a add 2001:db8::2/128 dev enp5s0
    incus exec v1 -- ip -4 r add 169.254.0.1/32 dev enp5s0
    incus exec v1 -- ip -4 r add default via 169.254.0.1 dev enp5s0
    incus exec v1 -- ip -6 r add fe80::1/128 dev enp5s0
    incus exec v1 -- ip -6 r add default via fe80::1 dev enp5s0

    # Test ping to/from VM NIC.
    ping -c1 -4 -W5 192.0.2.2
    ping -c1 -6 -W5 2001:db8::2
    incus exec v1 -- ping -c1 -4 -W5 192.0.2.1
    incus exec v1 -- ping -c1 -6 -W5 2001:db8::2
    incus exec v1 -- ping -c1 -4 -W5 169.254.0.1
    incus exec v1 -- ping -c1 -6 -W5 -I enp5s0 fe80::1

    # Test the addresses of a running VM change live on the host, the guest configures them itself.
    hostName="$(incus config get v1 volatile.eth0.host_name)"
    incus config device set v1 eth0 ipv4.address=192.0.2.2,192.0.2.4 ipv6.address=2001:db8::2,2001:db8::4
    [ "$(incus config get v1 volatile.eth0.host_name)" = "${hostName}" ]
    ip -4 route show dev "${hostName}" | grep -qwF "192.0.2.4"
    ip -6 route show dev "${hostName}" | grep -qwF "2001:db8::4"
    ! ip -4 route show dev "${hostName}" | grep -qwF "192.0.2.3" || false
    ! ip -6 route show dev "${hostName}" | grep -qwF "2001:db8::3" || false
    ip neigh show proxy dev dummy0 | grep -qwF "192.0.2.4"
    ! ip neigh show proxy dev dummy0 | grep -qwF "192.0.2.3" || false
    incus exec v1 -- ip -4 a add 192.0.2.4/32 dev enp5s0
    incus exec v1 -- ip -6 a add 2001:db8::4/128 dev enp5s0 nodad
    ping -c1 -4 -W5 192.0.2.4
    ping -c1 -6 -W5 2001:db8::4

    # Test IPv6 is disabled and enabled live on the host, while IPv4 keeps working.
    incus config device unset v1 eth0 ipv6.address
    [ "$(incus config get v1 volatile.eth0.host_name)" = "${hostName}" ]
    ! ip -6 addr show dev "${hostName}" | grep -qF "fe80::1/128" || false
    ! ip -6 route show dev "${hostName}" | grep -qwF "2001:db8::2" || false
    ! ip neigh show proxy dev dummy0 | grep -qwF "2001:db8::2" || false
    ip -4 addr show dev "${hostName}" | grep -qF "169.254.0.1/32"
    ping -c1 -4 -W5 192.0.2.2
    ! ip -6 route get 2001:db8::2 | grep -qF "dev ${hostName}" || false
    incus config device set v1 eth0 ipv6.address=2001:db8::2
    [ "$(incus config get v1 volatile.eth0.host_name)" = "${hostName}" ]
    ip -6 addr show dev "${hostName}" | grep -qF "inet6 fe80::1/128"
    ! ip -6 addr show dev "${hostName}" | grep -F "fe80::1/128" | grep -qF tentative || false
    ip -6 route show dev "${hostName}" | grep -qwF "2001:db8::2"
    ip neigh show proxy dev dummy0 | grep -qwF "2001:db8::2"
    ping -c1 -6 -W5 2001:db8::2
    incus exec v1 -- ping -c1 -6 -W5 -I enp5s0 fe80::1

    # Test IPv4 is disabled and enabled live on the host, while IPv6 keeps working.
    incus config device unset v1 eth0 ipv4.address
    [ "$(incus config get v1 volatile.eth0.host_name)" = "${hostName}" ]
    ! ip -4 addr show dev "${hostName}" | grep -qF "169.254.0.1" || false
    ! ip -4 route show dev "${hostName}" | grep -qwF "192.0.2.2" || false
    ! ip neigh show proxy dev dummy0 | grep -qwF "192.0.2.2" || false
    ping -c1 -6 -W5 2001:db8::2
    ! ip -4 route get 192.0.2.2 | grep -qF "dev ${hostName}" || false
    incus config device set v1 eth0 ipv4.address=192.0.2.2
    [ "$(incus config get v1 volatile.eth0.host_name)" = "${hostName}" ]
    ip -4 addr show dev "${hostName}" | grep -qF "inet 169.254.0.1/32"
    ip -4 route show dev "${hostName}" | grep -qwF "192.0.2.2"
    ip neigh show proxy dev dummy0 | grep -qwF "192.0.2.2"
    ping -c1 -4 -W5 192.0.2.2
    incus exec v1 -- ping -c1 -4 -W5 169.254.0.1

    # Test both IP families work together again, both ways.
    ip -4 route get 192.0.2.2 | grep -qF "dev ${hostName}"
    ip -6 route get 2001:db8::2 | grep -qF "dev ${hostName}"
    ping -c1 -4 -W5 192.0.2.2
    ping -c1 -6 -W5 2001:db8::2
    incus exec v1 -- ping -c1 -4 -W5 192.0.2.1
    incus exec v1 -- ping -c1 -6 -W5 2001:db8::2
    incus exec v1 -- ping -c1 -4 -W5 169.254.0.1
    incus exec v1 -- ping -c1 -6 -W5 -I enp5s0 fe80::1

    incus delete -f v1

    # Create a managed routed network.
    incus network create rtest --type=routed parent=dummy0 ipv4.subnets=198.51.100.0/24,192.0.2.0/24 ipv6.subnets=2001:db8::/64

    # Test NIC validation against the network.
    incus init images:debian/13 v1 --vm -c security.nesting=true
    ! incus config device add v1 eth0 nic network=rtest ipv4.address=203.0.113.2 || false
    ! incus config device add v1 eth0 nic network=rtest ipv6.address=2001:db8:: || false
    ! incus config device add v1 eth0 nic network=rtest nictype=routed ipv4.address=192.0.2.2 || false
    incus config device add v1 eth0 nic network=rtest name=eth0 ipv4.address=192.0.2.2 ipv6.address=2001:db8::2

    # Test DHCP with the network in the default VRF, then in a separate one.
    for vrf in "" rvrf; do
        if [ -n "${vrf}" ]; then
            ip link add "${vrf}" type vrf table 100
            ip link set "${vrf}" up
            ip link set dummy0 master "${vrf}"
            ip addr add 2001:db8::1/128 dev dummy0 # Re-add the IPv6 address dropped when joining the VRF.
            incus network set rtest vrf="${vrf}"
        fi

        incus start v1
        incus wait v1 agent --timeout=90 --interval=1

        # Test the addresses are handed out over DHCP.
        for _ in $(seq 30); do
            incus exec v1 -- ip -6 a show dev enp5s0 | grep -qF "2001:db8::2/128" && break
            sleep 1
        done

        incus exec v1 -- ip -4 a show dev enp5s0 | grep -qF "192.0.2.2/32"
        incus exec v1 -- ip -6 a show dev enp5s0 | grep -qF "2001:db8::2/128"
        incus exec v1 -- ip -4 r show default | grep -qF "via 169.254.0.1"
        incus exec v1 -- ip -6 r show default | grep -qF "via fe80::1"
        ping -c1 -4 -W5 ${vrf:+-I "${vrf}"} 192.0.2.2
        ping -c1 -6 -W5 ${vrf:+-I "${vrf}"} 2001:db8::2
        incus exec v1 -- ping -c1 -4 -W5 192.0.2.1
        incus exec v1 -- ping -c1 -6 -W5 2001:db8::1

        # Test the DHCP server is stopped with the instance.
        [ -e "${INCUS_DIR}/devices/v1/dnsmasq.eth0.pid" ]
        incus stop -f v1
        [ ! -e "${INCUS_DIR}/devices/v1/dnsmasq.eth0.pid" ]
    done

    # Test the DHCP server options.
    incus network set rtest dns.nameservers=192.0.2.53,2001:db8::53 mtu=9000
    incus start v1
    dhcpArgs="$(pgrep -af "^dnsmasq .*--interface=$(incus config get v1 volatile.eth0.host_name) ")"
    echo "${dhcpArgs}" | grep -qF -- "--dhcp-option-force=6,192.0.2.53"
    echo "${dhcpArgs}" | grep -qF -- "--dhcp-option-force=option6:dns-server,[2001:db8::53]"
    echo "${dhcpArgs}" | grep -qF -- "--dhcp-option-force=26,9000"
    echo "${dhcpArgs}" | grep -qF -- ",mtu:9000,"
    incus stop -f v1

    # Test DHCP can be turned off per family.
    incus network set rtest ipv4.dhcp=false
    incus start v1
    dhcpArgs="$(pgrep -af "^dnsmasq .*--interface=$(incus config get v1 volatile.eth0.host_name) ")"
    ! echo "${dhcpArgs}" | grep -qF -- "--shared-network" || false
    echo "${dhcpArgs}" | grep -qF -- "--enable-ra"
    incus stop -f v1
    incus network set rtest ipv6.dhcp=false
    incus start v1
    [ ! -e "${INCUS_DIR}/devices/v1/dnsmasq.eth0.pid" ]
    incus stop -f v1
    incus network unset rtest ipv4.dhcp
    incus network unset rtest ipv6.dhcp

    # Test assigned addresses are handed out over DHCP.
    incus config device unset v1 eth0 ipv4.address
    incus config device unset v1 eth0 ipv6.address
    incus start v1
    incus wait v1 agent --timeout=90 --interval=1
    assignedV4="$(incus config get v1 volatile.eth0.ipv4.address)"
    assignedV6="$(incus config get v1 volatile.eth0.ipv6.address)"
    [ "${assignedV4}" = "198.51.100.1" ]
    for _ in $(seq 30); do
        incus exec v1 -- ip -6 a show dev enp5s0 | grep -qF "${assignedV6}/128" && break
        sleep 1
    done

    incus exec v1 -- ip -4 a show dev enp5s0 | grep -qF "${assignedV4}/32"
    incus exec v1 -- ip -6 a show dev enp5s0 | grep -qF "${assignedV6}/128"

    # Test every NIC keeps the link-local route its DHCP server needs to reach the instance.
    incus init images:debian/13 v2 --vm
    incus config device add v2 eth0 nic network=rtest name=eth0
    incus start v2
    for inst in v1 v2; do
        ip -6 route show table all dev "$(incus config get "${inst}" volatile.eth0.host_name)" | grep -qF "fe80::/64"
    done

    # Test the address of the first VM is still renewed while the second one runs.
    incus exec v1 -- ip -6 a del "${assignedV6}/128" dev enp5s0
    incus exec v1 -- networkctl reconfigure enp5s0
    for _ in $(seq 30); do
        incus exec v1 -- ip -6 a show dev enp5s0 | grep -qF "${assignedV6}/128" && break
        sleep 1
    done

    incus exec v1 -- ip -6 a show dev enp5s0 | grep -qF "${assignedV6}/128"

    # Test a refused change gives the running VM its NIC back as it was.
    ! incus config device set v1 eth0 ipv4.address="$(incus config get v2 volatile.eth0.ipv4.address)" || false
    [ -z "$(incus config device get v1 eth0 ipv4.address)" ]
    [ "$(incus config get v1 volatile.eth0.ipv4.address)" = "${assignedV4}" ]
    [ "$(incus config get v1 volatile.eth0.ipv6.address)" = "${assignedV6}" ]
    hostName="$(incus config get v1 volatile.eth0.host_name)"
    [ -n "${hostName}" ]
    ip -4 route show table all dev "${hostName}" | grep -qwF "${assignedV4}"
    pgrep -af "^dnsmasq .*--interface=${hostName} " | grep -qF -- ",${assignedV4},[${assignedV6}]"
    for _ in $(seq 60); do
        incus exec v1 -- ip -4 a | grep -qF "${assignedV4}/32" && incus exec v1 -- ip -6 a | grep -qF "${assignedV6}/128" && break
        sleep 1
    done

    ping -c1 -4 -W5 -I rvrf "${assignedV4}"
    ping -c1 -6 -W5 -I rvrf "${assignedV6}"
    incus delete -f v2

    # Test changing the addresses of a running VM recreates its NIC, so that the guest gets them over DHCP right away.
    incus network set rtest ipv6.subnets=2001:db8::/64,2001:db8:1::/64
    hostName="$(incus config get v1 volatile.eth0.host_name)"
    incus config device set v1 eth0 ipv4.address=192.0.2.3 ipv6.address=2001:db8:1::3
    [ "$(incus config get v1 volatile.eth0.host_name)" != "${hostName}" ]
    hostName="$(incus config get v1 volatile.eth0.host_name)"
    ip -6 addr show dev "${hostName}" | grep -qF "inet6 2001:db8:1::/64"
    pgrep -af "^dnsmasq .*--interface=${hostName} " | grep -qF -- ",192.0.2.3,[2001:db8:1::3]"
    for _ in $(seq 60); do
        incus exec v1 -- ip -6 a | grep -qF "2001:db8:1::3/128" && incus exec v1 -- ip -4 a | grep -qF "192.0.2.3/32" && break
        sleep 1
    done

    incus exec v1 -- ip -br a
    incus exec v1 -- ip -4 a | grep -qF "192.0.2.3/32"
    incus exec v1 -- ip -6 a | grep -qF "2001:db8:1::3/128"
    ping -c1 -4 -W5 -I rvrf 192.0.2.3
    ping -c1 -6 -W5 -I rvrf 2001:db8:1::3

    # Test the address of a container is changed live.
    ensure_import_testimage
    incus init testimage c1
    incus config device add c1 eth0 nic network=rtest name=eth0 ipv4.address=192.0.2.4 ipv6.address=2001:db8::4
    incus start c1
    cHostName="$(incus config get c1 volatile.eth0.host_name)"
    incus config device set c1 eth0 ipv4.address=192.0.2.5
    [ "$(incus config get c1 volatile.eth0.host_name)" = "${cHostName}" ]
    incus exec c1 -- ip -4 a show dev eth0 | grep -qF "inet 192.0.2.5/32"
    ! incus exec c1 -- ip -4 a show dev eth0 | grep -qF "192.0.2.4/32" || false
    ip -4 route show table all dev "${cHostName}" | grep -qwF "192.0.2.5"
    incus config device set c1 eth0 ipv6.address=2001:db8:1::5
    [ "$(incus config get c1 volatile.eth0.host_name)" = "${cHostName}" ]
    incus exec c1 -- ip -6 a show dev eth0 | grep -qF "inet6 2001:db8:1::5/128"
    ! incus exec c1 -- ip -6 a show dev eth0 | grep -qF "2001:db8::4/128" || false
    ip -6 route show table all dev "${cHostName}" | grep -qwF "2001:db8:1::5"
    ! ip -6 route show table all dev "${cHostName}" | grep -qwF "2001:db8::4" || false

    # Test an address used by another NIC on the network is refused.
    ! incus config device set v1 eth0 ipv4.address=192.0.2.5 || false
    [ "$(incus config device get v1 eth0 ipv4.address)" = "192.0.2.3" ]

    # Test unsetting the address of a running container assigns one from the network live.
    incus config device unset c1 eth0 ipv4.address
    assignedC1="$(incus config get c1 volatile.eth0.ipv4.address)"
    [ -n "${assignedC1}" ] && [ "${assignedC1}" != "192.0.2.5" ]
    [ "$(incus config get c1 volatile.eth0.host_name)" = "${cHostName}" ]
    incus exec c1 -- ip -4 a show dev eth0 | grep -qF "inet ${assignedC1}/32"
    ip -4 route show table all dev "${cHostName}" | grep -qwF "${assignedC1}"
    ! ip -4 route show table all dev "${cHostName}" | grep -qwF "192.0.2.5" || false
    incus delete -f c1

    # Cleanup.
    incus delete -f v1
    incus network delete rtest
    ip link delete dummy0
    ip link delete rvrf
}
