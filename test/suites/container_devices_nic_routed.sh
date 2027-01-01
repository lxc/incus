test_container_devices_nic_routed() {
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    ctName="nt$$"
    ipRand=$(shuf -i 0-9 -n 1)

    # These special values are needed to be enabled in kernel.
    # No need to enable IPv4 forwarding, as Incus will do this on the veth host_name interface automatically.
    sysctl net.ipv6.conf.all.forwarding=1
    sysctl net.ipv6.conf.all.proxy_ndp=1

    # Standard bridge.
    incus network create "${ctName}" \
        ipv4.address=192.0.2.1/24 \
        ipv6.address=2001:db8::1/64
    sysctl net.ipv6.conf."${ctName}".proxy_ndp=1
    sysctl net.ipv6.conf."${ctName}".forwarding=1
    sysctl net.ipv4.conf."${ctName}".forwarding=1

    # Wait for IPv6 DAD to complete.
    wait_for_dad "${ctName}"

    # Create container connected to bridge (which will be used for neighbor probe testing).
    incus init testimage "${ctName}neigh"
    incus config device add "${ctName}neigh" eth0 nic network="${ctName}"
    incus start "${ctName}neigh"
    incus exec "${ctName}neigh" -- ip -4 addr add 192.0.2.254/24 dev eth0
    incus exec "${ctName}neigh" -- ip -4 route replace default via 192.0.2.1 dev eth0
    incus exec "${ctName}neigh" -- ip -6 addr add 2001:db8::FFFF/64 dev eth0
    incus exec "${ctName}neigh" -- ip -6 route replace default via 2001:db8::1 dev eth0

    # Wait for IPv6 DAD to complete.
    wait_for_dad "${ctName}neigh" eth0

    ping -c2 -W5 192.0.2.254
    ping6 -c2 -W5 "2001:db8::FFFF"

    # Create dummy vlan parent.
    # Use slash notation when setting sysctls on vlan interface (that has period in interface name).
    ip link add link "${ctName}" name "${ctName}.1234" type vlan id 1234
    sysctl net/ipv6/conf/"${ctName}.1234"/proxy_ndp=1
    sysctl net/ipv6/conf/"${ctName}.1234"/forwarding=1
    sysctl net/ipv4/conf/"${ctName}.1234"/forwarding=1

    # Add IP addresses to parent vlan interface (this is needed for automatic gateway detection in container).
    ip link set "${ctName}.1234" up
    ip addr add 192.0.3.254/32 dev "${ctName}.1234"
    ip addr add 2001:db8:2::1/128 dev "${ctName}.1234"

    # Record how many nics we started with.
    startNicCount=$(find /sys/class/net | wc -l)

    incus init testimage "${ctName}"

    # Check vlan option not allowed without parent option.
    ! incus config device add "${ctName}" eth0 nic \
        name=eth0 \
        nictype=routed \
        vlan=1234 || false

    # Check VLAN parent interface creation and teardown.
    incus config device add "${ctName}" eth0 nic \
        name=eth0 \
        nictype=routed \
        parent=${ctName} \
        vlan=1235
    incus start "${ctName}"
    stat "/sys/class/net/${ctName}.1235"
    incus stop -f "${ctName}"
    ! stat "/sys/class/net/${ctName}.1235" || false
    incus config device remove "${ctName}" eth0

    # Add routed NIC to instance.
    incus config device add "${ctName}" eth0 nic \
        name=eth0 \
        nictype=routed \
        parent=${ctName}

    # Check starting routed NIC with IPs in use on parent network is prevented.
    incus config device set "${ctName}" eth0 ipv4.address="192.0.2.254"
    ! incus start "${ctName}" || false
    incus config device set "${ctName}" eth0 ipv4.neighbor_probe=false
    incus start "${ctName}"
    incus stop "${ctName}" -f

    incus config device set "${ctName}" eth0 ipv4.address="" ipv6.address="2001:db8::FFFF"

    ! incus start "${ctName}" || false
    incus config device set "${ctName}" eth0 ipv6.neighbor_probe=false
    incus start "${ctName}"
    incus stop "${ctName}" -f
    incus config device unset "${ctName}" eth0 ipv4.neighbor_probe
    incus config device unset "${ctName}" eth0 ipv6.neighbor_probe

    # Check starting routed NIC with unused IPs.
    incus config device set "${ctName}" eth0 \
        ipv4.address="192.0.2.1${ipRand}" \
        ipv6.address="2001:db8::1${ipRand}" \
        ipv4.routes="192.0.3.0/24" \
        ipv6.routes="2001:db7::/64" \
        mtu=1600
    incus start "${ctName}"

    ctHost=$(incus config get "${ctName}" volatile.eth0.host_name)
    # Check profile routes are applied
    if ! ip -4 r list dev "${ctHost}" | grep "192.0.3.0/24"; then
        echo "ipv4.routes invalid"
        false
    fi
    if ! ip -6 r list dev "${ctHost}" | grep "2001:db7::/64"; then
        echo "ipv6.routes invalid"
        false
    fi

    # Check IP is assigned and doesn't have a broadcast address set.
    incus exec "${ctName}" -- ip a | grep "inet 192.0.2.1${ipRand}/32 scope global eth0"

    # Check neighbor proxy entries added to parent interface.
    ip neigh show proxy dev "${ctName}" | grep "192.0.2.1${ipRand}"
    ip neigh show proxy dev "${ctName}" | grep "2001:db8::1${ipRand}"

    # Check custom MTU is applied.
    if ! incus exec "${ctName}" -- ip link show eth0 | grep "mtu 1600"; then
        echo "mtu invalid"
        false
    fi

    # Check MAC address is applied.
    ctMAC=$(incus config get "${ctName}" volatile.eth0.hwaddr)
    if ! incus exec "${ctName}" -- grep -Fix "${ctMAC}" /sys/class/net/eth0/address; then
        echo "mac invalid"
        false
    fi

    # Check the host side uses the fixed MAC, the same on all hosts.
    grep -Fx "ee:ee:ee:ee:ee:ee" "/sys/class/net/${ctHost}/address"
    incus exec "${ctName}" -- ping -c1 -W5 169.254.0.1
    incus exec "${ctName}" -- ip neigh show 169.254.0.1 | grep -F "ee:ee:ee:ee:ee:ee"

    incus stop "${ctName}" --force

    # Check the instance can't use the host-side MAC, also when generated.
    ! incus config device set "${ctName}" eth0 hwaddr=ee:ee:ee:ee:ee:ee || false
    incus config set network.hwaddr_pattern=ee:ee:ee:ee:ee:ee
    incus init testimage "${ctName}mac"
    incus config device add "${ctName}mac" eth0 nic nictype=routed parent="${ctName}" ipv4.address="192.0.2.2${ipRand}" 2>&1 | grep -F "reserved for the host side"
    incus delete -f "${ctName}mac"
    incus config unset network.hwaddr_pattern

    # Check neighbor proxy entries removed from parent interface.
    ! ip neigh show proxy dev "${ctName}" | grep "192.0.2.1${ipRand}" || false
    ! ip neigh show proxy dev "${ctName}" | grep "2001:db8::1${ipRand}" || false

    # Check that MTU is inherited from parent device when not specified on device.
    ip link set "${ctName}" mtu 1605
    incus config device unset "${ctName}" eth0 mtu
    incus start "${ctName}"

    if ! incus exec "${ctName}" -- grep "1605" /sys/class/net/eth0/mtu; then
        echo "mtu not inherited from parent"
        false
    fi

    #Spin up another container with multiple IPv4 addresses (no IPv6 to check single family operation).
    incus init testimage "${ctName}2"
    incus config device add "${ctName}2" eth0 nic \
        name=eth0 \
        nictype=routed \
        parent=${ctName} \
        ipv4.address="192.0.2.2${ipRand}, 192.0.2.3${ipRand}"
    incus start "${ctName}2"
    incus exec "${ctName}2" -- ip -4 r | grep "169.254.0.1"
    ! incus exec "${ctName}2" -- ip -6 r | grep "fe80::1" || false
    incus stop -f "${ctName}2"

    # Check single IPv6 family auto default gateway works.
    incus config device unset "${ctName}2" eth0 ipv4.address
    incus config device set "${ctName}2" eth0 ipv6.address="2001:db8::2${ipRand}, 2001:db8::3${ipRand}"
    incus start "${ctName}2"
    ! incus exec "${ctName}2" -- ip r | grep "169.254.0.1" || false
    incus exec "${ctName}2" -- ip -6 r | grep "fe80::1"
    incus stop -f "${ctName}2"

    # Enable both IP families.
    incus config device set "${ctName}2" eth0 ipv4.address="192.0.2.2${ipRand}, 192.0.2.3${ipRand}"
    incus start "${ctName}2"

    # Wait for IPv6 DAD to complete.
    wait_for_dad "${ctName}" eth0
    wait_for_dad "${ctName}2" eth0

    # Check comms between containers.
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.1"
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::1"

    incus exec "${ctName}2" -- ping -c2 -W5 "192.0.2.1"
    incus exec "${ctName}2" -- ping6 -c2 -W5 "2001:db8::1"

    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.2${ipRand}"
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.3${ipRand}"

    incus exec "${ctName}" -- ping6 -c3 -W5 "2001:db8::3${ipRand}"
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::2${ipRand}"

    incus exec "${ctName}2" -- ping -c2 -W5 "192.0.2.1${ipRand}"
    incus exec "${ctName}2" -- ping6 -c2 -W5 "2001:db8::1${ipRand}"

    # Check a route used by another running instance can't be taken over.
    incus init testimage "${ctName}3"
    incus config device add "${ctName}3" eth0 nic name=eth0 nictype=routed ipv4.address="192.0.2.2${ipRand}"
    ! incus start "${ctName}3" || false
    ip -4 route show "192.0.2.2${ipRand}" | grep -F "$(incus config get "${ctName}2" volatile.eth0.host_name)"

    # Check a route of the host can't be taken over either.
    ip link add "${ctName}stl" type veth peer name "${ctName}stp"
    ip link set "${ctName}stl" up
    ip -4 route add "192.0.2.4${ipRand}/32" dev "${ctName}stl"
    incus config device set "${ctName}3" eth0 ipv4.address="192.0.2.4${ipRand}"
    ! incus start "${ctName}3" || false
    ip -4 route show "192.0.2.4${ipRand}" | grep -F "${ctName}stl"

    # Check a route left behind by an instance which isn't running gets replaced.
    incus init testimage "${ctName}4"
    incus config device add "${ctName}4" eth0 nic name=eth0 nictype=routed
    incus config set "${ctName}4" volatile.eth0.host_name="${ctName}stl"
    incus start "${ctName}3"
    ip -4 route show "192.0.2.4${ipRand}" | grep -F "$(incus config get "${ctName}3" volatile.eth0.host_name)"
    incus delete -f "${ctName}3"
    incus delete "${ctName}4"
    ip link delete "${ctName}stl" 2>/dev/null || true

    # Check addresses and routes are added live, without recreating the NIC.
    ctHost2=$(incus config get "${ctName}2" volatile.eth0.host_name)
    defaultRoute4=$(incus exec "${ctName}2" -- ip -4 route show default)
    defaultRoute6=$(incus exec "${ctName}2" -- ip -6 route show default)
    incus config device set "${ctName}2" eth0 \
        ipv4.address="192.0.2.2${ipRand}, 192.0.2.3${ipRand}, 192.0.2.4${ipRand}" \
        ipv6.address="2001:db8::2${ipRand}, 2001:db8::3${ipRand}, 2001:db8::4${ipRand}" \
        ipv4.routes="192.0.4.0/24"
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "inet 192.0.2.4${ipRand}/32 scope global eth0"
    incus exec "${ctName}2" -- ip -6 addr show dev eth0 | grep -F "inet6 2001:db8::4${ipRand}/128 scope global"
    ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.2.4${ipRand}"
    ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.4.0/24 via 192.0.2.2${ipRand}"
    ip -6 route show dev "${ctHost2}" | grep -Fw "2001:db8::4${ipRand}"
    ip neigh show proxy dev "${ctName}" | grep -Fw "192.0.2.4${ipRand}"
    ip neigh show proxy dev "${ctName}" | grep -Fw "2001:db8::4${ipRand}"
    wait_for_dad "${ctName}2" eth0
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.4${ipRand}"
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::4${ipRand}"

    # Check removing the first address, which the static route goes through.
    incus config device set "${ctName}2" eth0 \
        ipv4.address="192.0.2.3${ipRand}, 192.0.2.4${ipRand}" \
        ipv6.address="2001:db8::3${ipRand}, 2001:db8::4${ipRand}"
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    ! incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "192.0.2.2${ipRand}/32" || false
    ! incus exec "${ctName}2" -- ip -6 addr show dev eth0 | grep -F "2001:db8::2${ipRand}/128" || false
    ! ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.2.2${ipRand}" || false
    ! ip -6 route show dev "${ctHost2}" | grep -Fw "2001:db8::2${ipRand}" || false
    ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.4.0/24 via 192.0.2.3${ipRand}"
    ! ip neigh show proxy dev "${ctName}" | grep -Fw "192.0.2.2${ipRand}" || false
    ! ip neigh show proxy dev "${ctName}" | grep -Fw "2001:db8::2${ipRand}" || false
    [ "$(incus exec "${ctName}2" -- ip -4 route show default)" = "${defaultRoute4}" ]
    [ "$(incus exec "${ctName}2" -- ip -6 route show default)" = "${defaultRoute6}" ]
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.3${ipRand}"
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::3${ipRand}"

    # Check an address in use on the parent network is refused and changes nothing.
    ! incus config device set "${ctName}2" eth0 ipv4.address="192.0.2.3${ipRand}, 192.0.2.254" || false
    [ "$(incus config device get "${ctName}2" eth0 ipv4.address)" = "192.0.2.3${ipRand}, 192.0.2.4${ipRand}" ]
    incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "inet 192.0.2.4${ipRand}/32 scope global eth0"
    ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.2.4${ipRand}"
    ip neigh show proxy dev "${ctName}" | grep -Fw "192.0.2.4${ipRand}"

    # Check a failure after the old address was removed puts it back: the new address's host route belongs to the host.
    ip link add "${ctName}rb" type dummy
    ip link set "${ctName}rb" up
    ip -4 route add "192.0.2.5${ipRand}/32" dev "${ctName}rb"
    ! incus config device set "${ctName}2" eth0 ipv4.address="192.0.2.4${ipRand}, 192.0.2.5${ipRand}" || false
    [ "$(incus config device get "${ctName}2" eth0 ipv4.address)" = "192.0.2.3${ipRand}, 192.0.2.4${ipRand}" ]
    incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "inet 192.0.2.3${ipRand}/32 scope global eth0"
    ! incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "192.0.2.5${ipRand}/32" || false
    ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.2.3${ipRand}"
    ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.4.0/24 via 192.0.2.3${ipRand}"
    ip neigh show proxy dev "${ctName}" | grep -Fw "192.0.2.3${ipRand}"
    ! ip neigh show proxy dev "${ctName}" | grep -Fw "192.0.2.5${ipRand}" || false
    ip -4 route show dev "${ctName}rb" | grep -Fw "192.0.2.5${ipRand}"
    ip link delete "${ctName}rb"
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.3${ipRand}"

    # Restore the addresses and remove the static route live.
    incus config device set "${ctName}2" eth0 \
        ipv4.address="192.0.2.2${ipRand}, 192.0.2.3${ipRand}" \
        ipv6.address="2001:db8::2${ipRand}, 2001:db8::3${ipRand}"
    incus config device unset "${ctName}2" eth0 ipv4.routes
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    ! ip -4 route show dev "${ctHost2}" | grep -Fw "192.0.4.0/24" || false
    ! incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "192.0.2.4${ipRand}/32" || false
    wait_for_dad "${ctName}2" eth0
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.2${ipRand}"

    # Check an IP family is disabled and enabled live, without touching the other one.
    incus config device unset "${ctName}2" eth0 ipv6.address
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    ! incus exec "${ctName}2" -- ip -6 addr show dev eth0 scope global | grep -F "2001:db8::" || false
    ! incus exec "${ctName}2" -- ip -6 route show default | grep -F "fe80::1" || false
    ! ip -6 addr show dev "${ctHost2}" | grep -F "fe80::1/128" || false
    ! ip -6 route show | grep -Fw "2001:db8::2${ipRand}" || false
    incus exec "${ctName}2" -- ip -4 route show default | grep -F "default via 169.254.0.1 dev eth0"
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.2${ipRand}"

    incus config device set "${ctName}2" eth0 ipv6.address="2001:db8::2${ipRand}, 2001:db8::3${ipRand}"
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    ip -6 addr show dev "${ctHost2}" | grep -F "inet6 fe80::1/128"
    incus exec "${ctName}2" -- ip -6 route show default | grep -F "default via fe80::1 dev eth0"
    ip -6 route show dev "${ctHost2}" | grep -Fw "2001:db8::2${ipRand}"
    ip neigh show proxy dev "${ctName}" | grep -Fw "2001:db8::2${ipRand}"
    wait_for_dad "${ctName}2" eth0
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::2${ipRand}"
    incus exec "${ctName}2" -- ping6 -c2 -W5 "2001:db8::1"

    incus config device unset "${ctName}2" eth0 ipv4.address
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    ! incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "inet " || false
    ! incus exec "${ctName}2" -- ip -4 route show | grep -F "169.254.0.1" || false
    ! ip -4 addr show dev "${ctHost2}" | grep -F "169.254.0.1" || false
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::2${ipRand}"

    incus config device set "${ctName}2" eth0 ipv4.address="192.0.2.2${ipRand}, 192.0.2.3${ipRand}"
    [ "$(incus config get "${ctName}2" volatile.eth0.host_name)" = "${ctHost2}" ]
    incus exec "${ctName}2" -- ip -4 route show | grep -F "169.254.0.1 dev eth0"
    incus exec "${ctName}2" -- ip -4 route show default | grep -F "default via 169.254.0.1 dev eth0"
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.2${ipRand}"
    incus exec "${ctName}2" -- ping -c2 -W5 "192.0.2.1"

    # Check both IP families work together again, both ways.
    incus exec "${ctName}2" -- ip -4 route show default | grep -F "default via 169.254.0.1 dev eth0"
    incus exec "${ctName}2" -- ip -6 route show default | grep -F "default via fe80::1 dev eth0"
    incus exec "${ctName}2" -- ip -4 addr show dev eth0 | grep -F "inet 192.0.2.2${ipRand}/32"
    incus exec "${ctName}2" -- ip -6 addr show dev eth0 | grep -F "inet6 2001:db8::2${ipRand}/128"
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.2${ipRand}"
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::2${ipRand}"
    incus exec "${ctName}2" -- ping -c2 -W5 "192.0.2.1"
    incus exec "${ctName}2" -- ping6 -c2 -W5 "2001:db8::1"
    incus exec "${ctName}2" -- ping -c2 -W5 "192.0.2.1${ipRand}"
    incus exec "${ctName}2" -- ping6 -c2 -W5 "2001:db8::1${ipRand}"

    # Check IPv6 is enabled and disabled live with a global gateway, which needs a route of its own, as at start.
    incus init testimage "${ctName}3"
    incus config device add "${ctName}3" eth0 nic \
        nictype=routed \
        parent=${ctName} \
        name=eth0 \
        ipv4.address="192.0.2.7${ipRand}" \
        ipv6.host_address="2001:db8::fffe"
    incus start "${ctName}3"
    ctHost3=$(incus config get "${ctName}3" volatile.eth0.host_name)
    ! incus exec "${ctName}3" -- ip -6 route show | grep -F "2001:db8::fffe" || false

    incus config device set "${ctName}3" eth0 ipv6.address="2001:db8::7${ipRand}"
    [ "$(incus config get "${ctName}3" volatile.eth0.host_name)" = "${ctHost3}" ]
    ip -6 addr show dev "${ctHost3}" | grep -F "inet6 2001:db8::fffe/128"
    ! ip -6 addr show dev "${ctHost3}" | grep -F "2001:db8::fffe/128" | grep -F tentative || false
    incus exec "${ctName}3" -- ip -6 route show | grep -F "2001:db8::fffe dev eth0"
    incus exec "${ctName}3" -- ip -6 route show default | grep -F "default via 2001:db8::fffe dev eth0"
    wait_for_dad "${ctName}3" eth0
    incus exec "${ctName}3" -- ping6 -c2 -W5 "2001:db8::fffe"
    incus exec "${ctName}3" -- ping6 -c2 -W5 "2001:db8::1${ipRand}"
    incus exec "${ctName}" -- ping6 -c2 -W5 "2001:db8::7${ipRand}"
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.7${ipRand}"

    # A restart gets the same routes from liblxc.
    incus restart -f "${ctName}3"
    incus exec "${ctName}3" -- ip -6 route show | grep -F "2001:db8::fffe dev eth0"
    incus exec "${ctName}3" -- ip -6 route show default | grep -F "default via 2001:db8::fffe dev eth0"
    wait_for_dad "${ctName}3" eth0
    incus exec "${ctName}3" -- ping6 -c2 -W5 "2001:db8::1${ipRand}"

    incus config device unset "${ctName}3" eth0 ipv6.address
    ctHost3=$(incus config get "${ctName}3" volatile.eth0.host_name)
    ! ip -6 addr show dev "${ctHost3}" | grep -F "2001:db8::fffe" || false
    ! incus exec "${ctName}3" -- ip -6 route show | grep -F "2001:db8::fffe" || false
    ! incus exec "${ctName}3" -- ip -6 addr show dev eth0 scope global | grep -F "2001:db8::" || false
    incus exec "${ctName}" -- ping -c2 -W5 "192.0.2.7${ipRand}"
    incus exec "${ctName}3" -- ping -c2 -W5 "192.0.2.1${ipRand}"
    incus delete -f "${ctName}3"

    incus stop -f "${ctName}2"
    incus stop -f "${ctName}"

    # Check neighbor proxy entries are kept until the last instance using the address is stopped.
    incus config device set "${ctName}2" eth0 ipv4.address="192.0.2.1${ipRand}" ipv4.host_tables=100
    incus start "${ctName}"
    incus start "${ctName}2"
    incus stop -f "${ctName}2"
    ip neigh show proxy dev "${ctName}" | grep "192.0.2.1${ipRand}"
    incus stop -f "${ctName}"
    ! ip neigh show proxy dev "${ctName}" | grep "192.0.2.1${ipRand}" || false

    # Check routed on top of VLAN parent with custom routing tables.
    incus config device set "${ctName}" eth0 vlan 1234
    incus config device set "${ctName}" eth0 ipv4.host_table=100
    incus config device set "${ctName}" eth0 ipv6.host_table=101
    incus start "${ctName}"

    # Check VLAN interface created
    if ! grep "1" "/sys/class/net/${ctName}.1234/carrier"; then
        echo "vlan interface not created"
        false
    fi

    # Check static routes added to custom routing table
    ip -4 route show table 100 | grep "192.0.2.1${ipRand}"
    ip -6 route show table 101 | grep "2001:db8::1${ipRand}"

    # Undo settings
    incus stop -f "${ctName}"
    incus config device unset "${ctName}" eth0 vlan
    incus config device unset "${ctName}" eth0 ipv4.host_table
    incus config device unset "${ctName}" eth0 ipv6.host_table

    # Check that an interface which isn't a VRF is refused.
    incus config device set "${ctName}" eth0 vrf="${ctName}"
    ! incus start "${ctName}" || false

    # Add VRF
    ip link add test_vrf type vrf table 120

    # Check nic interface not in the vrf
    ! ip link show master test_vrf | grep "veth"

    # Configure VRF on nic
    incus config device set "${ctName}" eth0 vrf="test_vrf"
    incus start "${ctName}"

    # Check nic interface is in the vrf
    ip link show master test_vrf | grep "veth"

    # Check routes are in the vrf
    ip -4 route show vrf test_vrf | grep "192.0.2.1${ipRand}"
    ip -6 route show vrf test_vrf | grep "2001:db8::1${ipRand}"

    # Check no routes in the main table
    ! ip -4 route show table main | grep "192.0.2.1${ipRand}" || false
    ! ip -6 route show table main | grep "2001:db8::1${ipRand}" || false

    # Check a live change in a VRF with extra host tables is applied to, or rolled back from, every table.
    ctAddr4=$(incus config device get "${ctName}" eth0 ipv4.address)
    incus stop -f "${ctName}"
    incus config device set "${ctName}" eth0 ipv4.host_tables=121,122
    incus start "${ctName}"
    ctHostV=$(incus config get "${ctName}" volatile.eth0.host_name)
    for table in 120 121 122; do
        ip -4 route show table "${table}" | grep -Fw "192.0.2.1${ipRand}"
    done

    ip link add "${ctName}rb" type dummy
    ip link set "${ctName}rb" up
    ip -4 route add "192.0.2.8${ipRand}/32" dev "${ctName}rb" table 122
    ! incus config device set "${ctName}" eth0 ipv4.address="${ctAddr4}, 192.0.2.8${ipRand}" || false
    [ "$(incus config device get "${ctName}" eth0 ipv4.address)" = "${ctAddr4}" ]
    ! ip -4 route show table 120 | grep -Fw "192.0.2.8${ipRand}" || false
    ! ip -4 route show table 121 | grep -Fw "192.0.2.8${ipRand}" || false
    ip -4 route show table 122 | grep -Fw "192.0.2.8${ipRand}" | grep -F "dev ${ctName}rb"
    ! incus exec "${ctName}" -- ip -4 addr show dev eth0 | grep -F "192.0.2.8${ipRand}/32" || false
    ! ip neigh show proxy dev "${ctName}" | grep -Fw "192.0.2.8${ipRand}" || false
    for table in 120 121 122; do
        ip -4 route show table "${table}" | grep -Fw "192.0.2.1${ipRand}" | grep -F "dev ${ctHostV}"
    done

    ip link delete "${ctName}rb"
    incus config device set "${ctName}" eth0 ipv4.address="${ctAddr4}, 192.0.2.8${ipRand}"
    [ "$(incus config get "${ctName}" volatile.eth0.host_name)" = "${ctHostV}" ]
    for table in 120 121 122; do
        ip -4 route show table "${table}" | grep -Fw "192.0.2.8${ipRand}" | grep -F "dev ${ctHostV}"
    done

    incus exec "${ctName}" -- ip -4 addr show dev eth0 | grep -F "inet 192.0.2.8${ipRand}/32"
    incus config device set "${ctName}" eth0 ipv4.address="${ctAddr4}"
    for table in 120 121 122; do
        ! ip -4 route show table "${table}" | grep -Fw "192.0.2.8${ipRand}" || false
        ip -4 route show table "${table}" | grep -Fw "192.0.2.1${ipRand}"
    done

    incus stop -f "${ctName}"
    incus config device unset "${ctName}" eth0 ipv4.host_tables
    incus start "${ctName}"

    # Delete test VRF
    ip link delete test_vrf

    # Check volatile cleanup on stop.
    incus stop -f "${ctName}"
    if incus config show "${ctName}" | grep volatile.eth0 | grep -v volatile.eth0.hwaddr | grep -v volatile.eth0.name; then
        echo "unexpected volatile key remains"
        false
    fi

    # Check parent device is still up.
    if ! grep "1" "/sys/class/net/${ctName}/carrier"; then
        echo "parent is down"
        false
    fi

    # Check we haven't left any NICS lying around.
    endNicCount=$(find /sys/class/net | wc -l)
    if [ "$startNicCount" != "$endNicCount" ]; then
        echo "leftover NICS detected"
        false
    fi

    incus config device remove "${ctName}" eth0
    incus start "${ctName}"

    # Test attached and connected keys.
    incus config device add "${ctName}" eth0 nic network="${ctName}" name=eth0
    incus exec "${ctName}" ip link set eth0 up
    [ "$(incus file pull "${ctName}/sys/class/net/eth0/operstate" -)" = "up" ]
    incus config device set "${ctName}" eth0 connected=false
    incus exec "${ctName}" ip link set eth0 up
    [ "$(incus file pull "${ctName}/sys/class/net/eth0/operstate" -)" = "down" ]
    incus config device set "${ctName}" eth0 attached=false
    ! incus file pull "${ctName}/sys/class/net/eth0/operstate" - || false
    incus config device set "${ctName}" eth0 connected=true
    ! incus file pull "${ctName}/sys/class/net/eth0/operstate" - || false
    incus config device set "${ctName}" eth0 attached=true
    incus exec "${ctName}" ip link set eth0 up
    [ "$(incus file pull "${ctName}/sys/class/net/eth0/operstate" -)" = "up" ]
    incus config device set "${ctName}" eth0 connected=false
    incus exec "${ctName}" ip link set eth0 up
    [ "$(incus file pull "${ctName}/sys/class/net/eth0/operstate" -)" = "down" ]
    # Check that it survives a reboot.
    incus restart "${ctName}"
    incus exec "${ctName}" ip link set eth0 up
    [ "$(incus file pull "${ctName}/sys/class/net/eth0/operstate" -)" = "down" ]

    # Test address assignment from a managed routed network.
    incus network create "${ctName}r" --type=routed ipv4.subnets=198.51.100.0/30 ipv6.subnets=2001:db8:5::/64
    incus init testimage "${ctName}a"
    incus config device add "${ctName}a" eth0 nic network="${ctName}r" name=eth0
    incus copy "${ctName}a" "${ctName}b"
    incus copy "${ctName}a" "${ctName}c"
    incus start "${ctName}a"
    [ "$(incus config get "${ctName}a" volatile.eth0.ipv4.address)" = "198.51.100.1" ]
    [ "$(incus config get "${ctName}a" volatile.eth0.ipv6.address)" = "2001:db8:5::1" ]
    incus exec "${ctName}a" -- ip -4 addr show eth0 | grep -F "198.51.100.1/32"
    wait_for_dad "${ctName}a" eth0
    ping -c2 -W5 198.51.100.1
    ping6 -c2 -W5 2001:db8:5::1

    # Test the next free address is used and running out of addresses.
    incus start "${ctName}b"
    [ "$(incus config get "${ctName}b" volatile.eth0.ipv4.address)" = "198.51.100.2" ]
    [ "$(incus config get "${ctName}b" volatile.eth0.ipv6.address)" = "2001:db8:5::2" ]
    ! incus start "${ctName}c" || false

    # Test the address is kept on restart and released with the instance.
    incus restart -f "${ctName}a"
    [ "$(incus config get "${ctName}a" volatile.eth0.ipv4.address)" = "198.51.100.1" ]
    [ "$(incus config get "${ctName}a" volatile.eth0.ipv6.address)" = "2001:db8:5::1" ]
    incus delete -f "${ctName}a"
    incus start "${ctName}c"
    [ "$(incus config get "${ctName}c" volatile.eth0.ipv4.address)" = "198.51.100.1" ]
    [ "$(incus config get "${ctName}c" volatile.eth0.ipv6.address)" = "2001:db8:5::1" ]

    # Test copies get new addresses.
    incus stop -f "${ctName}c"
    incus copy "${ctName}c" "${ctName}d"
    [ -z "$(incus config get "${ctName}d" volatile.eth0.ipv4.address)" ]
    incus delete "${ctName}d"

    # Test a configured address replaces the assigned one.
    incus stop -f "${ctName}b"
    incus config device set "${ctName}b" eth0 ipv6.address=2001:db8:5::99
    incus start "${ctName}b"
    [ -z "$(incus config get "${ctName}b" volatile.eth0.ipv6.address)" ]
    [ "$(incus config get "${ctName}b" volatile.eth0.ipv4.address)" = "198.51.100.2" ]
    incus exec "${ctName}b" -- ip -6 addr show eth0 | grep -F "2001:db8:5::99/128"

    # Test a new address is assigned when the subnets no longer contain the assigned one.
    incus network set "${ctName}r" ipv4.subnets=203.0.113.0/30
    incus start "${ctName}c"
    [ "$(incus config get "${ctName}c" volatile.eth0.ipv4.address)" = "203.0.113.1" ]
    [ "$(incus config get "${ctName}c" volatile.eth0.ipv6.address)" = "2001:db8:5::1" ]
    incus exec "${ctName}c" -- ip -4 addr show eth0 | grep -F "203.0.113.1/32"

    # Test addresses can't be used twice and the network's routing keys can't be overridden.
    incus init testimage "${ctName}e"
    incus config device add "${ctName}e" eth0 nic network="${ctName}r" name=eth0 ipv4.address=203.0.113.1
    ! incus start "${ctName}e" || false
    ! incus config device set "${ctName}e" eth0 ipv4.routes=192.0.2.0/24 || false
    ! incus config device set "${ctName}e" eth0 ipv4.host_address=192.0.2.1 || false
    ! incus config device set "${ctName}e" eth0 ipv4.address=203.0.113.1,203.0.113.2 || false
    ! incus config device set "${ctName}e" eth0 ipv6.address=2001:db8:5:0::77 || false

    # Test an assigned address is kept when another NIC configured it.
    incus restart -f "${ctName}c"
    [ "$(incus config get "${ctName}c" volatile.eth0.ipv4.address)" = "203.0.113.1" ]
    [ "$(incus config get "${ctName}c" volatile.eth0.ipv6.address)" = "2001:db8:5::1" ]
    ! incus start "${ctName}e" || false
    incus config device set "${ctName}e" eth0 ipv4.address=203.0.113.2
    incus start "${ctName}e"

    # Test addresses of unmanaged routed NICs aren't assigned.
    incus network set "${ctName}r" ipv4.subnets=203.0.113.0/24
    incus init testimage "${ctName}f"
    incus config device add "${ctName}f" eth0 nic nictype=routed name=eth0 ipv4.address=203.0.113.3
    incus init testimage "${ctName}g"
    incus config device add "${ctName}g" eth0 nic network="${ctName}r" name=eth0
    incus start "${ctName}g"
    [ "$(incus config get "${ctName}g" volatile.eth0.ipv4.address)" = "203.0.113.4" ]

    # Test only one NIC per instance can use the automatic gateways.
    ! incus config device add "${ctName}g" eth1 nic network="${ctName}r" name=eth1 || false
    incus config device add "${ctName}g" eth1 nic network="${ctName}r" name=eth1 ipv4.gateway=none ipv6.gateway=none

    # Test NICs from a shared profile get their own addresses.
    incus profile create "${ctName}p"
    incus profile device add "${ctName}p" eth0 nic network="${ctName}r" name=eth0
    incus init testimage "${ctName}h" --profile default --profile "${ctName}p"
    incus init testimage "${ctName}i" --profile default --profile "${ctName}p"
    incus start "${ctName}h" "${ctName}i"
    [ -n "$(incus config get "${ctName}h" volatile.eth0.ipv4.address)" ]
    [ "$(incus config get "${ctName}h" volatile.eth0.ipv4.address)" != "$(incus config get "${ctName}i" volatile.eth0.ipv4.address)" ]
    [ "$(incus config get "${ctName}h" volatile.eth0.ipv6.address)" != "$(incus config get "${ctName}i" volatile.eth0.ipv6.address)" ]

    # Test an assigned address restored from a snapshot is replaced when another NIC got it.
    incus init testimage "${ctName}j"
    incus config device add "${ctName}j" eth0 nic network="${ctName}r" name=eth0
    incus start "${ctName}j"
    heldV4="$(incus config get "${ctName}j" volatile.eth0.ipv4.address)"
    incus snapshot create "${ctName}j" snap0
    incus stop -f "${ctName}j"
    incus config device set "${ctName}j" eth0 ipv4.address=203.0.113.200
    incus start "${ctName}j"
    incus init testimage "${ctName}k"
    incus config device add "${ctName}k" eth0 nic network="${ctName}r" name=eth0
    incus start "${ctName}k"
    [ "$(incus config get "${ctName}k" volatile.eth0.ipv4.address)" = "${heldV4}" ]
    incus stop -f "${ctName}j"
    incus snapshot restore "${ctName}j" snap0
    incus start "${ctName}j"
    [ -n "$(incus config get "${ctName}j" volatile.eth0.ipv4.address)" ]
    [ "$(incus config get "${ctName}j" volatile.eth0.ipv4.address)" != "${heldV4}" ]
    [ "$(incus config get "${ctName}k" volatile.eth0.ipv4.address)" = "${heldV4}" ]

    # Test an address set by hand is replaced when another NIC holds it.
    incus stop -f "${ctName}j"
    incus config set "${ctName}j" volatile.eth0.ipv4.address="${heldV4}"
    incus start "${ctName}j"
    [ "$(incus config get "${ctName}j" volatile.eth0.ipv4.address)" != "${heldV4}" ]

    incus delete -f "${ctName}b" "${ctName}c" "${ctName}e" "${ctName}f" "${ctName}g" "${ctName}h" "${ctName}i" "${ctName}j" "${ctName}k"
    incus profile delete "${ctName}p"
    incus network delete "${ctName}r"

    # Test addresses configured on the host aren't assigned.
    incus network create "${ctName}r" --type=routed ipv4.subnets=198.51.100.0/29
    ip addr add 198.51.100.1/32 dev lo
    incus init testimage "${ctName}a"
    incus config device add "${ctName}a" eth0 nic network="${ctName}r" name=eth0
    incus start "${ctName}a"
    [ "$(incus config get "${ctName}a" volatile.eth0.ipv4.address)" = "198.51.100.2" ]
    ip addr del 198.51.100.1/32 dev lo

    # Test the state of a network without a parent can be queried.
    incus network info "${ctName}r"

    # Test the VRF can't be changed while a running instance uses the network.
    ! incus network set "${ctName}r" vrf="${ctName}v" || false
    incus delete -f "${ctName}a"
    incus network set "${ctName}r" vrf="${ctName}v"
    incus network delete "${ctName}r"

    # Test routed network validation.
    ! incus network create "${ctName}r" --type=routed ipv4.subnets=203.0.113.1/24 || false
    ! incus network create "${ctName}r" --type=routed ipv4.host_table=100 || false
    ! incus network create "${ctName}r" --type=routed vlan=10 || false

    # Test renaming and deleting the network also handles its AppArmor profile.
    incus network create "${ctName}r" --type=routed
    profiles="${INCUS_DIR}/security/apparmor/profiles"
    if [ -e "${profiles}/incus_dnsmasq-${ctName}r" ]; then
        incus network rename "${ctName}r" "${ctName}s"
        [ ! -e "${profiles}/incus_dnsmasq-${ctName}r" ]
        [ -e "${profiles}/incus_dnsmasq-${ctName}s" ]
        incus network delete "${ctName}s"
        [ ! -e "${profiles}/incus_dnsmasq-${ctName}s" ]
    else
        incus network delete "${ctName}r"
    fi

    # Cleanup routed checks
    incus delete "${ctName}" -f
    incus delete "${ctName}2" -f
    incus delete "${ctName}neigh" -f
    ip link delete "${ctName}.1234"
    incus network show "${ctName}"
    incus network delete "${ctName}"
}
