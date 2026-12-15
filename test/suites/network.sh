test_network() {
    ensure_import_testimage
    ensure_has_localhost_remote "${INCUS_ADDR}"

    incus init testimage nettest

    # Test DNS resolution of instance names
    incus network create inct$$
    incus launch testimage 0abc -n inct$$
    incus launch testimage def0 -n inct$$
    v4_addr="$(incus network get inct$$ ipv4.address | cut -d/ -f1)"
    sleep 2
    dig @"${v4_addr}" 0abc.incus
    dig @"${v4_addr}" def0.incus
    incus delete -f 0abc
    incus delete -f def0

    # Test disabling host /etc/hosts records
    dnsmasq_pid="$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")"
    ! tr '\0' ' ' < "/proc/${dnsmasq_pid}/cmdline" | grep -q -- "--no-hosts" || false
    incus network set inct$$ dns.include_hosts=false
    dnsmasq_pid="$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")"
    tr '\0' ' ' < "/proc/${dnsmasq_pid}/cmdline" | grep -q -- "--no-hosts"

    # Test that a stale dnsmasq.pid never results in an unrelated process being signalled
    sleep infinity &
    victim_pid=$!
    kill -9 "${dnsmasq_pid}"
    sed -i "s/^pid: .*/pid: ${victim_pid}/" "${INCUS_DIR}/networks/inct$$/dnsmasq.pid"
    incus network set inct$$ dns.include_hosts=true
    kill -0 "${victim_pid}"
    [ "$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")" != "${victim_pid}" ]

    # Same with a pid file lacking the process identity (written by older versions)
    dnsmasq_pid="$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")"
    kill -9 "${dnsmasq_pid}"
    sed -i -e "s/^pid: .*/pid: ${victim_pid}/" -e "/^start_time:/d" -e "/^boot_id:/d" "${INCUS_DIR}/networks/inct$$/dnsmasq.pid"
    incus network set inct$$ dns.include_hosts=false
    kill -0 "${victim_pid}"
    kill -9 "${victim_pid}"
    wait "${victim_pid}" || true

    # Test that an empty dnsmasq.pid (left by a power loss) doesn't prevent the network from starting
    dnsmasq_pid="$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")"
    kill -9 "${dnsmasq_pid}"
    : > "${INCUS_DIR}/networks/inct$$/dnsmasq.pid"
    incus network set inct$$ dns.include_hosts=true
    [ -s "${INCUS_DIR}/networks/inct$$/dnsmasq.pid" ]
    incus network delete inct$$

    # Test that used_by points at the device referencing the network
    incus network create inct$$ ipv4.address=none ipv6.address=none dns.mode=none
    incus profile create inct$$
    incus profile device add inct$$ eth0 nic network=inct$$
    incus config device add nettest eth0 nic network=inct$$
    [ "$(incus query "/1.0/networks/inct$$" | jq -r '.used_by | sort | join(" ")')" = "/1.0/instances/nettest#devices/eth0/network /1.0/profiles/inct$$#devices/eth0/network" ]

    # An instance referencing the network from two devices is listed once, without a fragment
    incus config device add nettest eth1 nic network=inct$$
    [ "$(incus query "/1.0/networks/inct$$" | jq -r '.used_by | sort | join(" ")')" = "/1.0/instances/nettest /1.0/profiles/inct$$#devices/eth0/network" ]
    incus config device remove nettest eth0
    incus config device remove nettest eth1
    incus profile delete inct$$
    incus network delete inct$$

    # Test that an explicit default MTU isn't raised by a larger external interface
    ip link add "inct$$ext" mtu 9000 type dummy
    incus network create inct$$ ipv4.address=none ipv6.address=none bridge.mtu=1500 bridge.external_interfaces="inct$$ext"
    [ "$(cat /sys/class/net/inct$$/mtu)" = "1500" ]
    incus network delete inct$$
    ip link delete "inct$$ext"

    # Standard bridge with random subnet and a bunch of options
    incus network create inct$$
    incus network set inct$$ dns.mode dynamic
    incus network set inct$$ dns.domain blah

    # Check "none" stops dnsmasq from advertising a domain or a search list.
    incus network set inct$$ dns.domain none
    dnsmasq_pid="$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")"
    ! tr '\0' '\n' < "/proc/${dnsmasq_pid}/cmdline" | grep -xF -- "-s" || false
    incus network set inct$$ dns.domain blah dns.search none
    dnsmasq_pid="$(awk '/^pid/ {print $2}' "${INCUS_DIR}/networks/inct$$/dnsmasq.pid")"
    tr '\0' '\n' < "/proc/${dnsmasq_pid}/cmdline" | grep -xF -- "--dhcp-option-force=119"
    incus network unset inct$$ dns.search
    incus network set inct$$ ipv4.routing false
    incus network set inct$$ ipv6.routing false
    incus network set inct$$ ipv6.dhcp.stateful true
    incus network set inct$$ bridge.hwaddr 00:11:22:33:44:55
    [ "$(cat /sys/class/net/inct$$/address)" = "00:11:22:33:44:55" ]

    # validate unset and patch
    [ "$(incus network get inct$$ ipv6.dhcp.stateful)" = "true" ]
    incus network unset inct$$ ipv6.dhcp.stateful
    [ "$(incus network get inct$$ ipv6.dhcp.stateful)" = "" ]
    incus query -X PATCH -d "{\\\"config\\\": {\\\"ipv6.dhcp.stateful\\\": \\\"true\\\"}}" /1.0/networks/inct$$
    [ "$(incus network get inct$$ ipv6.dhcp.stateful)" = "true" ]

    # check ipv4.address and ipv6.address can be unset without triggering random subnet generation.
    incus network unset inct$$ ipv4.address
    ! incus network show inct$$ | grep ipv4.address || false
    incus network unset inct$$ ipv6.address
    ! incus network show inct$$ | grep ipv6.address || false

    # check ipv4.address and ipv6.address can be regenerated on update using "auto" value.
    incus network set inct$$ ipv4.address auto
    incus network show inct$$ | grep ipv4.address
    incus network set inct$$ ipv6.address auto
    incus network show inct$$ | grep ipv6.address

    # delete the network
    incus network delete inct$$

    # edit network description
    incus network create inct$$ --description "Test description"
    incus network list | grep -q 'Test description'
    incus network show inct$$ | grep -q 'description: Test description'
    incus network show inct$$ | sed 's/^description:.*/description: foo/' | incus network edit inct$$
    incus network list | grep -q 'foo'
    incus network show inct$$ | grep -q 'description: foo'
    incus network delete inct$$

    # rename network
    incus network create inct$$
    incus network rename inct$$ newnet$$
    incus network list | grep -qv inct$$ # the old name is gone
    incus network delete newnet$$

    # Unconfigured bridge
    incus network create inct$$ ipv4.address=none ipv6.address=none
    incus network delete inct$$

    # Configured bridge with static assignment
    incus network create inct$$ dns.domain=test dns.mode=managed ipv6.dhcp.stateful=true
    incus network attach inct$$ nettest eth0
    v4_addr="$(incus network get inct$$ ipv4.address | cut -d/ -f1)0"
    v6_addr="$(incus network get inct$$ ipv6.address | cut -d/ -f1)00"
    incus config device set nettest eth0 ipv4.address "${v4_addr}"
    incus config device set nettest eth0 ipv6.address "${v6_addr}"
    grep -q "${v4_addr}.*nettest" "${INCUS_DIR}/networks/inct$$/dnsmasq.hosts/nettest.eth0"
    grep -q "${v6_addr}.*nettest" "${INCUS_DIR}/networks/inct$$/dnsmasq.hosts/nettest.eth0"
    incus start nettest

    incus network list-leases inct$$ | grep STATIC | grep -q "${v4_addr}"
    incus network list-leases inct$$ | grep STATIC | grep -q "${v6_addr}"

    # Request DHCPv6 lease (if udhcpc6 is in busybox image).
    busyboxUdhcpc6=1
    if ! incus exec nettest -- busybox --list | grep udhcpc6; then
        busyboxUdhcpc6=0
    fi

    if [ "$busyboxUdhcpc6" = "1" ]; then
        incus exec nettest -- udhcpc6 -f -i eth0 -n -q -t5 2>&1 | grep 'IPv6 obtained'
    fi

    # Check IPAM information
    net_ipv4="$(incus network get inct$$ ipv4.address)"
    net_ipv6="$(incus network get inct$$ ipv6.address)"

    incus network list-allocations | grep -e "${net_ipv4}" -e "${net_ipv6}"
    incus network list-allocations | grep -e "/1.0/networks/inct$$" -e "/1.0/instances/nettest"
    incus network list-allocations | grep -e "${v4_addr}" -e "${v6_addr}"
    incus network list-allocations localhost: | grep -e "${net_ipv4}" -e "${net_ipv6}"
    incus network list-allocations localhost: | grep -e "/1.0/networks/inct$$" -e "/1.0/instances/nettest"
    incus network list-allocations localhost: | grep -e "${v4_addr}" -e "${v6_addr}"

    incus delete nettest -f
    incus network delete inct$$
}
