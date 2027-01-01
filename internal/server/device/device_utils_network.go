package device

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mdlayher/arp"
	"github.com/mdlayher/ndp"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/server/bgp"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	pcidev "github.com/lxc/incus/v7/internal/server/device/pci"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/ip"
	"github.com/lxc/incus/v7/internal/server/network"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

// Instances can be started in parallel, so lock the creation of VLANs.
var networkCreateSharedDeviceLock sync.Mutex

// NetworkSetDevMTU sets the MTU setting for a named network device if different from current.
func NetworkSetDevMTU(devName string, mtu uint32) error {
	curMTU, err := network.GetDevMTU(devName)
	if err != nil {
		return err
	}

	// Only try and change the MTU if the requested mac is different to current one.
	if curMTU != mtu {
		link := &ip.Link{Name: devName}
		err := link.SetMTU(mtu)
		if err != nil {
			return err
		}
	}

	return nil
}

// NetworkGetDevMAC retrieves the current MAC setting for a named network device.
func NetworkGetDevMAC(devName string) (string, error) {
	content, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/address", devName))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(content)), nil
}

// NetworkSetDevMAC sets the MAC setting for a named network device if different from current.
func NetworkSetDevMAC(devName string, mac string) error {
	curMac, err := NetworkGetDevMAC(devName)
	if err != nil {
		return err
	}

	// Only try and change the MAC if the requested mac is different to current one.
	if curMac != mac {
		hwaddr, err := net.ParseMAC(mac)
		if err != nil {
			return fmt.Errorf("Failed parsing MAC address %q: %w", mac, err)
		}

		link := &ip.Link{Name: devName}
		err = link.SetAddress(hwaddr)
		if err != nil {
			return err
		}
	}

	return nil
}

// networkNICUsesVLANDevice checks whether a NIC uses the given parent and VLAN, resolving managed networks.
func networkNICUsesVLANDevice(s *state.State, dev deviceConfig.Device, parent string, vlanID string, networks map[string]map[string]string) bool {
	if dev["type"] != "nic" {
		return false
	}

	devParent := dev["parent"]
	devVLAN := dev["vlan"]
	if dev["network"] != "" {
		netConfig, found := networks[dev["network"]]
		if !found {
			n, err := network.LoadByName(s, api.ProjectDefaultName, dev["network"])
			if err == nil {
				netConfig = n.Config()
			}

			networks[dev["network"]] = netConfig
		}

		devParent = netConfig["parent"]
		devVLAN = netConfig["vlan"]
	}

	return devParent == parent && devVLAN == vlanID
}

// networkRemoveInterfaceIfNeeded removes a network interface by name but only if no other instance is using it.
func networkRemoveInterfaceIfNeeded(s *state.State, nic string, current instance.Instance, parent string, vlanID string) error {
	// Check if it's used by another instance.
	instances, err := instance.LoadNodeAll(s, instancetype.Any)
	if err != nil {
		return err
	}

	networks := map[string]map[string]string{}
	for _, inst := range instances {
		if inst.Name() == current.Name() && inst.Project().Name == current.Project().Name {
			continue
		}

		for devName, dev := range inst.ExpandedDevices() {
			if !networkNICUsesVLANDevice(s, dev, parent, vlanID, networks) {
				continue
			}

			// Check if another running instance created the device, if so, don't touch it.
			if util.IsTrue(inst.ExpandedConfig()[fmt.Sprintf("volatile.%s.last_state.created", devName)]) {
				return nil
			}
		}
	}

	return network.InterfaceRemove(nic)
}

// networkNeighProxyDeleteIfNeeded deletes the neighbor proxy entries that no other started NIC uses.
// The caller must hold networkCreateSharedDeviceLock.
func networkNeighProxyDeleteIfNeeded(s *state.State, current instance.Instance, currentDevName string, entries ...ip.NeighProxy) error {
	instances, err := instance.LoadNodeAll(s, instancetype.Any)
	if err != nil {
		return err
	}

	inUse := func(entry ip.NeighProxy) bool {
		for _, inst := range instances {
			isCurrent := inst.Name() == current.Name() && inst.Project().Name == current.Project().Name

			for devName, dev := range inst.ExpandedDevices() {
				if dev["type"] != "nic" || dev["parent"] == "" || (isCurrent && devName == currentDevName) {
					continue
				}

				// Skip NICs that aren't started.
				hostName := inst.ExpandedConfig()[fmt.Sprintf("volatile.%s.host_name", devName)]
				if hostName == "" {
					continue
				}

				// Only routed and ipvlan (l3s mode) NICs have neighbor proxy entries.
				switch dev["nictype"] {
				case "routed":
					// A failed start leaves the volatile key behind, so check the interface too.
					if !network.InterfaceExists(hostName) {
						continue
					}

				case "ipvlan":
					if dev["mode"] == ipvlanModeL2 {
						continue
					}

				default:
					continue
				}

				for _, key := range []string{"ipv4.address", "ipv6.address"} {
					for _, addr := range util.SplitNTrimSpace(dev[key], ",", -1, true) {
						address := net.ParseIP(addr)
						if address == nil || !address.Equal(entry.Addr) {
							continue
						}

						// Check if its entry for the address is on the same interface.
						proxyDevName := network.GetHostDevice(dev["parent"], dev["vlan"])
						if dev["nictype"] == "routed" {
							proxyDevName = nicRoutedNeighProxyDevice(proxyDevName, address)
						}

						if proxyDevName == entry.DevName {
							return true
						}
					}
				}
			}
		}

		return false
	}

	errs := []error{}

	for _, entry := range entries {
		if inUse(entry) {
			continue
		}

		err := entry.Delete()
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// networkCreateVlanDeviceIfNeeded creates a VLAN device if doesn't already exist.
func networkCreateVlanDeviceIfNeeded(s *state.State, parent string, vlanDevice string, vlanID string, gvrp bool) (string, error) {
	if vlanID != "" {
		created, err := network.VLANInterfaceCreate(parent, vlanDevice, vlanID, gvrp)
		if err != nil {
			return "", err
		}

		if created {
			return "created", nil
		}

		// Check if it was created for another running instance.
		instances, err := instance.LoadNodeAll(s, instancetype.Any)
		if err != nil {
			return "", err
		}

		networks := map[string]map[string]string{}
		for _, inst := range instances {
			for devName, dev := range inst.ExpandedDevices() {
				if !networkNICUsesVLANDevice(s, dev, parent, vlanID, networks) {
					continue
				}

				// Check if another running instance created the device, if so, mark it as created.
				if util.IsTrue(inst.ExpandedConfig()[fmt.Sprintf("volatile.%s.last_state.created", devName)]) {
					return "reused", nil
				}
			}
		}
	}

	return "existing", nil
}

// networkInterfaceCheckNotInUse checks that the interface isn't in use by the host as a bridge or bond
// member or through assigned IP addresses.
func networkInterfaceCheckNotInUse(nicName string) error {
	// Check if the interface is a bridge or bond member.
	masterPath, err := os.Readlink(fmt.Sprintf("/sys/class/net/%s/master", nicName))
	if err == nil {
		return fmt.Errorf("Interface %q is in use by the host (member of %q)", nicName, filepath.Base(masterPath))
	}

	// Check if the interface has IP addresses assigned.
	addresses, _, err := network.InterfaceStatus(nicName)
	if err != nil {
		return err
	}

	if len(addresses) > 0 {
		return fmt.Errorf("Interface %q is in use by the host (has assigned IP addresses)", nicName)
	}

	return nil
}

// networkSnapshotPhysicalNIC records properties of the NIC to volatile so they can be restored later.
func networkSnapshotPhysicalNIC(hostName string, volatile map[string]string) error {
	// Store current MTU for restoration on detach.
	mtu, err := network.GetDevMTU(hostName)
	if err != nil {
		return err
	}

	volatile["last_state.mtu"] = fmt.Sprintf("%d", mtu)

	// Store current MAC for restoration on detach
	mac, err := NetworkGetDevMAC(hostName)
	if err != nil {
		return err
	}

	volatile["last_state.hwaddr"] = mac

	// Store the kind of device so that what comes back can be compared against it.
	linkInfo, err := ip.LinkByName(hostName)
	if err != nil {
		return err
	}

	volatile["last_state.kind"] = networkLinkKind(linkInfo)

	return nil
}

// networkLinkKind returns the kind of a link, using "physical" for those which don't have one.
func networkLinkKind(linkInfo ip.LinkInfo) string {
	if linkInfo.Kind == "" {
		return "physical"
	}

	return linkInfo.Kind
}

// networkRestorePhysicalNIC restores NIC properties from volatile to what they were before it was attached.
func networkRestorePhysicalNIC(hostName string, volatile map[string]string) error {
	// If we created the "physical" device and then it should be removed.
	if util.IsTrue(volatile["last_state.created"]) {
		return network.InterfaceRemove(hostName)
	}

	// Refuse a device of another kind handed back in place of the one the instance was given.
	if volatile["last_state.kind"] != "" {
		linkInfo, err := ip.LinkByName(hostName)
		if err != nil {
			return fmt.Errorf("Failed to get link info for %q: %w", hostName, err)
		}

		if networkLinkKind(linkInfo) != volatile["last_state.kind"] {
			_ = network.InterfaceRemove(hostName)
			return fmt.Errorf("Interface %q isn't the device given to the instance", hostName)
		}
	}

	// Bring the interface down, as this is sometimes needed to change settings on the nic.
	link := &ip.Link{Name: hostName}
	err := link.SetDown()
	if err != nil {
		return fmt.Errorf("Failed to bring down \"%s\": %w", hostName, err)
	}

	// If MTU value is specified then there is an original MTU that needs restoring.
	if volatile["last_state.mtu"] != "" {
		mtuInt, err := strconv.ParseUint(volatile["last_state.mtu"], 10, 32)
		if err != nil {
			return fmt.Errorf("Failed to convert mtu for \"%s\" mtu \"%s\": %w", hostName, volatile["last_state.mtu"], err)
		}

		err = NetworkSetDevMTU(hostName, uint32(mtuInt))
		if err != nil {
			return fmt.Errorf("Failed to restore physical dev \"%s\" mtu to \"%d\": %w", hostName, mtuInt, err)
		}
	}

	// If MAC value is specified then there is an original MAC that needs restoring.
	if volatile["last_state.hwaddr"] != "" {
		err := NetworkSetDevMAC(hostName, volatile["last_state.hwaddr"])
		if err != nil {
			return fmt.Errorf("Failed to restore physical dev \"%s\" mac to \"%s\": %w", hostName, volatile["last_state.hwaddr"], err)
		}
	}

	return nil
}

// networkCreateVethPair creates and configures a veth pair. It will set the hwaddr and mtu settings
// in the supplied config to the newly created peer interface. If mtu is not specified, but parent
// is supplied in config, then the MTU of the new peer interface will inherit the parent MTU.
// Accepts the name and optional MAC address of the host side interface, and returns the peer interface name and MTU used.
func networkCreateVethPair(hostName string, hostHwaddr net.HardwareAddr, m deviceConfig.Device) (string, uint32, error) {
	var err error

	veth := &ip.Veth{
		Link: ip.Link{
			Name:    hostName,
			Up:      true,
			Master:  m["vrf"],
			Address: hostHwaddr,
		},
		Peer: ip.Link{
			Name: network.RandomDevName("veth"),
		},
	}

	// Set the MTU on both ends.
	// The host side should always line up with the bridge to avoid accidentally lowering the bridge MTU.
	// The instance side should use the configured MTU (if any), if not, it should match the host side.
	var instanceMTU uint32
	var parentMTU uint32

	if m["parent"] != "" {
		mtu, err := network.GetDevMTU(m["parent"])
		if err != nil {
			return "", 0, fmt.Errorf("Failed to get the parent MTU: %w", err)
		}

		parentMTU = uint32(mtu)
	}

	if m["mtu"] != "" {
		mtu, err := strconv.ParseUint(m["mtu"], 10, 32)
		if err != nil {
			return "", 0, fmt.Errorf("Invalid MTU specified: %w", err)
		}

		instanceMTU = uint32(mtu)
	}

	if instanceMTU == 0 && parentMTU > 0 {
		instanceMTU = parentMTU
	}

	if parentMTU == 0 && instanceMTU > 0 {
		parentMTU = instanceMTU
	}

	if instanceMTU > 0 {
		veth.Peer.MTU = instanceMTU
	}

	if parentMTU > 0 {
		veth.MTU = parentMTU
	}

	// Set the MAC address on peer.
	if m["hwaddr"] != "" {
		hwaddr, err := net.ParseMAC(m["hwaddr"])
		if err != nil {
			return "", 0, fmt.Errorf("Failed parsing MAC address %q: %w", m["hwaddr"], err)
		}

		veth.Peer.Address = hwaddr
	}

	// Set TX queue length on both ends.
	if m["queue.tx.length"] != "" {
		nicTXqlen, err := strconv.ParseUint(m["queue.tx.length"], 10, 32)
		if err != nil {
			return "", 0, fmt.Errorf("Invalid txqueuelen specified: %w", err)
		}

		veth.TXQueueLength = uint32(nicTXqlen)
	} else if m["parent"] != "" {
		veth.TXQueueLength, err = network.GetTXQueueLength(m["parent"])
		if err != nil {
			return "", 0, fmt.Errorf("Failed to get the parent txqueuelen: %w", err)
		}
	}

	veth.Peer.TXQueueLength = veth.TXQueueLength

	// Add and configure the interface in one operation to reduce the number of executions and to avoid
	// systemd-udevd from applying the default MACAddressPolicy=persistent policy.
	err = veth.Add()
	if err != nil {
		return "", 0, fmt.Errorf("Failed to create the veth interfaces %q and %q: %w", hostName, veth.Peer.Name, err)
	}

	return veth.Peer.Name, veth.Peer.MTU, nil
}

// networkCreateTap creates and configures a TAP device, with an optional host-side MAC address.
// Returns the MTU used.
func networkCreateTap(hostName string, hostHwaddr net.HardwareAddr, m deviceConfig.Device) (uint32, error) {
	tuntap := &ip.Tuntap{
		Name:       hostName,
		Mode:       "tap",
		MultiQueue: true,
		Master:     m["vrf"],
	}

	err := tuntap.Add()
	if err != nil {
		return 0, fmt.Errorf("Failed to create the tap interfaces %q: %w", hostName, err)
	}

	reverter := revert.New()
	defer reverter.Fail()

	link := &ip.Link{Name: hostName}

	if hostHwaddr != nil {
		err = link.SetAddress(hostHwaddr)
		if err != nil {
			return 0, fmt.Errorf("Failed to set the MAC address of the tap interface %q: %w", hostName, err)
		}
	}

	err = link.SetUp()
	if err != nil {
		return 0, fmt.Errorf("Failed to bring up the tap interface %q: %w", hostName, err)
	}

	reverter.Add(func() { _ = network.InterfaceRemove(hostName) })

	// Set the MTU on both ends.
	// The host side should always line up with the bridge to avoid accidentally lowering the bridge MTU.
	// The instance side should use the configured MTU (if any), if not, it should match the host side.
	var mtu uint32
	var instanceMTU uint32
	var parentMTU uint32

	if m["parent"] != "" {
		mtu, err := network.GetDevMTU(m["parent"])
		if err != nil {
			return 0, fmt.Errorf("Failed to get the parent MTU: %w", err)
		}

		parentMTU = uint32(mtu)
	}

	if m["mtu"] != "" {
		mtu, err := strconv.ParseUint(m["mtu"], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("Invalid MTU specified: %w", err)
		}

		instanceMTU = uint32(mtu)
	}

	mtu = max(instanceMTU, parentMTU)

	if mtu > 0 {
		err = NetworkSetDevMTU(hostName, mtu)
		if err != nil {
			return 0, fmt.Errorf("Failed to set the MTU %d: %w", mtu, err)
		}
	}

	// Set TX queue length on both ends.
	var txqueuelen uint32
	if m["queue.tx.length"] != "" {
		nicTXqlen, err := strconv.ParseUint(m["queue.tx.length"], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("Invalid txqueuelen specified: %w", err)
		}

		txqueuelen = uint32(nicTXqlen)
	} else if m["parent"] != "" {
		txqueuelen, err = network.GetTXQueueLength(m["parent"])
		if err != nil {
			return 0, fmt.Errorf("Failed to get the parent txqueuelen: %w", err)
		}
	}

	if txqueuelen > 0 {
		err = link.SetTXQueueLength(txqueuelen)
		if err != nil {
			return 0, fmt.Errorf("Failed to set the TX queue length %d: %w", txqueuelen, err)
		}
	}

	reverter.Success()

	return mtu, nil
}

// networkVethFillFromVolatile fills veth host_name and hwaddr fields from volatile if not set in device config.
func networkVethFillFromVolatile(device deviceConfig.Device, volatile map[string]string) {
	// If not configured, check if volatile data contains the most recently added host_name.
	if device["host_name"] == "" {
		device["host_name"] = volatile["host_name"]
	}

	// If not configured, check if volatile data contains the most recently added hwaddr.
	if device["hwaddr"] == "" {
		device["hwaddr"] = volatile["hwaddr"]
	}
}

// nicCheckRestrictedRoutes checks a NIC's host-side routes against the project's restricted.networks.subnets.
func nicCheckRestrictedRoutes(p api.Project, config deviceConfig.Device, networkName string) error {
	if !util.IsTrue(p.Config["restricted"]) || p.Config["restricted.devices.nic"] == "allow" {
		return nil
	}

	var err error
	var routes []*net.IPNet
	for _, k := range []string{"ipv4.routes", "ipv6.routes", "ipv4.routes.external", "ipv6.routes.external"} {
		if config[k] == "" {
			continue
		}

		routes, err = network.SubnetParseAppend(routes, util.SplitNTrimSpace(config[k], ",", -1, false)...)
		if err != nil {
			return err
		}
	}

	if len(routes) == 0 {
		return nil
	}

	// Only the subnets listed for this network apply.
	var allowed []*net.IPNet
	for _, subnetRaw := range util.SplitNTrimSpace(p.Config["restricted.networks.subnets"], ",", -1, true) {
		subnetNetwork, subnetStr, ok := strings.Cut(subnetRaw, ":")
		if !ok || subnetNetwork != networkName {
			continue
		}

		_, subnet, err := net.ParseCIDR(subnetStr)
		if err != nil {
			return err
		}

		allowed = append(allowed, subnet)
	}

	for _, route := range routes {
		if !slices.ContainsFunc(allowed, func(subnet *net.IPNet) bool { return network.SubnetContains(subnet, route) }) {
			return fmt.Errorf("Route %q not allowed in project", route.String())
		}
	}

	return nil
}

// networkNICRouteAdd applies any static host-side routes configured for an instance NIC.
// If viaIPv4 or viaIPv6 are non-empty, they are used as the next-hop gateway for routes of the matching family.
func networkNICRouteAdd(routeDev string, viaIPv4 string, viaIPv6 string, routes ...string) error {
	if !network.InterfaceExists(routeDev) {
		return fmt.Errorf("Route interface missing %q", routeDev)
	}

	var parsedViaIPv4, parsedViaIPv6 net.IP

	if !util.IsNoneOrEmpty(viaIPv4) {
		parsedViaIPv4 = net.ParseIP(viaIPv4)
		if parsedViaIPv4 == nil || parsedViaIPv4.To4() == nil {
			return fmt.Errorf("Invalid IPv4 next-hop address %q", viaIPv4)
		}
	}

	if !util.IsNoneOrEmpty(viaIPv6) {
		parsedViaIPv6 = net.ParseIP(viaIPv6)
		if parsedViaIPv6 == nil || parsedViaIPv6.To4() != nil {
			return fmt.Errorf("Invalid IPv6 next-hop address %q", viaIPv6)
		}
	}

	reverter := revert.New()
	defer reverter.Fail()

	for _, r := range routes {
		route := r // Local var for revert.
		ipNet, err := ip.ParseIPNet(route)
		if err != nil {
			return fmt.Errorf("Invalid route %q: %w", route, err)
		}

		ipVersion := ip.FamilyV4
		via := parsedViaIPv4
		if ipNet.IP.To4() == nil {
			ipVersion = ip.FamilyV6
			via = parsedViaIPv6
		}

		// Add IP route (using boot proto to avoid conflicts with network defined static routes).
		r := &ip.Route{
			DevName: routeDev,
			Route:   ipNet,
			Proto:   "boot",
			Family:  ipVersion,
			Via:     via,
		}

		err = r.Add()
		if err != nil {
			return err
		}

		reverter.Add(func() {
			r := &ip.Route{
				DevName: routeDev,
				Route:   ipNet,
				Proto:   "boot",
				Family:  ipVersion,
				Via:     via,
			}

			_ = r.Flush()
		})
	}

	reverter.Success()

	return nil
}

// networkNICRouteDelete deletes any static host-side routes configured for an instance NIC.
// If viaIPv4 or viaIPv6 are non-empty, they are used as the next-hop gateway for routes of the matching family.
// Logs any errors and continues to next route to remove.
func networkNICRouteDelete(routeDev string, viaIPv4 string, viaIPv6 string, routes ...string) {
	if routeDev == "" {
		logger.Errorf("Failed removing static route, empty route device specified")
		return
	}

	if !network.InterfaceExists(routeDev) {
		return // Routes will already be gone if device doesn't exist.
	}

	var parsedViaIPv4, parsedViaIPv6 net.IP

	if !util.IsNoneOrEmpty(viaIPv4) {
		parsedViaIPv4 = net.ParseIP(viaIPv4)
		if parsedViaIPv4 == nil || parsedViaIPv4.To4() == nil {
			logger.Errorf("Failed to remove static routes from %q: Invalid IPv4 next-hop address %q", routeDev, viaIPv4)
			return
		}
	}

	if !util.IsNoneOrEmpty(viaIPv6) {
		parsedViaIPv6 = net.ParseIP(viaIPv6)
		if parsedViaIPv6 == nil || parsedViaIPv6.To4() != nil {
			logger.Errorf("Failed to remove static routes from %q: Invalid IPv6 next-hop address %q", routeDev, viaIPv6)
			return
		}
	}

	for _, r := range routes {
		route := r // Local var for revert.
		ipNet, err := ip.ParseIPNet(route)
		if err != nil {
			logger.Errorf("Failed to remove static route %q to %q: %v", route, routeDev, err)
			continue
		}

		ipVersion := ip.FamilyV4
		via := parsedViaIPv4
		if ipNet.IP.To4() == nil {
			ipVersion = ip.FamilyV6
			via = parsedViaIPv6
		}

		// Add IP route (using boot proto to avoid conflicts with network defined static routes).
		r := &ip.Route{
			DevName: routeDev,
			Route:   ipNet,
			Proto:   "boot",
			Family:  ipVersion,
			Via:     via,
		}

		err = r.Flush()
		if err != nil {
			logger.Errorf("Failed to remove static route %q to %q: %v", route, routeDev, err)
			continue
		}
	}
}

// nicLimitMax is the largest rate or bucket that can be represented, netlink storing both as a byte count in a uint32.
const nicLimitMax = int64(math.MaxUint32) * 8

// nicLimits represents the parsed rate limits of a nic device, rates in bit/s and buckets in bit.
type nicLimits struct {
	ingress       int64
	egress        int64
	ingressBurst  int64
	ingressBucket int64
	egressBurst   int64
	egressBucket  int64
}

// nicParseLimits parses a nic device configuration for its rate limits.
func nicParseLimits(config deviceConfig.Device) (*nicLimits, error) {
	limits := &nicLimits{}

	// parseValue parses a single bit or bit/s value, the max key taking precedence over the per-direction one.
	parseValue := func(key string, maxKey string) (int64, error) {
		value := config[key]

		if config[maxKey] != "" {
			key = maxKey
			value = config[maxKey]
		}

		if value == "" {
			return 0, nil
		}

		size, err := units.ParseBitSizeString(value)
		if err != nil {
			return -1, fmt.Errorf("Invalid %s value %q: %w", key, value, err)
		}

		return size, nil
	}

	fields := []struct {
		key    string
		maxKey string
		target *int64
	}{
		{"limits.ingress", "limits.max", &limits.ingress},
		{"limits.egress", "limits.max", &limits.egress},
		{"limits.ingress.burst", "limits.max.burst", &limits.ingressBurst},
		{"limits.egress.burst", "limits.max.burst", &limits.egressBurst},
		{"limits.ingress.bucket", "limits.max.bucket", &limits.ingressBucket},
		{"limits.egress.bucket", "limits.max.bucket", &limits.egressBucket},
	}

	for _, field := range fields {
		value, err := parseValue(field.key, field.maxKey)
		if err != nil {
			return nil, err
		}

		*field.target = value
	}

	return limits, nil
}

// Most entries the list options of routed and ipvlan NICs can have in restricted projects.
const (
	nicRestrictedMaxAddresses  = 256
	nicRestrictedMaxRoutes     = 256
	nicRestrictedMaxHostTables = 16
)

// nicValidateListLimits caps the entries of comma-delimited options for instances of restricted projects.
func nicValidateListLimits(instConf instance.ConfigReader, config deviceConfig.Device, limit int, keys ...string) error {
	if !util.IsTrue(instConf.Project().Config["restricted"]) {
		return nil
	}

	for _, key := range keys {
		count := 0
		for entry := range strings.SplitSeq(config[key], ",") {
			if strings.TrimSpace(entry) != "" {
				count++
			}
		}

		if count > limit {
			return fmt.Errorf("Too many entries in %q (%d, restricted projects are limited to %d)", key, count, limit)
		}
	}

	return nil
}

// nicValidateBurstLimits checks that the burst limits of a device are consistent with its sustained limits.
func nicValidateBurstLimits(config deviceConfig.Device, burstRate bool) error {
	limits, err := nicParseLimits(config)
	if err != nil {
		return err
	}

	checks := []struct {
		name      string
		sustained int64
		burst     int64
		bucket    int64
	}{
		{"ingress", limits.ingress, limits.ingressBurst, limits.ingressBucket},
		{"egress", limits.egress, limits.egressBurst, limits.egressBucket},
	}

	for _, check := range checks {
		if check.burst == 0 && check.bucket == 0 {
			continue
		}

		if check.sustained == 0 {
			return fmt.Errorf("The %s burst limit requires a matching sustained limit", check.name)
		}

		if check.bucket == 0 {
			return fmt.Errorf("The %s burst rate requires a matching burst bucket", check.name)
		}

		if burstRate && check.burst == 0 {
			return fmt.Errorf("The %s burst bucket requires a matching burst rate", check.name)
		}

		if check.burst != 0 && check.burst < check.sustained {
			return fmt.Errorf("The %s burst rate must be higher than the sustained limit", check.name)
		}

		if check.burst > nicLimitMax {
			return fmt.Errorf("The %s burst rate must be at most %d bit/s", check.name, nicLimitMax)
		}

		if check.bucket < 1000 {
			return fmt.Errorf("The %s burst bucket must be at least %d bit", check.name, 1000)
		}

		if check.bucket > nicLimitMax {
			return fmt.Errorf("The %s burst bucket must be at most %d bit", check.name, nicLimitMax)
		}
	}

	return nil
}

// nicValidateQdisc checks that the queuing discipline of a device is consistent with its other settings.
func nicValidateQdisc(config deviceConfig.Device, instType instancetype.Type) error {
	attach := config["queue.discipline.attach"]
	if attach == "" {
		return nil
	}

	if instType != instancetype.VM {
		return errors.New("The queuing discipline attachment cannot be applied to containers")
	}

	if config["queue.discipline"] == "" {
		return errors.New("The queuing discipline attachment requires a queuing discipline")
	}

	if attach == "queue" && (config["limits.ingress"] != "" || config["limits.max"] != "") {
		return errors.New("The queuing discipline cannot be attached per queue when an ingress limit is set")
	}

	return nil
}

// nicQdiscQueueCount returns the number of transmit queues QEMU attaches to a VM NIC.
func nicQdiscQueueCount(instConfig map[string]string) (int, error) {
	cpus, err := instance.CPUUsage(instConfig, api.InstanceTypeVM)
	if err != nil {
		return 0, err
	}

	// Match the queue count of the QEMU driver.
	return int(min(max(cpus, 2), 256)), nil
}

// networkSetupQdisc puts a qdisc in place, replacing any existing one at the same location.
func networkSetupQdisc(qdisc *ip.QdiscGeneric) error {
	// A qdisc cannot change kind in place, so clear any existing one first.
	err := qdisc.Delete()
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}

	return qdisc.Add()
}

// networkSetupHostVethQdisc sets the configured queuing discipline on the host side of a NIC.
// When a rate limit is in place the qdisc goes on the leaf of the limit's class, as that is where
// packets actually queue. Otherwise it becomes the root qdisc of the device, or on a VM asking for
// it, one qdisc per transmit queue underneath a multiqueue root.
func networkSetupHostVethQdisc(d *deviceCommon, veth string, limited bool) error {
	kind := d.config["queue.discipline"]
	if kind == "" {
		return nil
	}

	if limited {
		return networkSetupQdisc(&ip.QdiscGeneric{Qdisc: ip.Qdisc{Dev: veth, Handle: "10:0", Parent: "1:10"}, Kind: kind})
	}

	if d.inst.Type() != instancetype.VM || d.config["queue.discipline.attach"] == "root" {
		return networkSetupQdisc(&ip.QdiscGeneric{Qdisc: ip.Qdisc{Dev: veth, Handle: "1:0", Parent: "root"}, Kind: kind})
	}

	// The attached queues win, as limits.cpu may have changed since they were sized. Until
	// QEMU attaches them the interface has one queue, so predict the count it will use.
	queues, err := network.GetTXQueueCount(veth)
	if err != nil {
		return err
	}

	if queues <= 1 {
		queues, err = nicQdiscQueueCount(d.inst.ExpandedConfig())
		if err != nil {
			return err
		}
	}

	err = networkSetupQdisc(&ip.QdiscGeneric{Qdisc: ip.Qdisc{Dev: veth, Handle: "1:0", Parent: "root"}, Kind: "mq"})
	if err != nil {
		return err
	}

	for i := 1; i <= queues; i++ {
		err = networkSetupQdisc(&ip.QdiscGeneric{Qdisc: ip.Qdisc{Dev: veth, Handle: fmt.Sprintf("%d:0", i+1), Parent: fmt.Sprintf("1:%d", i)}, Kind: kind})
		if err != nil {
			return err
		}
	}

	return nil
}

// networkSetupHostVethLimits applies any network rate limits to the veth device specified in the config.
func networkSetupHostVethLimits(d *deviceCommon, oldConfig deviceConfig.Device, bridged bool) error {
	var err error

	veth := d.config["host_name"]

	if veth == "" || !network.InterfaceExists(veth) {
		return fmt.Errorf("Unknown or missing host side veth device %q", veth)
	}

	// Apply max limit
	if d.config["limits.max"] != "" {
		d.config["limits.ingress"] = d.config["limits.max"]
		d.config["limits.egress"] = d.config["limits.max"]
	}

	// Parse the values
	limits, err := nicParseLimits(d.config)
	if err != nil {
		return err
	}

	ingressInt := limits.ingress
	egressInt := limits.egress

	// Clean any existing entry
	qdiscIngress := &ip.QdiscIngress{Qdisc: ip.Qdisc{Dev: veth, Handle: "ffff:0"}}
	err = qdiscIngress.Delete()
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}

	qdiscHTB := &ip.QdiscHTB{Qdisc: ip.Qdisc{Dev: veth, Handle: "1:0", Parent: "root"}}
	err = qdiscHTB.Delete()
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}

	// Apply new limits
	if d.config["limits.ingress"] != "" {
		qdiscHTB = &ip.QdiscHTB{Qdisc: ip.Qdisc{Dev: veth, Handle: "1:0", Parent: "root"}, Default: 0x10}
		err := qdiscHTB.Add()
		if err != nil {
			return fmt.Errorf("Failed to create root tc qdisc: %s", err)
		}

		classHTB := &ip.ClassHTB{Class: ip.Class{Dev: veth, Parent: "1:0", Classid: "1:10"}, Rate: fmt.Sprintf("%dbit", ingressInt)}

		if limits.ingressBurst > 0 {
			classHTB.Ceil = fmt.Sprintf("%dbit", limits.ingressBurst)
			classHTB.Buffer = uint32(limits.ingressBucket / 8)
		}

		err = classHTB.Add()
		if err != nil {
			return fmt.Errorf("Failed to create limit tc class: %s", err)
		}

		filter := &ip.U32Filter{Filter: ip.Filter{Dev: veth, Parent: "1:0", Protocol: "all", Flowid: "1:1"}, Value: 0, Mask: 0}
		err = filter.Add()
		if err != nil {
			return fmt.Errorf("Failed to create tc filter: %s", err)
		}
	}

	if d.config["limits.egress"] != "" {
		qdiscIngress = &ip.QdiscIngress{Qdisc: ip.Qdisc{Dev: veth, Handle: "ffff:0"}}
		err := qdiscIngress.Add()
		if err != nil {
			return fmt.Errorf("Failed to create ingress tc qdisc: %s", err)
		}

		police := &ip.ActionPolice{Rate: uint32(egressInt / 8), Burst: uint32(egressInt / 40), Mtu: 65535, Drop: true}

		if limits.egressBurst > 0 {
			police.PeakRate = uint32(limits.egressBurst / 8)

			// Never go below the default bucket, police needs one large enough to pass a full packet.
			police.Burst = max(police.Burst, uint32(limits.egressBucket/8))
		}

		filter := &ip.U32Filter{Filter: ip.Filter{Dev: veth, Parent: "ffff:0", Protocol: "all"}, Value: 0, Mask: 0, Actions: []ip.Action{police}}
		err = filter.Add()
		if err != nil {
			return fmt.Errorf("Failed to create ingress tc filter: %s", err)
		}
	}

	err = networkSetupHostVethQdisc(d, veth, d.config["limits.ingress"] != "")
	if err != nil {
		return err
	}

	var networkPriority uint64
	if d.config["limits.priority"] != "" {
		networkPriority, err = strconv.ParseUint(d.config["limits.priority"], 10, 32)
		if err != nil {
			return fmt.Errorf("Failed to parse limits.priority %q: %w", d.config["limits.priority"], err)
		}
	}

	if oldConfig != nil && oldConfig["limits.priority"] != d.config["limits.priority"] {
		err = d.state.Firewall.InstanceClearNetPrio(d.inst.Project().Name, d.inst.Name(), veth)
		if err != nil {
			return err
		}
	}

	if oldConfig == nil || oldConfig["limits.priority"] != d.config["limits.priority"] {
		if networkPriority != 0 {
			err = d.state.Firewall.InstanceSetupNetPrio(d.inst.Project().Name, d.inst.Name(), veth, uint32(networkPriority))
			if err != nil {
				return fmt.Errorf("Failed to setup instance device network priority: %w", err)
			}
		}
	}

	return nil
}

// networkClearHostVethLimits clears any network rate limits to the veth device specified in the config.
func networkClearHostVethLimits(d *deviceCommon) error {
	// Detached NICs cannot be cleaned up this way.
	if !util.IsTrueOrEmpty(d.config["attached"]) {
		return nil
	}

	return d.state.Firewall.InstanceClearNetPrio(d.inst.Project().Name, d.inst.Name(), d.config["host_name"])
}

// networkValidGateway validates the gateway value.
func networkValidGateway(value string) error {
	if slices.Contains([]string{"none", "auto"}, value) {
		return nil
	}

	return fmt.Errorf("Invalid gateway: %s", value)
}

// networkValidGatewayV4 validates an IPv4 gateway that may also be set to "none" or "auto".
func networkValidGatewayV4(value string) error {
	if slices.Contains([]string{"", "none", "auto"}, value) {
		return nil
	}

	return validate.IsNetworkAddressV4(value)
}

// networkValidGatewayV6 validates an IPv6 gateway that may also be set to "none" or "auto".
func networkValidGatewayV6(value string) error {
	if slices.Contains([]string{"", "none", "auto"}, value) {
		return nil
	}

	return validate.IsNetworkAddressV6(value)
}

// bgpAddPrefix adds external routes to the BGP server.
func bgpAddPrefix(d *deviceCommon, n network.Network, config map[string]string) error {
	// BGP is only valid when tied to a managed network.
	if config["network"] == "" {
		return nil
	}

	// Don't export anything for an isolated OVN network, its external routes aren't validated.
	ovnNetwork, ok := n.(ovnNet)
	if ok && ovnNetwork.UplinkName() == "none" {
		return nil
	}

	// Parse nexthop configuration.
	nexthopV4 := net.ParseIP(n.Config()["bgp.ipv4.nexthop"])
	if nexthopV4 == nil {
		nexthopV4 = net.ParseIP(n.Config()["volatile.network.ipv4.address"])
		if nexthopV4 == nil {
			nexthopV4 = net.ParseIP("0.0.0.0")
		}
	}

	nexthopV6 := net.ParseIP(n.Config()["bgp.ipv6.nexthop"])
	if nexthopV6 == nil {
		nexthopV6 = net.ParseIP(n.Config()["volatile.network.ipv6.address"])
		if nexthopV6 == nil {
			nexthopV6 = net.ParseIP("::")
		}
	}

	// Parse the communities.
	communities, err := bgp.ParseCommunities(n.Config()["bgp.communities"])
	if err != nil {
		return err
	}

	// Add the prefixes.
	bgpOwner := fmt.Sprintf("instance_%d_%s", d.inst.ID(), d.name)
	if config["ipv4.routes.external"] != "" {
		for _, prefix := range util.SplitNTrimSpace(config["ipv4.routes.external"], ",", -1, true) {
			_, prefixNet, err := net.ParseCIDR(prefix)
			if err != nil {
				return err
			}

			err = d.state.BGP.AddPrefix(*prefixNet, nexthopV4, bgpOwner, communities)
			if err != nil {
				return err
			}
		}
	}

	if config["ipv6.routes.external"] != "" {
		for _, prefix := range util.SplitNTrimSpace(config["ipv6.routes.external"], ",", -1, true) {
			_, prefixNet, err := net.ParseCIDR(prefix)
			if err != nil {
				return err
			}

			err = d.state.BGP.AddPrefix(*prefixNet, nexthopV6, bgpOwner, communities)
			if err != nil {
				return err
			}
		}
	}

	// Advertise the instance's own addresses if enabled on the network.
	err = bgpAddInstancePrefixes(d, n, config, map[uint]net.IP{4: nexthopV4, 6: nexthopV6}, bgpOwner, communities)
	if err != nil {
		return err
	}

	return nil
}

func bgpRemovePrefix(d *deviceCommon, config map[string]string) error {
	// BGP is only valid when tied to a managed network.
	if config["network"] == "" {
		return nil
	}

	bgpOwner := fmt.Sprintf("instance_%d_%s", d.inst.ID(), d.name)

	// Stop any background neighbor scan started for the instance before removing its prefixes.
	stopInstanceNeighborScan(bgpOwner)

	// Remove all of the instance's prefixes.
	err := d.state.BGP.RemovePrefixByOwner(bgpOwner)
	if err != nil {
		return err
	}

	return nil
}

var (
	instanceNeighborScansMu sync.Mutex
	instanceNeighborScans   = map[string]context.CancelFunc{}
)

// startInstanceNeighborScan periodically detects an instance's usable addresses (of the requested IP
// versions) from the bridge's neighbor table and invokes onUpdate with them whenever any are found.
// The scan runs in the background until stopInstanceNeighborScan is called for the same owner, or
// until timeout elapses if non-zero. onUpdate is only called when at least one address is found and is
// serialized with stopInstanceNeighborScan so it won't run once the scan has been canceled.
func startInstanceNeighborScan(owner string, bridgeName string, hwAddr net.HardwareAddr, versions []uint, interval time.Duration, timeout time.Duration, onUpdate func(addrs []net.IP)) {
	ctx, cancel := context.WithCancel(context.Background())

	// Register the scan, canceling any previous one for the same owner.
	instanceNeighborScansMu.Lock()
	oldCancel := instanceNeighborScans[owner]
	if oldCancel != nil {
		oldCancel()
	}

	instanceNeighborScans[owner] = cancel
	instanceNeighborScansMu.Unlock()

	go func() {
		defer cancel()

		check := func() {
			addrs, err := network.GetNeighborAddresses(bridgeName, hwAddr, versions)
			if err != nil || len(addrs) == 0 {
				return
			}

			instanceNeighborScansMu.Lock()
			defer instanceNeighborScansMu.Unlock()

			// Bail out if the scan was canceled while detecting the addresses.
			if ctx.Err() != nil {
				return
			}

			onUpdate(addrs)
		}

		// Check immediately, then on every tick until canceled (or timed out).
		check()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		var timeoutCh <-chan time.Time
		if timeout > 0 {
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			timeoutCh = timer.C
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-timeoutCh:
				return
			case <-ticker.C:
				check()
			}
		}
	}()
}

// stopInstanceNeighborScan cancels and deregisters any running neighbor scan for the given owner.
func stopInstanceNeighborScan(owner string) {
	instanceNeighborScansMu.Lock()
	cancel := instanceNeighborScans[owner]
	if cancel != nil {
		cancel()
		delete(instanceNeighborScans, owner)
	}

	instanceNeighborScansMu.Unlock()
}

// bgpAddInstancePrefixes advertises the instance's own addresses over BGP when enabled on the network.
func bgpAddInstancePrefixes(d *deviceCommon, n network.Network, config map[string]string, nexthops map[uint]net.IP, bgpOwner string, communities []uint32) error {
	// Check which address families have instance advertisement enabled.
	scanVersions := []uint{}
	for _, ipVersion := range []uint{4, 6} {
		if util.IsFalseOrEmpty(n.Config()[fmt.Sprintf("bgp.ipv%d.instances", ipVersion)]) {
			continue
		}

		prefixLen := 128
		if ipVersion == 4 {
			prefixLen = 32
		}

		// If a static address is configured on the NIC, advertise it directly.
		staticAddr := config[fmt.Sprintf("ipv%d.address", ipVersion)]
		if !util.IsNoneOrEmpty(staticAddr) {
			ipAddr := net.ParseIP(staticAddr)
			if ipAddr == nil {
				continue
			}

			_, prefix, err := net.ParseCIDR(fmt.Sprintf("%s/%d", ipAddr.String(), prefixLen))
			if err != nil {
				return err
			}

			err = d.state.BGP.AddPrefix(*prefix, nexthops[ipVersion], bgpOwner, communities)
			if err != nil {
				return err
			}

			continue
		}

		// Otherwise discover the address dynamically from the neighbor table.
		scanVersions = append(scanVersions, ipVersion)
	}

	if len(scanVersions) == 0 {
		return nil
	}

	// Determine the MAC address to track in the neighbor table.
	hwaddrStr := d.configOrVolatile("hwaddr")
	if hwaddrStr == "" {
		return nil
	}

	hwAddr, err := net.ParseMAC(hwaddrStr)
	if err != nil {
		return err
	}

	// The managed bridge interface is named after the network.
	bgpStartInstanceScan(d, n.Name(), hwAddr, nexthops, scanVersions, bgpOwner, communities)

	return nil
}

// bgpStartInstanceScan advertises the instance's addresses found in the neighbor table, waiting up
// to 10s for containers and 30s for VMs (which are slower to bring up their network).
func bgpStartInstanceScan(d *deviceCommon, bridgeName string, hwAddr net.HardwareAddr, nexthops map[uint]net.IP, scanVersions []uint, bgpOwner string, communities []uint32) {
	scanTimeout := 10 * time.Second
	if d.inst.Type() == instancetype.VM {
		scanTimeout = 30 * time.Second
	}

	startInstanceNeighborScan(bgpOwner, bridgeName, hwAddr, scanVersions, time.Second, scanTimeout, func(addrs []net.IP) {
		for _, addr := range addrs {
			ipVersion := uint(6)
			prefixLen := 128
			if addr.To4() != nil {
				ipVersion = 4
				prefixLen = 32
			}

			_, prefix, err := net.ParseCIDR(fmt.Sprintf("%s/%d", addr.String(), prefixLen))
			if err != nil {
				continue
			}

			err = d.state.BGP.AddPrefix(*prefix, nexthops[ipVersion], bgpOwner, communities)
			if err != nil {
				d.logger.Warn("Failed to advertise instance address over BGP", logger.Ctx{"address": addr.String(), "err": err})
			}
		}
	})
}

// networkSRIOVParentVFInfo returns info about an SR-IOV virtual function from the parent NIC.
func networkSRIOVParentVFInfo(vfParent string, vfID int) (ip.VirtFuncInfo, error) {
	link := &ip.Link{Name: vfParent}
	vfi, err := link.GetVFInfo(vfID)
	return vfi, err
}

// networkSRIOVSetupVF configures a SR-IOV virtual function (VF) on the parent (PF) and stores original properties
// of the PF and VF devices into volatile for restoration on detach.
// If switchdev is in use, this additionally configures the VF representor.
// The useSpoofCheck argument controls whether to use the spoof check feature for the VF on the parent device.
// If this is false then "security.mac_filtering" must not be enabled.
// Returns IOMMU group number for VMs.
func networkSRIOVSetupVF(d deviceCommon, vfPCIDev pcidev.Device, vfParent string, vfDevice string, vfID int, volatile map[string]string, driver string, isOVN bool) (uint64, error) {
	// Retrieve VF settings from parent device.
	vfInfo, err := networkSRIOVParentVFInfo(vfParent, vfID)
	if err != nil {
		return 0, err
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Record properties of VF settings on the parent device.
	volatile["last_state.vf.parent"] = vfParent
	volatile["last_state.vf.hwaddr"] = vfInfo.Address.String()
	volatile["last_state.vf.id"] = fmt.Sprintf("%d", vfID)
	volatile["last_state.vf.vlan"] = fmt.Sprintf("%d", vfInfo.VLAN)
	volatile["last_state.vf.spoofcheck"] = fmt.Sprintf("%t", vfInfo.SpoofCheck)

	// Only persist trust state if it's supported by the NIC.
	if vfInfo.Trusted != ^uint32(0) {
		volatile["last_state.vf.trusted"] = fmt.Sprintf("%d", vfInfo.Trusted)
	}

	// Record the host interface we represents the VF device which we will move into instance.
	volatile["host_name"] = vfDevice
	volatile["last_state.created"] = "false" // Indicates don't delete device at stop time.

	// Record properties of VF device if it is recognized as a NIC.
	if vfDevice != "" {
		err = networkSnapshotPhysicalNIC(volatile["host_name"], volatile)
		if err != nil {
			return 0, fmt.Errorf("Failed recording NIC %q settings: %w", volatile["host_name"], err)
		}
	}

	// Unbind the VF if needed.
	rev, bound, err := pcidev.PreInit(vfPCIDev, driver)
	if err != nil {
		return 0, err
	}

	if rev != nil {
		reverter.Add(rev)
	}

	// Check if the PF is in switchdev mode.
	var representor netlink.Link
	if network.SRIOVSwitchdevEnabled(vfParent) && d.config["acceleration"] != pcidev.AccelerationVDPA {
		switchID, pfID, err := network.SRIOVGetSwitchAndPFID(vfParent)
		if err != nil {
			return 0, err
		}

		nics, err := os.ReadDir("/sys/class/net")
		if err != nil {
			return 0, err
		}

		representorPort := network.SRIOVFindRepresentorPort(nics, switchID, pfID, vfID)
		if representorPort == "" {
			return 0, fmt.Errorf("No representor found for VF %d on %q", vfID, vfParent)
		}

		volatile["last_state.representor"] = representorPort
		representor, err = netlink.LinkByName(representorPort)
		if err != nil {
			return 0, err
		}

		volatile["last_state.representor.up"] = strconv.FormatBool(representor.Attrs().Flags&net.FlagUp != 0)

		var bridge *netlink.Bridge
		if !isOVN {
			masterIndex := representor.Attrs().MasterIndex
			if masterIndex == 0 {
				return 0, fmt.Errorf("Representor %q must be attached to a Linux bridge", representorPort)
			}

			master, err := netlink.LinkByIndex(masterIndex)
			if err != nil {
				return 0, err
			}

			var ok bool
			bridge, ok = master.(*netlink.Bridge)
			if !ok {
				return 0, fmt.Errorf("Representor %q must be attached to a Linux bridge", representorPort)
			}
		}

		representorMTU := representor.Attrs().MTU
		volatile["last_state.representor.mtu"] = strconv.Itoa(representorMTU)
		if d.config["mtu"] != "" && d.config["mtu"] != volatile["last_state.representor.mtu"] {
			mtu, err := strconv.Atoi(d.config["mtu"])
			if err != nil {
				return 0, err
			}

			err = netlink.LinkSetMTU(representor, mtu)
			if err != nil {
				return 0, fmt.Errorf("Failed setting MTU on representor %q: %w", representorPort, err)
			}

			reverter.Add(func() { _ = netlink.LinkSetMTU(representor, representorMTU) })
		}

		if !isOVN {
			// VLAN 0 means no VLAN on a VF, so it gets the same treatment as an unset value.
			vlan := d.config["vlan"]
			if vlan == "" || vlan == "0" {
				// No matter whether the bridge has VLAN filtering enabled or not, setting the representor’s
				// VLAN to 1 will put it in a reproducible state.
				vlan = "1"
			} else if bridge.VlanFiltering == nil || !*bridge.VlanFiltering {
				return 0, fmt.Errorf("Bridge %q must have VLAN filtering enabled to set a VLAN", bridge.Attrs().Name)
			}

			vid, err := networkParseVLAN(vlan)
			if err != nil {
				return 0, err
			}

			pvid, untagged, tagged, err := networkSRIOVSaveRepresentorVLANs(representor)
			if err != nil {
				return 0, err
			}

			volatile["last_state.representor.pvid"] = pvid
			volatile["last_state.representor.untagged"] = untagged
			volatile["last_state.representor.tagged"] = tagged
			reverter.Add(func() { _ = networkSRIOVRestoreRepresentorVLANs(representor, pvid, untagged, tagged) })

			// Incus currently only supports a single tagged VLAN.
			err = networkSRIOVSetRepresentorVLAN(representor, vid)
			if err != nil {
				return 0, err
			}
		}
	} else {
		// Setting VLAN 0 clears whatever VLAN is configured on the VF.
		vlan := d.config["vlan"]
		if vlan == "" {
			vlan = "0"
		}

		link := &ip.Link{Name: vfParent}
		err := link.SetVfVlan(volatile["last_state.vf.id"], vlan)
		if err != nil {
			return 0, fmt.Errorf("Failed setting VLAN for VF %q: %w", volatile["last_state.vf.id"], err)
		}

		reverter.Add(func() { _ = link.SetVfVlan(volatile["last_state.vf.id"], volatile["last_state.vf.vlan"]) })
	}

	// Setup VF trust setting if specified
	if d.config["security.trusted"] != "" {
		if vfInfo.Trusted == ^uint32(0) {
			return 0, fmt.Errorf("Failed setting trusted for vf %q: The driver reported missing support for this feature", volatile["last_state.vf.id"])
		}

		link := &ip.Link{Name: vfParent}
		toSet := util.IsTrue(d.config["security.trusted"])
		err = link.SetVfTrusted(volatile["last_state.vf.id"], toSet)
		if err != nil {
			return 0, fmt.Errorf("Failed setting trusted to %t for VF %q: %w", toSet, volatile["last_state.vf.id"], err)
		}

		reverter.Add(func() {
			_ = link.SetVfTrusted(volatile["last_state.vf.id"], util.IsTrue(volatile["last_state.vf.trusted"]))
		})
	}

	// Setup VF MAC spoofing protection if specified.
	// The ordering of this section is very important, as Intel cards require a very specific
	// order of setup to allow setting custom MACs when using spoof check mode.
	if util.IsTrue(d.config["security.mac_filtering"]) {
		// If no MAC specified in config, use current VF interface MAC.
		mac := d.config["hwaddr"]
		if mac == "" {
			mac = volatile["last_state.hwaddr"]
		}

		// Set MAC on VF (this combined with spoof checking prevents any other MAC being used).
		link := &ip.Link{Name: vfParent}
		err = link.SetVfAddress(volatile["last_state.vf.id"], mac)
		if err != nil {
			return 0, fmt.Errorf("Failed setting MAC for VF %q: %w", volatile["last_state.vf.id"], err)
		}

		reverter.Add(func() { _ = link.SetVfAddress(volatile["last_state.vf.id"], volatile["last_state.vf.hwaddr"]) })

		// Now that MAC is set on VF, we can enable spoof checking.
		err = link.SetVfSpoofchk(volatile["last_state.vf.id"], true)
		if err != nil {
			return 0, fmt.Errorf("Failed enabling spoof check for VF %q: %w", volatile["last_state.vf.id"], err)
		}

		reverter.Add(func() {
			_ = link.SetVfSpoofchk(volatile["last_state.vf.id"], util.IsTrue(volatile["last_state.vf.spoofcheck"]))
		})
	} else {
		// Try to reset VF to ensure no previous MAC restriction exists, as some devices require this
		// before being able to set a new VF MAC or disable spoofchecking. However some devices don't
		// allow it so ignore failures.
		link := &ip.Link{Name: vfParent}
		_ = link.SetVfAddress(volatile["last_state.vf.id"], "00:00:00:00:00:00")

		// Ensure spoof checking is disabled if not enabled in instance (only for real VF).
		err = link.SetVfSpoofchk(volatile["last_state.vf.id"], false)
		if err != nil && d.config["security.mac_filtering"] != "" {
			return 0, fmt.Errorf("Failed disabling spoof check for VF %q: %w", volatile["last_state.vf.id"], err)
		}

		reverter.Add(func() {
			_ = link.SetVfSpoofchk(volatile["last_state.vf.id"], util.IsTrue(volatile["last_state.vf.spoofcheck"]))
		})

		// Set MAC on VF if specified (this should be passed through into VM when it is bound to a VFIO driver).
		if d.inst.Type() == instancetype.VM {
			// If no MAC specified in config, use current VF interface MAC.
			mac := d.config["hwaddr"]
			if mac == "" {
				mac = volatile["last_state.hwaddr"]
			}

			err = link.SetVfAddress(volatile["last_state.vf.id"], mac)
			if err != nil {
				return 0, fmt.Errorf("Failed setting MAC for VF %q: %w", volatile["last_state.vf.id"], err)
			}

			reverter.Add(func() { _ = link.SetVfAddress(volatile["last_state.vf.id"], volatile["last_state.vf.hwaddr"]) })
		}
	}

	// pciIOMMUGroup, used for VM physical passthrough.
	var pciIOMMUGroup uint64

	if (d.inst.Type() == instancetype.Container || d.config["acceleration"] == pcidev.AccelerationVDPA) && !bound {
		// Despite any potential driver quirk, the driver must be bound.
		err = pcidev.DeviceProbe(vfPCIDev)
		if err != nil {
			return 0, err
		}

		err = networkPCIWaitInterface(vfDevice)
		if err != nil {
			return 0, err
		}

		bound = true
	}

	if d.inst.Type() == instancetype.VM {
		pciIOMMUGroup, err = pcidev.DeviceIOMMUGroup(vfPCIDev.SlotName)
		if err != nil {
			return 0, fmt.Errorf("Failed getting IOMMU group for VF device %q: %w", vfPCIDev.SlotName, err)
		}

		if d.config["acceleration"] != pcidev.AccelerationVDPA && driver != pcidev.DriverVFIOGeneric {
			// Non-default drivers require setting the migratable bit.
			pfPath, err := os.Readlink(fmt.Sprintf("/sys/class/net/%s/device", vfParent))
			if err != nil {
				return 0, fmt.Errorf("Failed looking up PF device %q: %w", vfParent, err)
			}

			ports, err := netlink.DevLinkGetPortList("pci", filepath.Base(pfPath))
			if err != nil {
				return 0, fmt.Errorf("Failed listing devlink ports of PF %q: %w", vfParent, err)
			}

			// VF ports only show up in switchdev mode, which live migration requires.
			var port *netlink.DevlinkPort
			for _, candidate := range ports {
				if candidate.VfNumber != nil && int(*candidate.VfNumber) == vfID {
					port = candidate
					break
				}
			}

			if port == nil {
				return 0, fmt.Errorf("VF device %q has no devlink port, the PF must be in switchdev mode", vfPCIDev.SlotName)
			}

			if !port.Fn.MigratableSupported {
				return 0, fmt.Errorf("VF device %q is not live-migratable", vfPCIDev.SlotName)
			}

			volatile["last_state.migratable"] = strconv.FormatBool(port.Fn.Migratable)
			if !port.Fn.Migratable {
				// If the device is still bound, unbind it, as we cannot reconfigure the migratable bit
				// otherwise.
				if bound {
					err = pcidev.DeviceUnbind(vfPCIDev)
					if err != nil {
						return 0, err
					}

					// A simple probe is enough here to revert the VF.
					reverter.Add(func() { _ = pcidev.DeviceProbe(vfPCIDev) })
					bound = false
				}

				err = netlink.DevlinkPortFnSet(port.BusName, port.DeviceName, port.PortIndex, netlink.DevlinkPortFnSetAttrs{
					FnAttrs:         netlink.DevlinkPortFn{Migratable: true},
					MigratableValid: true,
				})
				if err != nil {
					return 0, fmt.Errorf("Failed making VF device %q live-migratable: %w", vfPCIDev.SlotName, err)
				}

				reverter.Add(func() {
					_ = netlink.DevlinkPortFnSet(port.BusName, port.DeviceName, port.PortIndex, netlink.DevlinkPortFnSetAttrs{MigratableValid: true})
				})
			}
		}
	}

	// Record original driver used by VF device for restore.
	volatile["last_state.pci.driver"] = vfPCIDev.Driver

	// Register the VF device with the requested driver.
	rev, err = pcidev.PostInit(vfPCIDev, driver, bound)
	if err != nil {
		return 0, fmt.Errorf("Failed overriding driver for VF device %q: %w", vfPCIDev.SlotName, err)
	}

	if rev != nil {
		reverter.Add(rev)
	}

	// Bring the representor up.
	if representor != nil && util.IsFalse(volatile["last_state.representor.up"]) {
		err = netlink.LinkSetUp(representor)
		if err != nil {
			return 0, err
		}
	}

	reverter.Success()

	return pciIOMMUGroup, nil
}

// networkSRIOVRestoreVF restores SR-IOV VF device settings on parent PF and on VF NIC. Used when removing a VF NIC
// from an instance. Use volatile data that was stored when the device was first added with networkSRIOVSetupVF().
// If switchdev is in use, this additionally restores the VF representor.
// The useSpoofCheck argument controls whether to use the spoof check feature for the VF on the parent device.
func networkSRIOVRestoreVF(d deviceCommon, useSpoofCheck bool, volatile map[string]string, isOVN bool) error {
	// Retrieve parent interface from config or volatile.
	parent := d.config["parent"]
	if parent == "" {
		parent = volatile["last_state.vf.parent"]
	}

	// Nothing to do if we don't know the VF ID or parent.
	if volatile["last_state.vf.id"] == "" || parent == "" {
		return nil
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Get VF device's PCI info so we can unbind and rebind it from the host.
	vfPCIDev, err := network.SRIOVGetVFDevicePCISlot(parent, volatile["last_state.vf.id"])
	if err != nil {
		return err
	}

	driver := volatile["last_state.pci.driver"]
	if driver == pcidev.DriverUnbound && d.inst.Type() == instancetype.Container {
		// Backward compatibility for containers.
		driver = vfPCIDev.Driver
	}

	// We don’t really care about the reverters here, as we don’t want to go back to the state we’re
	// trying to unset.
	_, bound, err := pcidev.PreInit(vfPCIDev, driver)
	if err != nil {
		return err
	}

	// However we return from this function, try to rebind the VF.
	reverter.Add(func() { _, _ = pcidev.PostInit(vfPCIDev, driver, bound) })

	representorPort := volatile["last_state.representor"]
	var representor netlink.Link
	if representorPort != "" {
		representor, err = netlink.LinkByName(representorPort)
		if err != nil {
			return err
		}

		// First, bring the representor down.
		err = netlink.LinkSetDown(representor)
		if err != nil {
			return err
		}

		// Reset the MTU.
		mtu, err := strconv.Atoi(volatile["last_state.representor.mtu"])
		if err != nil {
			return err
		}

		err = netlink.LinkSetMTU(representor, mtu)
		if err != nil {
			return fmt.Errorf("Failed resetting MTU on representor %q: %w", representorPort, err)
		}

		if !isOVN {
			// Reset VLANs.
			err = networkSRIOVRestoreRepresentorVLANs(representor, volatile["last_state.representor.pvid"], volatile["last_state.representor.untagged"], volatile["last_state.representor.tagged"])
			if err != nil {
				return fmt.Errorf("Failed restoring VLANs on representor %q: %w", representorPort, err)
			}
		}
	} else {
		// Reset VF VLAN if specified
		if volatile["last_state.vf.vlan"] != "" {
			link := &ip.Link{Name: parent}
			err := link.SetVfVlan(volatile["last_state.vf.id"], volatile["last_state.vf.vlan"])
			if err != nil {
				return err
			}
		}
	}

	// Reset VF MAC spoofing protection if recorded. Do this first before resetting the MAC
	// to avoid any issues with zero MACs refusing to be set whilst spoof check is on.
	if volatile["last_state.vf.spoofcheck"] != "" {
		mode := util.IsTrue(volatile["last_state.vf.spoofcheck"])
		link := &ip.Link{Name: parent}
		err := link.SetVfSpoofchk(volatile["last_state.vf.id"], mode)
		if err != nil && d.config["security.mac_filtering"] != "" {
			return err
		}
	}

	// Reset VF MAC specified if specified.
	if volatile["last_state.vf.hwaddr"] != "" {
		link := &ip.Link{Name: parent}
		err := link.SetVfAddress(volatile["last_state.vf.id"], volatile["last_state.vf.hwaddr"])
		if err != nil {
			return err
		}
	}

	// Reset VF trusted if specified.
	if volatile["last_state.vf.trusted"] != "" {
		mode := util.IsTrue(volatile["last_state.vf.trusted"])
		link := &ip.Link{Name: parent}
		err := link.SetVfTrusted(volatile["last_state.vf.id"], mode)
		if err != nil && d.config["security.trusted"] != "" {
			return err
		}
	}

	// Reset migratable bit.
	if util.IsFalse(volatile["last_state.migratable"]) {
		pfPath, err := os.Readlink(fmt.Sprintf("/sys/class/net/%s/device", parent))
		if err != nil {
			return fmt.Errorf("Failed looking up PF device %q: %w", parent, err)
		}

		ports, err := netlink.DevLinkGetPortList("pci", filepath.Base(pfPath))
		if err != nil {
			return fmt.Errorf("Failed listing devlink ports of PF %q: %w", parent, err)
		}

		vfID, err := strconv.Atoi(volatile["last_state.vf.id"])
		if err != nil {
			return fmt.Errorf("Failed parsing VF index %q: %w", volatile["last_state.vf.id"], err)
		}

		for _, port := range ports {
			if port.VfNumber == nil || int(*port.VfNumber) != vfID {
				continue
			}

			// As with the setup function, if the device is still bound, unbind it, as we cannot
			// reconfigure the migratable bit otherwise.
			if bound {
				err = pcidev.DeviceUnbind(vfPCIDev)
				if err != nil {
					return err
				}

				// Tell the reverter to take care of rebinding the VF.
				bound = false
			}

			err = netlink.DevlinkPortFnSet(port.BusName, port.DeviceName, port.PortIndex, netlink.DevlinkPortFnSetAttrs{MigratableValid: true})
			if err != nil {
				return fmt.Errorf("Failed resetting VF live migration bit: %w", err)
			}

			break
		}
	}

	// Restore the representor’s link state.
	if representor != nil && util.IsTrue(volatile["last_state.representor.up"]) {
		err = netlink.LinkSetUp(representor)
		if err != nil {
			return err
		}
	}

	// At this point, nothing can be done without rebinding.
	reverter.Success()
	_, err = pcidev.PostInit(vfPCIDev, driver, bound)
	if err != nil {
		return err
	}

	// Wait for the interface to reappear.
	hostName := volatile["host_name"]
	if hostName != "" {
		err = networkPCIWaitInterface(hostName)
		if err != nil {
			return err
		}

		// Restore VF interface settings.
		err = networkRestorePhysicalNIC(volatile["host_name"], volatile)
		if err != nil {
			return err
		}
	}

	return nil
}

// networkPCIWaitInterface repeatedly checks whether the expected network interface has appeared as
// the result of the device driver being bound.
func networkPCIWaitInterface(ifName string) error {
	waitDuration := time.Second * 10
	waitUntil := time.Now().Add(waitDuration)
	i := 0
	for time.Now().Before(waitUntil) && !network.InterfaceExists(ifName) {
		time.Sleep(min(10*time.Duration(1<<i)*time.Millisecond, time.Second))
		i++
	}

	if !network.InterfaceExists(ifName) {
		return fmt.Errorf("Interface %q not found after %v", ifName, waitDuration)
	}

	return nil
}

// networkSRIOVSetupContainerVFNIC configures the VF NIC interface ready for moving into container.
// It configures the MAC address and MTU, then brings the interface up.
func networkSRIOVSetupContainerVFNIC(hostName string, macPattern string, config map[string]string) error {
	// Set the MAC address.
	if config["hwaddr"] != "" {
		hwaddr, err := net.ParseMAC(config["hwaddr"])
		if err != nil {
			return fmt.Errorf("Failed parsing MAC address %q: %w", config["hwaddr"], err)
		}

		// Retry a few times as some vendors take a little while to initialize.
		link := &ip.Link{Name: hostName}

		for range 10 {
			err = link.SetAddress(hwaddr)
			if err == nil {
				break
			}

			time.Sleep(500 * time.Millisecond)
		}

		if err != nil {
			return fmt.Errorf("Failed setting MAC address %q on %q: %w", config["hwaddr"], hostName, err)
		}
	}

	// Set the MTU.
	if config["mtu"] != "" {
		mtu, err := strconv.ParseUint(config["mtu"], 10, 32)
		if err != nil {
			return fmt.Errorf("Invalid VF MTU specified %q: %w", config["mtu"], err)
		}

		link := &ip.Link{Name: hostName}
		err = link.SetMTU(uint32(mtu))
		if err != nil {
			return fmt.Errorf("Failed setting MTU %q on %q: %w", config["mtu"], hostName, err)
		}
	}

	// Bring the interface up.
	link := &ip.Link{Name: hostName}
	err := link.SetUp()
	if err != nil {
		if config["hwaddr"] != "" {
			return fmt.Errorf("Failed to bring up VF interface %q: %w", hostName, err)
		}

		upErr := err

		// If interface fails to come up and MAC not previously set, some NICs require us to set
		// a specific MAC before being allowed to bring up the VF interface. So check if interface
		// has an empty MAC and set a random one if needed.
		vfIF, err := net.InterfaceByName(hostName)
		if err != nil {
			return fmt.Errorf("Failed getting interface info for VF %q: %w", hostName, err)
		}

		// If the VF interface has a MAC already, something else prevented bringing interface up.
		if vfIF.HardwareAddr.String() != "00:00:00:00:00:00" {
			return fmt.Errorf("Failed to bring up VF interface %q: %w", hostName, upErr)
		}

		// Try using a random MAC address and bringing interface up.
		randMAC, err := instance.DeviceNextInterfaceHWAddr(macPattern)
		if err != nil {
			return fmt.Errorf("Failed generating random MAC for VF %q: %w", hostName, err)
		}

		hwaddr, err := net.ParseMAC(randMAC)
		if err != nil {
			return fmt.Errorf("Failed parsing MAC address %q: %w", randMAC, err)
		}

		link := &ip.Link{Name: hostName}
		err = link.SetAddress(hwaddr)
		if err != nil {
			return fmt.Errorf("Failed to set random MAC address %q on %q: %w", randMAC, hostName, err)
		}

		err = link.SetUp()
		if err != nil {
			return fmt.Errorf("Failed to bring up VF interface %q: %w", hostName, err)
		}
	}

	return nil
}

// isIPAvailable checks if address responds to ARP/NDP neighbor probe on the parentInterface.
// Returns true if IP is in use.
func isIPAvailable(ctx context.Context, address net.IP, parentInterface string) (bool, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		// Set default timeout of 500ms if no deadline context provided.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(500*time.Millisecond))
		defer cancel()
		deadline, _ = ctx.Deadline()
	}

	// Handle IPv4 address.
	if address.To4() != nil {
		err := pingOverIfaceByName(deadline, address, parentInterface)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return false, nil
			}

			return false, err
		}

		return true, nil
	}

	// Handle IPv6 address.
	networkInterface, err := net.InterfaceByName(parentInterface)
	if err != nil {
		return false, err
	}

	// Bind by interface index, the name to index cache of the net package can be stale for up to a minute.
	indexedInterface := *networkInterface
	indexedInterface.Name = strconv.Itoa(networkInterface.Index)

	conn, _, err := ndp.Listen(&indexedInterface, ndp.LinkLocal)
	if err != nil {
		return false, err
	}

	defer logger.WarnOnError(conn.Close, "Failed to close connection")

	netipAddr, ok := netip.AddrFromSlice(address)
	if !ok {
		return false, errors.New("Couldn't convert address to netip")
	}

	solicitedNodeMulticast, err := ndp.SolicitedNodeMulticast(netipAddr)
	if err != nil {
		return false, err
	}

	neighborSolicitationMessage := &ndp.NeighborSolicitation{
		TargetAddress: netipAddr,
	}

	_ = conn.SetDeadline(deadline)
	err = conn.WriteTo(neighborSolicitationMessage, nil, solicitedNodeMulticast)
	if err != nil {
		return false, err
	}

	_ = conn.SetDeadline(deadline)
	msg, _, _, err := conn.ReadFrom()
	if err != nil {
		var cause net.Error
		if errors.As(err, &cause) && cause.Timeout() {
			return false, nil
		}

		return false, err
	}

	neighborAdvertisement, ok := msg.(*ndp.NeighborAdvertisement)
	if ok && neighborAdvertisement.TargetAddress == netipAddr {
		return true, nil
	}

	return false, nil
}

// networkVLANListMax bounds a VLAN list to the number of VLAN IDs.
const networkVLANListMax = 4095

// networkVLANListExpand takes in a list of raw VLAN values (string) that includes
// different VLAN formats ("number" and "start-end") and convert them into a list of
// expanded VLAN values in integer.
func networkVLANListExpand(rawVLANValues []string) ([]int, error) {
	var networkVLANList []int
	for _, vlan := range rawVLANValues {
		start, count, err := validate.ParseNetworkVLANRange(vlan)
		if err != nil {
			return nil, err
		}

		// There are only so many VLAN IDs.
		if len(networkVLANList)+count > networkVLANListMax {
			return nil, fmt.Errorf("Too many VLAN IDs (maximum is %d)", networkVLANListMax)
		}

		for i := start; i < start+count; i++ {
			networkVLANList = append(networkVLANList, i)
		}
	}

	return networkVLANList, nil
}

// pingOverIfaceByName sends an ARP request to the given IPv4 address using the specified network interface.
// It respects the provided deadline and returns an error if resolution fails (unless due to timeout).
func pingOverIfaceByName(deadline time.Time, address net.IP, parentInterface string) error {
	// Obtain the network interface.
	ifi, err := net.InterfaceByName(parentInterface)
	if err != nil {
		return err
	}

	// Open an ARP client on that interface.
	c, err := arp.Dial(ifi)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(c.Close, "Failed to close connection")

	// Honour the caller’s deadline.
	_ = c.SetDeadline(deadline)

	// Convert to netip.Addr which arp.Client expects.
	netipAddr, ok := netip.AddrFromSlice(address.To4())
	if !ok {
		return fmt.Errorf("Invalid IPv4 address: %v", address)
	}

	// Try to resolve the IP → MAC. If it answers, the IP is in use.
	_, err = c.Resolve(netipAddr)
	if err != nil {
		return err
	}

	return nil
}

func networkSRIOVSaveRepresentorVLANs(representor netlink.Link) (string, string, string, error) {
	vlans, err := networkBridgeVLANList()
	if err != nil {
		return "", "", "", err
	}

	entries := vlans[int32(representor.Attrs().Index)]
	var pvid string
	var untagged []string
	var tagged []string
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		atom := strconv.FormatUint(uint64(entry.Vid), 10)
		isRange := false
		if entry.Flags&nl.BRIDGE_VLAN_INFO_RANGE_BEGIN != 0 {
			isRange = true
			i++
			if i >= len(entries) || entries[i].Flags&nl.BRIDGE_VLAN_INFO_RANGE_END == 0 || entries[i].Vid <= entry.Vid {
				return "", "", "", errors.New("Invalid bridge VLAN range")
			}

			atom = fmt.Sprintf("%s-%d", atom, entries[i].Vid)
		} else if entry.Flags&nl.BRIDGE_VLAN_INFO_RANGE_END != 0 {
			return "", "", "", errors.New("Unexpected bridge VLAN end marker")
		}

		if entry.PortVID() {
			if isRange || pvid != "" {
				return "", "", "", errors.New("Invalid PVID")
			}

			pvid = atom
		}

		if entry.EngressUntag() {
			untagged = append(untagged, atom)
		} else {
			tagged = append(tagged, atom)
		}
	}

	return pvid, strings.Join(untagged, ","), strings.Join(tagged, ","), nil
}

func networkParseVLAN(vlan string) (uint16, error) {
	vid, err := strconv.ParseUint(vlan, 10, 16)
	if err != nil || vid < 1 || vid > 4094 {
		return 0, fmt.Errorf("Invalid VLAN: %s", vlan)
	}

	return uint16(vid), nil
}

func networkSRIOVRestoreRepresentorVLANAtom(representor netlink.Link, pvid string, atom string, untagged bool) error {
	start, end, isRange := strings.Cut(atom, "-")
	startVLAN, err := networkParseVLAN(start)
	if err != nil {
		return err
	}

	if isRange {
		var endVLAN uint16
		endVLAN, err = networkParseVLAN(end)
		if err != nil {
			return err
		}

		err = netlink.BridgeVlanAddRange(representor, startVLAN, endVLAN, false, untagged, false, true)
	} else {
		err = netlink.BridgeVlanAdd(representor, startVLAN, start == pvid, untagged, false, true)
	}

	return err
}

func networkSRIOVRestoreRepresentorVLANs(representor netlink.Link, pvid string, untagged string, tagged string) error {
	err := netlink.BridgeVlanDelRange(representor, 1, 4094, false, false, false, true)
	if err != nil {
		return err
	}

	if untagged != "" {
		for _, atom := range strings.Split(untagged, ",") {
			err = networkSRIOVRestoreRepresentorVLANAtom(representor, pvid, atom, true)
			if err != nil {
				return err
			}
		}
	}

	if tagged != "" {
		for _, atom := range strings.Split(tagged, ",") {
			err = networkSRIOVRestoreRepresentorVLANAtom(representor, pvid, atom, false)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func networkSRIOVSetRepresentorVLAN(representor netlink.Link, vlan uint16) error {
	err := netlink.BridgeVlanDelRange(representor, 1, 4094, false, false, false, true)
	if err != nil {
		return err
	}

	return netlink.BridgeVlanAdd(representor, vlan, true, true, false, true)
}
