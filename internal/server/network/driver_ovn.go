package network

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flosch/pongo2/v6"
	"github.com/mdlayher/netx/eui64"
	ovsClient "github.com/ovn-kubernetes/libovsdb/client"
	ovsdbModel "github.com/ovn-kubernetes/libovsdb/model"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/internal/iprange"
	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/dnsmasq/dhcpalloc"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/operationlock"
	"github.com/lxc/incus/v7/internal/server/ip"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/locking"
	"github.com/lxc/incus/v7/internal/server/network/acl"
	addressset "github.com/lxc/incus/v7/internal/server/network/address-set"
	networkOVN "github.com/lxc/incus/v7/internal/server/network/ovn"
	ovnNB "github.com/lxc/incus/v7/internal/server/network/ovn/schema/ovn-nb"
	ovnSB "github.com/lxc/incus/v7/internal/server/network/ovn/schema/ovn-sb"
	"github.com/lxc/incus/v7/internal/server/network/ovs"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/state"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/resources"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

const (
	ovnChassisPriorityMax = 32767
	ovnVolatileUplinkIPv4 = "volatile.network.ipv4.address"
	ovnVolatileUplinkIPv6 = "volatile.network.ipv6.address"
)

const (
	ovnRouterPolicyPeerAllowPriority = 600
	ovnRouterPolicyPeerDropPriority  = 500
)

// ovnUplinkVars OVN object variables derived from uplink network.
type ovnUplinkVars struct {
	// Router.
	routerExtPortIPv4Net string
	routerExtPortIPv6Net string
	routerExtGwIPv4      net.IP
	routerExtGwIPv6      net.IP

	// External Switch.
	extSwitchProviderName string

	// DNS.
	dnsIPv6 []net.IP
	dnsIPv4 []net.IP
}

// ovnUplinkPortBridgeVars uplink bridge port variables used for start/stop.
type ovnUplinkPortBridgeVars struct {
	ovsBridge string
	uplinkEnd string
	ovsEnd    string
}

// OVNInstanceNICSetupOpts options for starting an OVN Instance NIC.
type OVNInstanceNICSetupOpts struct {
	InstanceUUID             string
	DeviceName               string
	DeviceConfig             deviceConfig.Device
	UplinkConfig             map[string]string
	DNSName                  string
	LastStateIPs             []net.IP
	RemovedExternalAddresses []net.IP
}

// OVNInstanceNICStopOpts options for stopping an OVN Instance NIC.
type OVNInstanceNICStopOpts struct {
	InstanceUUID string
	DeviceName   string
	DeviceConfig deviceConfig.Device
}

// ovn represents an OVN network.
type ovn struct {
	common

	ovnnb *networkOVN.NB
	ovnsb *networkOVN.SB

	// ID of the parent network owning our logical router (0 if we own it).
	parentID int64

	// Project of the parent network, which may be shared from the default project.
	parentProject string

	// Uplink network of the parent, as a child has none of its own.
	parentUplink string

	// Track the health state of load balancers (listen address -> online) so that lifecycle events can be
	// fired when the state changes.
	loadBalancerHealth     map[string]bool
	loadBalancerHealthLock sync.Mutex
}

func (n *ovn) init(s *state.State, id int64, projectName string, netInfo *api.Network, netNodes map[int64]db.NetworkNode) error {
	if s != nil {
		// Handle IncusOS services.
		if s.OS.IncusOS != nil {
			ok, err := s.OS.IncusOS.IsServiceEnabled("ovn")
			if err != nil {
				return err
			}

			if !ok {
				return errors.New("IncusOS service \"ovn\" isn't currently enabled")
			}
		}

		// Check that OVN is available.
		ovnnb, ovnsb, err := s.OVN()
		if err != nil {
			return err
		}

		n.ovnnb = ovnnb
		n.ovnsb = ovnsb
	}

	err := n.common.init(s, id, projectName, netInfo, netNodes)
	if err != nil {
		return err
	}

	// Skip a self-referencing parent, validation rejects it.
	if s != nil && n.config["parent"] != "" && n.config["parent"] != n.name {
		parentProject, err := n.parentProjectName(n.config["parent"])
		if err != nil {
			return err
		}

		var parentID int64
		var parentInfo *api.Network

		// Only read the record, loading the parent would recurse forever on a loop of parents.
		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			parentID, parentInfo, _, err = tx.GetNetworkInAnyState(ctx, parentProject, n.config["parent"])

			return err
		})
		if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
			return fmt.Errorf("Failed loading parent network %q: %w", n.config["parent"], err)
		}

		if err == nil && parentInfo.Type == "ovn" {
			n.parentID = parentID
			n.parentProject = parentProject
			n.parentUplink = parentInfo.Config["network"]
			n.bgpNextHopConfig = parentInfo.Config
		}
	}

	return nil
}

// DBType returns the network type DB ID.
func (n *ovn) DBType() db.NetworkType {
	return db.NetworkTypeOVN
}

// Info returns the network driver info.
func (n *ovn) Info() Info {
	info := n.common.Info()
	info.Projects = true
	info.NodeSpecificConfig = false
	info.AddressForwards = true
	info.LoadBalancers = true
	info.Peering = true

	return info
}

// State returns the current state of the network.
func (n *ovn) State() (*api.NetworkState, error) {
	// Get the addresses.
	var addresses []api.NetworkStateAddress
	IPv4Net, err := ParseIPCIDRToNet(n.config["ipv4.address"])
	if err == nil {
		ones, _ := IPv4Net.Mask.Size()
		addresses = append(addresses, api.NetworkStateAddress{
			Family:  "inet",
			Address: IPv4Net.IP.String(),
			Netmask: strconv.Itoa(ones),
			Scope:   "link",
		})
	}

	IPv6Net, err := ParseIPCIDRToNet(n.config["ipv6.address"])
	if err == nil {
		ones, _ := IPv6Net.Mask.Size()
		addresses = append(addresses, api.NetworkStateAddress{
			Family:  "inet6",
			Address: IPv6Net.IP.String(),
			Netmask: strconv.Itoa(ones),
			Scope:   "link",
		})
	}

	var chassis string
	var hwaddr string
	var uplinkIPv4 string
	var uplinkIPv6 string

	logicalRouterName := n.getRouterName()
	logicalSwitchName := n.getIntSwitchName()

	// Check if an uplink network is present.
	if n.UplinkName() != "none" {
		// Get the current active chassis.
		chassis, err = n.getActiveChassisName()
		if err != nil {
			return nil, err
		}

		// Get the IPv4 and IPv6 addresses on the uplink.
		uplinkConfig := n.config
		if n.parentID != 0 {
			parentNet, err := n.parentNetwork()
			if err != nil {
				return nil, err
			}

			uplinkConfig = parentNet.config
		}

		if uplinkConfig[ovnVolatileUplinkIPv4] != "" {
			uplinkIPv4 = uplinkConfig[ovnVolatileUplinkIPv4]
		}

		if uplinkConfig[ovnVolatileUplinkIPv6] != "" {
			uplinkIPv6 = uplinkConfig[ovnVolatileUplinkIPv6]
		}
	} else if n.config["ipv4.address"] == "none" && n.config["ipv6.address"] == "none" {
		// Networks with no uplink and no IP addresses will not have a router.
		logicalRouterName = ""
	}

	// Add the gateway MAC address if one is present.
	if logicalRouterName != "" {
		var ok bool

		hwaddr, ok = n.config["bridge.hwaddr"]
		if !ok {
			hwaddr, err = n.ovnnb.GetLogicalRouterPortHardwareAddress(context.TODO(), n.getRouterIntPortName())
			if err != nil {
				return nil, err
			}
		}
	}

	// Get the switch MTU.
	mtu := int(n.getBridgeMTU())
	if mtu == 0 {
		mtu = 1500
	}

	counters, err := n.counters()
	if err != nil {
		return nil, err
	}

	return &api.NetworkState{
		Addresses: addresses,
		Hwaddr:    hwaddr,
		Mtu:       mtu,
		State:     "up",
		Type:      "broadcast",
		Counters:  counters,
		OVN: &api.NetworkStateOVN{
			Chassis:       chassis,
			LogicalRouter: string(logicalRouterName),
			LogicalSwitch: string(logicalSwitchName),
			UplinkIPv4:    uplinkIPv4,
			UplinkIPv6:    uplinkIPv6,
		},
	}, nil
}

// counters returns the traffic counters of the local instance NICs.
func (n *ovn) counters() (*api.NetworkStateCounters, error) {
	counters := &api.NetworkStateCounters{}
	filter := dbCluster.InstanceFilter{Node: &n.state.ServerName}

	err := UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		hostName := inst.Config[fmt.Sprintf("volatile.%s.host_name", nicName)]
		if hostName == "" {
			return nil
		}

		hostCounters, err := resources.GetNetworkCounters(hostName)
		if err != nil {
			return fmt.Errorf("Failed getting network counters for %q: %w", hostName, err)
		}

		counters.BytesReceived += hostCounters.BytesReceived
		counters.BytesSent += hostCounters.BytesSent
		counters.PacketsReceived += hostCounters.PacketsReceived
		counters.PacketsSent += hostCounters.PacketsSent

		return nil
	}, filter)
	if err != nil {
		return counters, err
	}

	return counters, nil
}

// uplinkRoutes parses ipv4.routes and ipv6.routes settings for an uplink network into a slice of *net.IPNet.
func (n *ovn) uplinkRoutes(uplink *api.Network) ([]*net.IPNet, error) {
	var err error
	var uplinkRoutes []*net.IPNet
	for _, k := range []string{"ipv4.routes", "ipv6.routes"} {
		if uplink.Config[k] == "" {
			continue
		}

		uplinkRoutes, err = SubnetParseAppend(uplinkRoutes, util.SplitNTrimSpace(uplink.Config[k], ",", -1, false)...)
		if err != nil {
			return nil, err
		}
	}

	return uplinkRoutes, nil
}

// projectExternalSubnetsBlocked returns whether the project is restricted without any restricted.networks.subnets.
func projectExternalSubnetsBlocked(p *api.Project) bool {
	return util.IsTrue(p.Config["restricted"]) && p.Config["restricted.networks.subnets"] == ""
}

// projectRestrictedSubnets parses the restrict.networks.subnets project setting and returns slice of *net.IPNet.
// Returns nil slice if no project restrictions, or empty slice if no allowed subnets.
func (n *ovn) projectRestrictedSubnets(p *api.Project, uplinkNetworkName string) ([]*net.IPNet, error) {
	// Parse project's restricted subnets.
	var projectRestrictedSubnets []*net.IPNet // Nil value indicates not restricted.
	if util.IsTrue(p.Config["restricted"]) {
		projectRestrictedSubnets = []*net.IPNet{} // Empty slice indicates no allowed subnets.

		for _, subnetRaw := range util.SplitNTrimSpace(p.Config["restricted.networks.subnets"], ",", -1, true) {
			subnetParts := strings.SplitN(subnetRaw, ":", 2)
			if len(subnetParts) != 2 {
				return nil, fmt.Errorf(`Project subnet %q invalid, must be in the format of "<uplink network>:<subnet>"`, subnetRaw)
			}

			subnetUplinkName := subnetParts[0]
			subnetStr := subnetParts[1]

			if subnetUplinkName != uplinkNetworkName {
				continue // Only include subnets for our uplink.
			}

			_, restrictedSubnet, err := net.ParseCIDR(subnetStr)
			if err != nil {
				return nil, err
			}

			projectRestrictedSubnets = append(projectRestrictedSubnets, restrictedSubnet)
		}
	}

	return projectRestrictedSubnets, nil
}

// isLocallyCreated returns whether this member has finished creating the network (also true before it gets started).
func (n *ovn) isLocallyCreated() bool {
	node, found := n.nodes[n.state.DB.Cluster.GetNodeID()]

	return found && db.NetworkStateToAPIStatus(node.State) == api.NetworkStatusCreated
}

// warnUnlistedExternalSubnets logs the external subnets kept by a restricted project without restricted.networks.subnets.
func (n *ovn) warnUnlistedExternalSubnets() {
	if n.UplinkName() == "none" {
		return
	}

	var p *api.Project

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = dbProject.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil || !projectExternalSubnetsBlocked(p) {
		return
	}

	ourNetwork := map[string][]*api.Network{n.project: {{Name: n.name, NetworkPut: api.NetworkPut{Config: n.config}}}}

	externalSubnets, err := n.ovnNetworkExternalSubnets(ourNetwork)
	if err != nil {
		return
	}

	nicExternalRoutes, err := n.ovnNICExternalRoutes(ourNetwork)
	if err != nil {
		return
	}

	forwards, loadBalancers, err := n.listenerRecords()
	if err != nil {
		return
	}

	subnets := make([]string, 0, len(externalSubnets)+len(nicExternalRoutes)+len(forwards)+len(loadBalancers))
	for _, externalSubnet := range append(externalSubnets, nicExternalRoutes...) {
		subnets = append(subnets, externalSubnet.subnet.String())
	}

	for _, forward := range forwards {
		subnets = append(subnets, forward.ListenAddress)
	}

	for _, loadBalancer := range loadBalancers {
		subnets = append(subnets, loadBalancer.ListenAddress)
	}

	if len(subnets) == 0 {
		return
	}

	n.logger.Warn("Restricted project uses external subnets without restricted.networks.subnets, those can't be changed or added to until it is set", logger.Ctx{"project": n.project, "subnets": strings.Join(subnets, ",")})
}

// validateExternalSubnet checks the supplied ipNet is allowed within the uplink routes and project
// restricted subnets. If projectRestrictedSubnets is nil, then it is not checked as this indicates project has
// no restrictions. Whereas if uplinkRoutes is nil/empty then this will always return an error.
func (n *ovn) validateExternalSubnet(uplink *api.Network, projectRestrictedSubnets []*net.IPNet, ipNet *net.IPNet) error {
	// Check that the IP network is within the project's restricted subnets if restricted.
	if projectRestrictedSubnets != nil {
		foundMatch := false
		for _, projectRestrictedSubnet := range projectRestrictedSubnets {
			if SubnetContains(projectRestrictedSubnet, ipNet) {
				foundMatch = true
				break
			}
		}

		if !foundMatch {
			return fmt.Errorf("Project doesn't contain %q in its restricted uplink subnets (restricted.networks.subnets)", ipNet.String())
		}
	}

	// Check if the IP network is within the uplink network's routes.
	uplinkRoutes, err := n.uplinkRoutes(uplink)
	if err != nil {
		return err
	}

	for _, uplinkRoute := range uplinkRoutes {
		if SubnetContains(uplinkRoute, ipNet) {
			return nil
		}
	}

	// Load uplink network details.
	uplinkIPv4CIDR := uplink.Config["ipv4.address"]
	if uplinkIPv4CIDR == "" {
		uplinkIPv4CIDR = uplink.Config["ipv4.gateway"]
	}

	uplinkIPv6CIDR := uplink.Config["ipv6.address"]
	if uplinkIPv6CIDR == "" {
		uplinkIPv6CIDR = uplink.Config["ipv6.gateway"]
	}

	uplinkIPv4, uplinkIPv4Net, _ := net.ParseCIDR(uplinkIPv4CIDR)
	uplinkIPv6, uplinkIPv6Net, _ := net.ParseCIDR(uplinkIPv6CIDR)

	// Check if the IP network is within the uplink network.
	if uplinkIPv4Net != nil && SubnetContains(uplinkIPv4Net, ipNet) {
		if ipNet.Contains(uplinkIPv4) {
			return api.StatusErrorf(http.StatusBadRequest, "Requested subnet %q would mask the uplink gateway", ipNet.String())
		}

		return nil
	}

	if uplinkIPv6Net != nil && SubnetContains(uplinkIPv6Net, ipNet) {
		if ipNet.Contains(uplinkIPv6) {
			return api.StatusErrorf(http.StatusBadRequest, "Requested subnet %q would mask the uplink gateway", ipNet.String())
		}

		return nil
	}

	return api.StatusErrorf(http.StatusBadRequest, "Uplink network doesn't contain %q in its routes", ipNet.String())
}

// getExternalSubnetInUse returns information about usage of external subnets by networks and NICs connected to,
// or used by, the specified uplinkNetworkName.
func (n *ovn) getExternalSubnetInUse(uplinkNetworkName string) ([]externalSubnetUsage, error) {
	var err error
	var projectNetworks map[string]map[int64]api.Network
	var externalSubnets []externalSubnetUsage

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get all managed networks across all projects.
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed to load all networks: %w", err)
		}

		externalSubnets, err = n.common.getExternalSubnetInUse(ctx, tx, uplinkNetworkName, false)
		if err != nil {
			return fmt.Errorf("Failed getting external subnets in use: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Get OVN networks that use the same uplink as us.
	ovnProjectNetworksWithOurUplink := n.ovnProjectNetworksWithUplink(uplinkNetworkName, projectNetworks)

	// Get external subnets used by other OVN networks using our uplink.
	ovnNetworkExternalSubnets, err := n.ovnNetworkExternalSubnets(ovnProjectNetworksWithOurUplink)
	if err != nil {
		return nil, err
	}

	// Get external routes configured on OVN NICs using networks that use our uplink.
	ovnNICExternalRoutes, err := n.ovnNICExternalRoutes(ovnProjectNetworksWithOurUplink)
	if err != nil {
		return nil, err
	}

	// Get static addresses of the NICs that are connected to our uplink directly.
	uplinkNICAddresses, err := n.uplinkNICAddresses(uplinkNetworkName)
	if err != nil {
		return nil, err
	}

	externalSubnets = append(externalSubnets, ovnNetworkExternalSubnets...)
	externalSubnets = append(externalSubnets, ovnNICExternalRoutes...)
	externalSubnets = append(externalSubnets, uplinkNICAddresses...)

	return externalSubnets, nil
}

// otherRouterAddresses returns the uplink addresses of the logical routers on the uplink other than the one of the related networks.
func (n *ovn) otherRouterAddresses(uplinkNetworkName string, related []ovnRelatedNetwork) ([]net.IP, error) {
	var routerIPs []net.IP

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err := tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed to load all networks: %w", err)
		}

		for projectName, networks := range projectNetworks {
			for _, netInfo := range networks {
				if netInfo.Type != "ovn" || netInfo.Config["network"] != uplinkNetworkName {
					continue
				}

				if slices.Contains(related, ovnRelatedNetwork{project: projectName, name: netInfo.Name}) {
					continue
				}

				for _, k := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
					routerIP := net.ParseIP(netInfo.Config[k])
					if routerIP != nil {
						routerIPs = append(routerIPs, routerIP)
					}
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return routerIPs, nil
}

// subnetContainsAnyIP returns whether the subnet contains one of the addresses.
func subnetContainsAnyIP(subnet *net.IPNet, ipAddresses []net.IP) bool {
	return slices.ContainsFunc(ipAddresses, func(ipAddress net.IP) bool { return SubnetContainsIP(subnet, ipAddress) })
}

// validateUplinkAddressNotInUse checks for conflicting externAddresses in other networks/forwards/loadbalancers.
func (n *ovn) validateUplinkAddressNotInUse(uplinkNetworkName string, ipAddress net.IP, config map[string]string) error {
	if ipAddress == nil {
		return nil
	}

	// Check the external subnets, NAT addresses and NIC routes used by other logical routers.
	relatedNames, err := n.relatedNetworkNames(config)
	if err != nil {
		return err
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(uplinkNetworkName)
	if err != nil {
		return err
	}

	for _, externalSubnetUser := range externalSubnetsInUse {
		if externalSubnetUser.usageType == subnetUsageNetworkForward || externalSubnetUser.usageType == subnetUsageNetworkLoadBalancer {
			continue
		}

		if slices.Contains(relatedNames, ovnRelatedNetwork{project: externalSubnetUser.networkProject, name: externalSubnetUser.networkName}) {
			continue
		}

		if SubnetContainsIP(&externalSubnetUser.subnet, ipAddress) {
			// Vague error to avoid leaking resources from other projects.
			return fmt.Errorf("Uplink address %q is already in use by another OVN network or NIC", ipAddress.String())
		}
	}

	return n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err := tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed to load all networks: %w", err)
		}

		for projectName, networks := range projectNetworks {
			for _, netInfo := range networks {
				if netInfo.Type != "ovn" || netInfo.Config["network"] != uplinkNetworkName {
					continue
				}

				// Skip our own network so updates that keep the same IP don't conflict with themselves.
				if projectName == n.project && netInfo.Name == n.name {
					continue
				}

				for _, k := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
					otherIP := net.ParseIP(netInfo.Config[k])
					if otherIP != nil && otherIP.Equal(ipAddress) {
						// Vague error to avoid leaking resources from other projects.
						return fmt.Errorf("Uplink address %q is already in use by another OVN network", ipAddress.String())
					}
				}
			}
		}

		// Check forward and load balancer listen addresses across networks connected to our uplink.
		externalSubnetsInUse, err := n.common.getExternalSubnetInUse(ctx, tx, uplinkNetworkName, false)
		if err != nil {
			return fmt.Errorf("Failed getting external subnets in use: %w", err)
		}

		for _, externalSubnetUser := range externalSubnetsInUse {
			if externalSubnetUser.usageType != subnetUsageNetworkForward && externalSubnetUser.usageType != subnetUsageNetworkLoadBalancer {
				continue
			}

			if SubnetContainsIP(&externalSubnetUser.subnet, ipAddress) {
				kind := "network forward"
				if externalSubnetUser.usageType == subnetUsageNetworkLoadBalancer {
					kind = "network load balancer"
				}

				return fmt.Errorf("Uplink address %q is already in use by a %s", ipAddress.String(), kind)
			}
		}

		return nil
	})
}

// Validate network config.
func (n *ovn) Validate(config map[string]string, clientType request.ClientType) error {
	rules := map[string]func(value string) error{
		// gendoc:generate(entity=network_ovn, group=common, key=network)
		//
		// ---
		//  type: string
		//  shortdesc: Uplink network to use for external network access or `none` to keep isolated
		"network": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=bgp.communities)
		//
		// ---
		//  type: string
		//  condition: BGP server
		//  default: -
		//  shortdesc: Comma-separated BGP communities to attach to advertised prefixes
		"bgp.communities": validate.Optional(validate.IsListOf(validate.IsBGPCommunity)),

		// gendoc:generate(entity=network_ovn, group=common, key=parent)
		// The parent can be an OVN network of the same project or one shared from the default project through `restricted.networks.access`.
		// ---
		//  type: string
		//  shortdesc: Parent OVN network whose logical router and uplink to share
		"parent": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=bridge.hwaddr)
		// In a restricted project, the router port on the uplink network keeps its generated MAC address.
		// ---
		//  type: string
		//  shortdesc: MAC address for the virtual bridge interface
		"bridge.hwaddr": validate.Optional(validate.IsNetworkMAC),

		// gendoc:generate(entity=network_ovn, group=common, key=bridge.mtu)
		//
		// ---
		//  type: integer
		//  shortdesc: Bridge MTU (default allows host to host Geneve tunnels)
		//  default: `1442`
		"bridge.mtu": validate.Optional(validate.IsNetworkMTU),

		// gendoc:generate(entity=network_ovn, group=common, key=bridge.external_interfaces)
		//
		// ---
		//  type: string
		//  scope: local
		//  shortdesc: Comma-separated list of unconfigured network interfaces to include in the bridge
		"bridge.external_interfaces": validate.Optional(validateExternalInterfaces),

		// gendoc:generate(entity=network_ovn, group=common, key=bridge.multicast_snooping)
		//
		// ---
		//  type: bool
		//  default: `true`
		//  shortdesc: Whether to enable multicast snooping on the virtual network
		"bridge.multicast_snooping": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=bridge.multicast_relay)
		//
		// ---
		//  type: bool
		//  default: `false`
		//  shortdesc: Whether to relay multicast traffic through the network's logical router
		"bridge.multicast_relay": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.address)
		//
		// ---
		//  type: string
		//  shortdesc: IPv4 address for the bridge (use `none` to turn off IPv4 or `auto` to generate a new random unused subnet) (CIDR)
		//  condition: standard mode
		//  default: (initial value on creation: `auto`)
		"ipv4.address": validate.Optional(func(value string) error {
			if validate.IsOneOf("none", "auto")(value) == nil {
				return nil
			}

			return validate.IsNetworkAddressCIDRV4(value, true)
		}),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.dhcp)
		//
		// ---
		//  type: bool
		//  shortdesc: Whether to allocate addresses using DHCP
		//  condition: IPv4 address
		//  default: `true`
		"ipv4.dhcp": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.dhcp.gateway)
		//
		// ---
		//  type: string
		//  condition: IPv4 DHCP
		//  default: IPv4 address
		//  shortdesc: Address of the gateway for the subnet (use `none` to turn off gateway announcement)
		"ipv4.dhcp.gateway": validate.Optional(func(value string) error {
			if value == "none" {
				return nil
			}

			return validate.IsNetworkAddressV4(value)
		}),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.dhcp.expiry)
		//
		// ---
		//  type: string
		//  shortdesc: When to expire DHCP leases
		//  condition: IPv4 DHCP
		//  default: `1h`
		"ipv4.dhcp.expiry": validate.Optional(func(value string) error {
			_, err := time.ParseDuration(value)
			return err
		}),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.dhcp.ranges)
		//
		// ---
		//  type: string
		//  condition: IPv4 DHCP
		//  default: all addresses
		//  shortdesc: Comma-separated list of IP ranges to use for DHCP (FIRST-LAST format)
		"ipv4.dhcp.ranges": validate.Optional(validate.IsListOf(validate.IsNetworkRangeV4)),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.dhcp.routes)
		//
		// ---
		//  type: string
		//  condition: IPv4 DHCP
		//  shortdesc: Static routes to provide via DHCP option 121, as a comma-separated list of alternating subnets (CIDR) and gateway addresses (same syntax as dnsmasq and OVN)
		"ipv4.dhcp.routes": validate.Optional(validate.IsDHCPRouteList),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.address)
		//
		// ---
		//  type: string
		//  shortdesc: IPv6 address for the bridge (use `none` to turn off IPv6 or `auto` to generate a new random unused subnet) (CIDR)
		//  condition: standard mode
		//  default: (initial value on creation: `auto`)
		"ipv6.address": validate.Optional(func(value string) error {
			if validate.IsOneOf("none", "auto")(value) == nil {
				return nil
			}

			return validate.IsNetworkAddressCIDRV6(value, true)
		}),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.dhcp)
		//
		// ---
		//  type: bool
		//  condition: IPv6 address
		//  shortdesc: Whether to provide additional network configuration over DHCP
		//  default: `true`
		"ipv6.dhcp": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.dhcp.stateful)
		//
		// ---
		//  type: bool
		//  condition: IPv6 DHCP
		//  shortdesc: Whether to allocate addresses using DHCP
		//  default: `false`
		"ipv6.dhcp.stateful": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.ra)
		//
		// ---
		//  type: bool
		//  condition: IPv6 address
		//  default: `true`
		//  shortdesc: Whether to send IPv6 router advertisements
		"ipv6.ra": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.nat)
		//
		// ---
		//  type: bool
		//  shortdesc: Whether to NAT
		//  condition: IPv4 address
		//  default: `false` initial value on creation if `ipv4.address` is set to `auto: true`)
		"ipv4.nat": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.nat.address)
		//
		// ---
		//  type: string
		//  shortdesc: The source address used for outbound traffic from the network
		//  condition: IPv4 address
		"ipv4.nat.address": validate.Optional(validate.IsNetworkAddressV4),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.nat)
		//
		// ---
		//  type: bool
		//  condition: IPv6 address
		//  shortdesc: Whether to NAT
		//  default: `false` (initial value on creation if `ipv6.address` is set to `auto: true`)
		"ipv6.nat": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.nat.address)
		//
		// ---
		//  type: string
		//  condition: IPv6 address
		//  shortdesc: The source address used for outbound traffic from the network
		"ipv6.nat.address": validate.Optional(validate.IsNetworkAddressV6),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv4.l3only)
		//
		// ---
		//  type: bool
		//  shortdesc: Whether to enable layer 3 only mode.
		//  condition: IPv4 address
		//  default: `false`
		"ipv4.l3only": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=ipv6.l3only)
		//
		// ---
		//  type: bool
		//  condition: IPv6 DHCP stateful
		//  shortdesc: Whether to enable layer 3 only mode.
		//  default: `false`
		"ipv6.l3only": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=dns.nameservers)
		//
		// ---
		//  type: string
		//  shortdesc: DNS server IPs to advertise to DHCP clients and via Router Advertisements. Both IPv4 and IPv6 addresses get pushed via DHCP, and the first IPv6 address is also advertised as RDNSS via RA.
		//  default: Uplink DNS servers (IPv4 and IPv6 address if no uplink is configured)
		"dns.nameservers": validate.Optional(validate.IsListOf(validate.IsNetworkAddress)),

		// gendoc:generate(entity=network_ovn, group=common, key=dns.domain)
		// Set to `none` to not advertise a domain and register instance names without one.
		// ---
		//  type: string
		//  default: `incus`
		//  shortdesc: Domain to advertise to DHCP clients and use for DNS resolution
		"dns.domain": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=dns.mode)
		//
		// ---
		//  type: string
		//  condition: -
		//  default: `managed`
		//  shortdesc: DNS registration mode: none for no DNS record, managed for OVN managed records
		"dns.mode": validate.Optional(validate.IsOneOf("managed", "none")),

		// gendoc:generate(entity=network_ovn, group=common, key=dns.search)
		// Set to `none` to not advertise a search list.
		// ---
		//  type: string
		//  shortdesc: Full comma-separated domain search list, defaulting to `dns.domain` value
		"dns.search": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=dns.zone.forward)
		//
		// ---
		//  type: string
		//  shortdesc: Comma-separated list of DNS zone names for forward DNS records
		"dns.zone.forward": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=dns.zone.reverse.ipv4)
		//
		// ---
		//  type: string
		//  shortdesc: DNS zone name for IPv4 reverse DNS records
		"dns.zone.reverse.ipv4": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=dns.zone.reverse.ipv6)
		//
		// ---
		//  type: string
		//  shortdesc: DNS zone name for IPv6 reverse DNS records
		"dns.zone.reverse.ipv6": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=security.acls)
		//
		// ---
		//  type: string
		//  shortdesc: Comma-separated list of Network ACLs to apply to NICs connected to this network
		"security.acls": validate.IsAny,

		// gendoc:generate(entity=network_ovn, group=common, key=security.acls.default.ingress.action)
		//
		// ---
		//  type: string
		//  condition: `security.acls`
		//  shortdesc: Action to use for ingress traffic that doesn't match any ACL rule
		//  default: `reject`
		"security.acls.default.ingress.action": validate.Optional(validate.IsOneOf(acl.ValidActions...)),

		// gendoc:generate(entity=network_ovn, group=common, key=security.acls.default.egress.action)
		//
		// ---
		//  type: string
		//  shortdesc: Action to use for egress traffic that doesn't match any ACL rule
		//  default: `reject`
		//  condition: `security.acls`
		"security.acls.default.egress.action": validate.Optional(validate.IsOneOf(acl.ValidActions...)),

		// gendoc:generate(entity=network_ovn, group=common, key=security.acls.default.ingress.logged)
		//
		// ---
		//  type: bool
		//  condition: `security.acls`
		//  shortdesc: Whether to log ingress traffic that doesn't match any ACL rule
		//  default: `false`
		"security.acls.default.ingress.logged": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=security.acls.default.egress.logged)
		//
		// ---
		//  type: bool
		//  shortdesc: Whether to log egress traffic that doesn't match any ACL rule
		//  default: `false`
		//  condition: `security.acls`
		"security.acls.default.egress.logged": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=network_ovn, group=common, key=user.*)
		//
		// ---
		//  type: string
		//  shortdesc: User-provided free-form key/value pairs

		// Volatile keys populated automatically as needed.
		ovnVolatileUplinkIPv4: validate.Optional(validate.IsNetworkAddressV4),
		ovnVolatileUplinkIPv6: validate.Optional(validate.IsNetworkAddressV6),
	}

	// Add dynamic validation rules.
	for k := range config {
		// Tunnel keys have the remote name in their name, extract the suffix.
		if strings.HasPrefix(k, "tunnel.") {
			// Validate remote name in key.
			fields := strings.Split(k, ".")
			if len(fields) != 3 {
				return fmt.Errorf("Invalid network configuration key: %s", k)
			}

			// Full tunnel name: network_name + tunnel_name + interface_idx
			if len(n.name)+len(fields[1])+2 > 14 {
				return fmt.Errorf("Network name too long for tunnel interface: %s-%s-xx", n.name, fields[1])
			}

			tunnelKey := fields[2]

			// Add the correct validation rule for the dynamic field based on last part of key.
			switch tunnelKey {
			case "protocol":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.protocol)
				//
				// ---
				//  type: string
				//  condition: standard mode
				//  default: -
				//  shortdesc: Tunneling protocol: `vxlan` or `gre`
				rules[k] = validate.Optional(validate.IsOneOf("gre", "vxlan"))
			case "local":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.local)
				//
				// ---
				//  type: string
				//  condition: `gre`
				//  default: -
				//  shortdesc: Local address for the tunnel
				rules[k] = validate.Optional(validate.IsNetworkAddress)
			case "remote":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.remote)
				//
				// ---
				//  type: string
				//  condition: `gre`
				//  default: -
				//  shortdesc: Remote address for the tunnel
				rules[k] = validate.Optional(validate.IsListOf(validate.IsNetworkAddress))
			case "port":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.port)
				//
				// ---
				//  type: integer
				//  condition: `vxlan`
				//  default: `0`
				//  shortdesc: Specific port to use for the `vxlan` tunnel
				rules[k] = networkValidPort
			case "id":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.id)
				//
				// ---
				//  type: integer
				//  condition: `vxlan`
				//  default: `0`
				//  shortdesc: Specific tunnel ID to use for the `vxlan` tunnel
				rules[k] = validate.Optional(validate.IsInt64)
			case "group":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.group)
				//
				// ---
				//  type: string
				//  condition: `vxlan`
				//  default: `239.0.0.1`
				//  shortdesc: Multicast address for `vxlan`
				rules[k] = validate.Optional(validate.IsNetworkAddress)
			case "interface":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.interface)
				//
				// ---
				//  type: string
				//  condition: `vxlan`
				//  default: -
				//  shortdesc: Specific host interface to use for the tunnel
				rules[k] = validate.IsInterfaceName
			case "ttl":
				// gendoc:generate(entity=network_ovn, group=common, key=tunnel.NAME.ttl)
				//
				// ---
				//  type: integer
				//  condition: `vxlan`
				//  default: `1`
				//  shortdesc: Specific TTL to use for multicast routing topologies
				rules[k] = validate.Optional(validate.IsUint8)
			}
		}
	}

	err := n.validate(config, rules)
	if err != nil {
		return err
	}

	// Perform composite key checks after per-key validation.

	if config["parent"] != "" {
		err := n.validateParentNetwork(config)
		if err != nil {
			return err
		}
	} else if !ovnHasAddress(config) && ovnHasAddress(n.config) {
		// Our logical router only exists while we have an address.
		children, err := n.childNetworks()
		if err != nil {
			return err
		}

		if len(children) > 0 {
			return fmt.Errorf("Network needs an IP address as the parent of %d other network(s)", len(children))
		}
	}

	// Validate DNS zone names.
	err = n.validateZoneNames(config)
	if err != nil {
		return err
	}

	if config["ipv4.address"] != "" {
		ipv4Addr, ipv4Net, _ := net.ParseCIDR(config["ipv4.address"])
		if ipv4Net != nil {
			ovnRouter, err := netip.ParseAddr(dhcpalloc.GetIP(ipv4Net, -2).String())
			if err != nil {
				return err
			}

			addr, err := netip.ParseAddr(ipv4Addr.String())
			if err != nil {
				return err
			}

			if ovnRouter.Compare(addr) == 0 {
				return fmt.Errorf("'ipv4.address' cannot be set to %s because it is reserved for OVN load-balancer health checks", ovnRouter.String())
			}
		}
	}

	// Check that if IPv6 enabled then the network size must be at least a /64 as both RA and DHCPv6
	// in OVN (as it generates addresses using EUI64) require at least a /64 subnet to operate.
	_, ipv6Net, _ := net.ParseCIDR(config["ipv6.address"])
	if ipv6Net != nil {
		ones, _ := ipv6Net.Mask.Size()
		if ones > 64 {
			return errors.New("IPv6 subnet must be at least a /64")
		}
	}

	// Load the project to get uplink network restrictions.
	var p *api.Project
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = project.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
	}

	// Host interfaces and tunnels attach host traffic to the network, which a restricted project can't be trusted with.
	if util.IsTrue(p.Config["restricted"]) {
		for k := range config {
			if k == "bridge.external_interfaces" || strings.HasPrefix(k, "tunnel.") {
				return fmt.Errorf("Option %q isn't allowed in a restricted project", k)
			}
		}
	}

	// Check uplink network is valid and allowed in project.
	var uplink *api.Network
	projectRestrictedSubnets := []*net.IPNet{}

	uplinkNetworkName := config["network"]
	sharedParent := false
	if config["parent"] != "" {
		parentNet, err := n.loadParent(config["parent"])
		if err != nil {
			return err
		}

		uplinkNetworkName = parentNet.Config()["network"]
		sharedParent = parentNet.Project() != n.project
	}

	if uplinkNetworkName != "none" && clientType != request.ClientTypeNotifier {
		// The uplink of a parent shared from another project was allowed when that parent was created.
		if !sharedParent {
			uplinkNetworkName, err = n.validateUplinkNetwork(p, uplinkNetworkName)
			if err != nil {
				return err
			}
		}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get uplink routes.
			_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, uplinkNetworkName)

			return err
		})
		if err != nil {
			return fmt.Errorf("Failed to load uplink network %q: %w", uplinkNetworkName, err)
		}

		// Get project restricted routes.
		projectRestrictedSubnets, err = n.projectRestrictedSubnets(p, uplinkNetworkName)
		if err != nil {
			return err
		}
	}

	// Parse the network's address subnets for further checks.
	netSubnets := make(map[string]*net.IPNet)
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		addressKey := fmt.Sprintf("%s.address", keyPrefix)
		if validate.IsOneOf("", "none", "auto")(config[addressKey]) != nil {
			_, ipNet, err := net.ParseCIDR(config[addressKey])
			if err != nil {
				return fmt.Errorf("Failed parsing %q: %w", addressKey, err)
			}

			netSubnets[addressKey] = ipNet
		}
	}

	// Check Security ACLs exist.
	if config["security.acls"] != "" {
		err = acl.Exists(n.state, n.project, util.SplitNTrimSpace(config["security.acls"], ",", -1, true)...)
		if err != nil {
			return err
		}
	}

	// Check that ipv6.l3only mode is used with ipvp.dhcp.stateful.
	// As otherwise the router advertisements will configure an address using the subnet's mask.
	if util.IsTrue(config["ipv6.l3only"]) && util.IsTrueOrEmpty(config["ipv6.dhcp"]) && util.IsFalseOrEmpty(config["ipv6.dhcp.stateful"]) {
		return errors.New("The ipv6.dhcp.stateful setting must be enabled when using ipv6.l3only mode with ipv6.dhcp enabled")
	}

	// All tests below are related to the uplink network, skip if we don't have one.
	if uplink == nil {
		return nil
	}

	// If a caller has explicitly pinned the OVN router's external uplink IP via the volatile keys,
	// make sure the chosen address isn't already used elsewhere on the same uplink. Without this
	// check two networks (or a network and a forward/load balancer) can end up sharing the same
	// external IP, which silently breaks routing.
	for _, key := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
		if config[key] == "" {
			continue
		}

		// Skip if unchanged on a network that isn't being created.
		if config[key] == n.config[key] && n.LocalStatus() != api.NetworkStatusPending {
			continue
		}

		ipAddress := net.ParseIP(config[key])
		if ipAddress == nil {
			return fmt.Errorf("Invalid uplink address %q", config[key])
		}

		// A client-supplied address must come from the uplink's allocation ranges.
		if clientType == request.ClientTypeNormal {
			rangesKey := "ipv4.ovn.ranges"
			if key == ovnVolatileUplinkIPv6 {
				rangesKey = "ipv6.ovn.ranges"
			}

			if uplink.Config[rangesKey] == "" {
				return fmt.Errorf("Uplink address %q can't be set without %q on the uplink", config[key], rangesKey)
			}

			ipRanges, err := parseIPRanges(uplink.Config[rangesKey])
			if err != nil {
				return err
			}

			if !ipInPointerRanges(ipAddress, ipRanges) {
				return fmt.Errorf("Uplink address %q isn't within the uplink's %q", config[key], rangesKey)
			}
		}

		err = n.validateUplinkAddressNotInUse(uplink.Name, ipAddress, config)
		if err != nil {
			return err
		}
	}

	// Without restricted.networks.subnets, a restricted project only keeps the external subnets it already has.
	var storedSubnets []*net.IPNet
	isStored := func(keys ...string) bool {
		if !projectExternalSubnetsBlocked(p) || !n.isLocallyCreated() {
			return false
		}

		keys = append(keys, "network", "parent")

		return !slices.ContainsFunc(keys, func(key string) bool { return config[key] != n.config[key] })
	}

	// If NAT disabled, parse the external subnets that are being requested.
	var externalSubnets []*net.IPNet // Subnets to check for conflicts with other networks/NICs.
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		addressKey := fmt.Sprintf("%s.address", keyPrefix)
		natKey := fmt.Sprintf("%s.nat", keyPrefix)
		netSubnet := netSubnets[addressKey]

		if util.IsFalseOrEmpty(config[natKey]) && netSubnet != nil {
			// Add to list to check for conflicts.
			externalSubnets = append(externalSubnets, netSubnet)

			if isStored(addressKey, natKey) {
				storedSubnets = append(storedSubnets, netSubnet)
			}
		}
	}

	// Check SNAT addresses specified are within the uplink's routes and don't conflict with other networks/NICs.
	var externalSNATSubnets []*net.IPNet // Subnets to check for conflicts with other networks/NICs.
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		snatAddressKey := fmt.Sprintf("%s.nat.address", keyPrefix)
		if config[snatAddressKey] != "" {
			subnetSize := 128
			if keyPrefix == "ipv4" {
				subnetSize = 32
			}

			_, snatIPNet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", config[snatAddressKey], subnetSize))
			if err != nil {
				return fmt.Errorf("Failed parsing %q: %w", snatAddressKey, err)
			}

			// Add to list to check for conflicts.
			externalSNATSubnets = append(externalSNATSubnets, snatIPNet)

			if isStored(snatAddressKey) {
				storedSubnets = append(storedSubnets, snatIPNet)
			}
		}
	}

	if len(externalSubnets) > 0 || len(externalSNATSubnets) > 0 {
		externalSubnetsInUse, err := n.getExternalSubnetInUse(uplink.Name)
		if err != nil {
			return err
		}

		relatedNames, err := n.relatedNetworkNames(config)
		if err != nil {
			return err
		}

		// New or changed external subnets also have to stay clear of the uplink addresses of other routers.
		var otherRouterIPs []net.IP
		externalKeys := []string{"network", "parent", "ipv4.address", "ipv6.address", "ipv4.nat", "ipv6.nat", "ipv4.nat.address", "ipv6.nat.address"}
		if n.LocalStatus() != api.NetworkStatusCreated || slices.ContainsFunc(externalKeys, func(key string) bool { return config[key] != n.config[key] }) {
			otherRouterIPs, err = n.otherRouterAddresses(uplink.Name, relatedNames)
			if err != nil {
				return err
			}
		}

		// Check if uplink has routed ingress anycast mode enabled, as this relaxes the overlap checks.
		ipv4UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv4(uplink)
		ipv6UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv6(uplink)

		for _, externalSubnet := range externalSubnets {
			// Check the external subnet is allowed within both the uplink's external routes and any
			// project restricted subnets.
			allowedSubnets := projectRestrictedSubnets
			if slices.Contains(storedSubnets, externalSubnet) {
				allowedSubnets = nil
			}

			err = n.validateExternalSubnet(uplink, allowedSubnets, externalSubnet)
			if err != nil {
				return err
			}

			// Skip overlap checks if external subnet's protocol has anycast mode enabled on uplink.
			if externalSubnet.IP.To4() == nil {
				if ipv6UplinkAnycast {
					continue
				}
			} else if ipv4UplinkAnycast {
				continue
			}

			if subnetContainsAnyIP(externalSubnet, otherRouterIPs) {
				return fmt.Errorf("External subnet %q overlaps with another network or NIC", externalSubnet.String())
			}

			// Check the external subnet doesn't fall within any existing OVN network external subnets.
			for _, externalSubnetUser := range externalSubnetsInUse {
				// Skip our own network (but not NIC devices on our own network).
				if externalSubnetUser.usageType != subnetUsageInstance && externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
					continue
				}

				if SubnetContains(&externalSubnetUser.subnet, externalSubnet) || SubnetContains(externalSubnet, &externalSubnetUser.subnet) {
					// This error is purposefully vague so that it doesn't reveal any names of
					// resources potentially outside of the network's project.
					return fmt.Errorf("External subnet %q overlaps with another network or NIC", externalSubnet.String())
				}
			}
		}

		for _, externalSNATSubnet := range externalSNATSubnets {
			// Check the external subnet is allowed within both the uplink's external routes and any
			// project restricted subnets.
			allowedSubnets := projectRestrictedSubnets
			if slices.Contains(storedSubnets, externalSNATSubnet) {
				allowedSubnets = nil
			}

			err = n.validateExternalSubnet(uplink, allowedSubnets, externalSNATSubnet)
			if err != nil {
				return err
			}

			// Skip overlap checks if external subnet's protocol has anycast mode enabled on uplink.
			if externalSNATSubnet.IP.To4() == nil {
				if ipv6UplinkAnycast {
					continue
				}
			} else if ipv4UplinkAnycast {
				continue
			}

			if subnetContainsAnyIP(externalSNATSubnet, otherRouterIPs) {
				return fmt.Errorf("NAT address %q overlaps with another OVN network or NIC", externalSNATSubnet.IP.String())
			}

			// Check the external subnet doesn't fall within any existing OVN network external subnets.
			for _, externalSubnetUser := range externalSubnetsInUse {
				// Skip our own network (including NIC devices on our own network).
				// Because we may want to specify the SNAT address as the same address as one of
				// the NICs in our network.
				if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
					continue
				}

				// The same goes for the NICs and listeners on the other networks sharing our logical router.
				if slices.Contains([]subnetUsageType{subnetUsageInstance, subnetUsageNetworkForward, subnetUsageNetworkLoadBalancer}, externalSubnetUser.usageType) && slices.Contains(relatedNames, ovnRelatedNetwork{project: externalSubnetUser.networkProject, name: externalSubnetUser.networkName}) {
					continue
				}

				if SubnetContains(&externalSubnetUser.subnet, externalSNATSubnet) || SubnetContains(externalSNATSubnet, &externalSubnetUser.subnet) {
					// This error is purposefully vague so that it doesn't reveal any names of
					// resources potentially outside of the network's project.
					return fmt.Errorf("NAT address %q overlaps with another OVN network or NIC", externalSNATSubnet.IP.String())
				}
			}
		}
	}

	// A new uplink also has to allow what is already on our logical router.
	if n.UplinkName() != uplink.Name {
		err = n.validateRouterForUplink(uplink)
		if err != nil {
			return err
		}
	}

	// Check any existing network forward target addresses are suitable for this network's subnet.
	var forwards map[int64]*api.NetworkForward
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		networkID := n.ID()
		dbRecords, err := dbCluster.GetNetworkForwards(ctx, tx.Tx(), dbCluster.NetworkForwardFilter{
			NetworkID: &networkID,
		})
		if err != nil {
			return err
		}

		forwards = make(map[int64]*api.NetworkForward)
		for _, dbRecord := range dbRecords {
			forward, err := dbRecord.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			forwards[dbRecord.ID] = forward
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed loading network forwards: %w", err)
	}

	for _, forward := range forwards {
		if forward.Config["target_address"] != "" {
			defaultTargetIP := net.ParseIP(forward.Config["target_address"])

			netSubnet := netSubnets["ipv4.address"]
			if defaultTargetIP.To4() == nil {
				netSubnet = netSubnets["ipv6.address"]
			}

			if !SubnetContainsIP(netSubnet, defaultTargetIP) {
				return api.StatusErrorf(http.StatusBadRequest, "Network forward for %q has a default target address %q that is not within the network subnet", forward.ListenAddress, defaultTargetIP.String())
			}
		}

		for _, port := range forward.Ports {
			targetIP := net.ParseIP(port.TargetAddress)

			netSubnet := netSubnets["ipv4.address"]
			if targetIP.To4() == nil {
				netSubnet = netSubnets["ipv6.address"]
			}

			if !SubnetContainsIP(netSubnet, targetIP) {
				return api.StatusErrorf(http.StatusBadRequest, "Network forward for %q has a port target address %q that is not within the network subnet", forward.ListenAddress, targetIP.String())
			}
		}
	}

	var dbLoadBalancers []dbCluster.NetworkLoadBalancer
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		networkID := n.ID()

		// Get the load balancers.
		dbLoadBalancers, err = dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{
			NetworkID: &networkID,
		})
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed loading network load balancers: %w", err)
	}

	for _, dbLoadBalancer := range dbLoadBalancers {
		for _, port := range dbLoadBalancer.Backends {
			targetIP := net.ParseIP(port.TargetAddress)

			netSubnet := netSubnets["ipv4.address"]
			if targetIP.To4() == nil {
				netSubnet = netSubnets["ipv6.address"]
			}

			if !SubnetContainsIP(netSubnet, targetIP) {
				return api.StatusErrorf(http.StatusBadRequest, "Network load balancer for %q has a backend target address %q that is not within the network subnet", dbLoadBalancer.ListenAddress, targetIP.String())
			}
		}
	}

	return nil
}

// getBridgeMTU returns MTU that should be used for the bridge and instance devices.
// Will also be used to configure the OVN DHCP and IPv6 RA options. Returns 0 if the bridge.mtu is not set/invalid.
func (n *ovn) getBridgeMTU() uint32 {
	if n.config["bridge.mtu"] != "" {
		mtu, err := strconv.ParseUint(n.config["bridge.mtu"], 10, 32)
		if err != nil {
			return 0
		}

		return uint32(mtu)
	}

	return 0
}

// getUnderlayInfo returns the MTU for the underlay network interface and the enscapsulation IP for OVN tunnels.
func (n *ovn) getUnderlayInfo() (uint32, net.IP, error) {
	// findMTUFromIP searches all interfaces on the host looking for one that has specified IP.
	findMTUFromIP := func(findIP net.IP) (uint32, error) {
		// Look for interface that has the OVN enscapsulation IP assigned.
		ifaces, err := net.Interfaces()
		if err != nil {
			return 0, fmt.Errorf("Failed getting local network interfaces: %w", err)
		}

		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}

			for _, addr := range addrs {
				ipAddress, _, err := net.ParseCIDR(addr.String())
				if err != nil {
					continue
				}

				if ipAddress.Equal(findIP) {
					underlayMTU, err := GetDevMTU(iface.Name)
					if err != nil {
						return 0, fmt.Errorf("Failed getting MTU for %q: %w", iface.Name, err)
					}

					return underlayMTU, nil // Found what we were looking for.
				}
			}
		}

		return 0, fmt.Errorf("No matching interface found for OVN enscapsulation IP %q", findIP.String())
	}

	vswitch, err := n.state.OVS()
	if err != nil {
		return 0, nil, fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	encapIP, err := vswitch.GetOVNEncapIP(context.TODO())
	if err != nil {
		return 0, nil, fmt.Errorf("Failed getting OVN enscapsulation IP from OVS: %w", err)
	}

	underlayMTU, err := findMTUFromIP(encapIP)
	if err != nil {
		return 0, nil, err
	}

	return underlayMTU, encapIP, nil
}

// getOptimalBridgeMTU returns the MTU that can be used for the bridge and instance devices based on the MTU value
// of the OVN underlay network interface. This assumes that the OVN tunnel mechanism used is geneve and that the
// same underlying network settings (MTU and encapsulation IP family) are used on all OVN nodes.
func (n *ovn) getOptimalBridgeMTU() (uint32, error) {
	// Get underlay MTU and encapsulation IP.
	underlayMTU, encapIP, err := n.getUnderlayInfo()
	if err != nil {
		return 0, fmt.Errorf("Failed getting OVN underlay info: %w", err)
	}

	// Encapsulation family is IPv6.
	if encapIP.To4() == nil {
		// If the underlay's MTU is large enough to accommodate a 1500 overlay MTU and the geneve tunnel
		// overhead of 78 bytes (when used with IPv6 encapsulation) then indicate 1500 MTU can be used.
		if underlayMTU >= 1578 {
			return 1500, nil
		}

		// Default to 1422 which can work with an underlay MTU of 1500.
		return 1422, nil
	}

	// If the underlay's MTU is large enough to accommodate a 1500 overlay MTU and the geneve tunnel
	// overhead of 58 bytes (when used with IPv4 encapsulation) then indicate 1500 MTU can be used.
	if underlayMTU >= 1558 {
		return 1500, nil
	}

	// Default to 1442 which can work with underlay MTU of 1500.
	return 1442, nil
}

// getNetworkPrefix returns OVN network prefix to use for object names.
func (n *ovn) getNetworkPrefix() string {
	return acl.OVNNetworkPrefix(n.id)
}

// getRouterOwnerID returns the ID of the network owning our logical router.
func (n *ovn) getRouterOwnerID() int64 {
	if n.parentID != 0 {
		return n.parentID
	}

	return n.id
}

// getRouterNetworkPrefix returns OVN network prefix of the network owning our logical router.
func (n *ovn) getRouterNetworkPrefix() string {
	return acl.OVNNetworkPrefix(n.getRouterOwnerID())
}

// routerExtPortIPs returns the addresses of the external port of our logical router.
func (n *ovn) routerExtPortIPs() (net.IP, net.IP, error) {
	config := n.config

	if n.parentID != 0 {
		parentNet, err := n.parentNetwork()
		if err != nil {
			return nil, nil, err
		}

		config = parentNet.config
	}

	return net.ParseIP(config[ovnVolatileUplinkIPv4]), net.ParseIP(config[ovnVolatileUplinkIPv6]), nil
}

// checkRelatedListenAddress returns an error if another network on our logical router uses the listen address.
func (n *ovn) checkRelatedListenAddress(listenAddress string) error {
	related, err := n.relatedNetworks()
	if err != nil {
		return err
	}

	return n.checkListenAddressInNetworks(related, listenAddress)
}

// checkListenAddressInNetworks returns an error if another network uses the listen address.
func (n *ovn) checkListenAddressInNetworks(related []*ovn, listenAddress string) error {
	if len(related) < 2 {
		return nil
	}

	return n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		for _, member := range related {
			if member.ID() == n.ID() {
				continue
			}

			memberID := member.ID()

			dbForwards, err := dbCluster.GetNetworkForwards(ctx, tx.Tx(), dbCluster.NetworkForwardFilter{NetworkID: &memberID})
			if err != nil {
				return fmt.Errorf("Failed loading network forwards: %w", err)
			}

			for _, dbForward := range dbForwards {
				if dbForward.ListenAddress == listenAddress {
					return api.StatusErrorf(http.StatusConflict, "Network %q already uses that listen address", member.Name())
				}
			}

			dbLoadBalancers, err := dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{NetworkID: &memberID})
			if err != nil {
				return fmt.Errorf("Failed loading network load balancers: %w", err)
			}

			for _, dbLoadBalancer := range dbLoadBalancers {
				if dbLoadBalancer.ListenAddress == listenAddress {
					return api.StatusErrorf(http.StatusConflict, "Network %q already uses that listen address", member.Name())
				}
			}
		}

		return nil
	})
}

// UplinkName returns the name of the uplink network, which for a child network is its parent's uplink.
func (n *ovn) UplinkName() string {
	if n.parentID != 0 {
		return n.parentUplink
	}

	return n.config["network"]
}

// bgpSetup initializes BGP peers and prefixes.
func (n *ovn) bgpSetup(oldConfig map[string]string) error {
	// An isolated network has no uplink to validate its external subnets against, so export nothing.
	if n.UplinkName() == "none" {
		return n.bgpClear(n.config)
	}

	return n.common.bgpSetup(oldConfig)
}

// forwardBGPSetupPrefixes exports external forward addresses as prefixes.
func (n *ovn) forwardBGPSetupPrefixes() error {
	// Don't export anything for an isolated network.
	if n.UplinkName() == "none" {
		return n.state.BGP.RemovePrefixByOwner(fmt.Sprintf("network_%d_forward", n.id))
	}

	return n.common.forwardBGPSetupPrefixes()
}

// parentProjectName returns the project holding the named parent network, which may be shared from the default project.
func (n *ovn) parentProjectName(parentName string) (string, error) {
	parentProject, _, err := project.NetworkProjectForName(n.state.DB.Cluster, n.project, parentName)
	if err != nil {
		return "", fmt.Errorf("Failed resolving the project of parent network %q: %w", parentName, err)
	}

	return parentProject, nil
}

// loadParent loads the named parent network from the project it is shared from.
func (n *ovn) loadParent(parentName string) (*ovn, error) {
	parentProject, err := n.parentProjectName(parentName)
	if err != nil {
		return nil, err
	}

	parentNet, err := LoadByName(n.state, parentProject, parentName)
	if err != nil {
		return nil, fmt.Errorf("Failed loading parent network %q: %w", parentName, err)
	}

	ovnParent, ok := parentNet.(*ovn)
	if !ok {
		return nil, fmt.Errorf("Parent network %q isn't an OVN network", parentName)
	}

	return ovnParent, nil
}

// parentNetwork returns the network owning our logical router, or nil if we own it.
func (n *ovn) parentNetwork() (*ovn, error) {
	if n.parentID == 0 {
		return nil, nil
	}

	parentNet, err := LoadByName(n.state, n.parentProject, n.config["parent"])
	if err != nil {
		return nil, fmt.Errorf("Failed loading parent network %q: %w", n.config["parent"], err)
	}

	ovnParent, ok := parentNet.(*ovn)
	if !ok {
		return nil, fmt.Errorf("Parent network %q isn't an OVN network", n.config["parent"])
	}

	return ovnParent, nil
}

// refreshParent reloads the parent relationship from the supplied config.
func (n *ovn) refreshParent(config map[string]string) error {
	if config["parent"] == "" {
		n.parentID = 0
		n.parentProject = ""
		n.parentUplink = ""
		n.bgpNextHopConfig = nil
		return nil
	}

	parentNet, err := n.loadParent(config["parent"])
	if err != nil {
		return err
	}

	n.parentID = parentNet.ID()
	n.parentProject = parentNet.Project()
	n.parentUplink = parentNet.Config()["network"]
	n.bgpNextHopConfig = parentNet.Config()

	return nil
}

// checkReparentAllowed returns an error if the network is still in use.
func (n *ovn) checkReparentAllowed() error {
	// Refuse to reparent a network used by a running instance with routes, as the instance's routes
	// would be orphaned on the old logical router.
	l3only := util.IsTrue(n.config["ipv4.l3only"]) || util.IsTrue(n.config["ipv6.l3only"])

	var instancesWithRoutes []string
	err := UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		// With l3only every running instance has its address routed by the logical router.
		if !l3only && len(n.instanceNICGetRoutes(nicConfig)) == 0 {
			return nil
		}

		// Only running instances have their routes programmed on the logical router.
		loadedInst, err := instance.LoadByProjectAndName(n.state, inst.Project, inst.Name)
		if err != nil {
			return err
		}

		if loadedInst.IsRunning() {
			instancesWithRoutes = append(instancesWithRoutes, fmt.Sprintf("%s/%s", inst.Project, inst.Name))
		}

		return nil
	})
	if err != nil {
		return err
	}

	if len(instancesWithRoutes) > 0 {
		return fmt.Errorf("Network is used by running instance(s) with logical router routes: %s", strings.Join(instancesWithRoutes, ", "))
	}

	var peerCount int
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		networkID := n.ID()

		peers, err := dbCluster.GetNetworkPeers(ctx, tx.Tx(), dbCluster.NetworkPeerFilter{NetworkID: &networkID})
		if err != nil {
			return fmt.Errorf("Failed loading network peers: %w", err)
		}

		peerCount = len(peers)

		return nil
	})
	if err != nil {
		return err
	}

	if peerCount > 0 {
		return fmt.Errorf("Network has %d peering(s)", peerCount)
	}

	return nil
}

// childNetworks returns the networks sharing our logical router as their parent.
func (n *ovn) childNetworks() ([]*ovn, error) {
	if n.parentID != 0 {
		return nil, nil
	}

	var projectChildren map[string]map[int64]api.Network

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		projectChildren, err = project.NetworkChildren(ctx, tx, n.project, n.name)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("Failed loading child networks: %w", err)
	}

	children := []*ovn{}
	for childProject, childNetworks := range projectChildren {
		for _, childNetwork := range childNetworks {
			childNet, err := LoadByName(n.state, childProject, childNetwork.Name)
			if err != nil {
				return nil, fmt.Errorf("Failed loading child network %q: %w", childNetwork.Name, err)
			}

			ovnChild, ok := childNet.(*ovn)
			if !ok {
				return nil, fmt.Errorf("Child network %q isn't an OVN network", childNetwork.Name)
			}

			children = append(children, ovnChild)
		}
	}

	return children, nil
}

// routerOwner returns the network owning our logical router, which is our parent if we have one.
func (n *ovn) routerOwner() (*ovn, error) {
	if n.parentID == 0 {
		return n, nil
	}

	return n.parentNetwork()
}

// relatedNetworks returns the networks sharing our logical router, starting with its owner.
func (n *ovn) relatedNetworks() ([]*ovn, error) {
	owner, err := n.routerOwner()
	if err != nil {
		return nil, err
	}

	children, err := owner.childNetworks()
	if err != nil {
		return nil, err
	}

	related := append([]*ovn{owner}, children...)

	// We aren't part of the created networks yet while our own creation is in progress.
	if !slices.ContainsFunc(related, func(member *ovn) bool { return member.ID() == n.ID() }) {
		related = append(related, n)
	}

	return related, nil
}

// getChassisGroup returns OVN chassis group name to use.
func (n *ovn) getChassisGroupName() networkOVN.OVNChassisGroup {
	return networkOVN.OVNChassisGroup(n.getRouterNetworkPrefix())
}

// getRouterName returns OVN logical router name to use.
func (n *ovn) getRouterName() networkOVN.OVNRouter {
	return networkOVN.OVNRouter(fmt.Sprintf("%s-lr", n.getRouterNetworkPrefix()))
}

// getRouterExtPortName returns OVN logical router external port name to use.
func (n *ovn) getRouterExtPortName() networkOVN.OVNRouterPort {
	return networkOVN.OVNRouterPort(fmt.Sprintf("%s-lrp-ext", n.getRouterName()))
}

// getRouterIntPortName returns OVN logical router internal port name to use.
func (n *ovn) getRouterIntPortName() networkOVN.OVNRouterPort {
	if n.parentID != 0 {
		return networkOVN.OVNRouterPort(fmt.Sprintf("%s-lrp-int-net%d", n.getRouterName(), n.id))
	}

	return networkOVN.OVNRouterPort(fmt.Sprintf("%s-lrp-int", n.getRouterName()))
}

// getRouterMAC returns OVN router MAC address to use for ports. Uses a stable seed to return stable random MAC.
func (n *ovn) getRouterMAC() (net.HardwareAddr, error) {
	return n.getRouterMACFromConfig(n.config["bridge.hwaddr"])
}

// getRouterExtMAC returns OVN router MAC address to use for the port on the uplink network.
func (n *ovn) getRouterExtMAC(p *api.Project) (net.HardwareAddr, error) {
	// Don't let restricted projects choose their MAC address on the shared uplink.
	if util.IsTrue(p.Config["restricted"]) {
		return n.getRouterMACFromConfig("")
	}

	return n.getRouterMAC()
}

// getRouterMACFromConfig parses the supplied router MAC address or generates a stable random one if empty.
func (n *ovn) getRouterMACFromConfig(hwAddr string) (net.HardwareAddr, error) {
	if hwAddr == "" {
		// Load server certificate. This is needs to be the same certificate for all nodes in a cluster.
		cert, err := internalUtil.LoadCert(n.state.OS.VarDir)
		if err != nil {
			return nil, err
		}

		// Generate the random seed, this uses the server certificate fingerprint (to ensure that multiple
		// standalone nodes on the same external network don't generate the same MAC for their networks).
		// It relies on the certificate being the same for all nodes in a cluster to allow the same MAC to
		// be generated on each bridge interface in the network.
		seed := fmt.Sprintf("%s.%d.%d", cert.Fingerprint(), 0, n.ID())
		r, err := localUtil.GetStableRandomGenerator(seed)
		if err != nil {
			return nil, fmt.Errorf("Failed generating stable random router MAC: %w", err)
		}

		hwAddr = n.randomHwaddr(r)
		n.logger.Debug("Stable MAC generated", logger.Ctx{"seed": seed, "hwAddr": hwAddr})
	}

	mac, err := net.ParseMAC(hwAddr)
	if err != nil {
		return nil, fmt.Errorf("Failed parsing router MAC address %q: %w", mac, err)
	}

	return mac, nil
}

// getRouterIntPortIPv4Net returns OVN logical router internal port IPv4 address and subnet.
func (n *ovn) getRouterIntPortIPv4Net() string {
	return n.config["ipv4.address"]
}

// parseRouterIntPortIPv4Net returns OVN logical router internal port IPv4 address and subnet parsed (if set).
func (n *ovn) parseRouterIntPortIPv4Net() (net.IP, *net.IPNet, error) {
	ipNet := n.getRouterIntPortIPv4Net()

	if validate.IsOneOf("none", "")(ipNet) != nil {
		routerIntPortIPv4, routerIntPortIPv4Net, err := net.ParseCIDR(ipNet)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed parsing router's internal port IPv4 Net: %w", err)
		}

		return routerIntPortIPv4, routerIntPortIPv4Net, nil
	}

	return nil, nil, nil
}

// getRouterIntPortIPv4Net returns OVN logical router internal port IPv6 address and subnet.
func (n *ovn) getRouterIntPortIPv6Net() string {
	return n.config["ipv6.address"]
}

// parseRouterIntPortIPv6Net returns OVN logical router internal port IPv6 address and subnet parsed (if set).
func (n *ovn) parseRouterIntPortIPv6Net() (net.IP, *net.IPNet, error) {
	ipNet := n.getRouterIntPortIPv6Net()

	if validate.IsOneOf("none", "")(ipNet) != nil {
		routerIntPortIPv4, routerIntPortIPv4Net, err := net.ParseCIDR(ipNet)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed parsing router's internal port IPv6 Net: %w", err)
		}

		return routerIntPortIPv4, routerIntPortIPv4Net, nil
	}

	return nil, nil, nil
}

// getDomainName returns OVN DHCP domain name, empty when none is advertised.
func (n *ovn) getDomainName() string {
	if n.config["dns.domain"] == "none" {
		return ""
	}

	if n.config["dns.domain"] != "" {
		return n.config["dns.domain"]
	}

	return "incus"
}

// getGateway returns OVN DHCP domain name.
func (n *ovn) getGatewayIpv4() (net.IP, error) {
	addr := n.config["ipv4.dhcp.gateway"]

	if addr == "none" {
		return nil, nil
	}

	if addr != "" {
		return net.ParseIP(addr), nil
	}

	routerIntPortIPv4, _, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil, err
	}

	return routerIntPortIPv4, nil
}

// getDNSSearchList returns OVN DHCP DNS search list, defaulting to the domain name when one is advertised.
func (n *ovn) getDNSSearchList() []string {
	if n.config["dns.search"] == "none" {
		return nil
	}

	if n.config["dns.search"] != "" {
		return util.SplitNTrimSpace(n.config["dns.search"], ",", -1, false)
	}

	domainName := n.getDomainName()
	if domainName == "" {
		return nil
	}

	return []string{domainName}
}

// getExtSwitchName returns OVN  logical external switch name.
func (n *ovn) getExtSwitchName() networkOVN.OVNSwitch {
	return networkOVN.OVNSwitch(fmt.Sprintf("%s-ls-ext", n.getRouterNetworkPrefix()))
}

// getExtSwitchRouterPortName returns OVN logical external switch router port name.
func (n *ovn) getExtSwitchRouterPortName() networkOVN.OVNSwitchPort {
	return networkOVN.OVNSwitchPort(fmt.Sprintf("%s-lsp-router", n.getExtSwitchName()))
}

// getExtSwitchProviderPortName returns OVN logical external switch provider port name.
func (n *ovn) getExtSwitchProviderPortName() networkOVN.OVNSwitchPort {
	return networkOVN.OVNSwitchPort(fmt.Sprintf("%s-lsp-provider", n.getExtSwitchName()))
}

// getIntSwitchName returns OVN logical internal switch name.
func (n *ovn) getIntSwitchName() networkOVN.OVNSwitch {
	return acl.OVNIntSwitchName(n.id)
}

// getIntSwitchRouterPortName returns OVN logical internal switch router port name.
func (n *ovn) getIntSwitchRouterPortName() networkOVN.OVNSwitchPort {
	return acl.OVNIntSwitchRouterPortName(n.id)
}

// getIntSwitchInstancePortPrefix returns OVN logical internal switch instance port name prefix.
func (n *ovn) getIntSwitchInstancePortPrefix() string {
	return fmt.Sprintf("%s-instance", n.getNetworkPrefix())
}

// getLoadBalancerName returns OVN load balancer name to use for a listen address.
func (n *ovn) getLoadBalancerName(listenAddress string) networkOVN.OVNLoadBalancer {
	return networkOVN.OVNLoadBalancer(fmt.Sprintf("%s-lb-%s", n.getNetworkPrefix(), listenAddress))
}

// getLogicalRouterPeerPortName returns OVN logical router port name to use for a peer connection.
func (n *ovn) getLogicalRouterPeerPortName(peerNetworkID int64) networkOVN.OVNRouterPort {
	return networkOVN.OVNRouterPort(fmt.Sprintf("%s-lrp-peer-net%d", n.getRouterName(), peerNetworkID))
}

// setupUplinkPort initializes the uplink connection. Returns the derived ovnUplinkVars settings used
// during the initial creation of the logical network.
func (n *ovn) setupUplinkPort(routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	if n.parentID != 0 || n.config["network"] == "none" {
		return nil, nil
	}

	// Uplink network must be in default project.
	uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
	if err != nil {
		return nil, fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
	}

	switch uplinkNet.Type() {
	case "bridge":
		return n.setupUplinkPortBridge(uplinkNet, routerMAC)
	case "physical":
		return n.setupUplinkPortPhysical(uplinkNet, routerMAC)
	}

	return nil, fmt.Errorf("Failed setting up uplink port, network type %q unsupported as OVN uplink", uplinkNet.Type())
}

// setupUplinkPortBridge allocates external IPs on the uplink bridge.
// Returns the derived ovnUplinkVars settings.
func (n *ovn) setupUplinkPortBridge(uplinkNet Network, routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	bridgeNet, ok := uplinkNet.(*bridge)
	if !ok {
		return nil, errors.New("Network is not bridge type")
	}

	err := bridgeNet.checkClusterWideMACSafe(bridgeNet.config)
	if err != nil {
		return nil, fmt.Errorf("Network %q is not suitable for use as OVN uplink: %w", bridgeNet.name, err)
	}

	v, err := n.allocateUplinkPortIPs(uplinkNet, routerMAC)
	if err != nil {
		return nil, fmt.Errorf("Failed allocating uplink port IPs on network %q: %w", uplinkNet.Name(), err)
	}

	return v, nil
}

// setupUplinkPortPhysical allocates external IPs on the uplink network.
// Returns the derived ovnUplinkVars settings.
func (n *ovn) setupUplinkPortPhysical(uplinkNet Network, routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	v, err := n.allocateUplinkPortIPs(uplinkNet, routerMAC)
	if err != nil {
		return nil, fmt.Errorf("Failed allocating uplink port IPs on network %q: %w", uplinkNet.Name(), err)
	}

	return v, nil
}

// uplinkDNSServers returns the DNS servers to advertise from the uplink network config.
func uplinkDNSServers(uplinkNetConf map[string]string) ([]net.IP, []net.IP, error) {
	var dnsIPv4, dnsIPv6 []net.IP

	if uplinkNetConf["dns.nameservers"] != "" {
		nsList := util.SplitNTrimSpace(uplinkNetConf["dns.nameservers"], ",", -1, false)
		for _, ns := range nsList {
			nsIP := net.ParseIP(ns)
			if nsIP == nil {
				return nil, nil, errors.New("Invalid uplink nameserver")
			}

			if nsIP.To4() == nil {
				dnsIPv6 = append(dnsIPv6, nsIP)
			} else {
				dnsIPv4 = append(dnsIPv4, nsIP)
			}
		}

		return dnsIPv4, dnsIPv6, nil
	}

	uplinkIPv4CIDR := uplinkNetConf["ipv4.address"]
	if uplinkIPv4CIDR == "" {
		uplinkIPv4CIDR = uplinkNetConf["ipv4.gateway"]
	}

	uplinkIPv4, _, err := net.ParseCIDR(uplinkIPv4CIDR)
	if err == nil {
		dnsIPv4 = []net.IP{uplinkIPv4}
	}

	uplinkIPv6CIDR := uplinkNetConf["ipv6.address"]
	if uplinkIPv6CIDR == "" {
		uplinkIPv6CIDR = uplinkNetConf["ipv6.gateway"]
	}

	uplinkIPv6, _, err := net.ParseCIDR(uplinkIPv6CIDR)
	if err == nil {
		dnsIPv6 = []net.IP{uplinkIPv6}
	}

	return dnsIPv4, dnsIPv6, nil
}

// allocateUplinkPortIPs attempts to find a free IP in the uplink network's OVN ranges and then stores it in
// ovnVolatileUplinkIPv4 and ovnVolatileUplinkIPv6 config keys on this network. Returns ovnUplinkVars settings.
func (n *ovn) allocateUplinkPortIPs(uplinkNet Network, routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	v := &ovnUplinkVars{}

	uplinkNetConf := uplinkNet.Config()

	// Uplink derived settings.
	v.extSwitchProviderName = uplinkNet.Name()

	// Detect uplink gateway setting.
	uplinkIPv4CIDR := uplinkNetConf["ipv4.address"]
	if uplinkIPv4CIDR == "" {
		uplinkIPv4CIDR = uplinkNetConf["ipv4.gateway"]
	}

	uplinkIPv6CIDR := uplinkNetConf["ipv6.address"]
	if uplinkIPv6CIDR == "" {
		uplinkIPv6CIDR = uplinkNetConf["ipv6.gateway"]
	}

	// Optional uplink values.
	uplinkIPv4, uplinkIPv4Net, err := net.ParseCIDR(uplinkIPv4CIDR)
	if err == nil {
		v.routerExtGwIPv4 = uplinkIPv4
	}

	uplinkIPv6, uplinkIPv6Net, err := net.ParseCIDR(uplinkIPv6CIDR)
	if err == nil {
		v.routerExtGwIPv6 = uplinkIPv6
	}

	v.dnsIPv4, v.dnsIPv6, err = uplinkDNSServers(uplinkNetConf)
	if err != nil {
		return nil, err
	}

	// Parse existing allocated IPs for this network on the uplink network (if not set yet, will be nil).
	routerExtPortIPv4 := net.ParseIP(n.config[ovnVolatileUplinkIPv4])
	routerExtPortIPv6 := net.ParseIP(n.config[ovnVolatileUplinkIPv6])

	// Check if uplink is viable at all.
	if uplinkIPv4Net == nil && uplinkIPv6Net == nil {
		return nil, errors.New("Uplink network doesn't have IPv4 or IPv6 configured")
	}

	// Decide whether we need to allocate new IP(s) and go to the expense of retrieving all allocated IPs.
	if (uplinkIPv4Net != nil && routerExtPortIPv4 == nil) || (uplinkIPv6Net != nil && routerExtPortIPv6 == nil) {
		// Forwards, load balancers and external routes may also use addresses from the uplink ranges.
		externalSubnetsInUse, err := n.getExternalSubnetInUse(uplinkNet.Name())
		if err != nil {
			return nil, err
		}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			allAllocatedIPv4, allAllocatedIPv6, err := n.uplinkAllAllocatedIPs(ctx, tx, uplinkNet.Name())
			if err != nil {
				return fmt.Errorf("Failed to get all allocated IPs for uplink: %w", err)
			}

			if uplinkIPv4Net != nil && routerExtPortIPv4 == nil {
				if uplinkNetConf["ipv4.ovn.ranges"] == "" {
					return errors.New(`Missing required "ipv4.ovn.ranges" config key on uplink network`)
				}

				dhcpSubnet := uplinkNet.DHCPv4Subnet()
				allowedNets := []*net.IPNet{}

				if dhcpSubnet != nil {
					allowedNets = append(allowedNets, dhcpSubnet)
				} else {
					allowedNets = append(allowedNets, uplinkIPv4Net)
				}

				ipRanges, err := parseIPRanges(uplinkNetConf["ipv4.ovn.ranges"], allowedNets...)
				if err != nil {
					return fmt.Errorf("Failed to parse uplink IPv4 OVN ranges: %w", err)
				}

				routerExtPortIPv4, err = n.uplinkAllocateIP(ipRanges, allAllocatedIPv4, externalSubnetsInUse)
				if err != nil {
					return fmt.Errorf("Failed to allocate uplink IPv4 address: %w", err)
				}

				n.config[ovnVolatileUplinkIPv4] = routerExtPortIPv4.String()
			}

			if uplinkIPv6Net != nil && routerExtPortIPv6 == nil {
				// If IPv6 OVN ranges are specified by the uplink, allocate from them.
				if uplinkNetConf["ipv6.ovn.ranges"] != "" {
					dhcpSubnet := uplinkNet.DHCPv6Subnet()
					allowedNets := []*net.IPNet{}

					if dhcpSubnet != nil {
						allowedNets = append(allowedNets, dhcpSubnet)
					} else {
						allowedNets = append(allowedNets, uplinkIPv6Net)
					}

					ipRanges, err := parseIPRanges(uplinkNetConf["ipv6.ovn.ranges"], allowedNets...)
					if err != nil {
						return fmt.Errorf("Failed to parse uplink IPv6 OVN ranges: %w", err)
					}

					routerExtPortIPv6, err = n.uplinkAllocateIP(ipRanges, allAllocatedIPv6, externalSubnetsInUse)
					if err != nil {
						return fmt.Errorf("Failed to allocate uplink IPv6 address: %w", err)
					}
				} else {
					// Otherwise use EUI64 derived from MAC address.
					routerExtPortIPv6, err = eui64.ParseMAC(uplinkIPv6Net.IP, routerMAC)
					if err != nil {
						return err
					}
				}

				n.config[ovnVolatileUplinkIPv6] = routerExtPortIPv6.String()
			}

			err = tx.UpdateNetwork(ctx, n.project, n.name, n.description, n.config)
			if err != nil {
				return fmt.Errorf("Failed saving allocated uplink network IPs: %w", err)
			}

			return nil
		})
		if err != nil {
			return nil, err
		}

		// Notify the DNS peers of the uplink zone change.
		DNSNotifyZones(n.state, uplinkNetConf)
	}

	// Configure variables needed to configure OVN router.
	if uplinkIPv4Net != nil && routerExtPortIPv4 != nil {
		routerExtPortIPv4Net := &net.IPNet{
			Mask: uplinkIPv4Net.Mask,
			IP:   routerExtPortIPv4,
		}

		v.routerExtPortIPv4Net = routerExtPortIPv4Net.String()
	}

	if uplinkIPv6Net != nil {
		routerExtPortIPv6Net := &net.IPNet{
			Mask: uplinkIPv6Net.Mask,
			IP:   routerExtPortIPv6,
		}

		v.routerExtPortIPv6Net = routerExtPortIPv6Net.String()
	}

	return v, nil
}

// uplinkAllAllocatedIPs gets a list of all IPv4 and IPv6 addresses allocated to OVN networks connected to uplink.
func (n *ovn) uplinkAllAllocatedIPs(ctx context.Context, tx *db.ClusterTx, uplinkNetName string) ([]net.IP, []net.IP, error) {
	// Get all managed networks across all projects.
	projectNetworks, err := tx.GetCreatedNetworks(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to load all networks: %w", err)
	}

	v4IPs := make([]net.IP, 0)
	v6IPs := make([]net.IP, 0)

	for _, networks := range projectNetworks {
		for _, netInfo := range networks {
			if netInfo.Type != "ovn" || netInfo.Config["network"] != uplinkNetName {
				continue
			}

			for _, k := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
				if netInfo.Config[k] != "" {
					ipAddress := net.ParseIP(netInfo.Config[k])
					if ipAddress != nil {
						if ipAddress.To4() != nil {
							v4IPs = append(v4IPs, ipAddress)
						} else {
							v6IPs = append(v6IPs, ipAddress)
						}
					}
				}
			}
		}
	}

	return v4IPs, v6IPs, nil
}

// uplinkAllocateIP allocates a free IP from one of the IP ranges.
func (n *ovn) uplinkAllocateIP(ipRanges []*iprange.Range, allAllocated []net.IP, externalSubnetsInUse []externalSubnetUsage) (net.IP, error) {
	for _, ipRange := range ipRanges {
		inc := big.NewInt(1)

		// Convert IPs in range to native representations to allow incrementing and comparison.
		startIP := ipRange.Start.To4()
		if startIP == nil {
			startIP = ipRange.Start.To16()
		}

		endIP := ipRange.End.To4()
		if endIP == nil {
			endIP = ipRange.End.To16()
		}

		startBig := big.NewInt(0)
		startBig.SetBytes(startIP)
		endBig := big.NewInt(0)
		endBig.SetBytes(endIP)

		// Iterate through IPs in range, return the first unallocated one found.
		for startBig.Cmp(endBig) <= 0 {
			ipAddress := net.IP(startBig.Bytes())

			// Check IP is not already allocated.
			freeIP := true
			if slices.ContainsFunc(allAllocated, ipAddress.Equal) {
				freeIP = false
			}

			if !freeIP {
				startBig.Add(startBig, inc)
				continue
			}

			// Skip past any external subnet in use that contains the IP.
			subnetIndex := slices.IndexFunc(externalSubnetsInUse, func(usage externalSubnetUsage) bool {
				return SubnetContainsIP(&usage.subnet, ipAddress)
			})

			if subnetIndex >= 0 {
				startBig.SetBytes(dhcpalloc.GetIP(&externalSubnetsInUse[subnetIndex].subnet, -1))
				startBig.Add(startBig, inc)
				continue
			}

			return ipAddress, nil
		}
	}

	return nil, errors.New("No free IPs available")
}

// startUplinkPort performs any network start up logic needed to connect the uplink connection to OVN.
func (n *ovn) startUplinkPort() error {
	if n.parentID != 0 || n.config["network"] == "none" {
		return nil
	}

	// Uplink network must be in default project.
	uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
	if err != nil {
		return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
	}

	// Skip if uplink is physical network with parent set to "none".
	if uplinkNet.Type() == "physical" && uplinkNet.Config()["parent"] == "none" {
		return nil
	}

	// Lock uplink network so that if multiple OVN networks are trying to connect to the same uplink we don't
	// race each other setting up the connection.
	unlock, err := locking.Lock(context.TODO(), n.uplinkOperationLockName(uplinkNet))
	if err != nil {
		return err
	}

	defer unlock()

	switch uplinkNet.Type() {
	case "bridge":
		return n.startUplinkPortBridge(uplinkNet)
	case "physical":
		return n.startUplinkPortPhysical(uplinkNet)
	}

	return fmt.Errorf("Failed starting uplink port, network type %q unsupported as OVN uplink", uplinkNet.Type())
}

// uplinkOperationLockName returns the lock name to use for operations on the uplink network.
func (n *ovn) uplinkOperationLockName(uplinkNet Network) string {
	return fmt.Sprintf("network.ovn.%s", uplinkNet.Name())
}

// uplinkPortBridgeVars returns the uplink port bridge variables needed for port start/stop.
func (n *ovn) uplinkPortBridgeVars(uplinkNet Network) *ovnUplinkPortBridgeVars {
	ovsBridge := fmt.Sprintf("incusovn%d", uplinkNet.ID())

	return &ovnUplinkPortBridgeVars{
		ovsBridge: ovsBridge,
		uplinkEnd: fmt.Sprintf("%sa", ovsBridge),
		ovsEnd:    fmt.Sprintf("%sb", ovsBridge),
	}
}

// startUplinkPortBridge creates veth pair (if doesn't exist), creates OVS bridge (if doesn't exist) and
// connects veth pair to uplink bridge and OVS bridge.
func (n *ovn) startUplinkPortBridge(uplinkNet Network) error {
	if uplinkNet.Config()["bridge.driver"] != "openvswitch" {
		return n.startUplinkPortBridgeNative(uplinkNet, uplinkNet.Name(), "")
	}

	return n.startUplinkPortBridgeOVS(uplinkNet, uplinkNet.Name())
}

// startUplinkPortBridgeNative connects an OVN logical router to an uplink native bridge.
// If vlanID is set, the bridge end of the veth pair is configured as an access port for that VLAN so
// the connection only carries traffic for the requested VLAN without having to alter the bridge itself.
func (n *ovn) startUplinkPortBridgeNative(uplinkNet Network, bridgeDevice string, vlanID string) error {
	// Do this after gaining lock so that on failure we revert before release locking.
	reverter := revert.New()
	defer reverter.Fail()

	// If uplink is a native bridge, then use a separate OVS bridge with veth pair connection to native bridge.
	vars := n.uplinkPortBridgeVars(uplinkNet)

	// Ensure that the veth interfaces inherit the uplink bridge's MTU (which the OVS bridge also inherits).
	uplinkNetConfig := uplinkNet.Config()

	// Uplink may have type "bridge" or "physical"
	uplinkNetMTU := uplinkNetConfig["bridge.mtu"]
	if uplinkNetMTU == "" {
		uplinkNetMTU = uplinkNetConfig["mtu"]
	}

	var mtu uint32
	if uplinkNetMTU != "" {
		parsedMTU, err := strconv.ParseUint(uplinkNetMTU, 10, 32)
		if err != nil {
			return fmt.Errorf("Invalid uplink MTU %q: %w", uplinkNetMTU, err)
		}

		mtu = uint32(parsedMTU)
	} else {
		// Sample the bridge's current MTU before the veth pair can lower it.
		var err error
		mtu, err = GetDevMTU(bridgeDevice)
		if err != nil {
			return fmt.Errorf("Failed getting MTU of uplink bridge %q: %w", bridgeDevice, err)
		}
	}

	// Create veth pair if needed.
	if !InterfaceExists(vars.uplinkEnd) && !InterfaceExists(vars.ovsEnd) {
		veth := &ip.Veth{
			Link: ip.Link{
				Name: vars.uplinkEnd,
			},
			Peer: ip.Link{
				Name: vars.ovsEnd,
			},
		}

		err := veth.Add()
		if err != nil {
			return fmt.Errorf("Failed to create the uplink veth interfaces %q and %q: %w", vars.uplinkEnd, vars.ovsEnd, err)
		}

		reverter.Add(func() { _ = veth.Delete() })
	}

	uplinkEndLink := &ip.Link{Name: vars.uplinkEnd}
	err := uplinkEndLink.SetMTU(mtu)
	if err != nil {
		return fmt.Errorf("Failed setting MTU %d on %q: %w", mtu, uplinkEndLink.Name, err)
	}

	ovsEndLink := &ip.Link{Name: vars.ovsEnd}
	err = ovsEndLink.SetMTU(mtu)
	if err != nil {
		return fmt.Errorf("Failed setting MTU %d on %q: %w", mtu, ovsEndLink.Name, err)
	}

	// Ensure correct sysctls are set on uplink veth interfaces to avoid getting IPv6 link-local addresses.
	if util.PathExists("/proc/sys/net/ipv6") {
		err := localUtil.SysctlSet(
			fmt.Sprintf("net/ipv6/conf/%s/disable_ipv6", vars.uplinkEnd), "1",
			fmt.Sprintf("net/ipv6/conf/%s/disable_ipv6", vars.ovsEnd), "1",
			fmt.Sprintf("net/ipv6/conf/%s/forwarding", vars.uplinkEnd), "0",
			fmt.Sprintf("net/ipv6/conf/%s/forwarding", vars.ovsEnd), "0",
		)
		if err != nil {
			return fmt.Errorf("Failed to configure uplink veth interfaces %q and %q: %w", vars.uplinkEnd, vars.ovsEnd, err)
		}
	}

	// Connect uplink end of veth pair to uplink bridge and bring up.
	link := &ip.Link{Name: vars.uplinkEnd}
	err = link.SetMaster(bridgeDevice)
	if err != nil {
		return fmt.Errorf("Failed to connect uplink veth interface %q to uplink bridge %q: %w", vars.uplinkEnd, bridgeDevice, err)
	}

	link = &ip.Link{Name: vars.uplinkEnd}
	err = link.SetUp()
	if err != nil {
		return fmt.Errorf("Failed to bring up uplink veth interface %q: %w", vars.uplinkEnd, err)
	}

	// Apply VLAN filtering config if a VLAN ID is specified.
	if vlanID != "" {
		uplinkEndLink := &ip.Link{Name: vars.uplinkEnd}

		// Remove the bridge's default PVID that gets added automatically when the port joins the bridge.
		defaultPVID, err := BridgeVLANDefaultPVID(bridgeDevice)
		if err == nil && defaultPVID != "" && defaultPVID != "0" && defaultPVID != vlanID {
			err = uplinkEndLink.BridgeVLANDelete(defaultPVID, false)
			if err != nil {
				return fmt.Errorf("Failed to remove default VLAN %q from uplink veth interface %q: %w", defaultPVID, vars.uplinkEnd, err)
			}
		}

		// Add the requested VLAN as the port's PVID and egress it untagged.
		err = uplinkEndLink.BridgeVLANAdd(vlanID, true, true, false)
		if err != nil {
			return fmt.Errorf("Failed to add VLAN %q to uplink veth interface %q: %w", vlanID, vars.uplinkEnd, err)
		}
	}

	// Ensure uplink OVS end veth interface is up.
	link = &ip.Link{Name: vars.ovsEnd}
	err = link.SetUp()
	if err != nil {
		return fmt.Errorf("Failed to bring up uplink veth interface %q: %w", vars.ovsEnd, err)
	}

	// Create uplink OVS bridge if needed.
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	err = vswitch.CreateBridge(context.TODO(), vars.ovsBridge, true, nil, 0)
	if err != nil {
		return fmt.Errorf("Failed to create uplink OVS bridge %q: %w", vars.ovsBridge, err)
	}

	// Connect OVS end veth interface to OVS bridge.
	err = vswitch.CreateBridgePort(context.TODO(), vars.ovsBridge, vars.ovsEnd, true)
	if err != nil {
		return fmt.Errorf("Failed to connect uplink veth interface %q to uplink OVS bridge %q: %w", vars.ovsEnd, vars.ovsBridge, err)
	}

	// Associate OVS bridge to logical OVN provider.
	err = vswitch.AddOVNBridgeMapping(context.TODO(), vars.ovsBridge, uplinkNet.Name())
	if err != nil {
		return fmt.Errorf("Failed to associate uplink OVS bridge %q to OVN provider %q: %w", vars.ovsBridge, uplinkNet.Name(), err)
	}

	// Attempt to learn uplink MAC.
	n.pingOVNRouter()

	reverter.Success()

	return nil
}

// startUplinkPortBridgeOVS connects an OVN logical router to an uplink OVS bridge.
func (n *ovn) startUplinkPortBridgeOVS(uplinkNet Network, bridgeDevice string) error {
	// Do this after gaining lock so that on failure we revert before release locking.
	reverter := revert.New()
	defer reverter.Fail()

	// If uplink is an openvswitch bridge, have OVN logical provider connect directly to it.
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	err = vswitch.AddOVNBridgeMapping(context.TODO(), bridgeDevice, uplinkNet.Name())
	if err != nil {
		return fmt.Errorf("Failed to associate uplink OVS bridge %q to OVN provider %q: %w", bridgeDevice, uplinkNet.Name(), err)
	}

	// Attempt to learn uplink MAC.
	n.pingOVNRouter()

	reverter.Success()

	return nil
}

// pingOVNRouter pings the OVN router's external IP addresses to attempt to trigger MAC learning on uplink.
// This is to work around a bug in some versions of OVN.
func (n *ovn) pingOVNRouter() {
	var ips []net.IP

	for _, key := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
		ipAddress := net.ParseIP(n.config[key])
		if ipAddress != nil {
			ips = append(ips, ipAddress)
		}
	}

	for i := range ips {
		ipAddress := ips[i] // Local var

		// Now that the OVN router is connected to the uplink bridge, attempt to ping the OVN
		// router's external IPv6 from the host running the uplink bridge in an attempt to trigger the
		// OVN router to learn the uplink gateway's MAC address. This is to work around a bug in
		// older versions of OVN that meant that the OVN router would not attempt to learn the external
		// uplink IPv6 gateway MAC address when using SNAT, meaning that external IPv6 connectivity
		// wouldn't work until the next router advertisement was sent (which could be several minutes).
		// By pinging the OVN router's external IP this will trigger an NDP request from the uplink bridge
		// which will cause the OVN router to learn its MAC address.
		go func() {
			var err error

			// Try several attempts as it can take a few seconds for the network to come up.
			for range 5 {
				err = pingIP(context.TODO(), ipAddress)
				if err == nil {
					n.logger.Debug("OVN router external IP address reachable", logger.Ctx{"ip": ipAddress.String()})
					return
				}

				time.Sleep(time.Second)
			}

			// We would expect this on a chassis node that isn't the active router gateway, it doesn't
			// always indicate a problem.
			n.logger.Debug("OVN router external IP address unreachable", logger.Ctx{"ip": ipAddress.String(), "err": err})
		}()
	}
}

// startUplinkPortPhysical creates OVS bridge (if doesn't exist) and connects uplink interface to the OVS bridge.
func (n *ovn) startUplinkPortPhysical(uplinkNet Network) error {
	// Do this after gaining lock so that on failure we revert before release locking.
	reverter := revert.New()
	defer reverter.Fail()

	uplinkConfig := uplinkNet.Config()

	// Handle bridges with VLAN filtering.
	if uplinkConfig["vlan"] != "" && IsNativeBridge(uplinkConfig["parent"]) {
		status, err := BridgeVLANFilteringStatus(uplinkConfig["parent"])
		if err == nil && status == "1" {
			return n.startUplinkPortBridgeNative(uplinkNet, uplinkConfig["parent"], uplinkConfig["vlan"])
		}
	}

	uplinkHostName := GetHostDevice(uplinkConfig["parent"], uplinkConfig["vlan"])

	if !InterfaceExists(uplinkHostName) {
		return fmt.Errorf("Uplink network %q is not started (interface %q is missing)", uplinkNet.Name(), uplinkHostName)
	}

	// Detect if uplink interface is a native bridge.
	if IsNativeBridge(uplinkHostName) {
		return n.startUplinkPortBridgeNative(uplinkNet, uplinkHostName, "")
	}

	// Detect if uplink interface is a OVS bridge.
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	_, err = vswitch.GetBridge(context.TODO(), uplinkHostName)
	if err != nil && !errors.Is(err, ovs.ErrNotFound) {
		return err
	} else if err == nil {
		return n.startUplinkPortBridgeOVS(uplinkNet, uplinkHostName)
	}

	// If uplink is a normal physical interface, then use a separate OVS bridge and connect uplink to it.
	vars := n.uplinkPortBridgeVars(uplinkNet)

	// Check no global unicast IPs defined on uplink, as that may indicate it is in use by another application.
	addresses, _, err := InterfaceStatus(uplinkHostName)
	if err != nil {
		return fmt.Errorf("Failed getting interface status for %q: %w", uplinkHostName, err)
	}

	if len(addresses) > 0 {
		return fmt.Errorf("Cannot start network as uplink network interface %q has one or more IP addresses configured on it", uplinkHostName)
	}

	// Ensure correct sysctls are set on uplink interface to avoid getting IPv6 link-local addresses.
	err = localUtil.SysctlSet(
		fmt.Sprintf("net/ipv6/conf/%s/disable_ipv6", uplinkHostName), "1",
		fmt.Sprintf("net/ipv6/conf/%s/forwarding", uplinkHostName), "0",
	)
	if err != nil {
		return fmt.Errorf("Failed to configure uplink interface %q: %w", uplinkHostName, err)
	}

	// Create uplink OVS bridge if needed.
	err = vswitch.CreateBridge(context.TODO(), vars.ovsBridge, true, nil, 0)
	if err != nil {
		return fmt.Errorf("Failed to create uplink OVS bridge %q: %w", vars.ovsBridge, err)
	}

	// Connect OVS end veth interface to OVS bridge.
	err = vswitch.CreateBridgePort(context.TODO(), vars.ovsBridge, uplinkHostName, true)
	if err != nil {
		return fmt.Errorf("Failed to connect uplink interface %q to uplink OVS bridge %q: %w", uplinkHostName, vars.ovsBridge, err)
	}

	// Associate OVS bridge to logical OVN provider.
	err = vswitch.AddOVNBridgeMapping(context.TODO(), vars.ovsBridge, uplinkNet.Name())
	if err != nil {
		return fmt.Errorf("Failed to associate uplink OVS bridge %q to OVN provider %q: %w", vars.ovsBridge, uplinkNet.Name(), err)
	}

	// Bring uplink interface up.
	link := &ip.Link{Name: uplinkHostName}
	err = link.SetUp()
	if err != nil {
		return fmt.Errorf("Failed to bring up uplink interface %q: %w", uplinkHostName, err)
	}

	// Attempt to learn uplink MAC.
	n.pingOVNRouter()

	reverter.Success()

	return nil
}

// checkUplinkUse checks if uplink network is used by another OVN network.
func (n *ovn) checkUplinkUse() (bool, error) {
	if n.parentID != 0 || n.config["network"] == "none" {
		return false, nil
	}

	// Get all managed networks across all projects.
	var err error
	var projectNetworks map[string]map[int64]api.Network

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("Failed to load all networks: %w", err)
	}

	for projectName, networks := range projectNetworks {
		for _, network := range networks {
			if (projectName == n.project && network.Name == n.name) || network.Type != "ovn" {
				continue // Ignore our own DB record or non OVN networks.
			}

			// Check if another network is using our uplink.
			if network.Config["network"] == n.config["network"] {
				return true, nil
			}
		}
	}

	return false, nil
}

// deleteUplinkPort deletes the uplink connection.
func (n *ovn) deleteUplinkPort() error {
	if n.parentID != 0 || n.config["network"] == "none" {
		return nil
	}

	// Uplink network must be in default project.
	if n.config["network"] != "" {
		uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
		if err != nil {
			return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
		}

		// Lock uplink network so we don't race each other networks using the OVS uplink bridge.
		unlock, err := locking.Lock(context.TODO(), n.uplinkOperationLockName(uplinkNet))
		if err != nil {
			return err
		}

		defer unlock()

		switch uplinkNet.Type() {
		case "bridge":
			return n.deleteUplinkPortBridge(uplinkNet)
		case "physical":
			return n.deleteUplinkPortPhysical(uplinkNet)
		}

		return fmt.Errorf("Failed deleting uplink port, network type %q unsupported as OVN uplink", uplinkNet.Type())
	}

	return nil
}

// deleteUplinkPortBridge disconnects the uplink port from the bridge and performs any cleanup.
func (n *ovn) deleteUplinkPortBridge(uplinkNet Network) error {
	if uplinkNet.Config()["bridge.driver"] != "openvswitch" {
		return n.deleteUplinkPortBridgeNative(uplinkNet)
	}

	return n.deleteUplinkPortBridgeOVS(uplinkNet, uplinkNet.Name())
}

// deleteUplinkPortBridge deletes uplink OVS bridge, OVN bridge mappings and veth interfaces if not in use.
func (n *ovn) deleteUplinkPortBridgeNative(uplinkNet Network) error {
	// Check OVS uplink bridge exists, if it does, check whether the uplink network is in use.
	removeVeths := false
	vars := n.uplinkPortBridgeVars(uplinkNet)
	if InterfaceExists(vars.ovsBridge) {
		uplinkUsed, err := n.checkUplinkUse()
		if err != nil {
			return err
		}

		// Remove OVS bridge if the uplink network isn't used by any other OVN networks.
		if !uplinkUsed {
			removeVeths = true

			vswitch, err := n.state.OVS()
			if err != nil {
				return fmt.Errorf("Failed to connect to OVS: %w", err)
			}

			err = vswitch.RemoveOVNBridgeMapping(context.TODO(), vars.ovsBridge, uplinkNet.Name())
			if err != nil {
				return err
			}

			err = vswitch.DeleteBridge(context.TODO(), vars.ovsBridge)
			if err != nil {
				return err
			}
		}
	} else {
		removeVeths = true // Remove the veths if OVS bridge already gone.
	}

	// Remove the veth interfaces if they exist.
	if removeVeths {
		if InterfaceExists(vars.uplinkEnd) {
			link := &ip.Link{Name: vars.uplinkEnd}
			err := link.Delete()
			if err != nil {
				return fmt.Errorf("Failed to delete the uplink veth interface %q: %w", vars.uplinkEnd, err)
			}
		}

		if InterfaceExists(vars.ovsEnd) {
			link := &ip.Link{Name: vars.ovsEnd}
			err := link.Delete()
			if err != nil {
				return fmt.Errorf("Failed to delete the uplink veth interface %q: %w", vars.ovsEnd, err)
			}
		}
	}

	return nil
}

// deleteUplinkPortBridge deletes OVN bridge mappings if not in use.
func (n *ovn) deleteUplinkPortBridgeOVS(uplinkNet Network, ovsBridge string) error {
	uplinkUsed, err := n.checkUplinkUse()
	if err != nil {
		return err
	}

	// Remove uplink OVS bridge mapping if not in use by other OVN networks.
	if !uplinkUsed {
		vswitch, err := n.state.OVS()
		if err != nil {
			return fmt.Errorf("Failed to connect to OVS: %w", err)
		}

		err = vswitch.RemoveOVNBridgeMapping(context.TODO(), ovsBridge, uplinkNet.Name())
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteUplinkPortPhysical deletes uplink OVS bridge and OVN bridge mappings if not in use.
func (n *ovn) deleteUplinkPortPhysical(uplinkNet Network) error {
	uplinkConfig := uplinkNet.Config()

	// Handle bridges with VLAN filtering.
	if uplinkConfig["vlan"] != "" && IsNativeBridge(uplinkConfig["parent"]) {
		status, err := BridgeVLANFilteringStatus(uplinkConfig["parent"])
		if err == nil && status == "1" {
			return n.deleteUplinkPortBridgeNative(uplinkNet)
		}
	}

	uplinkHostName := GetHostDevice(uplinkConfig["parent"], uplinkConfig["vlan"])

	// Detect if uplink interface is a native bridge.
	if IsNativeBridge(uplinkHostName) {
		return n.deleteUplinkPortBridgeNative(uplinkNet)
	}

	// Detect if uplink interface is a OVS bridge.
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	_, err = vswitch.GetBridge(context.TODO(), uplinkHostName)
	if err != nil && !errors.Is(err, ovs.ErrNotFound) {
		return err
	} else if err == nil {
		return n.deleteUplinkPortBridgeOVS(uplinkNet, uplinkHostName)
	}

	// Otherwise if uplink is normal physical interface, attempt cleanup of OVS bridge.

	// Check OVS uplink bridge exists, if it does, check whether the uplink network is in use.
	releaseIF := false
	vars := n.uplinkPortBridgeVars(uplinkNet)
	if InterfaceExists(vars.ovsBridge) {
		uplinkUsed, err := n.checkUplinkUse()
		if err != nil {
			return err
		}

		// Remove OVS bridge if the uplink network isn't used by any other OVN networks.
		if !uplinkUsed {
			releaseIF = true

			err = vswitch.RemoveOVNBridgeMapping(context.TODO(), vars.ovsBridge, uplinkNet.Name())
			if err != nil {
				return err
			}

			err = vswitch.DeleteBridge(context.TODO(), vars.ovsBridge)
			if err != nil {
				return err
			}
		}
	} else {
		releaseIF = true // Bring uplink interface down if not needed.
	}

	// Bring down uplink interface if not used and exists.
	if releaseIF && InterfaceExists(uplinkHostName) {
		link := &ip.Link{Name: uplinkHostName}
		err := link.SetDown()
		if err != nil {
			return fmt.Errorf("Failed to bring down uplink interface %q: %w", uplinkHostName, err)
		}
	}

	return nil
}

// FillConfig fills requested config with any default values.
func (n *ovn) FillConfig(config map[string]string) error {
	if config["ipv4.address"] == "" {
		config["ipv4.address"] = "auto"
	}

	if config["ipv6.address"] == "" {
		content, err := os.ReadFile("/proc/sys/net/ipv6/conf/default/disable_ipv6")
		if err == nil && string(content) == "0\n" {
			config["ipv6.address"] = "auto"
		}
	}

	// Now replace any "auto" keys with generated values.
	err := n.populateAutoConfig(config)
	if err != nil {
		return fmt.Errorf("Failed generating auto config: %w", err)
	}

	return nil
}

// populateAutoConfig replaces "auto" in config with generated values.
func (n *ovn) populateAutoConfig(config map[string]string) error {
	changedConfig := false

	var relatedSubnets []*net.IPNet

	if n.state != nil && config["parent"] != "" && (config["ipv4.address"] == "auto" || config["ipv6.address"] == "auto") {
		var err error

		relatedSubnets, err = n.relatedNetworkSubnets(config["parent"])
		if err != nil {
			return err
		}
	}

	if config["ipv4.address"] == "auto" {
		subnet, err := generateUnusedSubnet(randomSubnetV4, relatedSubnets)
		if err != nil {
			return err
		}

		config["ipv4.address"] = subnet

		if config["ipv4.nat"] == "" {
			config["ipv4.nat"] = "true"
		}

		changedConfig = true
	}

	if config["ipv6.address"] == "auto" {
		subnet, err := generateUnusedSubnet(randomSubnetV6, relatedSubnets)
		if err != nil {
			return err
		}

		config["ipv6.address"] = subnet

		if config["ipv6.nat"] == "" {
			config["ipv6.nat"] = "true"
		}

		changedConfig = true
	}

	// Re-validate config if changed.
	if changedConfig && n.state != nil {
		return n.Validate(config, request.ClientTypeNormal)
	}

	return nil
}

// Create sets up network in OVN Northbound database.
func (n *ovn) Create(clientType request.ClientType) error {
	n.logger.Debug("Create", logger.Ctx{"clientType": clientType, "config": n.config})

	// We only need to setup the OVN Northbound database once, not on every clustered node.
	if clientType == request.ClientTypeNormal {
		err := n.setup(false)
		if err != nil {
			return err
		}

		// Our subnets are routed by the peers of our parent.
		if n.parentID != 0 {
			err = n.peerRebuild()
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// allowedUplinkNetworks returns a list of allowed networks to use as uplinks based on project restrictions.
func (n *ovn) allowedUplinkNetworks(p *api.Project) ([]string, error) {
	var uplinkNetworkNames []string

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Uplink networks are always from the default project.
		networks, err := tx.GetCreatedNetworksByProject(ctx, api.ProjectDefaultName)
		if err != nil {
			return fmt.Errorf("Failed getting uplink networks: %w", err)
		}

		// Add any compatible networks to the uplink network list.
		for _, network := range networks {
			if network.Type == "bridge" || network.Type == "physical" {
				uplinkNetworkNames = append(uplinkNetworkNames, network.Name)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// If project is not restricted, return full network list.
	if util.IsFalseOrEmpty(p.Config["restricted"]) {
		return uplinkNetworkNames, nil
	}

	allowedUplinkNetworkNames := []string{}

	// There are no allowed networks if restricted.networks.uplinks is not set.
	if p.Config["restricted.networks.uplinks"] == "" {
		return allowedUplinkNetworkNames, nil
	}

	// Parse the allowed uplinks and return any that are present in the actual defined networks.
	allowedRestrictedUplinks := util.SplitNTrimSpace(p.Config["restricted.networks.uplinks"], ",", -1, false)

	for _, allowedRestrictedUplink := range allowedRestrictedUplinks {
		if slices.Contains(uplinkNetworkNames, allowedRestrictedUplink) {
			allowedUplinkNetworkNames = append(allowedUplinkNetworkNames, allowedRestrictedUplink)
		}
	}

	return allowedUplinkNetworkNames, nil
}

// validateUplinkNetwork checks if uplink network is allowed, and if empty string is supplied then tries to select
// an uplink network from the allowedUplinkNetworks() list if there is only one allowed network.
// Returns chosen uplink network name to use.
func (n *ovn) validateUplinkNetwork(p *api.Project, uplinkNetworkName string) (string, error) {
	allowedUplinkNetworks, err := n.allowedUplinkNetworks(p)
	if err != nil {
		return "", err
	}

	if uplinkNetworkName != "" {
		if !slices.Contains(allowedUplinkNetworks, uplinkNetworkName) {
			return "", fmt.Errorf(`Option "network" value %q is not one of the allowed uplink networks in project`, uplinkNetworkName)
		}

		return uplinkNetworkName, nil
	}

	allowedNetworkCount := len(allowedUplinkNetworks)
	switch allowedNetworkCount {
	case 0:
		return "", errors.New(`No allowed uplink networks in project`)
	case 1:
		// If there is only one allowed uplink network then use it if not specified by user.
		return allowedUplinkNetworks[0], nil
	}

	return "", errors.New(`Option "network" is required`)
}

// ovnHasAddress returns whether the network config has an IPv4 or IPv6 address.
func ovnHasAddress(config map[string]string) bool {
	return !util.IsNoneOrEmpty(config["ipv4.address"]) || !util.IsNoneOrEmpty(config["ipv6.address"])
}

// validateParentNetwork checks that the supplied parent network can be shared by a child.
func (n *ovn) validateParentNetwork(config map[string]string) error {
	if config["parent"] == n.name {
		return errors.New("Network can't be its own parent")
	}

	children, err := n.childNetworks()
	if err != nil {
		return err
	}

	if len(children) > 0 {
		return fmt.Errorf("Network is the parent of %d other network(s)", len(children))
	}

	for _, key := range []string{"network", "bridge.hwaddr", "bridge.external_interfaces", "bridge.multicast_relay"} {
		if config[key] != "" {
			return fmt.Errorf("Option %q can't be used on a network with a parent", key)
		}
	}

	if len(n.getTunnels(config)) > 0 {
		return errors.New(`Option "tunnel" can't be used on a network with a parent`)
	}

	parentNet, err := n.loadParent(config["parent"])
	if err != nil {
		return err
	}

	parentConfig := parentNet.Config()

	if parentConfig["parent"] != "" {
		return fmt.Errorf("Parent network %q is itself a child network", config["parent"])
	}

	// A network without addresses has no logical router to share, existing children are left alone.
	node, found := n.nodes[n.state.DB.Cluster.GetNodeID()]
	isNew := config["parent"] != n.config["parent"] || (found && db.NetworkStateToAPIStatus(node.State) != api.NetworkStatusCreated)
	if isNew && !ovnHasAddress(parentConfig) {
		return fmt.Errorf("Parent network %q has no IP addresses", config["parent"])
	}

	// Without an uplink the parent's router has no external address to translate to.
	if parentConfig["network"] == "none" {
		for _, key := range []string{"ipv4.nat", "ipv6.nat"} {
			if util.IsTrue(config[key]) {
				return fmt.Errorf("Option %q requires the parent network to have an uplink", key)
			}
		}
	}

	// Our subnets have to be routable alongside those of the other networks on the same router.
	relatedSubnets, err := n.relatedNetworkSubnets(config["parent"])
	if err != nil {
		return err
	}

	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		if validate.IsOneOf("none", "auto", "")(config[key]) == nil {
			continue
		}

		_, subnet, err := net.ParseCIDR(config[key])
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", key, err)
		}

		if subnetOverlapsAny(subnet, relatedSubnets) {
			return fmt.Errorf("Option %q overlaps with another network on the same logical router", key)
		}
	}

	return nil
}

// ovnRelatedNetwork identifies a network sharing a logical router.
type ovnRelatedNetwork struct {
	project string
	name    string
}

// relatedNetworkRecords returns the networks sharing the logical router of the named parent, or ours without one.
// Our own network is left out.
func (n *ovn) relatedNetworkRecords(parentName string) ([]ovnRelatedNetwork, []api.Network, error) {
	ownerProject := n.project
	ownerName := n.name
	if parentName != "" {
		var err error

		ownerName = parentName
		ownerProject, err = n.parentProjectName(parentName)
		if err != nil {
			return nil, nil, err
		}
	}

	var related []ovnRelatedNetwork
	var records []api.Network

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		if parentName != "" {
			_, owner, _, err := tx.GetNetworkInAnyState(ctx, ownerProject, ownerName)
			if err != nil {
				return err
			}

			related = append(related, ovnRelatedNetwork{project: ownerProject, name: ownerName})
			records = append(records, *owner)
		}

		projectChildren, err := project.NetworkChildren(ctx, tx, ownerProject, ownerName)
		if err != nil {
			return err
		}

		for childProject, childNetworks := range projectChildren {
			for _, childNetwork := range childNetworks {
				if childProject == n.project && childNetwork.Name == n.name {
					continue
				}

				related = append(related, ovnRelatedNetwork{project: childProject, name: childNetwork.Name})
				records = append(records, childNetwork)
			}
		}

		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("Failed loading the networks sharing the logical router: %w", err)
	}

	return related, records, nil
}

// relatedNetworkNames returns the networks sharing the logical router described by the config, including our own.
func (n *ovn) relatedNetworkNames(config map[string]string) ([]ovnRelatedNetwork, error) {
	related, _, err := n.relatedNetworkRecords(config["parent"])
	if err != nil {
		return nil, err
	}

	return append(related, ovnRelatedNetwork{project: n.project, name: n.name}), nil
}

// relatedNetworkSubnets returns the internal subnets of the other networks on the parent's logical router.
func (n *ovn) relatedNetworkSubnets(parentName string) ([]*net.IPNet, error) {
	_, records, err := n.relatedNetworkRecords(parentName)
	if err != nil {
		return nil, err
	}

	var subnets []*net.IPNet
	for _, network := range records {
		for _, key := range []string{"ipv4.address", "ipv6.address"} {
			if validate.IsOneOf("none", "auto", "")(network.Config[key]) == nil {
				continue
			}

			_, subnet, err := net.ParseCIDR(network.Config[key])
			if err != nil {
				continue
			}

			subnets = append(subnets, subnet)
		}
	}

	return subnets, nil
}

// subnetOverlapsAny reports whether the supplied subnet overlaps any of the others.
func subnetOverlapsAny(subnet *net.IPNet, others []*net.IPNet) bool {
	for _, other := range others {
		if SubnetContains(other, subnet) || SubnetContains(subnet, other) {
			return true
		}
	}

	return false
}

// generateUnusedSubnet returns a generated subnet that doesn't overlap any of the supplied subnets.
func generateUnusedSubnet(generate func() (string, error), used []*net.IPNet) (string, error) {
	for range 100 {
		cidr, err := generate()
		if err != nil {
			return "", err
		}

		_, subnet, err := net.ParseCIDR(cidr)
		if err != nil {
			return "", err
		}

		if !subnetOverlapsAny(subnet, used) {
			return cidr, nil
		}
	}

	return "", errors.New("Failed to automatically find a subnet not overlapping the other networks on the logical router")
}

// getDHCPv4Reservations returns list DHCP IPv4 reservations from NICs connected to this network.
func (n *ovn) getDHCPv4Reservations() ([]iprange.Range, error) {
	routerIntPortIPv4, ipv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil, fmt.Errorf("Failed parsing router's internal port IPv4 Net for DHCP reservation: %w", err)
	}

	var dhcpReserveIPv4s []iprange.Range
	if routerIntPortIPv4 != nil {
		if n.config["ipv4.dhcp.ranges"] == "" {
			dhcpReserveIPv4s = []iprange.Range{{Start: routerIntPortIPv4}, {Start: dhcpalloc.GetIP(ipv4Net, -2)}}
		} else {
			allowedNets := []*net.IPNet{n.DHCPv4Subnet()}
			dhcpRanges, err := parseIPRanges(n.config["ipv4.dhcp.ranges"], allowedNets...)
			if err != nil {
				return nil, err
			}

			sort.Slice(dhcpRanges, func(i, j int) bool {
				return bytes.Compare(dhcpRanges[i].Start, dhcpRanges[j].Start) < 0
			})

			reserverdIPs, err := complementRanges(dhcpRanges, ipv4Net)
			if err != nil {
				return nil, err
			}

			dhcpReserveIPv4s = append(dhcpReserveIPv4s, reserverdIPs...)

			if !ipInRanges(routerIntPortIPv4, dhcpReserveIPv4s) {
				dhcpReserveIPv4s = append(dhcpReserveIPv4s, iprange.Range{Start: routerIntPortIPv4})
			}

			// Convert the 4-byte IPv4 address returned by 'dhcpalloc.GetIP' to a 16-byte form
			// using net.ParseIP, to ensure compatibility with other IPs stored in 16-byte format.
			// This is necessary because direct comparison with 4-byte IPs would fail.
			ovnRouter := net.ParseIP(dhcpalloc.GetIP(ipv4Net, -2).String())
			if !ipInRanges(ovnRouter, dhcpReserveIPv4s) {
				dhcpReserveIPv4s = append(dhcpReserveIPv4s, iprange.Range{Start: ovnRouter})
			}
		}
	}

	err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		ip := net.ParseIP(nicAddressIP(nicConfig["ipv4.address"]))
		if ip != nil {
			if !ipInRanges(ip, dhcpReserveIPv4s) {
				dhcpReserveIPv4s = append(dhcpReserveIPv4s, iprange.Range{Start: ip})
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return dhcpReserveIPv4s, nil
}

func (n *ovn) setup(update bool) error {
	// If we are in mock mode, just no-op.
	if n.state.OS.MockMode {
		return nil
	}

	n.logger.Debug("Setting up network")

	if n.config["parent"] != "" && n.parentID == 0 {
		return fmt.Errorf("Parent network %q isn't available", n.config["parent"])
	}

	reverter := revert.New()
	defer reverter.Fail()

	var routerExtPortIPv4, routerExtPortIPv6 net.IP
	var routerExtPortIPv4Net, routerExtPortIPv6Net *net.IPNet

	// Record updated config so we can store back into DB and n.config variable.
	updatedConfig := make(map[string]string)

	// Logical switches and routers getting created.
	var datapaths []string

	// Load the project to get uplink network restrictions.
	var p *api.Project
	var projectID int64
	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		projectID = int64(project.ID)

		p, err = project.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
	}

	// Check project restrictions and get uplink network to use.
	if n.parentID == 0 {
		uplinkNetwork := "none"
		if n.config["network"] != "none" {
			uplinkNetwork, err = n.validateUplinkNetwork(p, n.config["network"])
			if err != nil {
				return err
			}
		}

		// Ensure automatically selected uplink network is saved into "network" key.
		if uplinkNetwork != n.config["network"] {
			updatedConfig["network"] = uplinkNetwork
		}
	}

	// Get bridge MTU to use.
	bridgeMTU := n.getBridgeMTU()
	if bridgeMTU == 0 {
		// If no manual bridge MTU specified, derive it from the underlay network.
		bridgeMTU, err = n.getOptimalBridgeMTU()
		if err != nil {
			return fmt.Errorf("Failed getting optimal bridge MTU: %w", err)
		}

		// Save to config so the value can be read by instances connecting to network.
		updatedConfig["bridge.mtu"] = fmt.Sprintf("%d", bridgeMTU)
	}

	// Get a list of all NICs connected to this network that have static DHCP IPv4 reservations.
	dhcpReserveIPv4s, err := n.getDHCPv4Reservations()
	if err != nil {
		return fmt.Errorf("Failed getting DHCPv4 IP reservations: %w", err)
	}

	// Apply any config dynamically generated to the current config and store back to DB in single transaction.
	if len(updatedConfig) > 0 {
		maps.Copy(n.config, updatedConfig)

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			err = tx.UpdateNetwork(ctx, n.project, n.name, n.description, n.config)
			if err != nil {
				return fmt.Errorf("Failed saving updated network config: %w", err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	// Get router MAC address.
	routerMAC, err := n.getRouterMAC()
	if err != nil {
		return err
	}

	// Get router MAC address on the uplink network.
	routerExtMAC, err := n.getRouterExtMAC(p)
	if err != nil {
		return err
	}

	// Setup uplink port (do this first to check uplink is suitable).
	uplinkNet, err := n.setupUplinkPort(routerExtMAC)
	if err != nil {
		return err
	}

	// Parse router IP config.
	if uplinkNet != nil && uplinkNet.routerExtPortIPv4Net != "" {
		routerExtPortIPv4, routerExtPortIPv4Net, err = net.ParseCIDR(uplinkNet.routerExtPortIPv4Net)
		if err != nil {
			return fmt.Errorf("Failed parsing router's external uplink port IPv4 Net: %w", err)
		}
	}

	if uplinkNet != nil && uplinkNet.routerExtPortIPv6Net != "" {
		routerExtPortIPv6, routerExtPortIPv6Net, err = net.ParseCIDR(uplinkNet.routerExtPortIPv6Net)
		if err != nil {
			return fmt.Errorf("Failed parsing router's external uplink port IPv6 Net: %w", err)
		}
	}

	if n.parentID != 0 {
		routerExtPortIPv4, routerExtPortIPv6, err = n.routerExtPortIPs()
		if err != nil {
			return err
		}
	}

	routerIntPortIPv4, routerIntPortIPv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return fmt.Errorf("Failed parsing router's internal port IPv4 Net: %w", err)
	}

	routerIntPortIPv6, routerIntPortIPv6Net, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return fmt.Errorf("Failed parsing router's internal port IPv6 Net: %w", err)
	}

	if (n.parentID != 0 || n.config["network"] != "none") && routerIntPortIPv4 == nil && routerIntPortIPv6 == nil {
		return errors.New("IPv4 or IPv6 subnets must be specified on a non-isolated OVN network")
	}

	// Create chassis group.
	if n.parentID == 0 {
		err = n.ovnnb.CreateChassisGroup(context.TODO(), n.getChassisGroupName(), update)
		if err != nil {
			return err
		}

		if !update {
			reverter.Add(func() { _ = n.ovnnb.DeleteChassisGroup(context.TODO(), n.getChassisGroupName()) })
		}
	}

	// Configure logical router.
	if n.parentID == 0 && (routerIntPortIPv4 != nil || routerIntPortIPv6 != nil) {
		// Create logical router.
		err = n.ovnnb.CreateLogicalRouter(context.TODO(), n.getRouterName(), update)
		if err != nil {
			return fmt.Errorf("Failed adding router: %w", err)
		}

		datapaths = append(datapaths, string(n.getRouterName()))

		if !update {
			reverter.Add(func() { _ = n.ovnnb.DeleteLogicalRouter(context.TODO(), n.getRouterName()) })
		}

		// Apply multicast relay setting.
		err = n.ovnnb.UpdateLogicalRouterMulticastRelay(context.TODO(), n.getRouterName(), util.IsTrue(n.config["bridge.multicast_relay"]))
		if err != nil {
			return fmt.Errorf("Failed setting multicast relay on router: %w", err)
		}
	} else if n.parentID == 0 {
		err := n.ovnnb.DeleteLogicalRouter(context.TODO(), n.getRouterName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return fmt.Errorf("Failed deleting router: %w", err)
		}
	}

	// Generate external router port IPs (in CIDR format).
	extRouterIPs := []*net.IPNet{}
	if routerExtPortIPv4Net != nil {
		extRouterIPs = append(extRouterIPs, &net.IPNet{
			IP:   routerExtPortIPv4,
			Mask: routerExtPortIPv4Net.Mask,
		})
	}

	if routerExtPortIPv6Net != nil {
		extRouterIPs = append(extRouterIPs, &net.IPNet{
			IP:   routerExtPortIPv6,
			Mask: routerExtPortIPv6Net.Mask,
		})
	}

	if len(extRouterIPs) > 0 {
		err = n.ovnnb.CreateLogicalSwitch(context.TODO(), n.getExtSwitchName(), update)
		if err != nil {
			return fmt.Errorf("Failed adding external switch: %w", err)
		}

		datapaths = append(datapaths, string(n.getExtSwitchName()))

		if !update {
			reverter.Add(func() { _ = n.ovnnb.DeleteLogicalSwitch(context.TODO(), n.getExtSwitchName()) })
		}

		// Create external router port.
		err = n.ovnnb.CreateLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterExtPortName(), routerExtMAC, bridgeMTU, extRouterIPs, n.getChassisGroupName(), update)
		if err != nil {
			return fmt.Errorf("Failed adding external router port: %w", err)
		}

		if !update {
			reverter.Add(func() {
				_ = n.ovnnb.DeleteLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterExtPortName())
			})
		}

		// Create external switch port and link to router port.
		err = n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getExtSwitchName(), n.getExtSwitchRouterPortName(), nil, update)
		if err != nil {
			return fmt.Errorf("Failed adding external switch router port: %w", err)
		}

		if !update {
			reverter.Add(func() {
				_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getExtSwitchName(), n.getExtSwitchRouterPortName())
			})
		}

		err = n.ovnnb.UpdateLogicalSwitchPortLinkRouter(context.TODO(), n.getExtSwitchRouterPortName(), n.getRouterExtPortName())
		if err != nil {
			return fmt.Errorf("Failed linking external router port to external switch port: %w", err)
		}

		// Create external switch port and link to external provider network.
		err = n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getExtSwitchName(), n.getExtSwitchProviderPortName(), nil, update)
		if err != nil {
			return fmt.Errorf("Failed adding external switch provider port: %w", err)
		}

		if !update {
			reverter.Add(func() {
				_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getExtSwitchName(), n.getExtSwitchProviderPortName())
			})
		}

		if uplinkNet != nil {
			err = n.ovnnb.UpdateLogicalSwitchPortLinkProviderNetwork(context.TODO(), n.getExtSwitchProviderPortName(), uplinkNet.extSwitchProviderName)
			if err != nil {
				return fmt.Errorf("Failed linking external switch provider port to external provider network: %w", err)
			}
		}

		// Only let the active gateway chassis answer neighbor requests from the uplink.
		err = acl.OVNApplyUplinkBaselineRules(n.ovnnb, n.getExtSwitchName(), n.getExtSwitchProviderPortName(), n.getRouterExtPortName())
		if err != nil {
			return err
		}

		// Check if uplink network states its gateway mac for static MAC binding.
		if uplinkNet != nil && n.config["network"] != "none" {
			// Load the uplink network.
			uplinkNetworkObj, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
			if err != nil {
				return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
			}

			uplinkConfig := uplinkNetworkObj.Config()

			// Handle IPv4 MAC.
			if uplinkConfig["ipv4.gateway.hwaddr"] != "" {
				// Set a static MAc binding for the gateway's IP and MAC.
				uplinkGatewayIP, _, err := net.ParseCIDR(uplinkConfig["ipv4.gateway"])
				if err != nil {
					return err
				}

				uplinkGatewayMAC, err := net.ParseMAC(uplinkConfig["ipv4.gateway.hwaddr"])
				if err != nil {
					return err
				}

				err = n.ovnnb.CreateStaticMACBinding(context.TODO(), n.getRouterExtPortName(), uplinkGatewayIP, uplinkGatewayMAC, true)
				if err != nil {
					return err
				}
			}

			// Handle IPv6 MAC.
			if uplinkConfig["ipv6.gateway.hwaddr"] != "" {
				// Set a static MAc binding for the gateway's IP and MAC.
				uplinkGatewayIP, _, err := net.ParseCIDR(uplinkConfig["ipv6.gateway"])
				if err != nil {
					return err
				}

				uplinkGatewayMAC, err := net.ParseMAC(uplinkConfig["ipv6.gateway.hwaddr"])
				if err != nil {
					return err
				}

				err = n.ovnnb.CreateStaticMACBinding(context.TODO(), n.getRouterExtPortName(), uplinkGatewayIP, uplinkGatewayMAC, true)
				if err != nil {
					return err
				}
			}

			// Clear any leftover MAC binding.
			err = n.ovnnb.DeleteStaticMACBindings(context.TODO(), n.getRouterExtPortName(), uplinkConfig["ipv4.gateway.hwaddr"] == "", uplinkConfig["ipv6.gateway.hwaddr"] == "")
			if err != nil {
				return err
			}
		}

		// Clear default routes (if existing) and re-apply based on current config.
		defaultIPv4Route := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
		defaultIPv6Route := net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}
		deleteRoutes := []networkOVN.OVNRouterRoute{
			{Prefix: defaultIPv4Route, Port: n.getRouterExtPortName()},
			{Prefix: defaultIPv6Route, Port: n.getRouterExtPortName()},
		}

		defaultRoutes := make([]networkOVN.OVNRouterRoute, 0, 2)

		if uplinkNet.routerExtGwIPv4 != nil {
			defaultRoutes = append(defaultRoutes, networkOVN.OVNRouterRoute{
				Prefix:  defaultIPv4Route,
				NextHop: uplinkNet.routerExtGwIPv4,
				Port:    n.getRouterExtPortName(),
			})
		}

		if uplinkNet.routerExtGwIPv6 != nil {
			defaultRoutes = append(defaultRoutes, networkOVN.OVNRouterRoute{
				Prefix:  defaultIPv6Route,
				NextHop: uplinkNet.routerExtGwIPv6,
				Port:    n.getRouterExtPortName(),
			})
		}

		if len(deleteRoutes) > 0 {
			err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), deleteRoutes...)
			if err != nil {
				return fmt.Errorf("Failed removing default routes: %w", err)
			}
		}

		if len(defaultRoutes) > 0 {
			err = n.ovnnb.CreateLogicalRouterRoute(context.TODO(), n.getRouterName(), update, defaultRoutes...)
			if err != nil {
				return fmt.Errorf("Failed adding default routes: %w", err)
			}
		}
	}

	// Gather internal router port IPs (in CIDR format).
	intRouterIPs := []*net.IPNet{}
	intSubnets := []net.IPNet{}

	if routerIntPortIPv4Net != nil {
		intRouterIPNet := &net.IPNet{
			IP:   routerIntPortIPv4,
			Mask: routerIntPortIPv4Net.Mask,
		}

		// In l3only mode the router's internal IP has a /32 mask instead of the internal subnet's mask.
		if util.IsTrue(n.config["ipv4.l3only"]) {
			intRouterIPNet.Mask = net.CIDRMask(32, 32)
		}

		intRouterIPs = append(intRouterIPs, intRouterIPNet)
		intSubnets = append(intSubnets, *routerIntPortIPv4Net)
	}

	if routerIntPortIPv6Net != nil {
		intRouterIPNet := &net.IPNet{
			IP:   routerIntPortIPv6,
			Mask: routerIntPortIPv6Net.Mask,
		}

		// In l3only mode the router's internal IP has a /128 mask instead of the internal subnet's mask.
		if util.IsTrue(n.config["ipv6.l3only"]) {
			intRouterIPNet.Mask = net.CIDRMask(128, 128)
		}

		intRouterIPs = append(intRouterIPs, intRouterIPNet)
		intSubnets = append(intSubnets, *routerIntPortIPv6Net)
	}

	// Create internal logical switch if not updating.
	err = n.ovnnb.CreateLogicalSwitch(context.TODO(), n.getIntSwitchName(), update)
	if err != nil {
		return fmt.Errorf("Failed adding internal switch: %w", err)
	}

	datapaths = append(datapaths, string(n.getIntSwitchName()))

	if !update {
		reverter.Add(func() { _ = n.ovnnb.DeleteLogicalSwitch(context.TODO(), n.getIntSwitchName()) })
	}

	// Apply multicast snooping setting.
	err = n.ovnnb.UpdateLogicalSwitchMulticastSnooping(context.TODO(), n.getIntSwitchName(), util.IsTrueOrEmpty(n.config["bridge.multicast_snooping"]))
	if err != nil {
		return fmt.Errorf("Failed setting multicast snooping on internal switch: %w", err)
	}

	// Add any listed existing external interface.
	if n.config["bridge.external_interfaces"] != "" {
		for entry := range strings.SplitSeq(n.config["bridge.external_interfaces"], ",") {
			entry = strings.TrimSpace(entry)

			// Test for extended configuration of external interface.
			entryParts := strings.Split(entry, "/")
			ifParent := ""
			vlanID := 0

			if len(entryParts) == 3 {
				vlanID, err = strconv.Atoi(entryParts[2])
				if err != nil || vlanID < 1 || vlanID > 4094 {
					vlanID = 0
					n.logger.Warn("Ignoring invalid VLAN ID", logger.Ctx{"interface": entry, "vlanID": entryParts[2]})
				} else {
					entry = strings.TrimSpace(entryParts[0])
					ifParent = strings.TrimSpace(entryParts[1])
				}
			}

			iface, err := net.InterfaceByName(entry)
			if err != nil {
				if vlanID == 0 {
					n.logger.Warn("Skipping attaching missing external interface", logger.Ctx{"interface": entry})
					continue
				}

				// If the interface doesn't exist and VLAN ID was provided, create the missing interface.
				ok, err := VLANInterfaceCreate(ifParent, entry, strconv.Itoa(vlanID), false)
				if ok {
					iface, err = net.InterfaceByName(entry)
				}

				if !ok || err != nil {
					return fmt.Errorf("Failed to create external interface %q", entry)
				}
			} else if vlanID > 0 {
				// If the interface exists and VLAN ID was provided, ensure it has the same parent and VLAN ID and is not attached to a different network.
				linkInfo, err := ip.LinkByName(entry)
				if err != nil {
					return fmt.Errorf("Failed to get link info for external interface %q", entry)
				}

				if linkInfo.Kind != "vlan" || linkInfo.Parent != ifParent || linkInfo.VlanID != vlanID || (linkInfo.Master != "" && linkInfo.Master != n.name) {
					return fmt.Errorf("External interface %q already in use", entry)
				}
			}

			unused := true
			addrs, err := iface.Addrs()
			if err == nil {
				for _, addr := range addrs {
					ipAddr, _, err := net.ParseCIDR(addr.String())
					if ipAddr != nil && err == nil && ipAddr.IsGlobalUnicast() {
						unused = false
						break
					}
				}
			}

			if !unused {
				return errors.New("Only unconfigured network interfaces can be bridged")
			}

			lspName := networkOVN.OVNSwitchPort(fmt.Sprintf("%s-external-n%d-%s", n.getNetworkPrefix(), n.state.DB.Cluster.GetNodeID(), entry))
			err = n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), lspName, &networkOVN.OVNSwitchPortOpts{
				IPV4:        "none",
				IPV6:        "none",
				Promiscuous: true,
			}, false)
			if err != nil {
				return fmt.Errorf("Failed to create logical switch port for %s: %w", entry, err)
			}

			reverter.Add(func() {
				_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), lspName)
			})

			// Attach host side veth interface to bridge.
			integrationBridge := n.state.GlobalConfig.NetworkOVNIntegrationBridge()

			vswitch, err := n.state.OVS()
			if err != nil {
				return fmt.Errorf("Failed to connect to OVS: %w", err)
			}

			err = vswitch.CreateBridgePort(context.TODO(), integrationBridge, entry, true)
			if err != nil {
				return err
			}

			reverter.Add(func() { _ = vswitch.DeleteBridgePort(context.TODO(), integrationBridge, entry) })

			// Link OVS port to OVN logical port.
			err = vswitch.AssociateInterfaceOVNSwitchPort(context.TODO(), entry, string(lspName))
			if err != nil {
				return err
			}

			// Make sure the port is up.
			link := &ip.Link{Name: entry}
			err = link.SetUp()
			if err != nil {
				return fmt.Errorf("Failed to bring up the host interface %s: %w", entry, err)
			}
		}
	}

	// Setup IP allocation config on logical switch.
	err = n.ovnnb.UpdateLogicalSwitchIPAllocation(context.TODO(), n.getIntSwitchName(), &networkOVN.OVNIPAllocationOpts{
		PrefixIPv4:  routerIntPortIPv4Net,
		PrefixIPv6:  routerIntPortIPv6Net,
		ExcludeIPv4: dhcpReserveIPv4s,
	})
	if err != nil {
		return fmt.Errorf("Failed setting IP allocation settings on internal switch: %w", err)
	}

	// Create internal switch address sets and add subnets to address set.
	if update {
		err = n.ovnnb.UpdateAddressSetAdd(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), intSubnets...)
		if err != nil {
			return fmt.Errorf("Failed adding internal subnet address set entries: %w", err)
		}
	} else {
		err = n.ovnnb.CreateAddressSet(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), intSubnets...)
		if err != nil {
			return fmt.Errorf("Failed creating internal subnet address set entries: %w", err)
		}

		reverter.Add(func() {
			_ = n.ovnnb.DeleteAddressSet(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()))
		})
	}

	if routerIntPortIPv4 != nil || routerIntPortIPv6 != nil {
		// Apply router security policy.
		err = n.logicalRouterPolicySetup(n.ovnnb)
		if err != nil {
			return fmt.Errorf("Failed applying router security policy: %w", err)
		}

		// Create internal router port.
		err = n.ovnnb.CreateLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterIntPortName(), routerMAC, bridgeMTU, intRouterIPs, "", update)
		if err != nil {
			return fmt.Errorf("Failed adding internal router port: %w", err)
		}

		if !update {
			reverter.Add(func() {
				_ = n.ovnnb.DeleteLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterIntPortName())
			})
		}

		// The uplink's ingress mode decides whether the NAT addresses are advertised with proxy ARP/NDP.
		uplinkIngressMode, err := n.uplinkIngressMode()
		if err != nil {
			return err
		}

		err = n.setupRouterSNAT(update, routerIntPortIPv4Net, routerIntPortIPv6Net, routerExtPortIPv4, routerExtPortIPv6, uplinkIngressMode)
		if err != nil {
			return err
		}

		err = n.setupRouterSubnetRoutes(update, routerIntPortIPv4Net, routerIntPortIPv6Net)
		if err != nil {
			return err
		}
	} else {
		err := n.ovnnb.DeleteLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterIntPortName())
		if err != nil && !errors.Is(err, ovs.ErrNotFound) {
			return fmt.Errorf("Failed deleting logical router port: %w", err)
		}
	}

	// Configure DHCP option sets.
	var dhcpv4UUID, dhcpv6UUID networkOVN.OVNDHCPOptionsUUID
	dhcpV4Subnet := n.DHCPv4Subnet()
	dhcpV6Subnet := n.DHCPv6Subnet()

	if update {
		dhcpv4UUID, dhcpv6UUID, err = n.getDhcpOptionUUIDs()
		if err != nil {
			return err
		}

		var deleteDHCPRecords []networkOVN.OVNDHCPOptionsUUID
		if dhcpV4Subnet == nil && dhcpv4UUID != "" {
			deleteDHCPRecords = append(deleteDHCPRecords, dhcpv4UUID)
		}

		if dhcpV6Subnet == nil && dhcpv6UUID != "" {
			deleteDHCPRecords = append(deleteDHCPRecords, dhcpv6UUID)
		}

		if len(deleteDHCPRecords) > 0 {
			err = n.ovnnb.DeleteLogicalSwitchDHCPOption(context.TODO(), n.getIntSwitchName(), deleteDHCPRecords...)
			if err != nil {
				return fmt.Errorf("Failed deleting existing DHCP settings for internal switch: %w", err)
			}
		}
	}

	var dnsIPv4 []net.IP
	var dnsIPv6 []net.IP

	if n.config["dns.nameservers"] != "" {
		for _, s := range util.SplitNTrimSpace(n.config["dns.nameservers"], ",", -1, false) {
			nsIP := net.ParseIP(s)
			if nsIP.To4() != nil {
				dnsIPv4 = append(dnsIPv4, nsIP)
			} else {
				dnsIPv6 = append(dnsIPv6, nsIP)
			}
		}
	} else {
		if uplinkNet != nil {
			dnsIPv4 = uplinkNet.dnsIPv4
			dnsIPv6 = uplinkNet.dnsIPv6
		} else if n.parentID != 0 && !util.IsNoneOrEmpty(n.UplinkName()) {
			uplink, err := LoadByName(n.state, api.ProjectDefaultName, n.UplinkName())
			if err != nil {
				return fmt.Errorf("Failed loading uplink network %q: %w", n.UplinkName(), err)
			}

			dnsIPv4, dnsIPv6, err = uplinkDNSServers(uplink.Config())
			if err != nil {
				return err
			}
		}

		if len(dnsIPv4) == 0 && routerIntPortIPv4 != nil {
			dnsIPv4 = []net.IP{routerIntPortIPv4}
		}

		if len(dnsIPv6) == 0 && routerIntPortIPv6 != nil {
			dnsIPv6 = []net.IP{routerIntPortIPv6}
		}
	}

	var dhcpv4Created, dhcpv6Created bool

	// Create DHCPv4 options for internal switch.
	if dhcpV4Subnet != nil {
		// In l3only mode we configure the DHCPv4 server to request the instances use a /32 subnet mask.
		var dhcpV4Netmask string
		if util.IsTrue(n.config["ipv4.l3only"]) {
			dhcpV4Netmask = "255.255.255.255"
		}

		leaseTime := time.Hour * 1
		if n.config["ipv4.dhcp.expiry"] != "" {
			duration, err := time.ParseDuration(n.config["ipv4.dhcp.expiry"])
			if err != nil {
				return fmt.Errorf("Failed to parse expiry: %w", err)
			}

			leaseTime = duration
		}

		dhcpV4Gateway, err := n.getGatewayIpv4()
		if err != nil {
			return fmt.Errorf("Failed parsing router's internal port IPv4 Net: %w", err)
		}

		opts := &networkOVN.OVNDHCPv4Opts{
			ServerID:           routerIntPortIPv4,
			ServerMAC:          routerMAC,
			Router:             dhcpV4Gateway,
			DomainName:         n.getDomainName(),
			LeaseTime:          leaseTime,
			MTU:                bridgeMTU,
			Netmask:            dhcpV4Netmask,
			DNSSearchList:      n.getDNSSearchList(),
			StaticRoutes:       n.config["ipv4.dhcp.routes"],
			RecursiveDNSServer: dnsIPv4,
		}

		err = n.ovnnb.UpdateLogicalSwitchDHCPv4Options(context.TODO(), n.getIntSwitchName(), dhcpv4UUID, dhcpV4Subnet, opts)
		if err != nil {
			return fmt.Errorf("Failed adding DHCPv4 settings for internal switch: %w", err)
		}

		if dhcpv4UUID == "" {
			dhcpv4Created = true
		}
	}

	// Create DHCPv6 options for internal switch.
	if dhcpV6Subnet != nil {
		opts := &networkOVN.OVNDHCPv6Opts{
			ServerID:           routerMAC,
			DNSSearchList:      n.getDNSSearchList(),
			RecursiveDNSServer: dnsIPv6,
			DHCPv6Stateless:    util.IsFalseOrEmpty(n.config["ipv6.dhcp.stateful"]),
		}

		err = n.ovnnb.UpdateLogicalSwitchDHCPv6Options(context.TODO(), n.getIntSwitchName(), dhcpv6UUID, dhcpV6Subnet, opts)
		if err != nil {
			return fmt.Errorf("Failed adding DHCPv6 settings for internal switch: %w", err)
		}

		if dhcpv6UUID == "" {
			dhcpv6Created = true
		}
	}

	if update && (dhcpv4Created || dhcpv6Created) {
		dhcpv4UUID, dhcpv6UUID, err = n.getDhcpOptionUUIDs()
		if err != nil {
			return err
		}

		ports, err := n.ovnnb.GetLogicalSwitchPorts(context.TODO(), n.getIntSwitchName())
		if err != nil {
			return err
		}

		for portName := range ports {
			err := n.ovnnb.UpdateLogicalSwitchPortDHCP(context.TODO(), portName, dhcpv4UUID, dhcpv6UUID)
			if err != nil {
				return err
			}
		}
	}

	// Set IPv6 router advertisement settings.
	if routerIntPortIPv6Net != nil && util.IsTrueOrEmpty(n.config["ipv6.ra"]) {
		adressMode := networkOVN.OVNIPv6AddressModeSLAAC
		if dhcpV6Subnet != nil {
			adressMode = networkOVN.OVNIPv6AddressModeDHCPStateless
			if util.IsTrue(n.config["ipv6.dhcp.stateful"]) {
				adressMode = networkOVN.OVNIPv6AddressModeDHCPStateful
			}
		}

		var recursiveDNSServer net.IP

		if len(dnsIPv6) > 0 {
			recursiveDNSServer = dnsIPv6[0] // OVN only supports 1 RA DNS server.
		}

		err = n.ovnnb.UpdateLogicalRouterPort(context.TODO(), n.getRouterIntPortName(), &networkOVN.OVNIPv6RAOpts{
			AddressMode:        adressMode,
			SendPeriodic:       true,
			DNSSearchList:      n.getDNSSearchList(),
			RecursiveDNSServer: recursiveDNSServer,
			MTU:                bridgeMTU,

			// Keep these low until we support DNS search domains via DHCPv4, as otherwise RA DNSSL
			// won't take effect until advert after DHCPv4 has run on instance.
			MinInterval: time.Duration(time.Second * 30),
			MaxInterval: time.Duration(time.Minute * 1),
		})
		if err != nil {
			return fmt.Errorf("Failed setting internal router port IPv6 advertisement settings: %w", err)
		}
	} else {
		err = n.ovnnb.UpdateLogicalRouterPort(context.TODO(), n.getRouterIntPortName(), &networkOVN.OVNIPv6RAOpts{})
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return fmt.Errorf("Failed removing internal router port IPv6 advertisement settings: %w", err)
		}
	}

	// Create internal switch port and link to router port.
	if routerIntPortIPv4Net != nil || routerIntPortIPv6Net != nil {
		err = n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), n.getIntSwitchRouterPortName(), nil, update)
		if err != nil {
			return fmt.Errorf("Failed adding internal switch router port: %w", err)
		}

		if !update {
			reverter.Add(func() {
				_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), n.getIntSwitchRouterPortName())
			})
		}

		err = n.ovnnb.UpdateLogicalSwitchPortLinkRouter(context.TODO(), n.getIntSwitchRouterPortName(), n.getRouterIntPortName())
		if err != nil {
			return fmt.Errorf("Failed linking internal router port to internal switch port: %w", err)
		}
	} else {
		err := n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), n.getIntSwitchRouterPortName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return fmt.Errorf("Failed removing logical switch port: %w", err)
		}
	}

	// Apply baseline ACL rules to internal logical switch.
	dnsServers := []net.IP{}
	if uplinkNet != nil {
		dnsServers = append(dnsServers, dnsIPv4...)
		dnsServers = append(dnsServers, dnsIPv6...)
	}

	err = acl.OVNApplyNetworkBaselineRules(n.ovnnb, n.getIntSwitchName(), n.getIntSwitchRouterPortName(), intRouterIPs, dnsServers)
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to internal switch: %w", err)
	}

	// Create network port group if needed.
	err = n.ensureNetworkPortGroup(projectID)
	if err != nil {
		return fmt.Errorf("Failed to setup network port group: %w", err)
	}

	// Ensure any network assigned security ACL port groups are created ready for instance NICs to use.
	securityACLS := util.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)
	if len(securityACLS) > 0 {
		var aclNameIDs map[string]int64

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			// Get map of ACL names to DB IDs (used for generating OVN port group names).
			acls, err := dbCluster.GetNetworkACLs(ctx, tx.Tx(), dbCluster.NetworkACLFilter{Project: &n.project})
			if err != nil {
				return err
			}

			aclNameIDs = make(map[string]int64, len(acls))
			for _, acl := range acls {
				aclNameIDs[acl.Name] = int64(acl.ID)
			}

			return nil
		})
		if err != nil {
			return fmt.Errorf("Failed getting network ACL IDs for security ACL setup: %w", err)
		}

		// Request our network is setup with the specified ACLs.
		aclNets := map[string]acl.NetworkACLUsage{
			n.Name(): {Name: n.Name(), Type: n.Type(), ID: n.ID(), Config: n.Config()},
		}

		cleanup, err := addressset.OVNEnsureAddressSetsViaACLs(n.state, n.logger, n.ovnnb, n.Project(), securityACLS)
		if err != nil {
			return fmt.Errorf("Failed ensuring address sets for added ACLs are configured in OVN for network: %w", err)
		}

		reverter.Add(cleanup)

		cleanup, err = acl.OVNEnsureACLs(n.state, n.logger, n.ovnnb, n.Project(), aclNameIDs, aclNets, securityACLS, false)
		if err != nil {
			return fmt.Errorf("Failed ensuring security ACLs are configured in OVN for network: %w", err)
		}

		reverter.Add(cleanup)
	}

	// Check that northd picked up the new network.
	if !update {
		ctx, cancel := context.WithTimeout(context.TODO(), 30*time.Second)
		defer cancel()

		err = n.ovnsb.WaitForDatapaths(ctx, datapaths...)
		if err != nil {
			return err
		}
	}

	reverter.Success()
	return nil
}

func (n *ovn) getDhcpOptionUUIDs() (v4Uuid networkOVN.OVNDHCPOptionsUUID, v6Uuid networkOVN.OVNDHCPOptionsUUID, err error) {
	// Find first existing DHCP options set for IPv4 and IPv6 and update them instead of adding sets.
	existingOpts, err := n.ovnnb.GetLogicalSwitchDHCPOptions(context.TODO(), n.getIntSwitchName())
	if err != nil {
		return "", "", fmt.Errorf("Failed getting existing DHCP settings for internal switch: %w", err)
	}

	for _, existingOpt := range existingOpts {
		if existingOpt.CIDR.IP.To4() == nil {
			if v6Uuid != "" {
				return "", "", fmt.Errorf("Multiple matching DHCPv6 option sets found for switch %q", n.getIntSwitchName())
			}

			v6Uuid = existingOpt.UUID
		} else {
			if v4Uuid != "" {
				return "", "", fmt.Errorf("Multiple matching DHCPv4 option sets found for switch %q", n.getIntSwitchName())
			}

			v4Uuid = existingOpt.UUID
		}
	}

	return v4Uuid, v6Uuid, nil
}

// uplinkIngressMode returns the ovn.ingress_mode of the uplink network (ours or our parent's).
func (n *ovn) uplinkIngressMode() (string, error) {
	uplinkName := n.UplinkName()
	if uplinkName == "" || uplinkName == "none" {
		return "", nil
	}

	// Uplink network must be in default project.
	uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, uplinkName)
	if err != nil {
		return "", fmt.Errorf("Failed loading uplink network %q: %w", uplinkName, err)
	}

	return uplinkNet.Config()["ovn.ingress_mode"], nil
}

// setupRouterSNAT applies the SNAT rules for our own internal subnets to the logical router.
func (n *ovn) setupRouterSNAT(update bool, intPortIPv4Net *net.IPNet, intPortIPv6Net *net.IPNet, extPortIPv4 net.IP, extPortIPv6 net.IP, uplinkIngressMode string) error {
	// Remove our own SNAT rules, matched on logical IP so the other rules on the router are left alone.
	if update {
		err := n.ovnnb.DeleteLogicalRouterNATByLogicalIP(context.TODO(), n.getRouterName(), "snat", intPortIPv4Net, intPortIPv6Net)
		if err != nil {
			return fmt.Errorf("Failed removing existing router SNAT rules: %w", err)
		}
	}

	uplinkIsL2Proxy := slices.Contains([]string{"l2proxy", ""}, uplinkIngressMode)

	// NAT addresses to proxy ARP/NDP on the uplink.
	var arpProxyIPNets []net.IPNet

	if util.IsTrue(n.config["ipv4.nat"]) && intPortIPv4Net != nil && extPortIPv4 != nil {
		snatIP := extPortIPv4

		if n.config["ipv4.nat.address"] != "" {
			snatIP = net.ParseIP(n.config["ipv4.nat.address"])
			if snatIP == nil {
				return fmt.Errorf("Failed parsing %q", "ipv4.nat.address")
			}

			if uplinkIsL2Proxy {
				arpProxyIPNets = append(arpProxyIPNets, IPToNet(snatIP))
			}
		}

		err := n.ovnnb.CreateLogicalRouterNAT(context.TODO(), n.getRouterName(), "snat", intPortIPv4Net, snatIP, nil, false, update)
		if err != nil {
			return fmt.Errorf("Failed adding router IPv4 SNAT rule: %w", err)
		}
	}

	if util.IsTrue(n.config["ipv6.nat"]) && intPortIPv6Net != nil && extPortIPv6 != nil {
		snatIP := extPortIPv6

		if n.config["ipv6.nat.address"] != "" {
			snatIP = net.ParseIP(n.config["ipv6.nat.address"])
			if snatIP == nil {
				return fmt.Errorf("Failed parsing %q", "ipv6.nat.address")
			}

			if uplinkIsL2Proxy {
				arpProxyIPNets = append(arpProxyIPNets, IPToNet(snatIP))
			}
		}

		err := n.ovnnb.CreateLogicalRouterNAT(context.TODO(), n.getRouterName(), "snat", intPortIPv6Net, snatIP, nil, false, update)
		if err != nil {
			return fmt.Errorf("Failed adding router IPv6 SNAT rule: %w", err)
		}
	}

	if len(arpProxyIPNets) > 0 {
		err := n.ovnnb.UpdateLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName(), arpProxyIPNets, nil)
		if err != nil {
			return fmt.Errorf("Failed advertising NAT address on uplink network: %w", err)
		}
	}

	return nil
}

// setupRouterSubnetRoutes applies the routes for our own internal subnets to the logical router.
func (n *ovn) setupRouterSubnetRoutes(update bool, intPortIPv4Net *net.IPNet, intPortIPv6Net *net.IPNet) error {
	currentRoutes, err := n.ovnnb.GetLogicalRouterRoutes(context.TODO(), n.getRouterName())
	if err != nil {
		return fmt.Errorf("Failed to retrieve currently set routes on network %s", n.name)
	}

	deleteRoutes := []networkOVN.OVNRouterRoute{}
	addRoutes := make([]networkOVN.OVNRouterRoute, 0, 2)

	if intPortIPv4Net != nil {
		// If l3only mode is enabled then each instance IPv4 will get its own /32 route added when
		// the instance NIC starts. However to stop packets toward unknown IPs within the internal
		// subnet escaping onto the uplink network we add a less specific discard route for the
		// whole internal subnet.
		if util.IsTrue(n.config["ipv4.l3only"]) {
			route := networkOVN.OVNRouterRoute{
				Prefix:  *intPortIPv4Net,
				Discard: true,
			}

			if !ovnRouteExists(currentRoutes, route) {
				addRoutes = append(addRoutes, route)
			}
		} else {
			deleteRoutes = append(deleteRoutes, networkOVN.OVNRouterRoute{Prefix: *intPortIPv4Net, Discard: true})
		}
	}

	if intPortIPv6Net != nil {
		// If l3only mode is enabled then each instance IPv6 will get its own /128 route added when
		// the instance NIC starts. However to stop packets toward unknown IPs within the internal
		// subnet escaping onto the uplink network we add a less specific discard route for the
		// whole internal subnet.
		if util.IsTrue(n.config["ipv6.l3only"]) {
			route := networkOVN.OVNRouterRoute{
				Prefix:  *intPortIPv6Net,
				Discard: true,
			}

			if !ovnRouteExists(currentRoutes, route) {
				addRoutes = append(addRoutes, route)
			}
		} else {
			deleteRoutes = append(deleteRoutes, networkOVN.OVNRouterRoute{Prefix: *intPortIPv6Net, Discard: true})
		}
	}

	if len(deleteRoutes) > 0 {
		err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), deleteRoutes...)
		if err != nil {
			return fmt.Errorf("Failed removing internal subnet routes: %w", err)
		}
	}

	if len(addRoutes) > 0 {
		err = n.ovnnb.CreateLogicalRouterRoute(context.TODO(), n.getRouterName(), update, addRoutes...)
		if err != nil {
			return fmt.Errorf("Failed adding internal subnet routes: %w", err)
		}
	}

	return nil
}

// deleteStaleRouterSNAT removes the SNAT rules of internal subnets that are no longer configured.
func (n *ovn) deleteStaleRouterSNAT(oldConfig map[string]string, newConfig map[string]string) error {
	staleSubnets := []*net.IPNet{}

	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		if oldConfig[key] == newConfig[key] || validate.IsOneOf("none", "")(oldConfig[key]) == nil {
			continue
		}

		_, subnet, err := net.ParseCIDR(oldConfig[key])
		if err != nil {
			return fmt.Errorf("Failed parsing previous %q: %w", key, err)
		}

		staleSubnets = append(staleSubnets, subnet)
	}

	if len(staleSubnets) == 0 {
		return nil
	}

	return n.ovnnb.DeleteLogicalRouterNATByLogicalIP(context.TODO(), n.getRouterName(), "snat", staleSubnets...)
}

// deleteStaleRouterNATAddressARPProxy removes any proxy ARP/NDP entry for a NAT address no longer configured.
func (n *ovn) deleteStaleRouterNATAddressARPProxy(oldConfig map[string]string, newConfig map[string]string) error {
	var staleIPNets []net.IPNet

	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		addressKey := fmt.Sprintf("%s.nat.address", keyPrefix)
		natKey := fmt.Sprintf("%s.nat", keyPrefix)

		oldAddress := oldConfig[addressKey]
		if oldAddress == "" {
			continue
		}

		// Still advertised under the new config, nothing to remove.
		if oldAddress == newConfig[addressKey] && util.IsTrue(newConfig[natKey]) {
			continue
		}

		ipAddress := net.ParseIP(oldAddress)
		if ipAddress == nil {
			continue
		}

		staleIPNets = append(staleIPNets, IPToNet(ipAddress))
	}

	if len(staleIPNets) == 0 {
		return nil
	}

	err := n.ovnnb.UpdateLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName(), nil, staleIPNets)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return err
	}

	return nil
}

// logicalRouterPolicySetup applies the security policy to the logical router (clearing any existing policies).
// Optionally excludePeers takes a list of peer network IDs to exclude from the router policy. This is useful
// when removing a peer connection as it allows the security policy to be removed from OVN for that peer before the
// peer connection has been removed from the database.
func (n *ovn) logicalRouterPolicySetup(ovnnb *networkOVN.NB, excludePeers ...int64) error {
	extRouterPort := n.getRouterExtPortName()

	// The logical router is shared with any child networks, so its policies are always applied as a whole.
	related, err := n.relatedNetworks()
	if err != nil {
		return err
	}

	policies := []networkOVN.OVNRouterPolicy{}

	for _, member := range related {
		intRouterPort := member.getRouterIntPortName()
		addrSetPrefix := acl.OVNIntSwitchPortGroupAddressSetPrefix(member.ID())

		policies = append(policies,
			networkOVN.OVNRouterPolicy{
				// Allow IPv6 packets arriving from internal router port with valid source address.
				Priority: ovnRouterPolicyPeerAllowPriority,
				Match:    fmt.Sprintf(`(inport == "%s" && ip6 && ip6.src == $%s_ip6)`, intRouterPort, addrSetPrefix),
				Action:   "allow",
			},
			networkOVN.OVNRouterPolicy{
				// Allow IPv4 packets arriving from internal router port with valid source address.
				Priority: ovnRouterPolicyPeerAllowPriority,
				Match:    fmt.Sprintf(`(inport == "%s" && ip4 && ip4.src == $%s_ip4)`, intRouterPort, addrSetPrefix),
				Action:   "allow",
			},
			networkOVN.OVNRouterPolicy{
				// Drop all other traffic arriving from internal router port.
				// This prevents packets with a source address that is not valid to be dropped, and ensures
				// that we can use the internal address set in ACL rules and trust that this represents all
				// possible routed traffic from the internal network.
				Priority: ovnRouterPolicyPeerDropPriority,
				Match:    fmt.Sprintf(`(inport == "%s")`, intRouterPort),
				Action:   "drop",
			},
			networkOVN.OVNRouterPolicy{
				// Drop IPv6 packets arriving on external uplink port with an internal source address.
				// This prevents spoofing of the internal address set that ACL rules (@internal/@external) rely on.
				Priority: ovnRouterPolicyPeerDropPriority,
				Match:    fmt.Sprintf(`(inport == "%s" && ip6 && ip6.src == $%s_ip6)`, extRouterPort, addrSetPrefix),
				Action:   "drop",
			},
			networkOVN.OVNRouterPolicy{
				// Drop IPv4 packets arriving on external uplink port with an internal source address.
				Priority: ovnRouterPolicyPeerDropPriority,
				Match:    fmt.Sprintf(`(inport == "%s" && ip4 && ip4.src == $%s_ip4)`, extRouterPort, addrSetPrefix),
				Action:   "drop",
			},
		)
	}

	// Add rules to drop inbound traffic arriving on external uplink port from peer connection addresses.
	// This prevents source address spoofing of peer connection routes from the external network, which in
	// turn allows us to use the peer connection's address set for referencing traffic from the peer in ACL.
	err = related[0].forPeers(func(targetOVNNet *ovn) error {
		if slices.Contains(excludePeers, targetOVNNet.ID()) {
			return nil // Don't setup rules for this peer network connection.
		}

		// The peer routes every network sharing its logical router.
		targetRelated, err := targetOVNNet.relatedNetworks()
		if err != nil {
			return err
		}

		// Associate the rules with the local peering port so we can identify them later if needed.
		comment := related[0].getLogicalRouterPeerPortName(targetOVNNet.ID())

		for _, targetMember := range targetRelated {
			targetAddrSetPrefix := acl.OVNIntSwitchPortGroupAddressSetPrefix(targetMember.ID())

			policies = append(policies, networkOVN.OVNRouterPolicy{
				Priority: ovnRouterPolicyPeerDropPriority,
				Match:    fmt.Sprintf(`(inport == "%s" && ip6 && ip6.src == $%s_ip6) // %s`, extRouterPort, targetAddrSetPrefix, comment),
				Action:   "drop",
			}, networkOVN.OVNRouterPolicy{
				Priority: ovnRouterPolicyPeerDropPriority,
				Match:    fmt.Sprintf(`(inport == "%s" && ip4 && ip4.src == $%s_ip4) // %s`, extRouterPort, targetAddrSetPrefix, comment),
				Action:   "drop",
			})
		}

		return nil
	})
	if err != nil {
		return err
	}

	return n.ovnnb.UpdateLogicalRouterPolicy(context.TODO(), n.getRouterName(), policies...)
}

// RouterPolicySetup re-applies the security policy of the network's logical router.
func (n *ovn) RouterPolicySetup() error {
	return n.logicalRouterPolicySetup(n.ovnnb)
}

// ensureNetworkPortGroup ensures that the network level port group (used for classifying NICs connected to this
// network as internal) exists.
func (n *ovn) ensureNetworkPortGroup(projectID int64) error {
	// Create port group (if needed) for NICs to classify as internal.
	intPortGroupName := acl.OVNIntSwitchPortGroupName(n.ID())
	intPortGroupUUID, _, err := n.ovnnb.GetPortGroupInfo(context.TODO(), intPortGroupName)
	if err != nil {
		return fmt.Errorf("Failed getting port group UUID for network %q setup: %w", n.Name(), err)
	}

	if intPortGroupUUID == "" {
		// Create internal port group and associate it with the logical switch, so that it will be
		// removed when the logical switch is removed.
		err = n.ovnnb.CreatePortGroup(context.TODO(), projectID, intPortGroupName, []networkOVN.OVNPortGroup{}, n.getIntSwitchName())
		if err != nil {
			return fmt.Errorf("Failed creating port group %q for network %q setup: %w", intPortGroupName, n.Name(), err)
		}
	}

	return nil
}

// addChassisGroupEntry adds an entry for the local OVS chassis to the OVN logical network's chassis group.
// The chassis priority value is a stable-random value derived from chassis group name and node ID. This is so we
// don't end up using the same chassis for the primary uplink chassis for all OVN networks in a cluster.
func (n *ovn) addChassisGroupEntry(memberIDs []int) error {
	// Get local chassis ID for chassis group.
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	chassisID, err := vswitch.GetChassisID(context.TODO())
	if err != nil {
		return fmt.Errorf("Failed getting OVS Chassis ID: %w", err)
	}

	// Seed the stable random number generator with the chassis group name.
	// This way each OVN network will have its own random seed, so that we don't end up using the same chassis
	// for the primary uplink chassis for all OVN networks in a cluster.
	chassisGroupName := n.getChassisGroupName()
	r, err := localUtil.GetStableRandomGenerator(string(chassisGroupName))
	if err != nil {
		return fmt.Errorf("Failed generating stable random chassis group priority: %w", err)
	}

	ourMemberID := int(n.state.DB.Cluster.GetNodeID())

	// Sort the nodes based on ID for stable priority generation.
	sort.Ints(memberIDs)

	// Generate a random priority from the seed for each node until we find a match for our node ID.
	// In this way the chassis priority for this node will be set to a per-node stable random value.
	var priority int
	for _, memberID := range memberIDs {
		priority = r.Intn(ovnChassisPriorityMax + 1)
		if memberID == ourMemberID {
			break
		}
	}

	err = n.ovnnb.SetChassisGroupPriority(context.TODO(), chassisGroupName, chassisID, priority)
	if err != nil {
		return fmt.Errorf("Failed adding OVS chassis %q with priority %d to chassis group %q: %w", chassisID, priority, chassisGroupName, err)
	}

	n.logger.Debug("Chassis group entry added", logger.Ctx{"chassisGroup": chassisGroupName, "memberID": ourMemberID, "priority": priority})

	return nil
}

// deleteChassisGroupEntry deletes an entry for the local OVS chassis from the OVN logical network's chassis group.
func (n *ovn) deleteChassisGroupEntry() error {
	// Remove local chassis from chassis group.
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	chassisID, err := vswitch.GetChassisID(context.TODO())
	if err != nil {
		return fmt.Errorf("Failed getting OVS Chassis ID: %w", err)
	}

	err = n.ovnnb.SetChassisGroupPriority(context.TODO(), n.getChassisGroupName(), chassisID, -1)
	if err != nil && !errors.Is(err, ovs.ErrNotFound) {
		return fmt.Errorf("Failed deleting OVS chassis %q from chassis group %q: %w", chassisID, n.getChassisGroupName(), err)
	}

	return nil
}

// deleteExternalInterfaces detaches the external interfaces from the integration bridge, removing those created from the extended syntax.
func (n *ovn) deleteExternalInterfaces() error {
	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	integrationBridge := n.state.GlobalConfig.NetworkOVNIntegrationBridge()
	for entry := range strings.SplitSeq(n.config["bridge.external_interfaces"], ",") {
		entry = strings.TrimSpace(entry)
		entryParts := strings.Split(entry, "/")
		if len(entryParts) == 3 {
			entry = strings.TrimSpace(entryParts[0])
		}

		if !InterfaceExists(entry) {
			continue
		}

		err = vswitch.DeleteBridgePort(context.TODO(), integrationBridge, entry)
		if err != nil {
			return fmt.Errorf("Failed detaching external interface %q: %w", entry, err)
		}

		if len(entryParts) != 3 {
			continue
		}

		// Only remove the VLAN interface the extended syntax describes, never a pre-existing one.
		vlanID, err := strconv.Atoi(strings.TrimSpace(entryParts[2]))
		if err != nil {
			continue
		}

		linkInfo, err := ip.LinkByName(entry)
		if err != nil {
			return fmt.Errorf("Failed to get link info for external interface %q", entry)
		}

		if linkInfo.Kind != "vlan" || linkInfo.Parent != strings.TrimSpace(entryParts[1]) || linkInfo.VlanID != vlanID {
			continue
		}

		err = InterfaceRemove(entry)
		if err != nil {
			return fmt.Errorf("Failed removing external interface %q: %w", entry, err)
		}
	}

	return nil
}

// Delete deletes a network.
func (n *ovn) Delete(clientType request.ClientType) error {
	n.logger.Debug("Delete", logger.Ctx{"clientType": clientType})

	// Refuse before touching anything so a refused delete leaves the network running.
	if clientType == request.ClientTypeNormal && n.parentID == 0 {
		children, err := n.childNetworks()
		if err != nil {
			return err
		}

		if len(children) > 0 {
			return fmt.Errorf("Network is the parent of %d other network(s)", len(children))
		}
	}

	// Don't fail on stop errors as that would prevent the northbound database cleanup below.
	err := n.Stop()
	if err != nil {
		n.logger.Warn("Failed stopping network during delete, continuing with deletion", logger.Ctx{"err": err})
	}

	// Detach the external interfaces, removing those created from the extended syntax.
	// A locally pending network never attached anything, so leave the host alone.
	if n.config["bridge.external_interfaces"] != "" && n.LocalStatus() != api.NetworkStatusPending {
		err = n.deleteExternalInterfaces()
		if err != nil {
			n.logger.Warn("Failed cleaning up external interfaces during delete, continuing with deletion", logger.Ctx{"err": err})
		}
	}

	if clientType == request.ClientTypeNormal {
		if n.parentID != 0 {
			// Our logical router belongs to our parent, so only remove what is ours from it.
			err = n.deleteRouterNetworkConfig()
			if err != nil {
				return err
			}
		} else {
			// Delete the router and anything tied to it (router ports, static routes, policies, nat, ...).
			err = n.ovnnb.DeleteLogicalRouter(context.TODO(), n.getRouterName())
			if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
				return err
			}

			// Delete the external logical switch and anything tied to it (ports, ...).
			err = n.ovnnb.DeleteLogicalSwitch(context.TODO(), n.getExtSwitchName())
			if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
				return err
			}
		}

		// Delete the internal logical switch and anything tied to it (ports, ...).
		err = n.ovnnb.DeleteLogicalSwitch(context.TODO(), n.getIntSwitchName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}

		// Stop the ACLs of our parent's peers from referring to our address set.
		if n.parentID != 0 {
			owner, err := n.routerOwner()
			if err != nil {
				return err
			}

			err = owner.peerACLsRebuild(&acl.OVNRouterMemberChange{RouterNetworkID: owner.ID(), NetworkID: n.ID(), Leaving: true})
			if err != nil {
				return err
			}
		}

		// Delete any related address sets.
		err = n.ovnnb.DeleteAddressSet(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()))
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}

		// Delete address sets used in ACLs.
		securityACLS := util.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)

		// Load address sets referenced by ACLs.
		err = addressset.OVNDeleteAddressSetsViaACLs(n.state, n.logger, n.ovnnb, n.Project(), securityACLS, &api.Network{Name: n.name}, "")
		if err != nil {
			return fmt.Errorf("Failed deleting address sets for security ACLs in OVN for network: %w", err)
		}

		// Delete the chassis group for the network.
		if n.parentID == 0 {
			err = n.ovnnb.DeleteChassisGroup(context.TODO(), n.getChassisGroupName())
			if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
				return err
			}
		}

		// Clean up any now unused port group.
		securityACLs := util.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)
		if len(securityACLs) > 0 {
			err = acl.OVNPortGroupDeleteIfUnused(n.state, n.logger, n.ovnnb, n.project, &api.Network{Name: n.name}, "")
			if err != nil {
				return fmt.Errorf("Failed removing unused OVN port groups: %w", err)
			}
		}

		// Delete any network forwards and load balancers.
		forwardListenAddresses := map[int64]string{}
		loadBalancerListenAddresses := map[int64]string{}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			networkID := n.ID()

			// Get the forward addresses.
			dbForwards, err := dbCluster.GetNetworkForwards(ctx, tx.Tx(), dbCluster.NetworkForwardFilter{
				NetworkID: &networkID,
			})
			if err != nil {
				return fmt.Errorf("Failed loading network forwards: %w", err)
			}

			// Get the load balancers.
			dbLoadBalancers, err := dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{
				NetworkID: &networkID,
			})
			if err != nil {
				return fmt.Errorf("Failed loading network load balancers: %w", err)
			}

			for _, fwd := range dbForwards {
				forwardListenAddresses[fwd.ID] = fwd.ListenAddress
			}

			for _, lb := range dbLoadBalancers {
				loadBalancerListenAddresses[lb.ID] = lb.ListenAddress
			}

			return nil
		})
		if err != nil {
			return err
		}

		loadBalancers := make([]networkOVN.OVNLoadBalancer, 0, len(forwardListenAddresses)+len(loadBalancerListenAddresses))
		for _, listenAddress := range forwardListenAddresses {
			loadBalancers = append(loadBalancers, n.getLoadBalancerName(listenAddress))
		}

		for _, listenAddress := range loadBalancerListenAddresses {
			loadBalancers = append(loadBalancers, n.getLoadBalancerName(listenAddress))
		}

		err = n.ovnnb.DeleteLoadBalancer(context.TODO(), loadBalancers...)
		if err != nil {
			return fmt.Errorf("Failed deleting network forwards and load balancers: %w", err)
		}
	}

	err = n.delete(clientType)
	if err != nil {
		return err
	}

	// Re-apply the shared router policies now that we are no longer one of its networks.
	if clientType == request.ClientTypeNormal && n.parentID != 0 {
		parentNet, err := n.parentNetwork()
		if err != nil {
			return err
		}

		// A parent without addresses has no logical router.
		err = parentNet.logicalRouterPolicySetup(n.ovnnb)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}
	}

	// Notify the DNS peers of the uplink zone change (uplink address released).
	if clientType == request.ClientTypeNormal && n.UplinkName() != "" {
		uplink, err := LoadByName(n.state, api.ProjectDefaultName, n.UplinkName())
		if err == nil {
			DNSNotifyZones(n.state, uplink.Config())
		}
	}

	return nil
}

// deleteRouterNetworkConfig removes our own ports, routes and NAT rules from a shared logical router.
func (n *ovn) deleteRouterNetworkConfig() error {
	err := n.ovnnb.DeleteLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterIntPortName())
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return err
	}

	// Remove any NAT address we were advertising via proxy ARP/NDP on this router.
	var arpProxyIPNets []net.IPNet
	for _, key := range []string{"ipv4.nat.address", "ipv6.nat.address"} {
		ipAddress := net.ParseIP(n.config[key])
		if ipAddress == nil {
			continue
		}

		arpProxyIPNets = append(arpProxyIPNets, IPToNet(ipAddress))
	}

	if len(arpProxyIPNets) > 0 {
		err = n.ovnnb.UpdateLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName(), nil, arpProxyIPNets)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}
	}

	_, routerIntPortIPv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return err
	}

	_, routerIntPortIPv6Net, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return err
	}

	relatedSubnets, err := n.relatedNetworkSubnets(n.config["parent"])
	if err != nil {
		return err
	}

	ownSubnets := []*net.IPNet{}
	routePrefixes := []net.IPNet{}
	for _, subnet := range []*net.IPNet{routerIntPortIPv4Net, routerIntPortIPv6Net} {
		if subnet != nil && !subnetOverlapsAny(subnet, relatedSubnets) {
			ownSubnets = append(ownSubnets, subnet)
			routePrefixes = append(routePrefixes, *subnet)
		}
	}

	err = n.ovnnb.DeleteLogicalRouterNATByLogicalIP(context.TODO(), n.getRouterName(), "snat", ownSubnets...)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return err
	}

	if len(routePrefixes) > 0 {
		// Our subnets only have discard routes on our router (l3only mode).
		discardRoutes := make([]networkOVN.OVNRouterRoute, 0, len(routePrefixes))
		for _, routePrefix := range routePrefixes {
			discardRoutes = append(discardRoutes, networkOVN.OVNRouterRoute{Prefix: routePrefix, Discard: true})
		}

		err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), discardRoutes...)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}

		// The peers of our parent route our subnets too.
		var owner *ovn

		owner, err = n.routerOwner()
		if err != nil {
			return err
		}

		err = owner.forPeers(func(targetOVNNet *ovn) error {
			// Only delete the routes going through the peer port to our router.
			targetRouterPort := targetOVNNet.getLogicalRouterPeerPortName(owner.ID())
			targetRouterRoutes := make([]networkOVN.OVNRouterRoute, 0, len(routePrefixes))
			for _, routePrefix := range routePrefixes {
				targetRouterRoutes = append(targetRouterRoutes, networkOVN.OVNRouterRoute{Prefix: routePrefix, Port: targetRouterPort})
			}

			err := n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), targetOVNNet.getRouterName(), targetRouterRoutes...)
			if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
				return fmt.Errorf("Failed deleting static routes from peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteRouterUplinkConfig removes what connects our own logical router to an uplink network.
func (n *ovn) deleteRouterUplinkConfig() error {
	err := n.ovnnb.DeleteStaticMACBindings(context.TODO(), n.getRouterExtPortName(), true, true)
	if err != nil {
		return fmt.Errorf("Failed removing static MAC bindings: %w", err)
	}

	// Delete the default routes (the router itself is gone if we have no subnets).
	defaultIPv4Route := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	defaultIPv6Route := net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}

	err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), networkOVN.OVNRouterRoute{Prefix: defaultIPv4Route, Port: n.getRouterExtPortName()}, networkOVN.OVNRouterRoute{Prefix: defaultIPv6Route, Port: n.getRouterExtPortName()})
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return fmt.Errorf("Failed removing default routes: %w", err)
	}

	// Delete the external router port.
	err = n.ovnnb.DeleteLogicalRouterPort(context.TODO(), n.getRouterName(), n.getRouterExtPortName())
	if err != nil {
		return fmt.Errorf("Failed deleting external router port: %w", err)
	}

	// Delete the external logical switch and anything tied to it (ports, ...).
	err = n.ovnnb.DeleteLogicalSwitch(context.TODO(), n.getExtSwitchName())
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return fmt.Errorf("Failed deleting external switch: %w", err)
	}

	return nil
}

// Rename renames a network.
func (n *ovn) Rename(newName string) error {
	n.logger.Debug("Rename", logger.Ctx{"newName": newName})

	// Rename common steps.
	err := n.rename(newName)
	if err != nil {
		return err
	}

	return nil
}

// chassisEnabled checks the cluster config to see if this particular
// member should act as an OVN chassis.
func (n *ovn) chassisEnabled(ctx context.Context, tx *db.ClusterTx, members []db.NodeInfo) (bool, error) {
	// Check that we have an uplink network, that it's physical, and that parent is not "none".
	if n.UplinkName() == "none" {
		return false, nil
	}

	// Get uplink network to check its configuration.
	_, uplinkNet, _, err := tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.UplinkName())
	if err != nil {
		return false, fmt.Errorf("Failed to load uplink network %q: %w", n.UplinkName(), err)
	}

	if uplinkNet.Type == "physical" && uplinkNet.Config["parent"] == "none" {
		return false, nil
	}

	// Get the member info.
	memberID := tx.GetNodeID()

	// Determine whether to add ourselves as a chassis.
	// If no server has the role, enable the chassis, otherwise only
	// enable if the local server has the role.
	enableChassis := -1

	for _, member := range members {
		hasRole := slices.Contains(member.Roles, string(db.ClusterRoleOVNChassis))

		if hasRole {
			if member.ID == memberID {
				// Local node has the OVN chassis role, enable chassis.
				enableChassis = 1
				break
			}

			// Some other node has the OVN chassis role, don't enable.
			enableChassis = 0
		}
	}

	return enableChassis != 0, nil
}

// Start starts adds the local OVS chassis ID to the OVN chass group and starts the local OVS uplink port.
func (n *ovn) Start() error {
	n.logger.Debug("Start")

	reverter := revert.New()
	defer reverter.Fail()

	var err error

	reverter.Add(func() { n.setUnavailable() })

	// Check that uplink network is available.
	if !util.IsNoneOrEmpty(n.UplinkName()) && !IsAvailable(api.ProjectDefaultName, n.UplinkName()) {
		return fmt.Errorf("Uplink network %q is unavailable", n.UplinkName())
	}

	var projectID int64
	var chassisEnabled bool
	var memberIDs []int
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the project ID.
		projectID, err = dbCluster.GetProjectID(context.Background(), tx.Tx(), n.project)
		if err != nil {
			return err
		}

		// Get all members in the cluster.
		members, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		for _, member := range members {
			memberIDs = append(memberIDs, int(member.ID))
		}

		// Check if we should enable the chassis.
		chassisEnabled, err = n.chassisEnabled(ctx, tx, members)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed getting project ID for project %q: %w", n.project, err)
	}

	n.warnUnlistedExternalSubnets()

	// Ensure network level port group exists.
	err = n.ensureNetworkPortGroup(projectID)
	if err != nil {
		return err
	}

	// Handle chassis groups.
	if n.parentID == 0 {
		if chassisEnabled {
			// Add local member's OVS chassis ID to logical chassis group.
			err = n.addChassisGroupEntry(memberIDs)
			if err != nil {
				return err
			}
		} else {
			// Make sure we don't have a group entry.
			err = n.deleteChassisGroupEntry()
			if err != nil {
				return err
			}
		}
	}

	err = n.startUplinkPort()
	if err != nil {
		return err
	}

	// Setup BGP.
	err = n.bgpSetup(nil)
	if err != nil {
		return err
	}

	err = n.loadBalancerBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	// Setup event handler for monitored services.
	handler := networkOVN.EventHandler{
		Tables: []string{"Service_Monitor", "Port_Binding"},
		Hook: func(action string, table string, oldObject ovsdbModel.Model, newObject ovsdbModel.Model) {
			// Skip invalid notifications.
			if oldObject == nil && newObject == nil {
				return
			}

			// Get the object.
			dbObject := newObject
			if dbObject == nil {
				dbObject = oldObject
			}

			switch ovnSBObject := dbObject.(type) {
			case *ovnSB.ServiceMonitor:
				// Check if this is our network.
				if !strings.HasPrefix(ovnSBObject.LogicalPort, fmt.Sprintf("incus-net%d-instance-", n.id)) {
					return
				}

				// Locate affected load-balancers.
				lbs, err := n.ovnnb.GetLoadBalancersByStatusUpdate(context.TODO(), *ovnSBObject)
				if err != nil {
					return
				}

				for _, lb := range lbs {
					// Check for status of all backends on this load-balancer.
					online, err := n.ovnsb.CheckLoadBalancerOnline(context.TODO(), lb)
					if err != nil {
						return
					}

					// Parse the name.
					fields := strings.Split(lb.Name, "-")
					listenAddr := net.ParseIP(fields[3])
					if listenAddr == nil {
						return
					}

					// Check if we have a matching UDP load-balancer.
					fields[4] = "udp"
					lbUDP, _ := n.ovnnb.GetLoadBalancer(context.TODO(), networkOVN.OVNLoadBalancer(strings.Join(fields, "-")))
					if lbUDP != nil {
						// UDP backends can't be checked, so have to assume online.
						online = true
					}

					// Fire a lifecycle event if the load balancer health state changed.
					n.loadBalancerHealthEvent(lb, listenAddr.String(), online)

					// Don't export anything for an isolated network.
					if n.UplinkName() == "none" {
						continue
					}

					// Prepare advertisement.
					ipVersion := uint(4)
					if listenAddr.To4() == nil {
						ipVersion = 6
					}

					bgpOwner := fmt.Sprintf("network_%d_load_balancer", n.id)
					nextHopAddr := n.bgpNextHopAddress(ipVersion)
					natEnabled := util.IsTrue(n.config[fmt.Sprintf("ipv%d.nat", ipVersion)])
					_, netSubnet, _ := net.ParseCIDR(n.config[fmt.Sprintf("ipv%d.address", ipVersion)])

					routeSubnetSize := 128
					if ipVersion == 4 {
						routeSubnetSize = 32
					}

					// Don't export internal address forwards (those inside the NAT enabled network's subnet).
					if natEnabled && netSubnet != nil && netSubnet.Contains(listenAddr) {
						return
					}

					_, ipRouteSubnet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", listenAddr.String(), routeSubnetSize))
					if err != nil {
						return
					}

					// Update the BGP state.
					if online {
						err = n.state.BGP.AddPrefix(*ipRouteSubnet, nextHopAddr, bgpOwner, n.bgpCommunities())
						if err != nil {
							return
						}
					} else {
						err = n.state.BGP.RemovePrefix(*ipRouteSubnet, nextHopAddr)
						if err != nil {
							return
						}
					}
				}

			case *ovnSB.PortBinding:
				if ovnSBObject.Type != "chassisredirect" || ovnSBObject.LogicalPort != fmt.Sprintf("cr-incus-net%d-lr-lrp-ext", n.id) {
					return
				}

				err := n.updateTunnels(n.config, []string{}, true)
				if err != nil {
					return
				}
			}
		},
	}

	err = networkOVN.AddOVNSBHandler(fmt.Sprintf("network_%d", n.id), handler)
	if err != nil {
		return err
	}

	reverter.Success()

	// Ensure network is marked as available now its started.
	n.setAvailable()

	return nil
}

// Stop deletes the local OVS uplink port (if unused) and deletes the local OVS chassis ID from the
// OVN chassis group.
func (n *ovn) Stop() error {
	n.logger.Debug("Stop")

	// Delete local OVS chassis ID from logical OVN HA chassis group.
	if n.parentID == 0 {
		err := n.deleteChassisGroupEntry()
		if err != nil {
			return err
		}
	}

	// Delete local uplink port if not used by other OVN networks.
	err := n.deleteUplinkPort()
	if err != nil {
		return err
	}

	// Clear BGP.
	err = n.bgpClear(n.config)
	if err != nil {
		return err
	}

	// Clear event handler for monitored services.
	err = networkOVN.RemoveOVNSBHandler(fmt.Sprintf("network_%d", n.id))
	if err != nil {
		return err
	}

	return nil
}

// instanceNICGetRoutes returns list of routes defined in nicConfig.
func (n *ovn) instanceNICGetRoutes(nicConfig map[string]string) []net.IPNet {
	var routes []net.IPNet

	routeKeys := []string{"ipv4.routes", "ipv4.routes.external", "ipv6.routes", "ipv6.routes.external"}

	for _, key := range routeKeys {
		for _, routeStr := range util.SplitNTrimSpace(nicConfig[key], ",", -1, true) {
			_, route, err := net.ParseCIDR(routeStr)
			if err != nil {
				continue // Skip invalid routes (should never happen).
			}

			routes = append(routes, *route)
		}
	}

	return routes
}

// Update updates the network. Accepts notification boolean indicating if this update request is coming from a
// cluster notification, in which case do not update the database, just apply local changes needed.
func (n *ovn) Update(newNetwork api.NetworkPut, targetNode string, clientType request.ClientType) error {
	n.logger.Debug("Update", logger.Ctx{"clientType": clientType, "newNetwork": newNetwork})

	err := n.populateAutoConfig(newNetwork.Config)
	if err != nil {
		return fmt.Errorf("Failed generating auto config: %w", err)
	}

	dbUpdateNeeded, changedKeys, oldNetwork, err := n.configChanged(newNetwork)
	if err != nil {
		return err
	}

	if clientType == request.ClientTypeNotifier {
		//  We notify members before database updates so we should apply new config first.
		n.config = newNetwork.Config

		// The parent may have changed, so refresh from the incoming config.
		err = n.refreshParent(n.config)
		if err != nil {
			n.logger.Warn("Failed refreshing parent network relationship", logger.Ctx{"err": err})
		}

		// Reload BGP on notifications, replace old config.
		err = n.bgpSetup(oldNetwork.Config)
		if err != nil {
			return err
		}

		err = n.forwardBGPSetupPrefixes()
		if err != nil {
			return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
		}

		err = n.loadBalancerBGPSetupPrefixes()
		if err != nil {
			return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
		}

		if len(n.getTunnelsFromChangedKeys(changedKeys)) > 0 {
			err = n.updateTunnels(newNetwork.Config, changedKeys, false)
			if err != nil {
				return err
			}
		}

		return nil
	}

	if !dbUpdateNeeded {
		return nil // Nothing changed.
	}

	// If the network as a whole has not had any previous creation attempts, or the node itself is still
	// pending, then don't apply the new settings to the node, just to the database record (ready for the
	// actual global create request to be initiated).
	if n.Status() == api.NetworkStatusPending || n.LocalStatus() == api.NetworkStatusPending {
		return n.update(newNetwork, targetNode, clientType, cluster.NotifyAll)
	}

	// Ensure that tunnels and uplink changes use NotifyAll, other changes can proceed with online members.
	notifyPolicy := cluster.NotifyAlive
	if slices.Contains(changedKeys, "network") || len(n.getTunnelsFromChangedKeys(changedKeys)) > 0 {
		notifyPolicy = cluster.NotifyAll
	}

	reverter := revert.New()
	defer reverter.Fail()

	// The parent network owning our logical router before the change, kept around so
	// its policies can be refreshed once we are no longer one of its networks.
	var parentOldNet *ovn

	// The parent network whose logical router we joined during this update, captured
	// so the revert can remove anything we applied to it.
	var parentNewNet *ovn

	listenersDetached := false

	// Define a function which reverts everything.
	reverter.Add(func() {
		// Remove the listeners from whichever router has them.
		if listenersDetached {
			_ = n.detachListeners()
		}

		// Remove what we applied to the logical router we joined before reverting the config.
		if parentNewNet != nil {
			_ = n.deleteRouterNetworkConfig()
		}

		// Reset changes to all nodes and database.
		_ = n.update(oldNetwork, targetNode, clientType, notifyPolicy)

		// Refresh the policies of the logical router we joined so any leftover references are removed.
		if parentNewNet != nil {
			_ = parentNewNet.logicalRouterPolicySetup(n.ovnnb)
		}

		// Reset any change that was made to logical network.
		if clientType == request.ClientTypeNormal {
			_ = n.refreshParent(n.config)
			_ = n.setup(true)

			// Setup doesn't disconnect from an uplink, so remove what a failed move to one left behind.
			if n.parentID == 0 && n.config["network"] == "none" {
				_ = n.deleteRouterUplinkConfig()
			}

			if listenersDetached {
				_ = n.attachListeners()
			}

			if parentOldNet != nil {
				_ = n.peerRebuild()
			}

			// Drop our subnets from the peers of the parent we joined.
			if parentNewNet != nil {
				_ = parentNewNet.peerRebuild()
			}
		}

		_ = n.Start()
	})

	parentChanged := slices.Contains(changedKeys, "parent")
	oldParent := oldNetwork.Config["parent"]
	newParent := newNetwork.Config["parent"]

	// Refuse to reparent a network that is still in use.
	if parentChanged && oldParent != newParent {
		err = n.checkReparentAllowed()
		if err != nil {
			return err
		}

		err = n.validateListenersForParent(newNetwork.Config)
		if err != nil {
			return err
		}

		// Move the listeners to the new logical router.
		err = n.detachListeners()
		if err != nil {
			return err
		}

		listenersDetached = true
	}

	// Stop network before new config applied if uplink network is changing.
	if slices.Contains(changedKeys, "network") {
		err = n.Stop()
		if err != nil {
			return err
		}

		// Remove volatile keys associated with old network in new config, unless explicitly changed.
		for _, key := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
			if newNetwork.Config[key] == oldNetwork.Config[key] {
				delete(newNetwork.Config, key)
			}
		}
	}

	// When the parent is changing, detach from the logical router we are attached to
	// before the new config is applied.
	if parentChanged && oldParent != "" {
		// Remove our ports, routes and NAT rules from the old parent's logical router.
		err = n.deleteRouterNetworkConfig()
		if err != nil {
			return err
		}

		// Remember the old parent so we can refresh its policies once the config has changed.
		parentOldNet, err = n.parentNetwork()
		if err != nil {
			return err
		}
	}

	// Tear down our own logical router and anything tied to it when becoming a child network.
	if parentChanged && oldParent == "" && newParent != "" {
		err = n.ovnnb.DeleteLogicalRouter(context.TODO(), n.getRouterName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}

		err = n.ovnnb.DeleteLogicalSwitch(context.TODO(), n.getExtSwitchName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}

		err = n.ovnnb.DeleteChassisGroup(context.TODO(), n.getChassisGroupName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}
	}

	// Take our own logical router off the uplink before its addresses there are released.
	if oldParent == "" && newParent == "" && slices.Contains(changedKeys, "network") && newNetwork.Config["network"] == "none" {
		err = n.deleteRouterUplinkConfig()
		if err != nil {
			return err
		}
	}

	// Apply changes to all nodes and database.
	err = n.update(newNetwork, targetNode, clientType, notifyPolicy)
	if err != nil {
		return err
	}

	// Reload the parent relationship now that the config has been applied so the logical
	// network is (re)created against the correct router.
	err = n.refreshParent(n.config)
	if err != nil {
		return err
	}

	// Capture the parent we joined so the revert can clean up after us if needed.
	if newParent != "" {
		parentNewNet, err = n.parentNetwork()
		if err != nil {
			return err
		}
	}

	// Re-apply the policies of the parent network we left, as we are no longer one of the
	// networks sharing its logical router.
	if parentOldNet != nil && clientType == request.ClientTypeNormal {
		err = parentOldNet.logicalRouterPolicySetup(n.ovnnb)
		if err != nil {
			return err
		}
	}

	// Re-setup the logical network after config applied if needed.
	if len(changedKeys) > 0 && clientType == request.ClientTypeNormal {
		err = n.deleteStaleRouterSNAT(oldNetwork.Config, newNetwork.Config)
		if err != nil {
			return err
		}

		err = n.deleteStaleRouterNATAddressARPProxy(oldNetwork.Config, newNetwork.Config)
		if err != nil {
			return err
		}

		err = n.setup(true)
		if err != nil {
			return err
		}

		if listenersDetached {
			err = n.attachListeners()
			if err != nil {
				return err
			}
		}

		// Our subnets are routed by the peers of the parents we joined and left.
		if parentChanged && parentNewNet != nil {
			err = n.peerRebuild()
			if err != nil {
				return err
			}
		}

		if parentOldNet != nil {
			err = parentOldNet.peerRebuild()
			if err != nil {
				return err
			}
		}

		// Any child network shares our logical router, so re-apply those that are affected by the change.
		routerKeys := []string{"network", "bridge.hwaddr", "ipv4.nat.address", "ipv6.nat.address", ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6}
		if slices.ContainsFunc(changedKeys, func(key string) bool { return slices.Contains(routerKeys, key) }) {
			var children []*ovn

			children, err = n.childNetworks()
			if err != nil {
				return err
			}

			for _, child := range children {
				err = child.setup(true)
				if err != nil {
					return fmt.Errorf("Failed updating child network %q: %w", child.Name(), err)
				}
			}
		}

		// Work out which ACLs have been added and removed.
		oldACLs := util.SplitNTrimSpace(oldNetwork.Config["security.acls"], ",", -1, true)
		newACLs := util.SplitNTrimSpace(newNetwork.Config["security.acls"], ",", -1, true)
		removedACLs := []string{}
		for _, oldACL := range oldACLs {
			if !slices.Contains(newACLs, oldACL) {
				removedACLs = append(removedACLs, oldACL)
			}
		}

		addedACLs := []string{}
		for _, newACL := range newACLs {
			if !slices.Contains(oldACLs, newACL) {
				addedACLs = append(addedACLs, newACL)
			}
		}

		// Detect if network default rule config has changed.
		defaultRuleKeys := []string{"security.acls.default.ingress.action", "security.acls.default.egress.action", "security.acls.default.ingress.logged", "security.acls.default.egress.logged"}
		changedDefaultRuleKeys := []string{}
		for _, k := range defaultRuleKeys {
			if slices.Contains(changedKeys, k) {
				changedDefaultRuleKeys = append(changedDefaultRuleKeys, k)
			}
		}

		var aclNameIDs map[string]int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get map of ACL names to DB IDs (used for generating OVN port group names).
			acls, err := dbCluster.GetNetworkACLs(ctx, tx.Tx(), dbCluster.NetworkACLFilter{Project: &n.project})
			if err != nil {
				return err
			}

			aclNameIDs = make(map[string]int64, len(acls))
			for _, acl := range acls {
				aclNameIDs[acl.Name] = int64(acl.ID)
			}

			return nil
		})
		if err != nil {
			return fmt.Errorf("Failed getting network ACL IDs for security ACL update: %w", err)
		}

		addChangeSet := map[networkOVN.OVNPortGroup][]networkOVN.OVNSwitchPortUUID{}
		removeChangeSet := map[networkOVN.OVNPortGroup][]networkOVN.OVNSwitchPortUUID{}

		// Get list of active switch ports (avoids repeated querying of OVN NB).
		activePorts, err := n.ovnnb.GetLogicalSwitchActivePorts(context.TODO(), n.getIntSwitchName())
		if err != nil {
			return fmt.Errorf("Failed getting active ports: %w", err)
		}

		aclConfigChanged := len(addedACLs) > 0 || len(removedACLs) > 0 || len(changedDefaultRuleKeys) > 0

		var localNICRoutes []net.IPNet

		// Apply ACL changes to running instance NICs that use this network.
		err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
			nicACLs := util.SplitNTrimSpace(nicConfig["security.acls"], ",", -1, true)

			// Get logical port UUID and name.
			instancePortName := n.getInstanceDevicePortName(inst.Config["volatile.uuid"], nicName)

			portUUID, found := activePorts[instancePortName]
			if !found {
				return nil // No need to update a port that isn't started yet.
			}

			// Apply security ACL and default rule changes.
			if aclConfigChanged {
				// Update relevant address sets and Remove from removedACL.
				if len(addedACLs) > 0 {
					cleanup, err := addressset.OVNEnsureAddressSetsViaACLs(n.state, n.logger, n.ovnnb, n.Project(), addedACLs)
					if err != nil {
						return fmt.Errorf("Failed ensuring address sets for added ACLs are configured in OVN for network: %w", err)
					}

					reverter.Add(cleanup)
				}

				if len(removedACLs) > 0 {
					err = addressset.OVNDeleteAddressSetsViaACLs(n.state, n.logger, n.ovnnb, n.Project(), removedACLs, &api.Network{Name: n.name}, "", newACLs...)
					if err != nil {
						return fmt.Errorf("Failed to delete address set for removed ACLs are configured in OVN for network: %w", err)
					}
				}

				ingressAction, ingressLogged := n.instanceDeviceACLDefaults(nicConfig, "ingress")
				egressAction, egressLogged := n.instanceDeviceACLDefaults(nicConfig, "egress")

				// Check whether we need to add any of the new ACLs to the NIC.
				for _, addedACL := range addedACLs {
					if slices.Contains(nicACLs, addedACL) {
						continue // NIC already has this ACL applied directly, so no need to add.
					}

					aclID, found := aclNameIDs[addedACL]
					if !found {
						return fmt.Errorf("Cannot find security ACL ID for %q", addedACL)
					}

					directionalPortGroups := acl.OVNACLDirectionalPortGroups(aclID)
					// Add NIC port to ACL port group.
					var ingressPortGroupName networkOVN.OVNPortGroup
					if ingressAction == "allow" {
						ingressPortGroupName = directionalPortGroups.IngressReversed
					} else {
						ingressPortGroupName = directionalPortGroups.Ingress
					}

					acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, ingressPortGroupName)
					n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": addedACL, "portGroup": ingressPortGroupName, "port": instancePortName})

					var egressPortGroupName networkOVN.OVNPortGroup
					if egressAction == "allow" {
						egressPortGroupName = directionalPortGroups.EgressReversed
					} else {
						egressPortGroupName = directionalPortGroups.Egress
					}

					acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, egressPortGroupName)
					n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": addedACL, "portGroup": egressPortGroupName, "port": instancePortName})
					acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, directionalPortGroups.All)
					n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": addedACL, "portGroup": directionalPortGroups.All, "port": instancePortName})
				}

				// Check whether we need to remove any of the removed ACLs from the NIC.
				for _, removedACL := range removedACLs {
					if slices.Contains(nicACLs, removedACL) {
						continue // NIC still has this ACL applied directly, so don't remove.
					}

					aclID, found := aclNameIDs[removedACL]
					if !found {
						return fmt.Errorf("Cannot find security ACL ID for %q", removedACL)
					}

					// Remove NIC port from ACL port group.
					directionalPortGroups := acl.OVNACLDirectionalPortGroups(aclID)
					directionalPortGroups.AddToChangeSet(portUUID, removeChangeSet)
					n.logger.Debug("Scheduled logical port for ACL port group removal", logger.Ctx{"networkACL": removedACL, "portGroup": directionalPortGroups.Ingress, "port": instancePortName})
				}

				// If there are no ACLs being applied to the NIC (either from network or NIC) then
				// we should remove the default rule from the NIC.
				if len(newACLs) <= 0 && len(nicACLs) <= 0 {
					err = n.ovnnb.ClearPortGroupPortACLRules(context.TODO(), acl.OVNIntSwitchPortGroupName(n.ID()), instancePortName)
					if err != nil {
						return fmt.Errorf("Failed clearing OVN default ACL rules for instance NIC: %w", err)
					}

					n.logger.Debug("Cleared NIC default rules", logger.Ctx{"port": instancePortName})
				} else {
					defaultRuleChange := false

					// If there are ACLs being applied, then decide if the default rule config
					// has changed materially for the NIC and update it if needed.
					for _, k := range changedDefaultRuleKeys {
						// The NIC can't override the action of a network with ACLs.
						_, found := nicConfig[k]
						if found && (len(newACLs) == 0 || !strings.HasSuffix(k, ".action")) {
							continue // Skip if changed key is overridden in NIC.
						}

						defaultRuleChange = true
						break
					}

					// The action set on the NIC starts or stops being used as the network gets or loses its ACLs.
					if (len(oldACLs) == 0) != (len(newACLs) == 0) && (nicConfig["security.acls.default.ingress.action"] != "" || nicConfig["security.acls.default.egress.action"] != "") {
						defaultRuleChange = true
					}

					// If the default rule config has changed materially for this NIC or the
					// network previously didn't have any ACLs applied and now does, then add
					// the default rule to the NIC.
					if defaultRuleChange || len(oldACLs) <= 0 {
						// Set the automatic default ACL rule for the port.
						logPrefix := fmt.Sprintf("%s-%s", inst.Config["volatile.uuid"], nicName)
						err = acl.OVNApplyInstanceNICDefaultRules(n.ovnnb, acl.OVNIntSwitchPortGroupName(n.ID()), logPrefix, instancePortName, ingressAction, ingressLogged, egressAction, egressLogged)
						if err != nil {
							return fmt.Errorf("Failed applying OVN default ACL rules for instance NIC: %w", err)
						}

						n.logger.Debug("Set NIC default rule", logger.Ctx{"port": instancePortName, "ingressAction": ingressAction, "ingressLogged": ingressLogged, "egressAction": egressAction, "egressLogged": egressLogged})
					}

					// Move the NIC port to the ACL port groups matching its new default actions.
					if defaultRuleChange {
						portACLs := slices.Clone(nicACLs)
						for _, newACL := range newACLs {
							// The added ACLs have been scheduled above.
							if !slices.Contains(portACLs, newACL) && !slices.Contains(addedACLs, newACL) {
								portACLs = append(portACLs, newACL)
							}
						}

						for _, portACL := range portACLs {
							aclID, found := aclNameIDs[portACL]
							if !found {
								return fmt.Errorf("Cannot find security ACL ID for %q", portACL)
							}

							directionalPortGroups := acl.OVNACLDirectionalPortGroups(aclID)

							if ingressAction == "allow" {
								acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, directionalPortGroups.IngressReversed)
								acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, directionalPortGroups.Ingress)
							} else {
								acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, directionalPortGroups.Ingress)
								acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, directionalPortGroups.IngressReversed)
							}

							if egressAction == "allow" {
								acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, directionalPortGroups.EgressReversed)
								acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, directionalPortGroups.Egress)
							} else {
								acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, directionalPortGroups.Egress)
								acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, directionalPortGroups.EgressReversed)
							}

							n.logger.Debug("Scheduled logical port for ACL port group move", logger.Ctx{"networkACL": portACL, "port": instancePortName, "ingressAction": ingressAction, "egressAction": egressAction})
						}
					}
				}
			}

			// Add NIC routes to list.
			localNICRoutes = append(localNICRoutes, n.instanceNICGetRoutes(nicConfig)...)

			return nil
		})
		if err != nil {
			return err
		}

		// Apply add/remove changesets.
		if len(addChangeSet) > 0 || len(removeChangeSet) > 0 {
			n.logger.Debug("Applying ACL port group member change sets")
			err = n.ovnnb.UpdatePortGroupMembers(context.TODO(), addChangeSet, removeChangeSet)
			if err != nil {
				return fmt.Errorf("Failed applying OVN port group member change sets for instance NIC: %w", err)
			}
		}

		// Check if any of the removed ACLs should have any unused port groups deleted.
		if len(removedACLs) > 0 {
			err = acl.OVNPortGroupDeleteIfUnused(n.state, n.logger, n.ovnnb, n.project, &api.Network{Name: n.name}, "", newACLs...)
			if err != nil {
				return fmt.Errorf("Failed removing unused OVN port groups: %w", err)
			}
		}

		// Ensure all active NIC routes are present in internal switch's address set.
		err = n.ovnnb.UpdateAddressSetAdd(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), localNICRoutes...)
		if err != nil {
			return fmt.Errorf("Failed adding active NIC routes to switch address set: %w", err)
		}

		// Remove any old unused subnet addresses from the internal switch's address set.
		rebuildPeers := false
		for _, key := range []string{"ipv4.address", "ipv6.address"} {
			if slices.Contains(changedKeys, key) {
				rebuildPeers = true
				_, oldRouterIntPortIPNet, _ := net.ParseCIDR(oldNetwork.Config[key])
				if oldRouterIntPortIPNet != nil {
					err = n.ovnnb.UpdateAddressSetRemove(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), *oldRouterIntPortIPNet)
					if err != nil {
						return fmt.Errorf("Failed removing old network subnet %q from switch address set: %w", oldRouterIntPortIPNet.String(), err)
					}
				}
			}
		}

		if rebuildPeers {
			// Rebuild peering config.
			err = n.peerRebuild()
			if err != nil {
				return err
			}
		}
	}

	// If uplink network is changing, start network after config applied.
	if slices.Contains(changedKeys, "network") {
		err = n.Start()
		if err != nil {
			return err
		}

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).UpdateNetwork(n.name, newNetwork, "")
		})
		if err != nil {
			return err
		}
	} else {
		// Setup BGP.
		err = n.bgpSetup(oldNetwork.Config)
		if err != nil {
			return err
		}
	}

	err = n.loadBalancerBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	err = n.updateTunnels(newNetwork.Config, changedKeys, false)
	if err != nil {
		return err
	}

	if len(n.getTunnelsFromChangedKeys(changedKeys)) > 0 {
		// Notify all other members about tunnels configuration change.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).UpdateNetwork(n.name, newNetwork, "")
		})
		if err != nil {
			return err
		}
	}

	// Delete any address set that is unused
	err = addressset.OVNAddressSetsDeleteIfUnused(n.state, n.logger, n.ovnnb, n.Project())
	if err != nil {
		return fmt.Errorf("Failed removing unused OVN address sets: %w", err)
	}

	reverter.Success()
	return nil
}

// getInstanceDevicePortName returns the switch port name to use for an instance device.
func (n *ovn) getInstanceDevicePortName(instanceUUID string, deviceName string) networkOVN.OVNSwitchPort {
	return networkOVN.OVNSwitchPort(fmt.Sprintf("%s-%s-%s", n.getIntSwitchInstancePortPrefix(), instanceUUID, deviceName))
}

// instanceDevicePortSecurity returns the OVN port security entries for an instance NIC (nil if filtering is disabled).
func (n *ovn) instanceDevicePortSecurity(devConfig deviceConfig.Device, mac net.HardwareAddr, ipv4 net.IP, ipv6 net.IP, routes []*net.IPNet) []string {
	filterIPv4 := util.IsTrue(devConfig["security.ipv4_filtering"])
	filterIPv6 := util.IsTrue(devConfig["security.ipv6_filtering"])

	if !filterIPv4 && !filterIPv6 && !util.IsTrue(devConfig["security.mac_filtering"]) {
		return nil
	}

	entry := []string{mac.String()}

	// OVN blocks an IP family entirely once the other family is listed, so an unfiltered family gets a wildcard.
	if filterIPv4 {
		if ipv4 != nil {
			entry = append(entry, ipv4.String())
		}

		for _, route := range routes {
			if route.IP.To4() != nil {
				entry = append(entry, route.String())
			}
		}
	} else if filterIPv6 {
		entry = append(entry, "0.0.0.0/0")
	}

	if filterIPv6 {
		if ipv6 != nil {
			entry = append(entry, ipv6.String())
		}

		for _, route := range routes {
			if route.IP.To4() == nil {
				entry = append(entry, route.String())
			}
		}
	} else if filterIPv4 {
		entry = append(entry, "::/0")
	}

	// OVN treats a MAC-only entry as allowing any IP, so list the unusable 0.0.0.0 source to block all IP traffic.
	if filterIPv4 && filterIPv6 && len(entry) == 1 {
		entry = append(entry, "0.0.0.0")
	}

	return []string{strings.Join(entry, " ")}
}

// instanceDevicePortRoutesParse parses the instance NIC device config for internal routes and external routes.
func (n *ovn) instanceDevicePortRoutesParse(devConfig map[string]string) ([]*net.IPNet, []*net.IPNet, error) {
	var err error

	internalRoutes := []*net.IPNet{}
	for _, key := range []string{"ipv4.routes", "ipv6.routes"} {
		if devConfig[key] == "" {
			continue
		}

		internalRoutes, err = SubnetParseAppend(internalRoutes, util.SplitNTrimSpace(devConfig[key], ",", -1, false)...)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid %q value: %w", key, err)
		}
	}

	externalRoutes := []*net.IPNet{}
	for _, key := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
		if devConfig[key] == "" {
			continue
		}

		externalRoutes, err = SubnetParseAppend(externalRoutes, util.SplitNTrimSpace(devConfig[key], ",", -1, false)...)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid %q value: %w", key, err)
		}
	}

	return internalRoutes, externalRoutes, nil
}

// instanceDeviceStoredConfigs returns the configs already stored for a NIC name on this network.
// This covers the NICs of all instances in the project when no instance is supplied, as device validation
// doesn't always know its instance. An instance still being created never counts as it is recorded before validation.
func (n *ovn) instanceDeviceStoredConfigs(instanceProject string, deviceInstance instance.Instance, deviceName string) ([]map[string]string, error) {
	var stored []map[string]string

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			if deviceInstance != nil && inst.Name != deviceInstance.Name() {
				return nil
			}

			instOp := operationlock.Get(inst.Project, inst.Name)
			if instOp != nil && instOp.Action() == operationlock.ActionCreate {
				return nil
			}

			devConfig, found := db.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)[deviceName]
			if !found || devConfig["type"] != "nic" || devConfig["network"] != n.name {
				return nil
			}

			if project.NetworkProjectForNameFromRecord(&p, devConfig["network"]) != n.project {
				return nil
			}

			stored = append(stored, devConfig)

			return nil
		}, dbCluster.InstanceFilter{Project: &instanceProject})
	})
	if err != nil {
		return nil, fmt.Errorf("Failed loading the instances of project %q: %w", instanceProject, err)
	}

	return stored, nil
}

// instanceDeviceStoredExternals returns the external addresses and routes already stored for a NIC name on this network.
func (n *ovn) instanceDeviceStoredExternals(instanceProject string, deviceInstance instance.Instance, deviceName string) (map[string]struct{}, error) {
	devConfigs, err := n.instanceDeviceStoredConfigs(instanceProject, deviceInstance, deviceName)
	if err != nil {
		return nil, err
	}

	stored := map[string]struct{}{}
	for _, devConfig := range devConfigs {
		for _, key := range []string{"ipv4.address.external", "ipv6.address.external"} {
			address := net.ParseIP(devConfig[key])
			if address != nil {
				stored[address.String()] = struct{}{}
			}
		}

		for _, key := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
			for _, cidr := range util.SplitNTrimSpace(devConfig[key], ",", -1, true) {
				_, ipNet, _ := net.ParseCIDR(cidr)
				if ipNet != nil {
					stored[ipNet.String()] = struct{}{}
				}
			}
		}
	}

	return stored, nil
}

// InstanceDevicePortValidateExternalAddress validates the external address for an OVN instance port.
func (n *ovn) InstanceDevicePortValidateExternalAddress(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, externalAddress net.IP) error {
	if util.IsFalseOrEmpty(instanceProject.Config["restricted"]) {
		return nil
	}

	// Without restricted.networks.subnets, a restricted project only keeps the external addresses it already has.
	if projectExternalSubnetsBlocked(&instanceProject) {
		stored, err := n.instanceDeviceStoredExternals(instanceProject.Name, deviceInstance, deviceName)
		if err != nil {
			return err
		}

		_, found := stored[externalAddress.String()]
		if found {
			return nil
		}

		return fmt.Errorf("External address %q requires the project to have restricted.networks.subnets set", externalAddress.String())
	}

	// Forwards were validated against our own project when created.
	if instanceProject.Name == n.project {
		return nil
	}

	// A restricted project using a network from another project only gets its allocated subnets.
	projectRestrictedSubnets, err := n.projectRestrictedSubnets(&instanceProject, n.UplinkName())
	if err != nil {
		return err
	}

	for _, projectRestrictedSubnet := range projectRestrictedSubnets {
		if SubnetContainsIP(projectRestrictedSubnet, externalAddress) {
			return nil
		}
	}

	return fmt.Errorf("Project doesn't contain %q in its restricted uplink subnets (restricted.networks.subnets)", externalAddress.String())
}

// InstanceDevicePortValidateExternalRoutes validates the external routes for an OVN instance port.
// An empty device name leaves all of the instance's own NICs out of the overlap checks.
func (n *ovn) InstanceDevicePortValidateExternalRoutes(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, portExternalRoutes []*net.IPNet) error {
	if n.UplinkName() == "none" {
		return nil
	}

	var p *api.Project
	var uplink *api.Network

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get uplink routes.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.UplinkName())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load uplink network %q: %w", n.UplinkName(), err)
	}

	// Check port's external routes are sufficiently small when using l2proxy ingress mode on uplink.
	if slices.Contains([]string{"l2proxy", ""}, uplink.Config["ovn.ingress_mode"]) {
		for _, portExternalRoute := range portExternalRoutes {
			rOnes, rBits := portExternalRoute.Mask.Size()
			if rBits > 32 && rOnes < 122 {
				return fmt.Errorf("External route %q is too large. Maximum size for IPv6 external route is /122", portExternalRoute.String())
			} else if rOnes < 26 {
				return fmt.Errorf("External route %q is too large. Maximum size for IPv4 external route is /26", portExternalRoute.String())
			}
		}
	}

	// Load the project to get uplink network restrictions.
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = project.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(n.UplinkName())
	if err != nil {
		return err
	}

	relatedNames, err := n.relatedNetworkNames(n.config)
	if err != nil {
		return err
	}

	// Get project restricted routes.
	projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, n.UplinkName())
	if err != nil {
		return err
	}

	// Get the restricted routes of the instance's project when it uses a network from another project.
	var instanceProjectRestrictedSubnets []*net.IPNet
	if instanceProject.Name != n.project {
		instanceProjectRestrictedSubnets, err = n.projectRestrictedSubnets(&instanceProject, n.UplinkName())
		if err != nil {
			return err
		}
	}

	// Without restricted.networks.subnets, a restricted project only keeps the external routes it already has.
	var storedRoutes map[string]struct{}
	if projectExternalSubnetsBlocked(p) || projectExternalSubnetsBlocked(&instanceProject) {
		storedRoutes, err = n.instanceDeviceStoredExternals(instanceProject.Name, deviceInstance, deviceName)
		if err != nil {
			return err
		}
	}

	otherRouterIPs, err := n.otherRouterAddresses(n.UplinkName(), relatedNames)
	if err != nil {
		return err
	}

	// A restricted project using a network from another project can't take over its SNAT addresses.
	snatAddressesAllowed := instanceProject.Name == n.project || util.IsFalseOrEmpty(instanceProject.Config["restricted"])

	// Check if uplink has routed ingress anycast mode enabled, as this relaxes the overlap checks.
	ipv4UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv4(uplink)
	ipv6UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv6(uplink)

	for _, portExternalRoute := range portExternalRoutes {
		// Check the external port route is allowed within both the uplink's external routes and any
		// project restricted subnets.
		_, isStored := storedRoutes[portExternalRoute.String()]

		allowedSubnets := projectRestrictedSubnets
		if isStored && projectExternalSubnetsBlocked(p) {
			allowedSubnets = nil
		}

		err = n.validateExternalSubnet(uplink, allowedSubnets, portExternalRoute)
		if err != nil {
			return err
		}

		// Check the external port route is allowed within the instance project's restricted subnets too.
		if instanceProjectRestrictedSubnets != nil && (!isStored || !projectExternalSubnetsBlocked(&instanceProject)) {
			err = n.validateExternalSubnet(uplink, instanceProjectRestrictedSubnets, portExternalRoute)
			if err != nil {
				return err
			}
		}

		// Skip overlap checks if the external route's protocol has anycast mode enabled on the uplink.
		if portExternalRoute.IP.To4() == nil {
			if ipv6UplinkAnycast {
				continue
			}
		} else if ipv4UplinkAnycast {
			continue
		}

		if subnetContainsAnyIP(portExternalRoute, otherRouterIPs) {
			return fmt.Errorf("External subnet %q overlaps with another network or NIC", portExternalRoute.String())
		}

		// Check the external port route doesn't fall within any existing OVN network external subnets.
		for _, externalSubnetUser := range externalSubnetsInUse {
			// Skip the SNAT addresses of the networks sharing our logical router (as they can be used for NICs in those networks).
			if snatAddressesAllowed && externalSubnetUser.usageType == subnetUsageNetworkSNAT && slices.Contains(relatedNames, ovnRelatedNetwork{project: externalSubnetUser.networkProject, name: externalSubnetUser.networkName}) {
				continue
			}

			if deviceInstance == nil {
				// Skip checking instance devices during profile validation, only do this when
				// an instance is supplied.
				if externalSubnetUser.instanceDevice != "" {
					continue
				}
			} else {
				// Skip our own NIC device.
				if externalSubnetUser.instanceProject == deviceInstance.Project().Name && externalSubnetUser.instanceName == deviceInstance.Name() && (deviceName == "" || externalSubnetUser.instanceDevice == deviceName) {
					continue
				}
			}

			if SubnetContains(&externalSubnetUser.subnet, portExternalRoute) || SubnetContains(portExternalRoute, &externalSubnetUser.subnet) {
				// This error is purposefully vague so that it doesn't reveal any names of
				// resources potentially outside of the network's project.
				return fmt.Errorf("External subnet %q overlaps with another network or NIC", portExternalRoute.String())
			}
		}
	}

	return nil
}

// InstanceDevicePortValidateAddresses checks that no other port on the internal switch holds the NIC's addresses.
// Returns api.StatusError with status code set to http.StatusConflict if conflicting address found.
func (n *ovn) InstanceDevicePortValidateAddresses(instanceUUID string, deviceName string, devConfig deviceConfig.Device) error {
	addresses := make([]net.IP, 0, 3)
	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		address := net.ParseIP(devConfig[key])
		if address != nil {
			addresses = append(addresses, address)
		}
	}

	// Without a static IPv6 address the port gets the EUI64 one (generated by us or allocated by OVN).
	_, routerIntPortIPv6Net, _ := n.parseRouterIntPortIPv6Net()
	mac, _ := net.ParseMAC(devConfig["hwaddr"])
	if devConfig["ipv6.address"] == "" && routerIntPortIPv6Net != nil && mac != nil {
		eui64IP, err := eui64.ParseMAC(routerIntPortIPv6Net.IP, mac)
		if err == nil {
			addresses = append(addresses, eui64IP)
		}
	}

	if len(addresses) == 0 {
		return nil
	}

	// The ports also have the dynamic and generated addresses that aren't part of the NIC configs.
	existingPortIPs, err := n.ovnnb.GetLogicalSwitchIPs(context.TODO(), n.getIntSwitchName())
	if err != nil {
		return fmt.Errorf("Failed getting existing switch port IPs: %w", err)
	}

	instancePortName := n.getInstanceDevicePortName(instanceUUID, deviceName)
	for portName, ips := range existingPortIPs {
		// Skip our own port (this allows for its dynamic addresses to be made static).
		if portName == instancePortName {
			continue
		}

		for _, address := range addresses {
			if IPInSlice(address, ips) {
				return api.StatusErrorf(http.StatusConflict, "IP address %q already in use on another NIC", address.String())
			}
		}
	}

	return nil
}

// instanceDevicePortOpts derives the logical switch port options for an instance NIC device.
func (n *ovn) instanceDevicePortOpts(instanceUUID string, deviceName string, devConfig deviceConfig.Device, ipv4 string, ipv6 string, enabled bool, location string) (*networkOVN.OVNSwitchPortOpts, error) {
	mac, err := net.ParseMAC(devConfig["hwaddr"])
	if err != nil {
		return nil, err
	}

	dhcpv4Subnet := n.DHCPv4Subnet()
	dhcpv6Subnet := n.DHCPv6Subnet()
	var dhcpV4UUID, dhcpV6UUID networkOVN.OVNDHCPOptionsUUID

	if dhcpv4Subnet != nil || dhcpv6Subnet != nil {
		dhcpV4UUID, dhcpV6UUID, err = n.getDhcpOptionUUIDs()
		if err != nil {
			return nil, err
		}
	}

	if dhcpv4Subnet != nil && dhcpV4UUID == "" {
		return nil, fmt.Errorf("Could not find DHCPv4 options for instance port for subnet %q", dhcpv4Subnet.String())
	}

	if dhcpv6Subnet != nil {
		if dhcpV6UUID == "" {
			return nil, fmt.Errorf("Could not find DHCPv6 options for instance port for subnet %q", dhcpv6Subnet.String())
		}

		// If port isn't going to have fully dynamic IPs allocated by OVN, and instead only static
		// IPv4 addresses have been added, then add an EUI64 static IPv6 address so that the switch
		// port has an IPv6 address that will be used to generate a DNS record. This works around a
		// limitation in OVN that prevents us requesting dynamic IPv6 address allocation when
		// static IPv4 allocation is used.
		if ipv4 != "" && ipv6 == "" {
			eui64IP, err := eui64.ParseMAC(dhcpv6Subnet.IP, mac)
			if err != nil {
				return nil, fmt.Errorf("Failed generating EUI64 for instance port %q: %w", mac.String(), err)
			}

			// Add EUI64 as the IPv6 address.
			ipv6 = eui64IP.String()
		}
	}

	var nestedPortParentName networkOVN.OVNSwitchPort
	var nestedPortVLAN uint16
	if devConfig["nested"] != "" {
		nestedPortParentName = n.getInstanceDevicePortName(instanceUUID, devConfig["nested"])
		nestedPortVLANInt64, err := strconv.ParseUint(devConfig["vlan"], 10, 16)
		if err != nil {
			return nil, fmt.Errorf("Invalid VLAN ID %q: %w", devConfig["vlan"], err)
		}

		nestedPortVLAN = uint16(nestedPortVLANInt64)
	}

	return &networkOVN.OVNSwitchPortOpts{
		DHCPv4OptsID: dhcpV4UUID,
		DHCPv6OptsID: dhcpV6UUID,
		MAC:          mac,
		IPV4:         ipv4,
		IPV6:         ipv6,
		Parent:       nestedPortParentName,
		VLAN:         nestedPortVLAN,
		Location:     location,
		Promiscuous:  util.IsTrue(devConfig["security.promiscuous"]),
		Enabled:      &enabled,
	}, nil
}

// InstanceDevicePortAdd creates the disabled logical switch port, empty DNS record and any DHCP
// reservations for an instance device port.
func (n *ovn) InstanceDevicePortAdd(instanceUUID string, deviceName string, devConfig deviceConfig.Device) error {
	if instanceUUID == "" {
		return errors.New("Instance UUID is required")
	}

	instancePortName := n.getInstanceDevicePortName(instanceUUID, deviceName)

	reverter := revert.New()
	defer reverter.Fail()

	dnsUUID, err := n.ovnnb.UpdateLogicalSwitchPortDNS(context.TODO(), n.getIntSwitchName(), instancePortName, "", nil)
	if err != nil {
		return fmt.Errorf("Failed adding DNS record: %w", err)
	}

	reverter.Add(func() {
		_ = n.ovnnb.DeleteLogicalSwitchPortDNS(context.TODO(), n.getIntSwitchName(), dnsUUID, true)
	})

	// If NIC has static IPv4 address then create a DHCPv4 reservation.
	if devConfig["ipv4.address"] != "" {
		ipAddress := net.ParseIP(devConfig["ipv4.address"])
		if ipAddress != nil {
			dhcpReservations, err := n.ovnnb.GetLogicalSwitchDHCPv4Revervations(context.TODO(), n.getIntSwitchName())
			if err != nil {
				return fmt.Errorf("Failed getting DHCPv4 reservations: %w", err)
			}

			if !n.hasDHCPv4Reservation(dhcpReservations, ipAddress) {
				dhcpReservations = append(dhcpReservations, iprange.Range{Start: ipAddress})
				err = n.ovnnb.UpdateLogicalSwitchDHCPv4Revervations(context.TODO(), n.getIntSwitchName(), dhcpReservations)
				if err != nil {
					return fmt.Errorf("Failed adding DHCPv4 reservation for %q: %w", ipAddress.String(), err)
				}
			}
		}
	}

	// Create the logical switch port in disabled state.
	portOpts, err := n.instanceDevicePortOpts(instanceUUID, deviceName, devConfig, devConfig["ipv4.address"], devConfig["ipv6.address"], false, "")
	if err != nil {
		return err
	}

	err = n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), instancePortName, portOpts, true)
	if err != nil {
		return err
	}

	reverter.Add(func() {
		_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), instancePortName)
	})

	reverter.Success()

	// Notify the DNS peers of the zone change.
	DNSNotifyZones(n.state, n.config)

	return nil
}

// hasDHCPv4Reservation returns whether IP is in the supplied reservation list.
func (n *ovn) hasDHCPv4Reservation(dhcpReservations []iprange.Range, ipAddress net.IP) bool {
	for _, dhcpReservation := range dhcpReservations {
		if dhcpReservation.Start.Equal(ipAddress) && dhcpReservation.End == nil {
			return true
		}
	}

	return false
}

// InstanceDevicePortStart sets up and enables an instance device port on the internal logical switch.
// Accepts a list of ACLs being removed from the NIC device (if called as part of a NIC update).
// Returns the logical switch port name and a list of IPs that were allocated to the port for DNS.
func (n *ovn) InstanceDevicePortStart(opts *OVNInstanceNICSetupOpts, securityACLsRemove []string) (networkOVN.OVNSwitchPort, []net.IP, error) {
	if opts.InstanceUUID == "" {
		return "", nil, errors.New("Instance UUID is required")
	}

	ipv4 := opts.DeviceConfig["ipv4.address"]
	ipv6 := opts.DeviceConfig["ipv6.address"]

	internalRoutes, externalRoutes, err := n.instanceDevicePortRoutesParse(opts.DeviceConfig)
	if err != nil {
		return "", nil, fmt.Errorf("Failed parsing NIC device routes: %w", err)
	}

	instancePortName := n.getInstanceDevicePortName(opts.InstanceUUID, opts.DeviceName)

	reverter := revert.New()
	defer reverter.Fail()

	// Check if the persistent port already exists (may be missing after an upgrade or database restore).
	existingPortUUID, err := n.ovnnb.GetLogicalSwitchPortUUID(context.TODO(), instancePortName)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return "", nil, err
	}

	portExists := existingPortUUID != ""

	// Get existing DHCPv4 static reservations.
	// This is used for both checking sticky DHCPv4 allocation availability and for ensuring static DHCP
	// reservations exist.
	dhcpReservations, err := n.ovnnb.GetLogicalSwitchDHCPv4Revervations(context.TODO(), n.getIntSwitchName())
	if err != nil {
		return "", nil, fmt.Errorf("Failed getting DHCPv4 reservations: %w", err)
	}

	dhcpv4Subnet := n.DHCPv4Subnet()
	dhcpv6Subnet := n.DHCPv6Subnet()

	// Sticky IPs are only needed when re-creating the port as an existing port keeps its allocation.
	if dhcpv4Subnet != nil && !portExists {
		// If using dynamic IPv4, look for previously used sticky IPs from the NIC's last state.
		var dhcpV4StickyIP net.IP
		if opts.DeviceConfig["ipv4.address"] == "" {
			for _, entry := range opts.LastStateIPs {
				if entry.To4() != nil && SubnetContainsIP(dhcpv4Subnet, entry) {
					dhcpV4StickyIP = entry
					break
				}
			}
		}

		// If a previously used IP has been found and its not one of the static IPs, then check if
		// the IP is available for use and if not then we can request this port use it statically.
		if dhcpV4StickyIP != nil && dhcpV4StickyIP.String() != ipv4 {
			// If the sticky IP isn't statically reserved, lets check its not used dynamically
			// on any active port.
			if !n.hasDHCPv4Reservation(dhcpReservations, dhcpV4StickyIP) {
				existingPortIPs, err := n.ovnnb.GetLogicalSwitchIPs(context.TODO(), n.getIntSwitchName())
				if err != nil {
					return "", nil, fmt.Errorf("Failed getting existing switch port IPs: %w", err)
				}

				found := false
				for _, ips := range existingPortIPs {
					if IPInSlice(dhcpV4StickyIP, ips) {
						found = true
						break // IP is in use with another port, so cannot use it.
					}
				}

				// If IP is not in use then request OVN use previously used IP for port.
				if !found {
					ipv4 = dhcpV4StickyIP.String()
				}
			}
		}
	}

	portOpts, err := n.instanceDevicePortOpts(opts.InstanceUUID, opts.DeviceName, opts.DeviceConfig, ipv4, ipv6, true, n.state.ServerName)
	if err != nil {
		return "", nil, err
	}

	// Pick up any address override from the port options (such as the EUI64 IPv6 address).
	ipv4 = portOpts.IPV4
	ipv6 = portOpts.IPV6

	// Create the port if missing, otherwise update its configuration, and enable it.
	err = n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), instancePortName, portOpts, true)
	if err != nil {
		return "", nil, err
	}

	reverter.Add(func() {
		if portExists {
			released, err := n.instanceDevicePortRelease(instancePortName)
			if err == nil && released {
				return
			}

			_ = n.ovnnb.UpdateLogicalSwitchPortEnabled(context.TODO(), instancePortName, false)
		} else {
			_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), instancePortName)
		}
	})

	// Add DNS records for port's IPs, and retrieve the IP addresses used.
	var dnsIPv4, dnsIPv6 net.IP
	dnsIPs := make([]net.IP, 0, 2)

	// checkAndStoreIP checks if the supplied IP is valid and can be used for a missing DNS IP.
	// If the found IP is needed, stores into the relevant dnsIPv{X} variable and into dnsIPs slice.
	checkAndStoreIP := func(ipAddress net.IP) {
		if ipAddress != nil {
			isV4 := ipAddress.To4() != nil
			if dnsIPv4 == nil && isV4 {
				dnsIPv4 = ipAddress
			} else if dnsIPv6 == nil && !isV4 {
				dnsIPv6 = ipAddress
			}

			dnsIPs = append(dnsIPs, ipAddress)
		}
	}

	// Populate DNS IP variables with any static IPs first before checking if we need to extract dynamic IPs.
	for _, staticIP := range []string{ipv4, ipv6} {
		if util.IsNoneOrEmpty(staticIP) {
			continue
		}

		checkAndStoreIP(net.ParseIP(staticIP))
	}

	// Get dynamic IPs for switch port if any IPs not assigned statically.
	if (ipv4 != "none" && dnsIPv4 == nil) || (ipv6 != "none" && dnsIPv6 == nil) {
		var dynamicIPs []net.IP

		// Retry a few times in case port has not yet allocated dynamic IPs.
		for range 40 {
			dynamicIPs, err = n.ovnnb.GetLogicalSwitchPortDynamicIPs(context.TODO(), instancePortName)
			if err == nil {
				if len(dynamicIPs) > 0 {
					break
				}
			} else if !errors.Is(err, ovsClient.ErrNotFound) {
				return "", nil, err
			}

			time.Sleep(250 * time.Millisecond)
		}

		for _, dynamicIP := range dynamicIPs {
			// Try and find the first IPv4 and IPv6 addresses from the dynamic address list.
			checkAndStoreIP(dynamicIP)
		}

		// Check, after considering all dynamic IPs, whether we have got the required ones.
		if (dnsIPv4 == nil && dhcpv4Subnet != nil) || (dnsIPv6 == nil && dhcpv6Subnet != nil) {
			return "", nil, errors.New("Insufficient dynamic addresses allocated")
		}
	}

	// Apply port security now that the port's addresses are known.
	portSecurity := n.instanceDevicePortSecurity(opts.DeviceConfig, portOpts.MAC, dnsIPv4, dnsIPv6, slices.Concat(internalRoutes, externalRoutes))
	err = n.ovnnb.UpdateLogicalSwitchPortSecurity(context.TODO(), instancePortName, portSecurity)
	if err != nil {
		return "", nil, fmt.Errorf("Failed setting port security: %w", err)
	}

	// Remove the NIC's own SNAT rules for external addresses it no longer uses.
	for _, extIP := range opts.RemovedExternalAddresses {
		for _, natType := range []string{"snat", "dnat_and_snat"} {
			err := n.ovnnb.DeleteLogicalRouterNATByIPs(context.TODO(), n.getRouterName(), natType, extIP, dnsIPs...)
			if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
				return "", nil, err
			}
		}
	}

	// Apply device specific external address if any.
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		// Check if the address is present.
		value := opts.DeviceConfig[fmt.Sprintf("%s.address.external", keyPrefix)]
		if value == "" {
			continue
		}

		// Get the NIC address for the family (static or dynamically allocated).
		var intIP net.IP
		if keyPrefix == "ipv4" {
			intIP = dnsIPv4
		} else {
			intIP = dnsIPv6
		}

		// Check if the family is configured.
		if intIP == nil {
			continue
		}

		intNet := IPToNet(intIP)

		// Parse the external address.
		extIP := net.ParseIP(value)
		if extIP == nil {
			return "", nil, fmt.Errorf("Invalid external address %q", value)
		}

		// Egress-only; paired network forward handles inbound (see forwardApplyDefaultTargetNAT).
		err = n.ovnnb.CreateLogicalRouterNAT(context.TODO(), n.getRouterName(), "snat", &intNet, extIP, nil, false, true)
		if err != nil {
			return "", nil, fmt.Errorf("Failed to add SNAT %q: %w", value, err)
		}

		reverter.Add(func() {
			_ = n.ovnnb.DeleteLogicalRouterNATByIPs(context.TODO(), n.getRouterName(), "snat", extIP, intIP)
		})
	}

	if n.config["dns.mode"] == "managed" || n.config["dns.mode"] == "" {
		dnsName := opts.DNSName
		if n.getDomainName() != "" {
			dnsName = fmt.Sprintf("%s.%s", opts.DNSName, n.getDomainName())
		}

		dnsUUID, err := n.ovnnb.UpdateLogicalSwitchPortDNS(context.TODO(), n.getIntSwitchName(), instancePortName, dnsName, dnsIPs)
		if err != nil {
			return "", nil, fmt.Errorf("Failed setting DNS for %q: %w", dnsName, err)
		}

		reverter.Add(func() {
			_ = n.ovnnb.DeleteLogicalSwitchPortDNS(context.TODO(), n.getIntSwitchName(), dnsUUID, false)
		})
	}

	// If NIC has static IPv4 address then ensure a DHCPv4 reservation exists.
	// Do this at start time as well as add time in case an instance was copied (causing a duplicate address
	// conflict at add time) which is later resolved by deleting the original instance, meaning a reservation needs to
	// be added when the copied instance next starts.
	if opts.DeviceConfig["ipv4.address"] != "" && dnsIPv4 != nil {
		if !n.hasDHCPv4Reservation(dhcpReservations, dnsIPv4) {
			dhcpReservations = append(dhcpReservations, iprange.Range{Start: dnsIPv4})
			err = n.ovnnb.UpdateLogicalSwitchDHCPv4Revervations(context.TODO(), n.getIntSwitchName(), dhcpReservations)
			if err != nil {
				return "", nil, fmt.Errorf("Failed adding DHCPv4 reservation for %q: %w", dnsIPv4.String(), err)
			}
		}
	}

	// Addresses to advertise on the uplink network using proxy ARP/NDP.
	var arpProxyIPNets []net.IPNet

	// Publish NIC's IPs on uplink network if NAT is disabled and using l2proxy ingress mode on uplink.
	if n.UplinkName() != "none" && slices.Contains([]string{"l2proxy", ""}, opts.UplinkConfig["ovn.ingress_mode"]) {
		for _, k := range []string{"ipv4.nat", "ipv6.nat"} {
			if util.IsTrue(n.config[k]) {
				continue
			}

			// Select the correct destination IP from the DNS records.
			var ipAddress net.IP
			switch k {
			case "ipv4.nat":
				ipAddress = dnsIPv4
			case "ipv6.nat":
				ipAddress = dnsIPv6
			}

			if ipAddress == nil {
				continue // No qualifying target IP from DNS records.
			}

			arpProxyIPNets = append(arpProxyIPNets, IPToNet(ipAddress))
		}
	}

	var routes []networkOVN.OVNRouterRoute

	// In l3only mode we add the instance port's IPs as static routes to the router.
	if util.IsTrue(n.config["ipv4.l3only"]) && dnsIPv4 != nil {
		ipNet := IPToNet(dnsIPv4)
		internalRoutes = append(internalRoutes, &ipNet)
	}

	if util.IsTrue(n.config["ipv6.l3only"]) && dnsIPv6 != nil {
		ipNet := IPToNet(dnsIPv6)
		internalRoutes = append(internalRoutes, &ipNet)
	}

	// Add each internal route (using the IPs set for DNS as target).
	for _, internalRoute := range internalRoutes {
		targetIP := dnsIPv4
		if internalRoute.IP.To4() == nil {
			targetIP = dnsIPv6
		}

		if targetIP == nil {
			return "", nil, fmt.Errorf("Cannot add static route for %q as target IP is not set", internalRoute.String())
		}

		routes = append(routes, networkOVN.OVNRouterRoute{
			Prefix:  *internalRoute,
			NextHop: targetIP,
			Port:    n.getRouterIntPortName(),
		})
	}

	// Add each external route (using the IPs set for DNS as target).
	for _, externalRoute := range externalRoutes {
		targetIP := dnsIPv4
		if externalRoute.IP.To4() == nil {
			targetIP = dnsIPv6
		}

		if targetIP == nil {
			return "", nil, fmt.Errorf("Cannot add static route for %q as target IP is not set", externalRoute.String())
		}

		routes = append(routes, networkOVN.OVNRouterRoute{
			Prefix:  *externalRoute,
			NextHop: targetIP,
			Port:    n.getRouterIntPortName(),
		})

		// When using l2proxy ingress mode on uplink, advertise the external route on the uplink
		// network using proxy ARP/NDP.
		if n.UplinkName() != "none" && slices.Contains([]string{"l2proxy", ""}, opts.UplinkConfig["ovn.ingress_mode"]) {
			arpProxyIPNets = append(arpProxyIPNets, *externalRoute)
		}
	}

	// Advertise the addresses on the uplink network through the external switch's router port.
	if len(arpProxyIPNets) > 0 {
		err = n.ovnnb.UpdateLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName(), arpProxyIPNets, nil)
		if err != nil {
			return "", nil, err
		}

		reverter.Add(func() {
			_ = n.ovnnb.UpdateLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName(), nil, arpProxyIPNets)
		})
	}

	if len(routes) > 0 {
		// Add routes to local router.
		err = n.ovnnb.CreateLogicalRouterRoute(context.TODO(), n.getRouterName(), true, routes...)
		if err != nil {
			return "", nil, err
		}

		routePrefixes := make([]net.IPNet, 0, len(routes))
		for _, route := range routes {
			routePrefixes = append(routePrefixes, route.Prefix)
		}

		reverter.Add(func() {
			_ = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), routes...)
		})

		// Add routes to internal switch's address set for ACL usage.
		err = n.ovnnb.UpdateAddressSetAdd(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), routePrefixes...)
		if err != nil {
			return "", nil, fmt.Errorf("Failed adding switch address set entries: %w", err)
		}

		reverter.Add(func() {
			_ = n.ovnnb.UpdateAddressSetRemove(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), routePrefixes...)
		})

		// The peerings and their router ports belong to the owner of the logical router.
		owner, err := n.routerOwner()
		if err != nil {
			return "", nil, err
		}

		routerIntPortIPv4, _, err := owner.parseRouterIntPortIPv4Net()
		if err != nil {
			return "", nil, fmt.Errorf("Failed parsing local router's peering port IPv4 Net: %w", err)
		}

		routerIntPortIPv6, _, err := owner.parseRouterIntPortIPv6Net()
		if err != nil {
			return "", nil, fmt.Errorf("Failed parsing local router's peering port IPv6 Net: %w", err)
		}

		// Add routes to peer routers, and security policies for each peer port on local router.
		err = owner.forPeers(func(targetOVNNet *ovn) error {
			targetRouterName := targetOVNNet.getRouterName()
			targetRouterPort := targetOVNNet.getLogicalRouterPeerPortName(owner.ID())
			targetRouterRoutes := make([]networkOVN.OVNRouterRoute, 0, len(routes))
			for _, route := range routes {
				nexthop := routerIntPortIPv4
				if route.Prefix.IP.To4() == nil {
					nexthop = routerIntPortIPv6
				}

				if nexthop == nil {
					continue // Skip routes that cannot be supported by local router.
				}

				targetRouterRoutes = append(targetRouterRoutes, networkOVN.OVNRouterRoute{
					Prefix:  route.Prefix,
					NextHop: nexthop,
					Port:    targetRouterPort,
				})
			}

			err = n.ovnnb.CreateLogicalRouterRoute(context.TODO(), targetRouterName, true, targetRouterRoutes...)
			if err != nil {
				return fmt.Errorf("Failed adding static routes to peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			reverter.Add(func() { _ = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), targetRouterName, targetRouterRoutes...) })

			return nil
		})
		if err != nil {
			return "", nil, err
		}
	}

	// Merge network and NIC assigned security ACL lists.
	netACLNames := util.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)
	nicACLNames := util.SplitNTrimSpace(opts.DeviceConfig["security.acls"], ",", -1, true)

	for _, aclName := range netACLNames {
		if !slices.Contains(nicACLNames, aclName) {
			nicACLNames = append(nicACLNames, aclName)
		}
	}

	// Apply Security ACL port group settings.
	addChangeSet := map[networkOVN.OVNPortGroup][]networkOVN.OVNSwitchPortUUID{}
	removeChangeSet := map[networkOVN.OVNPortGroup][]networkOVN.OVNSwitchPortUUID{}

	// Get logical port UUID.
	portUUID, err := n.ovnnb.GetLogicalSwitchPortUUID(context.TODO(), instancePortName)
	if err != nil || portUUID == "" {
		return "", nil, fmt.Errorf("Failed getting logical port UUID for security ACL removal: %w", err)
	}

	// Add NIC port to network port group (this includes the port in the @internal subject for ACL rules).
	acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, acl.OVNIntSwitchPortGroupName(n.ID()))
	n.logger.Debug("Scheduled logical port for network port group addition", logger.Ctx{"portGroup": acl.OVNIntSwitchPortGroupName(n.ID()), "port": instancePortName})

	ingressAction, ingressLogged := n.instanceDeviceACLDefaults(opts.DeviceConfig, "ingress")
	egressAction, egressLogged := n.instanceDeviceACLDefaults(opts.DeviceConfig, "egress")

	for actionKey, action := range map[string]string{"security.acls.default.ingress.action": ingressAction, "security.acls.default.egress.action": egressAction} {
		if opts.DeviceConfig[actionKey] != "" && opts.DeviceConfig[actionKey] != action {
			n.logger.Warn("Ignoring NIC default ACL action as the network has ACLs", logger.Ctx{"port": instancePortName, "key": actionKey, "nicAction": opts.DeviceConfig[actionKey], "networkAction": action})
		}
	}

	if len(nicACLNames) > 0 || len(securityACLsRemove) > 0 {
		var aclNameIDs map[string]int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get map of ACL names to DB IDs (used for generating OVN port group names).
			acls, err := dbCluster.GetNetworkACLs(ctx, tx.Tx(), dbCluster.NetworkACLFilter{Project: &n.project})
			if err != nil {
				return err
			}

			aclNameIDs = make(map[string]int64, len(acls))
			for _, acl := range acls {
				aclNameIDs[acl.Name] = int64(acl.ID)
			}

			return nil
		})
		if err != nil {
			return "", nil, fmt.Errorf("Failed getting network ACL IDs for security ACL setup: %w", err)
		}

		// Add port to ACLs requested.
		if len(nicACLNames) > 0 {
			// Request our network is setup with the specified ACLs.
			aclNets := map[string]acl.NetworkACLUsage{
				n.Name(): {Name: n.Name(), Type: n.Type(), ID: n.ID(), Config: n.Config()},
			}

			cleanup, err := addressset.OVNEnsureAddressSetsViaACLs(n.state, n.logger, n.ovnnb, n.Project(), nicACLNames)
			if err != nil {
				return "", nil, fmt.Errorf("Failed ensuring address sets for nic ACLs are configured in OVN for network: %w", err)
			}

			reverter.Add(cleanup)
			cleanup, err = acl.OVNEnsureACLs(n.state, n.logger, n.ovnnb, n.Project(), aclNameIDs, aclNets, nicACLNames, false)
			if err != nil {
				return "", nil, fmt.Errorf("Failed ensuring security ACLs are configured in OVN for instance: %w", err)
			}

			reverter.Add(cleanup)

			for _, aclName := range nicACLNames {
				aclID, found := aclNameIDs[aclName]
				if !found {
					return "", nil, fmt.Errorf("Cannot find security ACL ID for %q", aclName)
				}

				directionalPortGroups := acl.OVNACLDirectionalPortGroups(aclID)
				// Add NIC port to ACL port group.
				var ingressPortGroupName networkOVN.OVNPortGroup
				if ingressAction == "allow" {
					ingressPortGroupName = directionalPortGroups.IngressReversed
				} else {
					ingressPortGroupName = directionalPortGroups.Ingress
				}

				acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, ingressPortGroupName)
				n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": aclName, "portGroup": ingressPortGroupName, "port": instancePortName})

				var egressPortGroupName networkOVN.OVNPortGroup
				if egressAction == "allow" {
					egressPortGroupName = directionalPortGroups.EgressReversed
				} else {
					egressPortGroupName = directionalPortGroups.Egress
				}

				acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, egressPortGroupName)
				n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": aclName, "portGroup": egressPortGroupName, "port": instancePortName})

				acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, directionalPortGroups.All)
				n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": aclName, "portGroup": directionalPortGroups.All, "port": instancePortName})
			}
		}

		// Remove port from ACLs requested.
		for _, aclName := range securityACLsRemove {
			// Don't remove ACLs that are in the add ACLs list (there are possibly added from
			// the network assigned ACLs).
			if slices.Contains(nicACLNames, aclName) {
				continue
			}

			aclID, found := aclNameIDs[aclName]
			if !found {
				return "", nil, fmt.Errorf("Cannot find security ACL ID for %q", aclName)
			}

			directionalPortGroups := acl.OVNACLDirectionalPortGroups(aclID)
			directionalPortGroups.AddToChangeSet(portUUID, removeChangeSet)
		}
	}

	// Remove the persistent port from any port group no longer requested above.
	currentPortGroups, err := n.ovnnb.GetPortGroupsByPort(context.TODO(), portUUID)
	if err != nil {
		return "", nil, fmt.Errorf("Failed getting port groups for instance NIC port: %w", err)
	}

	for _, portGroup := range currentPortGroups {
		_, foundAdd := addChangeSet[portGroup]
		_, foundRemove := removeChangeSet[portGroup]
		if !foundAdd && !foundRemove {
			acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, portGroup)
			n.logger.Debug("Scheduled logical port for port group removal", logger.Ctx{"portGroup": portGroup, "port": instancePortName})
		}
	}

	// Add instance NIC switch port to port groups required. Always run this as the addChangeSet should always
	// be populated even if no ACLs being applied, because the NIC port needs to be added to the network level
	// port group.
	n.logger.Debug("Applying instance NIC port group member change sets")
	err = n.ovnnb.UpdatePortGroupMembers(context.TODO(), addChangeSet, removeChangeSet)
	if err != nil {
		return "", nil, fmt.Errorf("Failed applying OVN port group member change sets for instance NIC: %w", err)
	}

	// Set the automatic default ACL rule for the port.
	if len(nicACLNames) > 0 {
		logPrefix := fmt.Sprintf("%s-%s", opts.InstanceUUID, opts.DeviceName)
		err = acl.OVNApplyInstanceNICDefaultRules(n.ovnnb, acl.OVNIntSwitchPortGroupName(n.ID()), logPrefix, instancePortName, ingressAction, ingressLogged, egressAction, egressLogged)
		if err != nil {
			return "", nil, fmt.Errorf("Failed applying OVN default ACL rules for instance NIC: %w", err)
		}

		n.logger.Debug("Set NIC default rule", logger.Ctx{"port": instancePortName, "ingressAction": ingressAction, "ingressLogged": ingressLogged, "egressAction": egressAction, "egressLogged": egressLogged})
	} else {
		err = n.ovnnb.ClearPortGroupPortACLRules(context.TODO(), acl.OVNIntSwitchPortGroupName(n.ID()), instancePortName)
		if err != nil {
			return "", nil, fmt.Errorf("Failed clearing OVN default ACL rules for instance NIC: %w", err)
		}

		err := addressset.OVNAddressSetsDeleteIfUnused(n.state, n.logger, n.ovnnb, n.Project())
		if err != nil {
			return "", nil, fmt.Errorf("Failed removing unused OVN address sets: %w", err)
		}

		n.logger.Debug("Cleared NIC default rule", logger.Ctx{"port": instancePortName})
	}

	var qosPriority uint64
	if opts.DeviceConfig["limits.priority"] != "" {
		qosPriority, err = strconv.ParseUint(opts.DeviceConfig["limits.priority"], 10, 32)
		if err != nil {
			return "", nil, fmt.Errorf("Failed to parse limits.priority %q: %w", opts.DeviceConfig["limits.priority"], err)
		}
	} else {
		qosPriority = 100
	}

	egressRate, err := units.ParseBitSizeString(opts.DeviceConfig["limits.egress"])
	if err != nil {
		return "", nil, fmt.Errorf("Failed converting limits.egress to int: %w", err)
	}

	ingressRate, err := units.ParseBitSizeString(opts.DeviceConfig["limits.ingress"])
	if err != nil {
		return "", nil, fmt.Errorf("Failed converting limits.ingress to int: %w", err)
	}

	if opts.DeviceConfig["limits.max"] != "" {
		maxRate, err := units.ParseBitSizeString(opts.DeviceConfig["limits.max"])
		if err != nil {
			return "", nil, fmt.Errorf("Failed converting limits.max to int: %w", err)
		}

		// Overwrite the egress and ingress rate limits if the max rate limit is set.
		ingressRate = maxRate
		egressRate = maxRate
	}

	egressBucket, err := units.ParseBitSizeString(opts.DeviceConfig["limits.egress.bucket"])
	if err != nil {
		return "", nil, fmt.Errorf("Failed converting limits.egress.bucket to int: %w", err)
	}

	ingressBucket, err := units.ParseBitSizeString(opts.DeviceConfig["limits.ingress.bucket"])
	if err != nil {
		return "", nil, fmt.Errorf("Failed converting limits.ingress.bucket to int: %w", err)
	}

	if opts.DeviceConfig["limits.max.bucket"] != "" {
		maxBucket, err := units.ParseBitSizeString(opts.DeviceConfig["limits.max.bucket"])
		if err != nil {
			return "", nil, fmt.Errorf("Failed converting limits.max.bucket to int: %w", err)
		}

		// Overwrite the egress and ingress burst buckets if the max burst bucket is set.
		ingressBucket = maxBucket
		egressBucket = maxBucket
	}

	var rules []networkOVN.OVNQoSRule
	if opts.DeviceConfig["limits.egress"] != "" || opts.DeviceConfig["limits.max"] != "" {
		bandwidth := map[string]int{
			"rate": int(egressRate / 1000),
		}

		if egressBucket > 0 {
			bandwidth["burst"] = int(egressBucket / 1000)
		}

		egressRule := networkOVN.OVNQoSRule{
			Direction: ovnNB.QoSDirectionFromLport,
			Action:    map[string]int{},
			Bandwidth: bandwidth,
			Match:     fmt.Sprintf("inport == \"%s\"", instancePortName),
			Priority:  int(qosPriority),
		}

		rules = append(rules, egressRule)
	}

	if opts.DeviceConfig["limits.ingress"] != "" || opts.DeviceConfig["limits.max"] != "" {
		bandwidth := map[string]int{
			"rate": int(ingressRate / 1000),
		}

		if ingressBucket > 0 {
			bandwidth["burst"] = int(ingressBucket / 1000)
		}

		ingressRule := networkOVN.OVNQoSRule{
			Direction: ovnNB.QoSDirectionToLport,
			Action:    map[string]int{},
			Bandwidth: bandwidth,
			Match:     fmt.Sprintf("outport == \"%s\"", instancePortName),
			Priority:  int(qosPriority),
		}

		rules = append(rules, ingressRule)
	}

	err = n.ovnnb.SetLogicalSwitchQoSRules(context.TODO(), n.getIntSwitchName(), instancePortName, rules...)
	if err != nil {
		return "", nil, err
	}

	reverter.Success()

	// Notify the DNS peers of the zone change.
	DNSNotifyZones(n.state, n.config)

	return instancePortName, dnsIPs, nil
}

// hasACLs returns whether the network has ACLs of its own.
func (n *ovn) hasACLs() bool {
	return len(util.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)) > 0
}

// instanceDeviceACLDefaults returns the action and logging mode to use for the specified direction's default rule.
// If the security.acls.default.{in,e}gress.action or security.acls.default.{in,e}gress.logged settings are not
// specified in the NIC device config, then the settings on the network are used, and if not specified there then
// it returns "reject" and false respectively.
// The action of a network with ACLs can't be overridden, as it also decides how those ACLs are ordered.
func (n *ovn) instanceDeviceACLDefaults(devConfig deviceConfig.Device, direction string) (string, bool) {
	actionKey := fmt.Sprintf("security.acls.default.%s.action", direction)
	defaults := map[string]string{
		actionKey: "reject",
		fmt.Sprintf("security.acls.default.%s.logged", direction): "false",
	}

	for k := range defaults {
		if devConfig[k] != "" && (k != actionKey || !n.hasACLs()) {
			defaults[k] = devConfig[k]
		} else if n.config[k] != "" {
			defaults[k] = n.config[k]
		}
	}

	return defaults[actionKey], util.IsTrue(defaults[fmt.Sprintf("security.acls.default.%s.logged", direction)])
}

// InstanceDevicePortValidateACLDefaults checks that the NIC doesn't change the default action of a network with ACLs.
func (n *ovn) InstanceDevicePortValidateACLDefaults(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, devConfig deviceConfig.Device) error {
	if !n.hasACLs() {
		return nil
	}

	for _, direction := range []string{"ingress", "egress"} {
		actionKey := fmt.Sprintf("security.acls.default.%s.action", direction)
		netAction, _ := n.instanceDeviceACLDefaults(nil, direction)
		if devConfig[actionKey] == "" || devConfig[actionKey] == netAction {
			continue
		}

		// Values stored before the network got its ACLs are kept (and ignored) so that existing instances remain valid.
		storedConfigs, err := n.instanceDeviceStoredConfigs(instanceProject.Name, deviceInstance, deviceName)
		if err != nil {
			return err
		}

		if slices.ContainsFunc(storedConfigs, func(storedConfig map[string]string) bool { return storedConfig[actionKey] == devConfig[actionKey] }) {
			continue
		}

		return fmt.Errorf("NIC %q must be %q or unset as network %q has ACLs", actionKey, netAction, n.name)
	}

	return nil
}

// InstanceDevicePortIPs returns the allocated IPs for a device port.
func (n *ovn) InstanceDevicePortIPs(instanceUUID string, deviceName string) ([]net.IP, error) {
	if instanceUUID == "" {
		return nil, errors.New("Instance UUID is required")
	}

	instancePortName := n.getInstanceDevicePortName(instanceUUID, deviceName)

	devIPs, err := n.ovnnb.GetLogicalSwitchPortIPs(context.TODO(), instancePortName)
	if err != nil {
		return nil, fmt.Errorf("Failed to get OVN switch port IPs: %w", err)
	}

	return devIPs, nil
}

// instanceDevicePortRelease gives up a port that is still bound to another chassis and returns whether it did.
func (n *ovn) instanceDevicePortRelease(instancePortName networkOVN.OVNSwitchPort) (bool, error) {
	portChassis, err := n.ovnsb.GetLogicalSwitchPortChassis(context.TODO(), instancePortName)
	if err != nil {
		return false, fmt.Errorf("Failed getting instance switch port chassis: %w", err)
	}

	if portChassis == "" {
		return false, nil
	}

	vswitch, err := n.state.OVS()
	if err != nil {
		return false, fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	chassisID, err := vswitch.GetChassisID(context.TODO())
	if err != nil {
		return false, fmt.Errorf("Failed getting OVS Chassis ID: %w", err)
	}

	if portChassis == chassisID {
		return false, nil
	}

	// Let the member running the instance stop the port later on.
	err = n.ovnnb.UpdateLogicalSwitchPortLocation(context.TODO(), instancePortName, "")
	if err != nil {
		return false, fmt.Errorf("Failed clearing instance switch port location: %w", err)
	}

	return true, nil
}

// InstanceDevicePortStop disables an instance device port and removes its routes and NAT rules.
func (n *ovn) InstanceDevicePortStop(ovsExternalOVNPort networkOVN.OVNSwitchPort, opts *OVNInstanceNICStopOpts) error {
	// Decide whether to use OVS provided OVN port name or internally derived OVN port name.
	instancePortName := ovsExternalOVNPort
	source := "OVS"
	if ovsExternalOVNPort == "" {
		if opts.InstanceUUID == "" {
			return errors.New("Instance UUID is required")
		}

		instancePortName = n.getInstanceDevicePortName(opts.InstanceUUID, opts.DeviceName)
		source = "internal"
	}

	portLocation, err := n.ovnnb.GetLogicalSwitchPortLocation(context.TODO(), instancePortName)
	if err != nil {
		return fmt.Errorf("Failed getting instance switch port options: %w", err)
	}

	// Don't disable logical switch port if already active on another chassis (i.e during live cluster move).
	if portLocation != "" && portLocation != n.state.ServerName {
		return nil
	}

	// Don't disable a logical switch port still in use on another chassis (i.e failed live cluster move).
	released, err := n.instanceDevicePortRelease(instancePortName)
	if err != nil {
		return err
	}

	if released {
		return nil
	}

	n.logger.Debug("Disabling instance port", logger.Ctx{"port": instancePortName, "source": source})

	internalRoutes, externalRoutes, err := n.instanceDevicePortRoutesParse(opts.DeviceConfig)
	if err != nil {
		return fmt.Errorf("Failed parsing NIC device routes: %w", err)
	}

	var uplink *api.Network

	if n.UplinkName() != "none" {
		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Load uplink network config.
			_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.UplinkName())

			return err
		})
		if err != nil {
			return fmt.Errorf("Failed to load uplink network %q: %w", n.UplinkName(), err)
		}
	}

	// Get DNS records.
	_, _, dnsIPs, err := n.ovnnb.GetLogicalSwitchPortDNS(context.TODO(), instancePortName)
	if err != nil {
		return err
	}

	// Get the port's addresses (needed to identify its own NAT rules and routes).
	portIPs, err := n.ovnnb.GetLogicalSwitchPortIPs(context.TODO(), instancePortName)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return fmt.Errorf("Failed getting instance switch port IPs: %w", err)
	}

	// Disable the logical switch port.
	err = n.ovnnb.UpdateLogicalSwitchPortEnabled(context.TODO(), instancePortName, false)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return err
	}

	var removeRoutes []net.IPNet
	var removeARPProxyIPNets []net.IPNet

	if len(dnsIPs) > 0 {
		// When using l3only mode the instance port's IPs are added as static routes to the router.
		// So try and remove these in case l3only is (or was) being used.
		for _, dnsIP := range dnsIPs {
			removeRoutes = append(removeRoutes, IPToNet(dnsIP))
		}

		// Delete any associated proxy ARP/NDP entries for the DNS IPs.
		for _, dnsIP := range dnsIPs {
			removeARPProxyIPNets = append(removeARPProxyIPNets, IPToNet(dnsIP))
		}

		// Delete any MAC bindings learned by the router for those IPs.
		err = n.ovnsb.DeleteMACBindings(context.TODO(), n.getRouterIntPortName(), dnsIPs...)
		if err != nil {
			return err
		}
	}

	// Delete internal routes.
	if len(internalRoutes) > 0 {
		for _, internalRoute := range internalRoutes {
			removeRoutes = append(removeRoutes, *internalRoute)
		}
	}

	// Delete external routes.
	for _, externalRoute := range externalRoutes {
		removeRoutes = append(removeRoutes, *externalRoute)

		// Remove the proxy ARP/NDP entries when using l2proxy ingress mode on uplink.
		if uplink != nil && slices.Contains([]string{"l2proxy", ""}, uplink.Config["ovn.ingress_mode"]) {
			removeARPProxyIPNets = append(removeARPProxyIPNets, *externalRoute)
		}
	}

	if len(removeRoutes) > 0 {
		// The routes use one of the port's addresses as next hop.
		nextHops := slices.Clone(portIPs)
		for _, dnsIP := range dnsIPs {
			if !slices.ContainsFunc(nextHops, dnsIP.Equal) {
				nextHops = append(nextHops, dnsIP)
			}
		}

		// Delete routes from local router (only those going to the port).
		routes := make([]networkOVN.OVNRouterRoute, 0, len(removeRoutes))
		for _, removeRoute := range removeRoutes {
			for _, portIP := range nextHops {
				if (portIP.To4() == nil) != (removeRoute.IP.To4() == nil) {
					continue
				}

				routes = append(routes, networkOVN.OVNRouterRoute{
					Prefix:  removeRoute,
					NextHop: portIP,
					Port:    n.getRouterIntPortName(),
				})
			}
		}

		err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), routes...)
		if err != nil {
			return err
		}

		// Delete routes from switch address set.
		err = n.ovnnb.UpdateAddressSetRemove(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), removeRoutes...)
		if err != nil {
			return fmt.Errorf("Failed deleting switch address set entries: %w", err)
		}

		// Delete routes from peer routers.
		owner, err := n.routerOwner()
		if err != nil {
			return err
		}

		err = owner.forPeers(func(targetOVNNet *ovn) error {
			targetRouterName := targetOVNNet.getRouterName()
			targetRouterPort := targetOVNNet.getLogicalRouterPeerPortName(owner.ID())
			targetRouterRoutes := make([]networkOVN.OVNRouterRoute, 0, len(removeRoutes))
			for _, removeRoute := range removeRoutes {
				targetRouterRoutes = append(targetRouterRoutes, networkOVN.OVNRouterRoute{
					Prefix: removeRoute,
					Port:   targetRouterPort,
				})
			}

			err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), targetRouterName, targetRouterRoutes...)
			if err != nil {
				return fmt.Errorf("Failed deleting static routes from peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	if uplink != nil && len(removeARPProxyIPNets) > 0 {
		err = n.ovnnb.UpdateLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName(), nil, removeARPProxyIPNets)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}
	}

	// Tear down per‑NIC egress SNAT rules (ipv4/ipv6.address.external)
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		// Check if the address is present.
		value := opts.DeviceConfig[fmt.Sprintf("%s.address.external", keyPrefix)]
		if value == "" {
			continue
		}

		// Validate the address.
		extIP := net.ParseIP(value)
		if extIP == nil {
			return fmt.Errorf("Invalid external address %q", value)
		}

		// Remove the port's own NAT entry for the external address (other NICs may share it).
		for _, natType := range []string{"snat", "dnat_and_snat"} {
			err := n.ovnnb.DeleteLogicalRouterNATByIPs(context.TODO(), n.getRouterName(), natType, extIP, portIPs...)
			if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
				return err
			}
		}
	}

	// Notify the DNS peers of the zone change.
	DNSNotifyZones(n.state, n.config)

	return nil
}

// InstanceDevicePortRemove deletes an instance device port and all its associated OVN config.
func (n *ovn) InstanceDevicePortRemove(instanceUUID string, devName string, devConfig deviceConfig.Device, hasDuplicate bool) error {
	instancePortName := n.getInstanceDevicePortName(instanceUUID, devName)

	reverter := revert.New()
	defer reverter.Fail()

	// If NIC has static IPv4 address then remove the DHCPv4 reservation.
	if devConfig["ipv4.address"] != "" && !hasDuplicate {
		ipv4 := net.ParseIP(devConfig["ipv4.address"])
		if ipv4 != nil {
			dhcpReservations, err := n.ovnnb.GetLogicalSwitchDHCPv4Revervations(context.TODO(), n.getIntSwitchName())
			if err != nil {
				return fmt.Errorf("Failed getting DHCPv4 reservations: %w", err)
			}

			dhcpReservations = append(dhcpReservations, iprange.Range{Start: ipv4})
			dhcpReservationsNew := make([]iprange.Range, 0, len(dhcpReservations))

			found := false
			for _, dhcpReservation := range dhcpReservations {
				if dhcpReservation.Start.Equal(ipv4) && dhcpReservation.End == nil {
					found = true
					continue
				}

				dhcpReservationsNew = append(dhcpReservationsNew, dhcpReservation)
			}

			if found {
				err = n.ovnnb.UpdateLogicalSwitchDHCPv4Revervations(context.TODO(), n.getIntSwitchName(), dhcpReservationsNew)
				if err != nil {
					return fmt.Errorf("Failed removing DHCPv4 reservation for %q: %w", ipv4.String(), err)
				}
			}
		}
	}

	// Remove the port from any port groups it is a member of.
	portUUID, err := n.ovnnb.GetLogicalSwitchPortUUID(context.TODO(), instancePortName)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return fmt.Errorf("Failed getting logical port UUID for port group removal: %w", err)
	}

	if portUUID != "" {
		portGroups, err := n.ovnnb.GetPortGroupsByPort(context.TODO(), portUUID)
		if err != nil {
			return fmt.Errorf("Failed getting port groups for instance NIC port: %w", err)
		}

		if len(portGroups) > 0 {
			removeChangeSet := map[networkOVN.OVNPortGroup][]networkOVN.OVNSwitchPortUUID{}
			for _, pg := range portGroups {
				acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, pg)
			}

			err = n.ovnnb.UpdatePortGroupMembers(context.TODO(), map[networkOVN.OVNPortGroup][]networkOVN.OVNSwitchPortUUID{}, removeChangeSet)
			if err != nil {
				return fmt.Errorf("Failed removing instance NIC port from port groups: %w", err)
			}
		}
	}

	// Get DNS records.
	dnsUUID, _, _, err := n.ovnnb.GetLogicalSwitchPortDNS(context.TODO(), instancePortName)
	if err != nil {
		return err
	}

	// Cleanup logical switch port and associated config.
	err = n.ovnnb.CleanupLogicalSwitchPort(context.TODO(), instancePortName, n.getIntSwitchName(), acl.OVNIntSwitchPortGroupName(n.ID()), dnsUUID)
	if err != nil {
		return err
	}

	reverter.Success()

	// Notify the DNS peers of the zone change.
	DNSNotifyZones(n.state, n.config)

	return nil
}

// DHCPv4Subnet returns the DHCPv4 subnet (if DHCP is enabled on network).
func (n *ovn) DHCPv4Subnet() *net.IPNet {
	// DHCP is disabled on this network (an empty ipv4.dhcp setting indicates enabled by default).
	if util.IsFalse(n.config["ipv4.dhcp"]) {
		return nil
	}

	_, subnet, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil
	}

	return subnet
}

// DHCPv6Subnet returns the DHCPv6 subnet (if DHCP or SLAAC is enabled on network).
func (n *ovn) DHCPv6Subnet() *net.IPNet {
	// DHCP is disabled on this network (an empty ipv6.dhcp setting indicates enabled by default).
	if util.IsFalse(n.config["ipv6.dhcp"]) {
		return nil
	}

	_, subnet, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return nil
	}

	if subnet != nil {
		ones, _ := subnet.Mask.Size()
		if ones < 64 {
			return nil // OVN only supports DHCPv6 allocated using EUI64 (which needs at least a /64).
		}
	}

	return subnet
}

// ovnNetworkExternalSubnets returns a list of external subnets used by OVN networks using the same uplink as this
// OVN network. OVN networks are considered to be using external subnets for their ipv4.address and/or ipv6.address
// if they have NAT disabled, and/or if they have external NAT addresses specified.
func (n *ovn) ovnNetworkExternalSubnets(ovnProjectNetworksWithOurUplink map[string][]*api.Network) ([]externalSubnetUsage, error) {
	externalSubnets := make([]externalSubnetUsage, 0)
	for netProject, networks := range ovnProjectNetworksWithOurUplink {
		for _, netInfo := range networks {
			for _, keyPrefix := range []string{"ipv4", "ipv6"} {
				// If NAT is disabled, then network subnet is an external subnet.
				if util.IsFalseOrEmpty(netInfo.Config[fmt.Sprintf("%s.nat", keyPrefix)]) {
					key := fmt.Sprintf("%s.address", keyPrefix)

					_, ipNet, err := net.ParseCIDR(netInfo.Config[key])
					if err != nil {
						continue // Skip invalid/unspecified network addresses.
					}

					externalSubnets = append(externalSubnets, externalSubnetUsage{
						subnet:         *ipNet,
						networkProject: netProject,
						networkName:    netInfo.Name,
						usageType:      subnetUsageNetwork,
					})
				}

				// Find any external subnets used for network SNAT.
				if netInfo.Config[fmt.Sprintf("%s.nat.address", keyPrefix)] != "" {
					key := fmt.Sprintf("%s.nat.address", keyPrefix)

					subnetSize := 128
					if keyPrefix == "ipv4" {
						subnetSize = 32
					}

					_, ipNet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", netInfo.Config[key], subnetSize))
					if err != nil {
						return nil, fmt.Errorf("Failed parsing %q of %q in project %q: %w", key, netInfo.Name, netProject, err)
					}

					externalSubnets = append(externalSubnets, externalSubnetUsage{
						subnet:         *ipNet,
						networkProject: netProject,
						networkName:    netInfo.Name,
						usageType:      subnetUsageNetworkSNAT,
					})
				}
			}
		}
	}

	return externalSubnets, nil
}

// ovnNICExternalRoutes returns a list of external routes currently used by OVN NICs that are connected to OVN
// networks that share the same uplink as this network uses.
func (n *ovn) ovnNICExternalRoutes(ovnProjectNetworksWithOurUplink map[string][]*api.Network) ([]externalSubnetUsage, error) {
	externalRoutes := make([]externalSubnetUsage, 0)

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			// Get the instance's effective network project name.
			instNetworkProject := project.NetworkProjectFromRecord(&p)
			devices := db.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)

			// Iterate through each of the instance's devices, looking for OVN NICs that are linked to networks
			// that use our uplink.
			for devName, devConfig := range devices {
				if devConfig["type"] != "nic" {
					continue
				}

				// Get the effective network project of the NIC (accounts for shared networks).
				devNetworkProject := instNetworkProject
				if devConfig["network"] != "" {
					devNetworkProject = project.NetworkProjectForNameFromRecord(&p, devConfig["network"])
				}

				// Check whether the NIC device references one of the OVN networks supplied.
				if !NICUsesNetwork(devConfig, ovnProjectNetworksWithOurUplink[devNetworkProject]...) {
					continue
				}

				// For OVN NICs that are connected to networks that use the same uplink as we do, check
				// if they have any external routes configured, and if so add them to the list to return.
				for _, key := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
					for _, cidr := range util.SplitNTrimSpace(devConfig[key], ",", -1, true) {
						_, ipNet, _ := net.ParseCIDR(cidr)
						if ipNet == nil {
							// Sip if NIC device doesn't have a valid route.
							continue
						}

						externalRoutes = append(externalRoutes, externalSubnetUsage{
							subnet:          *ipNet,
							networkProject:  devNetworkProject,
							networkName:     devConfig["network"],
							instanceProject: inst.Project,
							instanceName:    inst.Name,
							instanceDevice:  devName,
							usageType:       subnetUsageInstance,
						})
					}
				}
			}

			return nil
		})
	})
	if err != nil {
		return nil, err
	}

	return externalRoutes, nil
}

// uplinkNICAddresses returns a list of the static addresses used by NICs connected directly to the uplink network.
func (n *ovn) uplinkNICAddresses(uplinkNetworkName string) ([]externalSubnetUsage, error) {
	nicAddresses := make([]externalSubnetUsage, 0)

	// Uplink networks are always in the default project and are never OVN networks.
	err := UsedByInstanceDevices(n.state, api.ProjectDefaultName, uplinkNetworkName, "", func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		for _, key := range []string{"ipv4.address", "ipv6.address"} {
			// Routed and IPVLAN NICs accept a list of addresses.
			for _, address := range util.SplitNTrimSpace(nicConfig[key], ",", -1, true) {
				nicIP := net.ParseIP(nicAddressIP(address))
				if nicIP == nil {
					continue
				}

				nicAddresses = append(nicAddresses, externalSubnetUsage{
					subnet:          IPToNet(nicIP),
					networkProject:  api.ProjectDefaultName,
					networkName:     uplinkNetworkName,
					instanceProject: inst.Project,
					instanceName:    inst.Name,
					instanceDevice:  nicName,
					usageType:       subnetUsageInstance,
				})
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return nicAddresses, nil
}

// validateRouterForUplink checks the child networks, NIC external routes and listen addresses on our logical router against a new uplink.
func (n *ovn) validateRouterForUplink(uplink *api.Network) error {
	children, err := n.childNetworks()
	if err != nil {
		return err
	}

	// Our own external subnets come from the config being validated, so only our name is needed to find our NICs.
	routerNetworks := map[string][]*api.Network{n.project: {{Name: n.name}}}
	for _, child := range children {
		routerNetworks[child.project] = append(routerNetworks[child.project], &api.Network{Name: child.name, NetworkPut: api.NetworkPut{Config: child.config}})
	}

	externalSubnets, err := n.ovnNetworkExternalSubnets(routerNetworks)
	if err != nil {
		return err
	}

	nicExternalRoutes, err := n.ovnNICExternalRoutes(routerNetworks)
	if err != nil {
		return err
	}

	externalSubnets = append(externalSubnets, nicExternalRoutes...)

	for _, member := range append([]*ovn{n}, children...) {
		forwards, loadBalancers, err := member.listenerRecords()
		if err != nil {
			return err
		}

		listenAddresses := make([]string, 0, len(forwards)+len(loadBalancers))
		for _, forward := range forwards {
			listenAddresses = append(listenAddresses, forward.ListenAddress)
		}

		for _, loadBalancer := range loadBalancers {
			listenAddresses = append(listenAddresses, loadBalancer.ListenAddress)
		}

		for _, listenAddress := range listenAddresses {
			listenAddressNet, err := ParseIPToNet(listenAddress)
			if err != nil {
				return fmt.Errorf("Failed parsing %q: %w", listenAddress, err)
			}

			externalSubnets = append(externalSubnets, externalSubnetUsage{
				subnet:         *listenAddressNet,
				networkProject: member.project,
				networkName:    member.name,
				usageType:      subnetUsageNetworkForward,
			})
		}
	}

	if len(externalSubnets) == 0 {
		return nil
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(uplink.Name)
	if err != nil {
		return err
	}

	// Load the restricted subnets of the projects involved.
	restrictedSubnets := map[string][]*net.IPNet{}
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		for _, externalSubnet := range externalSubnets {
			for _, projectName := range []string{externalSubnet.networkProject, externalSubnet.instanceProject} {
				_, found := restrictedSubnets[projectName]
				if projectName == "" || found {
					continue
				}

				dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
				if err != nil {
					return err
				}

				p, err := dbProject.ToAPI(ctx, tx.Tx())
				if err != nil {
					return err
				}

				restrictedSubnets[projectName], err = n.projectRestrictedSubnets(p, uplink.Name)
				if err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed to load project network restrictions: %w", err)
	}

	// Nothing on our logical router is on the new uplink yet, so every router address there is another one's.
	otherRouterIPs, err := n.otherRouterAddresses(uplink.Name, []ovnRelatedNetwork{{project: n.project, name: n.name}})
	if err != nil {
		return err
	}

	ipv4UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv4(uplink)
	ipv6UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv6(uplink)

	for _, externalSubnet := range externalSubnets {
		for _, projectName := range []string{externalSubnet.networkProject, externalSubnet.instanceProject} {
			if projectName == "" {
				continue
			}

			err = n.validateExternalSubnet(uplink, restrictedSubnets[projectName], &externalSubnet.subnet)
			if err != nil {
				return err
			}
		}

		// Skip overlap checks if the subnet's protocol has anycast mode enabled on the uplink.
		if externalSubnet.subnet.IP.To4() == nil {
			if ipv6UplinkAnycast {
				continue
			}
		} else if ipv4UplinkAnycast {
			continue
		}

		if subnetContainsAnyIP(&externalSubnet.subnet, otherRouterIPs) {
			return fmt.Errorf("External subnet %q overlaps with another network or NIC", externalSubnet.subnet.String())
		}

		for _, externalSubnetUser := range externalSubnetsInUse {
			// Skip what is on our own logical router.
			onRouter := slices.ContainsFunc(routerNetworks[externalSubnetUser.networkProject], func(routerNetwork *api.Network) bool {
				return routerNetwork.Name == externalSubnetUser.networkName
			})

			if onRouter {
				continue
			}

			if SubnetContains(&externalSubnetUser.subnet, &externalSubnet.subnet) || SubnetContains(&externalSubnet.subnet, &externalSubnetUser.subnet) {
				return fmt.Errorf("External subnet %q overlaps with another network or NIC", externalSubnet.subnet.String())
			}
		}
	}

	return nil
}

// ovnProjectNetworksWithUplink accepts a map of all networks in all projects and returns a filtered map of OVN
// networks that use the uplink specified.
func (n *ovn) ovnProjectNetworksWithUplink(uplink string, projectNetworks map[string]map[int64]api.Network) map[string][]*api.Network {
	ovnProjectNetworksWithOurUplink := make(map[string][]*api.Network)
	for netProject, networks := range projectNetworks {
		for _, ni := range networks {
			network := ni // Local var creating pointer to rather than iterator.

			// Skip non-OVN networks or those networks that don't use the uplink specified.
			if network.Type != "ovn" {
				continue
			}

			if network.Config["network"] != uplink {
				if network.Config["parent"] == "" {
					continue
				}

				// A parent missing from the project is shared from the default project.
				parentUplink := ""
				for _, candidates := range []map[int64]api.Network{networks, projectNetworks[api.ProjectDefaultName]} {
					parentFound := false
					for _, candidate := range candidates {
						if candidate.Name == network.Config["parent"] {
							parentUplink = candidate.Config["network"]
							parentFound = true
							break
						}
					}

					if parentFound {
						break
					}
				}

				if parentUplink != uplink {
					continue
				}
			}

			if ovnProjectNetworksWithOurUplink[netProject] == nil {
				ovnProjectNetworksWithOurUplink[netProject] = []*api.Network{&network}
			} else {
				ovnProjectNetworksWithOurUplink[netProject] = append(ovnProjectNetworksWithOurUplink[netProject], &network)
			}
		}
	}

	return ovnProjectNetworksWithOurUplink
}

// uplinkHasIngressRoutedAnycastIPv4 returns true if the uplink network has IPv4 routed ingress anycast enabled.
func (n *ovn) uplinkHasIngressRoutedAnycastIPv4(uplink *api.Network) bool {
	return util.IsTrue(uplink.Config["ipv4.routes.anycast"]) && uplink.Config["ovn.ingress_mode"] == "routed"
}

// uplinkHasIngressRoutedAnycastIPv6 returns true if the uplink network has routed IPv6 ingress anycast enabled.
func (n *ovn) uplinkHasIngressRoutedAnycastIPv6(uplink *api.Network) bool {
	return util.IsTrue(uplink.Config["ipv6.routes.anycast"]) && uplink.Config["ovn.ingress_mode"] == "routed"
}

// handleDependencyChange applies changes from uplink network if specific watched keys have changed.
func (n *ovn) handleDependencyChange(uplinkName string, uplinkConfig map[string]string, changedKeys []string) error {
	// Detect changes that need to be applied to the network.
	uplinkKeys := []string{"ipv4.ovn.ranges", "ipv6.ovn.ranges"}
	uplinkNetwork := n.config["network"]

	for _, k := range uplinkKeys {
		if !slices.Contains(changedKeys, k) {
			continue
		}

		// Clear any IP that's now invalid.
		ipv4Ranges, _ := parseIPRanges(uplinkConfig["ipv4.ovn.ranges"])
		routerExtPortIPv4 := net.ParseIP(n.config[ovnVolatileUplinkIPv4])
		if !ipInPointerRanges(routerExtPortIPv4, ipv4Ranges) {
			n.config[ovnVolatileUplinkIPv4] = ""
		}

		ipv6Ranges, _ := parseIPRanges(uplinkConfig["ipv6.ovn.ranges"])
		routerExtPortIPv6 := net.ParseIP(n.config[ovnVolatileUplinkIPv6])
		if !ipInPointerRanges(routerExtPortIPv6, ipv6Ranges) {
			n.config[ovnVolatileUplinkIPv6] = ""
		}

		// Save the configuration change.
		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			err := tx.UpdateNetwork(ctx, n.project, n.name, n.description, n.config)
			if err != nil {
				return fmt.Errorf("Failed saving updated network config: %w", err)
			}

			return nil
		})
		if err != nil {
			return err
		}

		// Disconnect from the existing uplink.
		n.config["network"] = "none"

		err = n.setup(true)
		if err != nil {
			return err
		}

		// And re-attach to it.
		n.config["network"] = uplinkNetwork

		err = n.setup(true)
		if err != nil {
			return err
		}

		break // Only run setup once per notification (all changes will be applied).
	}

	watchedKeys := []string{"dns.nameservers", "ipv4.gateway", "ipv6.gateway", "ipv4.gateway.hwaddr", "ipv6.gateway.hwaddr"}
	for _, k := range append(watchedKeys, uplinkKeys...) {
		if !slices.Contains(changedKeys, k) {
			continue
		}

		n.logger.Debug("Applying changes from uplink network", logger.Ctx{"uplink": uplinkName})

		// Re-setup logical network in order to apply uplink changes.
		err := n.setup(true)
		if err != nil {
			return err
		}

		// Any child network shares our logical router and NATs to its external port.
		children, err := n.childNetworks()
		if err != nil {
			return err
		}

		for _, child := range children {
			err = child.setup(true)
			if err != nil {
				return fmt.Errorf("Failed updating child network %q: %w", child.Name(), err)
			}
		}

		break // Only run setup once per notification (all changes will be applied).
	}

	// Add or remove the instance NIC l2proxy advertisements if uplink's ovn.ingress_mode has changed.
	if slices.Contains(changedKeys, "ovn.ingress_mode") {
		n.logger.Debug("Applying ingress mode changes from uplink network to instance NICs", logger.Ctx{"uplink": uplinkName})

		if slices.Contains([]string{"l2proxy", ""}, uplinkConfig["ovn.ingress_mode"]) {
			// Re-run network setup to proxy ARP/NDP any configured NAT address.
			err := n.setup(true)
			if err != nil {
				return err
			}

			// Any child network NATs through our router and may have a NAT address of its own.
			children, err := n.childNetworks()
			if err != nil {
				return err
			}

			for _, child := range children {
				err = child.setup(true)
				if err != nil {
					return fmt.Errorf("Failed updating child network %q: %w", child.Name(), err)
				}
			}

			// Get list of active switch ports (avoids repeated querying of OVN NB).
			activePorts, err := n.ovnnb.GetLogicalSwitchActivePorts(context.TODO(), n.getIntSwitchName())
			if err != nil {
				return fmt.Errorf("Failed getting active ports: %w", err)
			}

			// Find all instance NICs that use this network, and re-add the logical OVN instance port.
			// This will restore the l2proxy proxy ARP/NDP entries.
			err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
					// Get the effective network project name for this network name.
					instNetworkProject := project.NetworkProjectForNameFromRecord(&p, n.Name())

					// Skip instances who's effective network project doesn't match this network's
					// project.
					if n.Project() != instNetworkProject {
						return nil
					}

					devices := db.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)

					// Iterate through each of the instance's devices, looking for NICs that are linked
					// this network.
					for devName, devConfig := range devices {
						if devConfig["type"] != "nic" || n.Name() != devConfig["network"] {
							continue
						}

						// Check if instance port exists, if not then we can skip.
						instanceUUID := inst.Config["volatile.uuid"]
						instancePortName := n.getInstanceDevicePortName(instanceUUID, devName)
						_, found := activePorts[instancePortName]
						if !found {
							continue // No need to update a port that isn't started yet.
						}

						if devConfig["hwaddr"] == "" {
							// Load volatile MAC if no static MAC specified.
							devConfig["hwaddr"] = inst.Config[fmt.Sprintf("volatile.%s.hwaddr", devName)]
						}

						// Re-add logical switch port to apply the l2proxy proxy ARP/NDP entries.
						n.logger.Debug("Re-adding instance OVN NIC port to apply ingress mode changes", logger.Ctx{"project": inst.Project, "instance": inst.Name, "device": devName})
						_, _, err = n.InstanceDevicePortStart(&OVNInstanceNICSetupOpts{
							InstanceUUID: instanceUUID,
							DNSName:      inst.Name,
							DeviceName:   devName,
							DeviceConfig: devConfig,
							UplinkConfig: uplinkConfig,
						}, nil)
						if err != nil {
							n.logger.Error("Failed re-adding instance OVN NIC port", logger.Ctx{"project": inst.Project, "instance": inst.Name, "err": err})
							continue
						}
					}

					return nil
				})
			})
			if err != nil {
				return fmt.Errorf("Failed adding instance NIC ingress mode l2proxy rules: %w", err)
			}
		} else {
			// Remove all proxy ARP/NDP entries if not using l2proxy ingress mode, as currently we
			// only use them for this feature so it is safe to do.
			err := n.ovnnb.ClearLogicalSwitchPortARPProxy(context.TODO(), n.getExtSwitchRouterPortName())
			if err != nil {
				return fmt.Errorf("Failed clearing instance NIC ingress mode l2proxy entries: %w", err)
			}
		}
	}

	return nil
}

// forwardFlattenVIPs flattens forwards into format compatible with OVN load balancers.
func (n *ovn) forwardFlattenVIPs(listenAddress net.IP, portMaps []*forwardPortMap) []networkOVN.OVNLoadBalancerVIP {
	var vips []networkOVN.OVNLoadBalancerVIP

	for _, portMap := range portMaps {
		targetPortsLen := len(portMap.target.ports)

		for i, lp := range portMap.listenPorts {
			targetPort := lp // Default to using same port as listen port for target port.

			if targetPortsLen == 1 {
				// If a single target port is specified, forward all listen ports to it.
				targetPort = portMap.target.ports[0]
			} else if targetPortsLen > 1 {
				// If more than 1 target port specified, use listen port index to get the
				// target port to use.
				targetPort = portMap.target.ports[i]
			}

			vips = append(vips, networkOVN.OVNLoadBalancerVIP{
				ListenAddress: listenAddress,
				Protocol:      portMap.protocol,
				ListenPort:    lp,
				Targets: []networkOVN.OVNLoadBalancerTarget{
					{
						Address: portMap.target.address,
						Port:    targetPort,
					},
				},
			})
		}
	}

	return vips
}

// forwardApplyDefaultTargetNAT creates, refreshes or removes a forward's default target dnat rule and hairpin load balancer.
func (n *ovn) forwardApplyDefaultTargetNAT(listenAddress net.IP, loadBalancerName networkOVN.OVNLoadBalancer, targetAddress net.IP) error {
	err := n.ovnnb.DeleteLogicalRouterNAT(context.TODO(), n.getRouterName(), "dnat", false, listenAddress)
	if err != nil {
		return err
	}

	err = n.ovnnb.DeleteSwitchLoadBalancer(context.TODO(), loadBalancerName)
	if err != nil {
		return err
	}

	if targetAddress == nil {
		return nil
	}

	err = n.ovnnb.CreateLogicalRouterNAT(context.TODO(), n.getRouterName(), "dnat", nil, listenAddress, targetAddress, false, true)
	if err != nil {
		return err
	}

	return n.ovnnb.CreateSwitchLoadBalancer(context.TODO(), loadBalancerName, n.getIntSwitchName(), listenAddress, targetAddress)
}

// forwardApplyOVN applies the load balancer and default target NAT of a forward.
func (n *ovn) forwardApplyOVN(listenAddress string, portMaps []*forwardPortMap, targetAddress net.IP) error {
	listenIP := net.ParseIP(listenAddress)
	vips := n.forwardFlattenVIPs(listenIP, portMaps)

	loadBalancerName := n.getLoadBalancerName(listenAddress)

	err := n.ovnnb.CreateLoadBalancer(context.TODO(), loadBalancerName, n.getRouterName(), n.getIntSwitchName(), vips...)
	if err != nil {
		return fmt.Errorf("Failed applying OVN load balancer: %w", err)
	}

	err = n.forwardApplyDefaultTargetNAT(listenIP, loadBalancerName, targetAddress)
	if err != nil {
		return fmt.Errorf("Failed applying default target NAT rule: %w", err)
	}

	return nil
}

// listenAddressRouteApply adds the static route for a listen address.
func (n *ovn) listenAddressRouteApply(listenAddress *net.IPNet) error {
	var nexthop net.IP
	if listenAddress.IP.To4() == nil {
		routerV6, _, err := n.parseRouterIntPortIPv6Net()
		if err == nil {
			nexthop = routerV6
		}
	} else {
		routerV4, _, err := n.parseRouterIntPortIPv4Net()
		if err == nil {
			nexthop = routerV4
		}
	}

	if nexthop == nil {
		return nil
	}

	return n.ovnnb.CreateLogicalRouterRoute(context.TODO(), n.getRouterName(), true, networkOVN.OVNRouterRoute{NextHop: nexthop, Prefix: *listenAddress})
}

// ForwardCreate creates a network forward.
func (n *ovn) ForwardCreate(forward api.NetworkForwardsPost, clientType request.ClientType) error {
	if n.UplinkName() == "none" {
		return errors.New("Isolated OVN network cannot use network forwards")
	}

	reverter := revert.New()
	defer reverter.Fail()

	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member forwards.

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Check if there is an existing forward using the same listen address.
			_, err := dbCluster.GetNetworkForward(ctx, tx.Tx(), n.ID(), forward.ListenAddress)

			return err
		})
		if err == nil {
			return api.StatusErrorf(http.StatusConflict, "A forward for that listen address already exists")
		}

		err = n.checkRelatedListenAddress(forward.ListenAddress)
		if err != nil {
			return err
		}

		// Load before the transaction as a child network loads its parent from the database.
		networkIPv4, networkIPv6, err := n.routerExtPortIPs()
		if err != nil {
			return err
		}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			listenIP := net.ParseIP(forward.ListenAddress)

			if listenIP == nil {
				return fmt.Errorf("Invalid forward listen address %s", forward.ListenAddress)
			}

			allAllocatedIPv4, allAllocatedIPv6, err := n.uplinkAllAllocatedIPs(ctx, tx, n.UplinkName())
			if err != nil {
				return err
			}

			for _, usedIP := range allAllocatedIPv4 {
				// Skip our own network because its a valid overlap.
				if usedIP.Equal(networkIPv4) {
					continue
				}

				if usedIP.Equal(listenIP) {
					return fmt.Errorf("Forward listen address %q overlaps with another network or NIC", forward.ListenAddress)
				}
			}

			for _, usedIP := range allAllocatedIPv6 {
				// Skip our own network because its a valid overlap.
				if usedIP.Equal(networkIPv6) {
					continue
				}

				if usedIP.Equal(listenIP) {
					return fmt.Errorf("Forward listen address %q overlaps with another network or NIC", forward.ListenAddress)
				}
			}
			return err
		})
		if err != nil {
			return err
		}

		// Convert listen address to subnet so we can check its valid and can be used.
		listenAddressNet, err := ParseIPToNet(forward.ListenAddress)
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", forward.ListenAddress, err)
		}

		portMaps, err := n.forwardValidate(listenAddressNet.IP, &forward.NetworkForwardPut)
		if err != nil {
			return err
		}

		// Load the project to get uplink network restrictions.
		var p *api.Project
		var uplink *api.Network

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
			if err != nil {
				return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
			}

			p, err = project.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
			}

			// Get uplink routes.
			_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.UplinkName())
			if err != nil {
				return fmt.Errorf("Failed to load uplink network %q: %w", n.UplinkName(), err)
			}

			return nil
		})
		if err != nil {
			return err
		}

		// Get project restricted routes.
		projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, n.UplinkName())
		if err != nil {
			return err
		}

		externalSubnetsInUse, err := n.getExternalSubnetInUse(n.UplinkName())
		if err != nil {
			return err
		}

		// Check the listen address subnet is allowed within both the uplink's external routes and any
		// project restricted subnets.
		err = n.validateExternalSubnet(uplink, projectRestrictedSubnets, listenAddressNet)
		if err != nil {
			return err
		}

		// Check the listen address subnet doesn't fall within any existing OVN network external subnets.
		for _, externalSubnetUser := range externalSubnetsInUse {
			// Check if usage is from our own network.
			if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
				// Skip checking conflict with our own network's subnet or SNAT address.
				// But do not allow other conflict with other usage types within our own network.
				if externalSubnetUser.usageType == subnetUsageNetwork || externalSubnetUser.usageType == subnetUsageNetworkSNAT {
					continue
				}
			}

			if SubnetContains(&externalSubnetUser.subnet, listenAddressNet) || SubnetContains(listenAddressNet, &externalSubnetUser.subnet) {
				// This error is purposefully vague so that it doesn't reveal any names of
				// resources potentially outside of the network's project.
				return fmt.Errorf("Forward listen address %q overlaps with another network or NIC", listenAddressNet.String())
			}
		}

		var forwardID int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Create forward DB record.
			nodeID := sql.NullInt64{
				Valid: memberSpecific,
				Int64: tx.GetNodeID(),
			}

			dbRecord := dbCluster.NetworkForward{
				NetworkID:     n.ID(),
				NodeID:        nodeID,
				ListenAddress: forward.ListenAddress,
				Description:   forward.Description,
				Ports:         forward.Ports,
			}

			if forward.Ports == nil {
				dbRecord.Ports = []api.NetworkForwardPort{}
			}

			forwardID, err = dbCluster.CreateNetworkForward(ctx, tx.Tx(), dbRecord)
			if err != nil {
				return err
			}

			err = dbCluster.CheckLimits(ctx, tx.Tx(), "networks_forwards", "network_forward", -1, forward.Config, nil)
			if err != nil {
				return err
			}

			err = dbCluster.CreateNetworkForwardConfig(ctx, tx.Tx(), forwardID, forward.Config)
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		reverter.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return dbCluster.DeleteNetworkForward(ctx, tx.Tx(), n.ID(), forwardID)
			})

			_ = n.ovnnb.DeleteLoadBalancer(context.TODO(), n.getLoadBalancerName(forward.ListenAddress))
			_ = n.ovnnb.DeleteLogicalRouterNAT(context.TODO(), n.getRouterName(), "dnat", false, listenAddressNet.IP)
			_ = n.forwardBGPSetupPrefixes()
		})

		err = n.forwardApplyOVN(forward.ListenAddress, portMaps, net.ParseIP(forward.Config["target_address"]))
		if err != nil {
			return err
		}

		// Add internal static route to the network forward (helps with OVN IC).
		err = n.listenAddressRouteApply(listenAddressNet)
		if err != nil {
			return err
		}

		reverter.Add(func() {
			_ = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), networkOVN.OVNRouterRoute{Prefix: *listenAddressNet})
		})

		// Notify online members to refresh their BGP prefixes, offline members rebuild them on startup.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).CreateNetworkForward(n.name, forward)
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	err := n.forwardBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	reverter.Success()
	return nil
}

// ForwardUpdate updates a network forward.
func (n *ovn) ForwardUpdate(listenAddress string, req api.NetworkForwardPut, clientType request.ClientType, ifMatch string) error {
	reverter := revert.New()
	defer reverter.Fail()

	if clientType == request.ClientTypeNormal {
		var curForwardID int64
		var curForward *api.NetworkForward

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			// No memberSpecific filtering needed because OVN doesn't support per-member-forwards
			dbRecord, err := dbCluster.GetNetworkForward(ctx, tx.Tx(), n.ID(), listenAddress)
			if err != nil {
				return err
			}

			curForwardID = dbRecord.ID
			curForward, err = dbRecord.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		portMaps, err := n.forwardValidate(net.ParseIP(curForward.ListenAddress), &req)
		if err != nil {
			return err
		}

		curForwardEtagHash, err := localUtil.EtagHash(curForward.Etag())
		if err != nil {
			return err
		}

		newForward := api.NetworkForward{
			ListenAddress:     curForward.ListenAddress,
			NetworkForwardPut: req,
		}

		newForwardEtagHash, err := localUtil.EtagHash(newForward.Etag())
		if err != nil {
			return err
		}

		if curForwardEtagHash == newForwardEtagHash {
			return nil // Nothing has changed.
		}

		err = n.forwardApplyOVN(newForward.ListenAddress, portMaps, net.ParseIP(newForward.Config["target_address"]))
		if err != nil {
			return err
		}

		reverter.Add(func() {
			// Apply old settings to OVN on failure.
			portMaps, err := n.forwardValidate(net.ParseIP(curForward.ListenAddress), &curForward.NetworkForwardPut)
			if err == nil {
				_ = n.forwardApplyOVN(curForward.ListenAddress, portMaps, net.ParseIP(curForward.Config["target_address"]))
				_ = n.forwardBGPSetupPrefixes()
			}
		})

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Re-check the ETag now, the forward may have been updated since it was loaded.
			if ifMatch != "" {
				dbRecord, err := dbCluster.GetNetworkForward(ctx, tx.Tx(), n.ID(), listenAddress)
				if err != nil {
					return err
				}

				current, err := dbRecord.ToAPI(ctx, tx.Tx())
				if err != nil {
					return err
				}

				err = localUtil.EtagCompare(ifMatch, current.Etag())
				if err != nil {
					return err
				}
			}

			fwd := dbCluster.NetworkForward{
				NetworkID:     n.ID(),
				ListenAddress: listenAddress,
				Description:   newForward.Description,
				Ports:         newForward.Ports,
			}

			err = dbCluster.UpdateNetworkForward(ctx, tx.Tx(), n.ID(), listenAddress, fwd)
			if err != nil {
				return err
			}

			err = dbCluster.CheckLimits(ctx, tx.Tx(), "networks_forwards", "network_forward", curForwardID, newForward.Config, nil)
			if err != nil {
				return err
			}

			err = dbCluster.UpdateNetworkForwardConfig(ctx, tx.Tx(), curForwardID, newForward.Config)
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		reverter.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				fwd := dbCluster.NetworkForward{
					NetworkID:     n.ID(),
					ListenAddress: listenAddress,
					Description:   curForward.Description,
					Ports:         curForward.Ports,
				}

				err = dbCluster.UpdateNetworkForward(ctx, tx.Tx(), n.ID(), listenAddress, fwd)
				if err != nil {
					return err
				}

				err = dbCluster.UpdateNetworkForwardConfig(ctx, tx.Tx(), curForwardID, curForward.Config)
				if err != nil {
					return err
				}

				return nil
			})
		})

		// Notify online members to refresh their BGP prefixes, offline members rebuild them on startup.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).UpdateNetworkForward(n.name, curForward.ListenAddress, req, "")
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	err := n.forwardBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	reverter.Success()
	return nil
}

// ForwardDelete deletes a network forward.
func (n *ovn) ForwardDelete(listenAddress string, clientType request.ClientType) error {
	if clientType == request.ClientTypeNormal {
		var forwardID int64
		var forward *api.NetworkForward

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			// No memberSpecific filtering needed because OVN doesn't support per-member-forwards
			dbRecord, err := dbCluster.GetNetworkForward(ctx, tx.Tx(), n.ID(), listenAddress)
			if err != nil {
				return err
			}

			forwardID = dbRecord.ID
			forward, err = dbRecord.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		// Refuse to release a listen address still used as the external address of an instance NIC.
		listenIP := net.ParseIP(forward.ListenAddress)
		err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
			for _, keyPrefix := range []string{"ipv4", "ipv6"} {
				extIP := net.ParseIP(nicConfig[fmt.Sprintf("%s.address.external", keyPrefix)])
				if extIP != nil && extIP.Equal(listenIP) {
					return api.StatusErrorf(http.StatusBadRequest, "Network forward is in use as the external address of an instance NIC")
				}
			}

			return nil
		})
		if err != nil {
			return err
		}

		// Delete the network forward itself.
		err = n.ovnnb.DeleteLoadBalancer(context.TODO(), n.getLoadBalancerName(forward.ListenAddress))
		if err != nil {
			return fmt.Errorf("Failed deleting OVN load balancer: %w", err)
		}

		err = n.forwardApplyDefaultTargetNAT(net.ParseIP(forward.ListenAddress), n.getLoadBalancerName(forward.ListenAddress), nil)
		if err != nil {
			return fmt.Errorf("Failed deleting default target NAT rule: %w", err)
		}

		// Delete static route to network forward if present.
		vip, err := ParseIPToNet(forward.ListenAddress)
		if err != nil {
			return err
		}

		_ = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), networkOVN.OVNRouterRoute{Prefix: *vip})

		// Delete the database records.
		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return dbCluster.DeleteNetworkForward(ctx, tx.Tx(), n.ID(), forwardID)
		})
		if err != nil {
			return err
		}

		// Notify online members to refresh their BGP prefixes, offline members rebuild them on startup.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).DeleteNetworkForward(n.name, forward.ListenAddress)
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	err := n.forwardBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	return nil
}

// loadBalancerFlattenVIPs flattens port maps into format compatible with OVN load balancers.
func (n *ovn) loadBalancerFlattenVIPs(listenAddress net.IP, portMaps []*loadBalancerPortMap) []networkOVN.OVNLoadBalancerVIP {
	var vips []networkOVN.OVNLoadBalancerVIP

	for _, portMap := range portMaps {
		for i, lp := range portMap.listenPorts {
			vip := networkOVN.OVNLoadBalancerVIP{
				ListenAddress: listenAddress,
				Protocol:      portMap.protocol,
				ListenPort:    lp,
			}

			for _, target := range portMap.targets {
				targetPort := lp // Default to using same port as listen port for target port.
				targetPortsLen := len(target.ports)

				if targetPortsLen == 1 {
					// If a single target port is specified, forward all listen ports to it.
					targetPort = target.ports[0]
				} else if targetPortsLen > 1 {
					// If more than 1 target port specified, use listen port index to get the
					// target port to use.
					targetPort = target.ports[i]
				}

				vip.Targets = append(vip.Targets, networkOVN.OVNLoadBalancerTarget{
					Address: target.address,
					Port:    targetPort,
				})
			}

			vips = append(vips, vip)
		}
	}

	return vips
}

// loadBalancerApplyOVN applies the OVN load balancer.
func (n *ovn) loadBalancerApplyOVN(listenAddress string, portMaps []*loadBalancerPortMap, put api.NetworkLoadBalancerPut) error {
	vips := n.loadBalancerFlattenVIPs(net.ParseIP(listenAddress), portMaps)

	// Look at health checking configuration.
	healthCheck, err := n.getHealthCheck(put)
	if err != nil {
		return err
	}

	if healthCheck != nil {
		for i := range vips {
			vips[i].HealthCheck = healthCheck
		}
	}

	err = n.ovnnb.CreateLoadBalancer(context.TODO(), n.getLoadBalancerName(listenAddress), n.getRouterName(), n.getIntSwitchName(), vips...)
	if err != nil {
		return fmt.Errorf("Failed applying OVN load balancer: %w", err)
	}

	return nil
}

// listenerRecords returns the network's forwards and load balancers.
func (n *ovn) listenerRecords() ([]api.NetworkForward, []api.NetworkLoadBalancer, error) {
	var forwards []api.NetworkForward
	var loadBalancers []api.NetworkLoadBalancer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		networkID := n.ID()

		dbForwards, err := dbCluster.GetNetworkForwards(ctx, tx.Tx(), dbCluster.NetworkForwardFilter{NetworkID: &networkID})
		if err != nil {
			return fmt.Errorf("Failed loading network forwards: %w", err)
		}

		for _, dbForward := range dbForwards {
			forward, err := dbForward.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			forwards = append(forwards, *forward)
		}

		dbLoadBalancers, err := dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{NetworkID: &networkID})
		if err != nil {
			return fmt.Errorf("Failed loading network load balancers: %w", err)
		}

		for _, dbLoadBalancer := range dbLoadBalancers {
			loadBalancer, err := dbLoadBalancer.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			loadBalancers = append(loadBalancers, *loadBalancer)
		}

		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	return forwards, loadBalancers, nil
}

// validateListenersForParent checks the listen addresses are usable with the new config.
func (n *ovn) validateListenersForParent(config map[string]string) error {
	forwards, loadBalancers, err := n.listenerRecords()
	if err != nil {
		return err
	}

	if len(forwards) == 0 && len(loadBalancers) == 0 {
		return nil
	}

	uplinkName := config["network"]
	routerConfig := config
	related := []*ovn{n}

	if config["parent"] != "" {
		parentNet, err := LoadByName(n.state, n.project, config["parent"])
		if err != nil {
			return fmt.Errorf("Failed loading parent network %q: %w", config["parent"], err)
		}

		parentOVN, ok := parentNet.(*ovn)
		if !ok {
			return fmt.Errorf("Parent network %q isn't an OVN network", config["parent"])
		}

		uplinkName = parentOVN.config["network"]
		routerConfig = parentOVN.config

		related, err = parentOVN.relatedNetworks()
		if err != nil {
			return err
		}
	}

	if uplinkName == "none" {
		return errors.New("Network forwards and load balancers require an uplink")
	}

	var p *api.Project
	var uplink *api.Network
	var allAllocatedIPs []net.IP

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
		}

		p, err = project.ToAPI(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
		}

		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, uplinkName)
		if err != nil {
			return fmt.Errorf("Failed to load uplink network %q: %w", uplinkName, err)
		}

		allocatedIPv4, allocatedIPv6, err := n.uplinkAllAllocatedIPs(ctx, tx, uplinkName)
		if err != nil {
			return err
		}

		allAllocatedIPs = append(allocatedIPv4, allocatedIPv6...)

		return nil
	})
	if err != nil {
		return err
	}

	projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, uplinkName)
	if err != nil {
		return err
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(uplinkName)
	if err != nil {
		return err
	}

	// The destination router addresses are valid listen addresses.
	routerIPs := []net.IP{net.ParseIP(routerConfig[ovnVolatileUplinkIPv4]), net.ParseIP(routerConfig[ovnVolatileUplinkIPv6])}

	listenAddresses := make([]string, 0, len(forwards)+len(loadBalancers))
	for _, forward := range forwards {
		listenAddresses = append(listenAddresses, forward.ListenAddress)
	}

	for _, loadBalancer := range loadBalancers {
		listenAddresses = append(listenAddresses, loadBalancer.ListenAddress)
	}

	for _, listenAddress := range listenAddresses {
		listenAddressNet, err := ParseIPToNet(listenAddress)
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", listenAddress, err)
		}

		err = n.validateExternalSubnet(uplink, projectRestrictedSubnets, listenAddressNet)
		if err != nil {
			return err
		}

		for _, externalSubnetUser := range externalSubnetsInUse {
			if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
				continue
			}

			if SubnetContains(&externalSubnetUser.subnet, listenAddressNet) || SubnetContains(listenAddressNet, &externalSubnetUser.subnet) {
				return fmt.Errorf("Listen address %q overlaps with another network or NIC", listenAddress)
			}
		}

		for _, usedIP := range allAllocatedIPs {
			if usedIP.Equal(listenAddressNet.IP) && !slices.ContainsFunc(routerIPs, usedIP.Equal) {
				return fmt.Errorf("Listen address %q overlaps with another network or NIC", listenAddress)
			}
		}

		err = n.checkListenAddressInNetworks(related, listenAddress)
		if err != nil {
			return err
		}
	}

	return nil
}

// forExternalAddressNICs runs f for each started NIC with an external address.
func (n *ovn) forExternalAddressNICs(f func(extIP net.IP, intNet net.IPNet) error) error {
	activePorts, err := n.ovnnb.GetLogicalSwitchActivePorts(context.TODO(), n.getIntSwitchName())
	if err != nil {
		return fmt.Errorf("Failed getting active ports: %w", err)
	}

	return UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		portName := n.getInstanceDevicePortName(inst.Config["volatile.uuid"], nicName)

		_, found := activePorts[portName]
		if !found {
			return nil
		}

		portIPs, err := n.ovnnb.GetLogicalSwitchPortIPs(context.TODO(), portName)
		if err != nil {
			return err
		}

		for _, keyPrefix := range []string{"ipv4", "ipv6"} {
			extIP := net.ParseIP(nicConfig[keyPrefix+".address.external"])
			if extIP == nil {
				continue
			}

			intIdx := slices.IndexFunc(portIPs, func(ip net.IP) bool { return (ip.To4() != nil) == (keyPrefix == "ipv4") })
			if intIdx < 0 {
				continue
			}

			err = f(extIP, IPToNet(portIPs[intIdx]))
			if err != nil {
				return err
			}
		}

		return nil
	})
}

// removeListenerOVN removes the load balancer and static route of a listen address.
func (n *ovn) removeListenerOVN(listenAddress string) error {
	err := n.ovnnb.DeleteLoadBalancer(context.TODO(), n.getLoadBalancerName(listenAddress))
	if err != nil {
		return fmt.Errorf("Failed deleting OVN load balancer: %w", err)
	}

	listenAddressNet, err := ParseIPToNet(listenAddress)
	if err != nil {
		return err
	}

	err = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), networkOVN.OVNRouterRoute{Prefix: *listenAddressNet})
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return fmt.Errorf("Failed deleting OVN static route: %w", err)
	}

	return nil
}

// detachListeners removes the forwards, load balancers and NIC SNAT rules from the current router.
func (n *ovn) detachListeners() error {
	forwards, loadBalancers, err := n.listenerRecords()
	if err != nil {
		return err
	}

	for _, forward := range forwards {
		err = n.removeListenerOVN(forward.ListenAddress)
		if err != nil {
			return err
		}

		err = n.ovnnb.DeleteLogicalRouterNAT(context.TODO(), n.getRouterName(), "dnat", false, net.ParseIP(forward.ListenAddress))
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return fmt.Errorf("Failed deleting default target NAT rule: %w", err)
		}
	}

	for _, loadBalancer := range loadBalancers {
		err = n.removeListenerOVN(loadBalancer.ListenAddress)
		if err != nil {
			return err
		}
	}

	return n.forExternalAddressNICs(func(_ net.IP, intNet net.IPNet) error {
		err := n.ovnnb.DeleteLogicalRouterNATByLogicalIP(context.TODO(), n.getRouterName(), "snat", &intNet)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return fmt.Errorf("Failed deleting NIC SNAT rule: %w", err)
		}

		return nil
	})
}

// attachListeners applies the forwards, load balancers and NIC SNAT rules to the current router.
func (n *ovn) attachListeners() error {
	forwards, loadBalancers, err := n.listenerRecords()
	if err != nil {
		return err
	}

	for _, forward := range forwards {
		listenAddressNet, err := ParseIPToNet(forward.ListenAddress)
		if err != nil {
			return err
		}

		portMaps, err := n.forwardValidate(listenAddressNet.IP, &forward.NetworkForwardPut)
		if err != nil {
			return err
		}

		err = n.forwardApplyOVN(forward.ListenAddress, portMaps, net.ParseIP(forward.Config["target_address"]))
		if err != nil {
			return err
		}

		err = n.listenAddressRouteApply(listenAddressNet)
		if err != nil {
			return err
		}
	}

	for _, loadBalancer := range loadBalancers {
		listenAddressNet, err := ParseIPToNet(loadBalancer.ListenAddress)
		if err != nil {
			return err
		}

		portMaps, err := n.loadBalancerValidate(listenAddressNet.IP, &loadBalancer.NetworkLoadBalancerPut)
		if err != nil {
			return err
		}

		err = n.loadBalancerApplyOVN(loadBalancer.ListenAddress, portMaps, loadBalancer.NetworkLoadBalancerPut)
		if err != nil {
			return err
		}

		err = n.listenAddressRouteApply(listenAddressNet)
		if err != nil {
			return err
		}
	}

	err = n.forExternalAddressNICs(func(extIP net.IP, intNet net.IPNet) error {
		err := n.ovnnb.CreateLogicalRouterNAT(context.TODO(), n.getRouterName(), "snat", &intNet, extIP, nil, false, true)
		if err != nil {
			return fmt.Errorf("Failed to add SNAT %q: %w", extIP.String(), err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	err = n.forwardBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	err = n.loadBalancerBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	return nil
}

// LoadBalancerCreate creates a network load balancer.
func (n *ovn) LoadBalancerCreate(loadBalancer api.NetworkLoadBalancersPost, clientType request.ClientType) error {
	if n.UplinkName() == "none" {
		return errors.New("Isolated OVN network cannot use network load balancers")
	}

	reverter := revert.New()
	defer reverter.Fail()

	if clientType == request.ClientTypeNormal {
		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Check if there is an existing load balancer using the same listen address.
			_, err := dbCluster.GetNetworkLoadBalancer(ctx, tx.Tx(), n.ID(), loadBalancer.ListenAddress)
			if err != nil {
				return err
			}

			return nil
		})
		if err == nil {
			return api.StatusErrorf(http.StatusConflict, "A load balancer for that listen address already exists")
		}

		err = n.checkRelatedListenAddress(loadBalancer.ListenAddress)
		if err != nil {
			return err
		}

		// Load before the transaction as a child network loads its parent from the database.
		networkIPv4, networkIPv6, err := n.routerExtPortIPs()
		if err != nil {
			return err
		}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			listenIP := net.ParseIP(loadBalancer.ListenAddress)

			if listenIP == nil {
				return fmt.Errorf("Invalid load balancer listen address %s", loadBalancer.ListenAddress)
			}

			allAllocatedIPv4, allAllocatedIPv6, err := n.uplinkAllAllocatedIPs(ctx, tx, n.UplinkName())
			if err != nil {
				return err
			}

			for _, usedIP := range allAllocatedIPv4 {
				// Skip our own network because its a valid overlap.
				if usedIP.Equal(networkIPv4) {
					continue
				}

				if usedIP.Equal(listenIP) {
					return fmt.Errorf("Load balancer listen address %q overlaps with another network or NIC", loadBalancer.ListenAddress)
				}
			}

			for _, usedIP := range allAllocatedIPv6 {
				// Skip our own network because its a valid overlap.
				if usedIP.Equal(networkIPv6) {
					continue
				}

				if usedIP.Equal(listenIP) {
					return fmt.Errorf("Load balancer listen address %q overlaps with another network or NIC", loadBalancer.ListenAddress)
				}
			}
			return err
		})
		if err != nil {
			return err
		}

		// Convert listen address to subnet so we can check its valid and can be used.
		listenAddressNet, err := ParseIPToNet(loadBalancer.ListenAddress)
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", loadBalancer.ListenAddress, err)
		}

		portMaps, err := n.loadBalancerValidate(listenAddressNet.IP, &loadBalancer.NetworkLoadBalancerPut)
		if err != nil {
			return err
		}

		// Load the project to get uplink network restrictions.
		var p *api.Project
		var uplink *api.Network

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
			if err != nil {
				return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
			}

			p, err = project.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
			}

			// Get uplink routes.
			_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.UplinkName())
			if err != nil {
				return fmt.Errorf("Failed to load uplink network %q: %w", n.UplinkName(), err)
			}

			return nil
		})
		if err != nil {
			return err
		}

		// Get project restricted routes.
		projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, n.UplinkName())
		if err != nil {
			return err
		}

		externalSubnetsInUse, err := n.getExternalSubnetInUse(n.UplinkName())
		if err != nil {
			return err
		}

		// Check the listen address subnet is allowed within both the uplink's external routes and any
		// project restricted subnets.
		err = n.validateExternalSubnet(uplink, projectRestrictedSubnets, listenAddressNet)
		if err != nil {
			return err
		}

		// Check the listen address subnet doesn't fall within any existing OVN network external subnets.
		for _, externalSubnetUser := range externalSubnetsInUse {
			// Check if usage is from our own network.
			if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
				// Skip checking conflict with our own network's subnet or SNAT address.
				// But do not allow other conflict with other usage types within our own network.
				if externalSubnetUser.usageType == subnetUsageNetwork || externalSubnetUser.usageType == subnetUsageNetworkSNAT {
					continue
				}
			}

			if SubnetContains(&externalSubnetUser.subnet, listenAddressNet) || SubnetContains(listenAddressNet, &externalSubnetUser.subnet) {
				// This error is purposefully vague so that it doesn't reveal any names of
				// resources potentially outside of the network's project.
				return fmt.Errorf("Load balancer listen address %q overlaps with another network or NIC", listenAddressNet.String())
			}
		}

		var loadBalancerID int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Create load balancer DB record.
			lb := dbCluster.NetworkLoadBalancer{
				NetworkID:     n.ID(),
				ListenAddress: loadBalancer.ListenAddress,
				Description:   loadBalancer.Description,
				Backends:      loadBalancer.Backends,
				Ports:         loadBalancer.Ports,
			}

			loadBalancerID, err = dbCluster.CreateNetworkLoadBalancer(ctx, tx.Tx(), lb)
			if err != nil {
				return err
			}

			// Save the load balancer configuration.
			err = dbCluster.CheckLimits(ctx, tx.Tx(), "networks_load_balancers", "network_load_balancer", -1, loadBalancer.Config, nil)
			if err != nil {
				return err
			}

			err = dbCluster.CreateNetworkLoadBalancerConfig(ctx, tx.Tx(), loadBalancerID, loadBalancer.Config)
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		reverter.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return dbCluster.DeleteNetworkLoadBalancer(ctx, tx.Tx(), n.ID(), loadBalancerID)
			})

			_ = n.ovnnb.DeleteLoadBalancer(context.TODO(), n.getLoadBalancerName(loadBalancer.ListenAddress))
			_ = n.loadBalancerBGPSetupPrefixes()
		})

		err = n.loadBalancerApplyOVN(loadBalancer.ListenAddress, portMaps, loadBalancer.NetworkLoadBalancerPut)
		if err != nil {
			return err
		}

		// Add internal static route to the load-balancer (helps with OVN IC).
		err = n.listenAddressRouteApply(listenAddressNet)
		if err != nil {
			return err
		}

		reverter.Add(func() {
			_ = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), networkOVN.OVNRouterRoute{Prefix: *listenAddressNet})
		})

		// Notify online members to refresh their BGP prefixes, offline members rebuild them on startup.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).CreateNetworkLoadBalancer(n.name, loadBalancer)
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	err := n.loadBalancerBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	reverter.Success()
	return nil
}

// LoadBalancerUpdate updates a network load balancer.
func (n *ovn) LoadBalancerUpdate(listenAddress string, req api.NetworkLoadBalancerPut, clientType request.ClientType, ifMatch string) error {
	reverter := revert.New()
	defer reverter.Fail()

	if clientType == request.ClientTypeNormal {
		var curLoadBalancer *api.NetworkLoadBalancer
		var curLoadBalancerID int64

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			networkID := n.ID()

			// Get the load balancer.
			dbLoadBalancers, err := dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{
				NetworkID:     &networkID,
				ListenAddress: &listenAddress,
			})
			if err != nil {
				return err
			}

			if len(dbLoadBalancers) != 1 {
				return api.StatusErrorf(http.StatusNotFound, "Network load balancer not found")
			}

			// Get the API struct.
			curLoadBalancer, err = dbLoadBalancers[0].ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			curLoadBalancerID = dbLoadBalancers[0].ID

			return nil
		})
		if err != nil {
			return err
		}

		portMaps, err := n.loadBalancerValidate(net.ParseIP(curLoadBalancer.ListenAddress), &req)
		if err != nil {
			return err
		}

		curEtagHash, err := localUtil.EtagHash(curLoadBalancer.Etag())
		if err != nil {
			return err
		}

		newLoadBalancer := api.NetworkLoadBalancer{
			ListenAddress:          curLoadBalancer.ListenAddress,
			NetworkLoadBalancerPut: req,
		}

		newLoadBalancerEtagHash, err := localUtil.EtagHash(newLoadBalancer.Etag())
		if err != nil {
			return err
		}

		if curEtagHash == newLoadBalancerEtagHash {
			return nil // Nothing has changed.
		}

		err = n.loadBalancerApplyOVN(newLoadBalancer.ListenAddress, portMaps, newLoadBalancer.NetworkLoadBalancerPut)
		if err != nil {
			return err
		}

		reverter.Add(func() {
			// Apply old settings to OVN on failure.
			portMaps, err := n.loadBalancerValidate(net.ParseIP(curLoadBalancer.ListenAddress), &curLoadBalancer.NetworkLoadBalancerPut)
			if err != nil {
				return
			}

			_ = n.loadBalancerApplyOVN(curLoadBalancer.ListenAddress, portMaps, curLoadBalancer.NetworkLoadBalancerPut)
			_ = n.loadBalancerBGPSetupPrefixes()
		})

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Re-check the ETag now, the load balancer may have been updated since it was loaded.
			if ifMatch != "" {
				dbRecord, err := dbCluster.GetNetworkLoadBalancer(ctx, tx.Tx(), n.ID(), listenAddress)
				if err != nil {
					return err
				}

				current, err := dbRecord.ToAPI(ctx, tx.Tx())
				if err != nil {
					return err
				}

				err = localUtil.EtagCompare(ifMatch, current.Etag())
				if err != nil {
					return err
				}
			}

			lb := dbCluster.NetworkLoadBalancer{
				NetworkID:     n.ID(),
				ListenAddress: listenAddress,
				Description:   newLoadBalancer.Description,
				Backends:      newLoadBalancer.Backends,
				Ports:         newLoadBalancer.Ports,
			}

			err = dbCluster.UpdateNetworkLoadBalancer(ctx, tx.Tx(), n.ID(), listenAddress, lb)
			if err != nil {
				return err
			}

			err = dbCluster.CheckLimits(ctx, tx.Tx(), "networks_load_balancers", "network_load_balancer", curLoadBalancerID, newLoadBalancer.Config, nil)
			if err != nil {
				return err
			}

			err = dbCluster.UpdateNetworkLoadBalancerConfig(ctx, tx.Tx(), curLoadBalancerID, newLoadBalancer.Config)
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		reverter.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				lb := dbCluster.NetworkLoadBalancer{
					NetworkID:     n.ID(),
					ListenAddress: listenAddress,
					Description:   curLoadBalancer.Description,
					Backends:      curLoadBalancer.Backends,
					Ports:         curLoadBalancer.Ports,
				}

				err = dbCluster.UpdateNetworkLoadBalancer(ctx, tx.Tx(), n.ID(), listenAddress, lb)
				if err != nil {
					return err
				}

				err = dbCluster.UpdateNetworkLoadBalancerConfig(ctx, tx.Tx(), curLoadBalancerID, curLoadBalancer.Config)
				if err != nil {
					return err
				}

				return nil
			})
		})

		// Notify online members to refresh their BGP prefixes, offline members rebuild them on startup.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).UpdateNetworkLoadBalancer(n.name, curLoadBalancer.ListenAddress, req, "")
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	err := n.loadBalancerBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	reverter.Success()
	return nil
}

// LoadBalancerState returns the current state of the load balancer.
func (n *ovn) LoadBalancerState(lb api.NetworkLoadBalancer) (*api.NetworkLoadBalancerState, error) {
	lbState := &api.NetworkLoadBalancerState{}

	if util.IsTrue(lb.Config["healthcheck"]) {
		lbState.BackendHealth = map[string]api.NetworkLoadBalancerStateBackendHealth{}

		// Get the OVN load balancers as those hold the logical ports of the backends.
		ovnLBs := map[string]ovnNB.LoadBalancer{}
		for _, protocol := range []string{"tcp", "udp"} {
			ovnLB, err := n.ovnnb.GetLoadBalancer(context.TODO(), networkOVN.OVNLoadBalancer(fmt.Sprintf("%s-%s", n.getLoadBalancerName(lb.ListenAddress), protocol)))
			if err != nil {
				if errors.Is(err, networkOVN.ErrNotFound) {
					continue
				}

				return nil, fmt.Errorf("Failed retrieving OVN load-balancer: %w", err)
			}

			ovnLBs[protocol] = *ovnLB
		}

		for _, backend := range lb.Backends {
			backendHealth := api.NetworkLoadBalancerStateBackendHealth{}
			backendHealth.Address = backend.TargetAddress
			backendHealth.Ports = []api.NetworkLoadBalancerStateBackendHealthPort{}

			for _, lbPort := range lb.Ports {
				if !slices.Contains(lbPort.TargetBackend, backend.Name) {
					continue
				}

				// Check valid listen port(s) supplied.
				listenPortRanges := util.SplitNTrimSpace(lbPort.ListenPort, ",", -1, true)
				if len(listenPortRanges) <= 0 {
					return nil, fmt.Errorf("Missing listen port in port specification %q", lbPort.ListenPort)
				}

				for _, pr := range listenPortRanges {
					portFirst, portRange, err := ParsePortRange(pr)
					if err != nil {
						return nil, fmt.Errorf("Invalid listen port in port specification %q: %w", lbPort.ListenPort, err)
					}

					for i := range portRange {
						port := portFirst + i

						status, err := n.ovnsb.GetServiceHealth(context.TODO(), ovnLBs[lbPort.Protocol], backend.TargetAddress, int(port))
						if err != nil {
							return nil, fmt.Errorf("Failed retrieving OVN load-balancer health: %w", err)
						}

						portHealth := api.NetworkLoadBalancerStateBackendHealthPort{
							Protocol: lbPort.Protocol,
							Port:     int(port),
							Status:   status,
						}

						backendHealth.Ports = append(backendHealth.Ports, portHealth)
					}
				}
			}

			lbState.BackendHealth[backend.Name] = backendHealth
		}
	}

	return lbState, nil
}

// LoadBalancerDelete deletes a network load balancer.
func (n *ovn) LoadBalancerDelete(listenAddress string, clientType request.ClientType) error {
	if clientType == request.ClientTypeNormal {
		var lb *dbCluster.NetworkLoadBalancer

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			networkID := n.ID()

			dbLoadBalancers, err := dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{
				NetworkID:     &networkID,
				ListenAddress: &listenAddress,
			})
			if err != nil {
				return err
			}

			if len(dbLoadBalancers) != 1 {
				return api.StatusErrorf(http.StatusNotFound, "Network load balancer not found")
			}

			lb = &dbLoadBalancers[0]

			return nil
		})
		if err != nil {
			return err
		}

		// Delete the load balancer itself.
		err = n.ovnnb.DeleteLoadBalancer(context.TODO(), n.getLoadBalancerName(lb.ListenAddress))
		if err != nil {
			return fmt.Errorf("Failed deleting OVN load balancer: %w", err)
		}

		// Delete static route to load-balancer if present.
		vip, err := ParseIPToNet(lb.ListenAddress)
		if err != nil {
			return err
		}

		_ = n.ovnnb.DeleteLogicalRouterRoute(context.TODO(), n.getRouterName(), networkOVN.OVNRouterRoute{Prefix: *vip})

		// Delete the database records.
		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return dbCluster.DeleteNetworkLoadBalancer(ctx, tx.Tx(), n.ID(), lb.ID)
		})
		if err != nil {
			return err
		}

		// Notify online members to refresh their BGP prefixes, offline members rebuild them on startup.
		notifier, err := cluster.NewNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(n.project).DeleteNetworkLoadBalancer(n.name, lb.ListenAddress)
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	err := n.loadBalancerBGPSetupPrefixes()
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	return nil
}

func (n *ovn) getHealthCheck(loadBalancer api.NetworkLoadBalancerPut) (*networkOVN.OVNLoadBalancerHealthCheck, error) {
	// Check if load-balancer is enabled.
	if !util.IsTrue(loadBalancer.Config["healthcheck"]) {
		return nil, nil
	}

	// Get IPv4 checker.
	var checkerIPV4 net.IP
	_, ipv4Net, err := n.parseRouterIntPortIPv4Net()
	if err == nil && ipv4Net != nil {
		checkerIPV4 = dhcpalloc.GetIP(ipv4Net, -2)
	}

	// Get IPv6 checker.
	var checkerIPV6 net.IP
	_, ipv6Net, err := n.parseRouterIntPortIPv6Net()
	if err == nil && ipv6Net != nil {
		checkerIPV6 = dhcpalloc.GetIP(ipv6Net, -2)
	}

	// Parse the healthcheck options.
	hcInterval, err := strconv.Atoi(loadBalancer.Config["healthcheck.interval"])
	if err != nil && loadBalancer.Config["healthcheck.interval"] != "" {
		return nil, err
	}

	hcTimeout, err := strconv.Atoi(loadBalancer.Config["healthcheck.timeout"])
	if err != nil && loadBalancer.Config["healthcheck.timeout"] != "" {
		return nil, err
	}

	hcFailureCount, err := strconv.Atoi(loadBalancer.Config["healthcheck.failure_count"])
	if err != nil && loadBalancer.Config["healthcheck.failure_count"] != "" {
		return nil, err
	}

	hcSuccessCount, err := strconv.Atoi(loadBalancer.Config["healthcheck.success_count"])
	if err != nil && loadBalancer.Config["healthcheck.success_count"] != "" {
		return nil, err
	}

	// Prepare the load-balancer health check.
	healthCheck := &networkOVN.OVNLoadBalancerHealthCheck{
		CheckerIPV4: checkerIPV4,
		CheckerIPV6: checkerIPV6,

		Interval:     hcInterval,
		Timeout:      hcTimeout,
		FailureCount: hcFailureCount,
		SuccessCount: hcSuccessCount,
	}

	return healthCheck, nil
}

// Leases returns a list of leases for the OVN network. Those are directly extracted from the OVN database.
func (n *ovn) Leases(projectName string, clientType request.ClientType, unknown bool) ([]api.NetworkLease, error) {
	var err error
	leases := []api.NetworkLease{}

	// If requested project matches network's project then include gateway IPs.
	if projectName == n.project {
		// Add our own gateway IPs.
		for _, addr := range []string{n.config["ipv4.address"], n.config["ipv6.address"]} {
			ipAddress, _, _ := net.ParseCIDR(addr)
			if ipAddress != nil {
				leases = append(leases, api.NetworkLease{
					Hostname: fmt.Sprintf("%s.gw", n.Name()),
					Address:  ipAddress.String(),
					Type:     "gateway",
				})
			}
		}
	}

	// Get all the instances in the requested project that are connected to this network.
	filter := dbCluster.InstanceFilter{Project: &projectName}
	err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		// Get the instance UUID needed for OVN port name generation.
		instanceUUID := inst.Config["volatile.uuid"]
		if instanceUUID == "" {
			return nil
		}

		devIPs, err := n.InstanceDevicePortIPs(instanceUUID, nicName)
		if err != nil {
			return nil // There is likely no active port and so no leases.
		}

		// Fill in the hwaddr from volatile.
		if nicConfig["hwaddr"] == "" {
			nicConfig["hwaddr"] = inst.Config[fmt.Sprintf("volatile.%s.hwaddr", nicName)]
		}

		// Parse the MAC.
		hwAddr, _ := net.ParseMAC(nicConfig["hwaddr"])

		// Add the leases.
		for _, ip := range devIPs {
			leaseType := "dynamic"
			if nicAddressIP(nicConfig["ipv4.address"]) == ip.String() || nicAddressIP(nicConfig["ipv6.address"]) == ip.String() {
				leaseType = "static"
			}

			leases = append(leases, api.NetworkLease{
				Hostname: inst.Name,
				Address:  ip.String(),
				Hwaddr:   hwAddr.String(),
				Type:     leaseType,
				Location: inst.Node,
			})
		}

		return nil
	}, filter)
	if err != nil {
		return nil, err
	}

	return leases, nil
}

// localPeerCreate creates a network peering with another local network.
func (n *ovn) localPeerCreate(peer api.NetworkPeersPost) error {
	ctx := context.TODO()

	reverter := revert.New()
	defer reverter.Fail()

	// Get the peer DB record.
	var peerInfo *api.NetworkPeer
	err := n.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Load peering to get mutual peering info.
		dbPeer, err := dbCluster.GetNetworkPeer(ctx, tx.Tx(), n.id, peer.Name)
		if err != nil {
			return fmt.Errorf("Failed getting network peer DB object: %w", err)
		}

		var apiErr error
		peerInfo, apiErr = dbPeer.ToAPI(ctx, tx.Tx())
		if apiErr != nil {
			return fmt.Errorf("Failed converting network peer DB object to API object: %w", apiErr)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Validate the peer.
	if peerInfo.Status != api.NetworkStatusCreated {
		return fmt.Errorf("Only peerings in %q state can be setup", api.NetworkStatusCreated)
	}

	// Apply router security policies.
	// Should have been done during network setup, but ensure its done here anyway.
	err = n.logicalRouterPolicySetup(n.ovnnb)
	if err != nil {
		return fmt.Errorf("Failed applying local router security policy: %w", err)
	}

	targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
	if err != nil {
		return fmt.Errorf("Failed loading target network: %w", err)
	}

	targetOVNNet, ok := targetNet.(*ovn)
	if !ok {
		return errors.New("Target network is not ovn interface type")
	}

	opts, err := n.peerGetLocalOpts()
	if err != nil {
		return err
	}

	err = n.peerSetup(n.ovnnb, targetOVNNet, *opts)
	if err != nil {
		return err
	}

	reverter.Success()
	return nil
}

// remotePeerCreate creates a network peering with an OVN-IC.
func (n *ovn) remotePeerCreate(peer api.NetworkPeersPost) error {
	ctx := context.TODO()

	reverter := revert.New()
	defer reverter.Fail()

	// Load the project.
	var p *api.Project
	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = project.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
	}

	// Validate restrictions.
	if !project.NetworkIntegrationAllowed(p.Config, peer.TargetIntegration) {
		return api.StatusErrorf(http.StatusForbidden, "Project isn't allowed to use this network integration")
	}

	// Load the integration.
	var integration *api.NetworkIntegration
	err = n.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		entry, err := dbCluster.GetNetworkIntegration(ctx, tx.Tx(), peer.TargetIntegration)
		if err != nil {
			return err
		}

		integration, err = entry.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load network integration %q: %w", peer.TargetIntegration, err)
	}

	// Get ICNB.
	icnb, err := networkOVN.NewICNB(integration.Config["ovn.northbound_connection"], integration.Config["ovn.ca_cert"], integration.Config["ovn.client_cert"], integration.Config["ovn.client_key"])
	if err != nil {
		return err
	}

	// Get ICSB.
	icsb, err := networkOVN.NewICSB(integration.Config["ovn.southbound_connection"], integration.Config["ovn.ca_cert"], integration.Config["ovn.client_cert"], integration.Config["ovn.client_key"])
	if err != nil {
		return err
	}

	// Get the OVN AZ name.
	azName, err := n.ovnnb.GetName(ctx)
	if err != nil {
		return err
	}

	// Get the list of interconnect gateways.
	gateways, err := icsb.GetGateways(ctx, azName)
	if err != nil {
		return err
	}

	if len(gateways) == 0 {
		return errors.New("No chassis gateways available for interconnect")
	}

	// Determine the transit switch name.
	pattern := integration.Config["ovn.transit.pattern"]
	if pattern == "" {
		pattern = "ts-incus-{{ integrationName }}-{{ projectName }}-{{ networkName }}"
	}

	tsValues := map[string]string{
		"projectName":     n.project,
		"networkName":     n.name,
		"integrationName": integration.Name,
		"peerName":        peer.Name,
	}

	// Different values can render to the same name, so keep track of those the pattern uses.
	tsContext := pongo2.Context{}
	tsOrigin := map[string]string{}
	for k, v := range tsValues {
		tsContext[k] = v

		if strings.Contains(pattern, k) {
			tsOrigin[k] = v
		}
	}

	tsNameRendered, err := internalUtil.RenderTemplate(pattern, tsContext)
	if err != nil {
		return err
	}

	tsName := networkOVN.OVNSwitch(tsNameRendered)

	// Determine the chassis group name.
	cgName := networkOVN.OVNChassisGroup(tsName)

	// Create the chassis group.
	err = n.ovnnb.CreateChassisGroup(ctx, cgName, false)
	if err != nil {
		return err
	}

	reverter.Add(func() { _ = n.ovnnb.DeleteChassisGroup(ctx, cgName) })

	// Seed the stable random number generator with the transit switch name.
	// This should cause a reasonable spread of networks on the available IC gateway chassis.
	r, err := localUtil.GetStableRandomGenerator(tsNameRendered)
	if err != nil {
		return fmt.Errorf("Failed generating stable random chassis group priority: %w", err)
	}

	// Assign some priorities.
	for _, gateway := range gateways {
		err = n.ovnnb.SetChassisGroupPriority(ctx, cgName, gateway, r.Intn(ovnChassisPriorityMax+1))
		if err != nil {
			return err
		}
	}

	// Create the transit switch if it doesn't exist already.
	err = icnb.CreateTransitSwitch(ctx, string(tsName), tsOrigin, true)
	if err != nil {
		return err
	}

	// Check that the switch appeared on the local OVN.
	found := false
	for range 10 {
		// Try to get the switch.
		logicalSwitch, err := n.ovnnb.GetLogicalSwitch(ctx, tsName)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}

		if logicalSwitch != nil {
			found = true
			break
		}

		time.Sleep(time.Second)
	}

	if !found {
		return errors.New("New transit switch didn't appear within 10s")
	}

	// Get router MAC address.
	routerMAC, err := n.getRouterMAC()
	if err != nil {
		return err
	}

	// Get bridge MTU.
	bridgeMTU := int(n.getBridgeMTU())
	if bridgeMTU == 0 {
		bridgeMTU = 1500
	}

	// Get peering addresses.
	ipv4Net, ipv6Net, err := icnb.CreateTransitSwitchAllocation(ctx, string(tsName), azName)
	if err != nil {
		return err
	}

	// Determine logical router port name.
	lrpName := networkOVN.OVNRouterPort(tsName)

	// Create the logical router port.
	err = n.ovnnb.CreateLogicalRouterPort(ctx, n.getRouterName(), lrpName, routerMAC, uint32(bridgeMTU), []*net.IPNet{ipv4Net, ipv6Net}, cgName, false)
	if err != nil {
		return err
	}

	reverter.Add(func() { _ = n.ovnnb.DeleteLogicalRouterPort(ctx, n.getRouterName(), lrpName) })

	// Create the logical switch port.
	lspOpts := &networkOVN.OVNSwitchPortOpts{RouterPort: lrpName}
	err = n.ovnnb.CreateLogicalSwitchPort(ctx, tsName, networkOVN.OVNSwitchPort(fmt.Sprintf("%s-%s", tsName, azName)), lspOpts, false)
	if err != nil {
		return err
	}

	reverter.Add(func() {
		_ = n.ovnnb.DeleteLogicalSwitchPort(ctx, tsName, networkOVN.OVNSwitchPort(fmt.Sprintf("%s-%s", tsName, azName)))
	})

	reverter.Success()
	return nil
}

// PeerCreate creates a network peering.
func (n *ovn) PeerCreate(peer api.NetworkPeersPost) error {
	// A peering connects two logical routers, and a child network has none of its own.
	if n.parentID != 0 {
		return api.StatusErrorf(http.StatusBadRequest, "Network peers must be configured on the parent network")
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Default type is local.
	if peer.Type == "" {
		peer.Type = "local"
	}

	// Perform create-time validation.
	switch peer.Type {
	case "local":
		// Default to network's project if target project not specified.
		if peer.TargetProject == "" {
			peer.TargetProject = n.Project()
		}

		// Target network name is required.
		if peer.TargetNetwork == "" {
			return api.StatusErrorf(http.StatusBadRequest, "Target network is required")
		}

		// Validate restrictions.
		var p *api.Project
		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
			if err != nil {
				return err
			}

			p, err = project.ToAPI(ctx, tx.Tx())

			return err
		})
		if err != nil {
			return fmt.Errorf("Failed to load network restrictions from project %q: %w", n.project, err)
		}

		if !project.NetworkPeerAllowed(p.Config, n.project, peer.TargetProject) {
			return api.StatusErrorf(http.StatusForbidden, "Project isn't allowed to peer with networks in project %q", peer.TargetProject)
		}

		// The target may not exist yet when setting up a mutual peering, so only check it if it does.
		// Don't reveal anything about the networks of other projects, those peerings just stay pending.
		if peer.TargetProject == n.Project() {
			targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
			if err == nil && targetNet.Type() == "ovn" && targetNet.Config()["parent"] != "" {
				return api.StatusErrorf(http.StatusBadRequest, "Target network %q is a child network, peer with %q instead", peer.TargetNetwork, targetNet.Config()["parent"])
			}
		}

	case "remote":
		// Target integration name is required.
		if peer.TargetIntegration == "" {
			return api.StatusErrorf(http.StatusBadRequest, "Target integration is required")
		}
	}

	// Look for an existing entry.
	var peers map[int64]*api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Use generated function to get peers.
		netID := n.ID()
		filter := dbCluster.NetworkPeerFilter{NetworkID: &netID}
		dbPeers, err := dbCluster.GetNetworkPeers(ctx, tx.Tx(), filter)
		if err != nil {
			return fmt.Errorf("Failed loading network peer DB objects: %w", err)
		}

		// Convert DB objects to API objects and build the map.
		peers = make(map[int64]*api.NetworkPeer, len(dbPeers))
		for _, dbPeer := range dbPeers {
			peer, err := dbPeer.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed converting network peer DB object to API object: %w", err)
			}

			peers[dbPeer.ID] = peer
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, existingPeer := range peers {
		if peer.Name == existingPeer.Name {
			return api.StatusErrorf(http.StatusConflict, "A peer for that name already exists")
		}

		if peer.Type == "local" && peer.TargetProject == existingPeer.TargetProject && peer.TargetNetwork == existingPeer.TargetNetwork {
			return api.StatusErrorf(http.StatusConflict, "A peer for that target network already exists")
		}
	}

	// Perform general (create and update) validation.
	err = n.peerValidate(peer.Name, &peer.NetworkPeerPut)
	if err != nil {
		return err
	}

	var peerID int64
	var mutualExists bool
	var mutualPeer dbCluster.NetworkPeer

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error { // Create peer DB record.
		record := dbCluster.NetworkPeer{
			NetworkID:   n.ID(),
			Name:        peer.Name,
			Description: peer.Description,
			Type:        dbCluster.NetworkPeerTypes[peer.Type],
		}

		switch peer.Type {
		case "remote":
			integrationID, err := dbCluster.GetNetworkIntegrationID(ctx, tx.Tx(), peer.TargetIntegration)
			if err != nil {
				return err
			}

			id := sql.NullInt64{}
			err = id.Scan(integrationID)
			if err != nil {
				return err
			}

			record.TargetNetworkIntegrationID = id

		case "local":
			// Check if the target network already has a pending peer pointing at us.
			// A missing target network isn't an error so the peer stays pending.
			var peers []dbCluster.NetworkPeer

			targetNetID, err := tx.GetNetworkID(ctx, peer.TargetProject, peer.TargetNetwork)
			if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
				return err
			}

			if err == nil {
				peers, err = dbCluster.GetNetworkPeers(ctx, tx.Tx(), dbCluster.NetworkPeerFilter{
					NetworkID:            &targetNetID,
					TargetNetworkProject: &n.project,
					TargetNetworkName:    &n.name,
				})
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}

			if len(peers) == 1 {
				// Keep the pending target peer so it can be restored on failure.
				mutualPeer = peers[0]

				// Update the target peer.
				peer := peers[0]

				empty := sql.NullString{}
				peer.TargetNetworkProject = empty
				peer.TargetNetworkName = empty

				targetID := sql.NullInt64{}
				err = targetID.Scan(n.id)
				if err != nil {
					return err
				}

				peer.TargetNetworkID = targetID

				err = dbCluster.UpdateNetworkPeer(ctx, tx.Tx(), peer.NetworkID, peer.Name, peer)
				if err != nil {
					return err
				}

				// Set our target network ID to match.
				id := sql.NullInt64{}
				err = id.Scan(peer.NetworkID)
				if err != nil {
					return err
				}

				record.TargetNetworkID = id

				mutualExists = true
			} else if len(peers) == 0 {
				networkProjectName := sql.NullString{}
				err = networkProjectName.Scan(peer.TargetProject)
				if err != nil {
					return err
				}

				networkName := sql.NullString{}
				err = networkName.Scan(peer.TargetNetwork)
				if err != nil {
					return err
				}

				record.TargetNetworkProject = networkProjectName
				record.TargetNetworkName = networkName
			} else {
				return errors.New("More than one matching network peer was found")
			}
		}

		peerID, err = dbCluster.CreateNetworkPeer(ctx, tx.Tx(), record)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	reverter.Add(func() {
		_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Put the target peer back to pending.
			if mutualExists {
				err := dbCluster.UpdateNetworkPeer(ctx, tx.Tx(), mutualPeer.NetworkID, mutualPeer.Name, mutualPeer)
				if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) && !errors.Is(err, dbCluster.ErrNotFound) {
					return err
				}
			}

			err := dbCluster.DeleteNetworkPeer(ctx, tx.Tx(), n.ID(), peerID)
			if errors.Is(err, dbCluster.ErrNotFound) {
				return nil
			}

			return err
		})
	})

	// Apply the OVN configuration.
	if peer.Type == "local" && mutualExists {
		err := n.localPeerCreate(peer)
		if err != nil {
			return err
		}
	} else if peer.Type == "remote" {
		err := n.remotePeerCreate(peer)
		if err != nil {
			return err
		}
	}

	reverter.Success()
	return nil
}

// peerRoutes returns the subnets and active NIC routes a peer needs to reach every network sharing our logical router, syncing each network's address set.
func (n *ovn) peerRoutes() ([]net.IPNet, error) {
	related, err := n.relatedNetworks()
	if err != nil {
		return nil, err
	}

	var routes []net.IPNet

	for _, member := range related {
		var memberRoutes []net.IPNet

		for _, parseSubnet := range []func() (net.IP, *net.IPNet, error){member.parseRouterIntPortIPv4Net, member.parseRouterIntPortIPv6Net} {
			_, subnet, err := parseSubnet()
			if err != nil {
				return nil, fmt.Errorf("Failed parsing subnet of network %q: %w", member.Name(), err)
			}

			if subnet != nil {
				memberRoutes = append(memberRoutes, *subnet)
			}
		}

		// Get list of active switch ports (avoids repeated querying of OVN NB).
		activeNICPorts, err := n.ovnnb.GetLogicalSwitchActivePorts(context.TODO(), member.getIntSwitchName())
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return nil, fmt.Errorf("Failed getting active NIC ports: %w", err)
		}

		// Get routes on the started instance NICs.
		err = UsedByInstanceDevices(n.state, member.Project(), member.Name(), member.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
			instancePortName := member.getInstanceDevicePortName(inst.Config["volatile.uuid"], nicName)
			_, found := activeNICPorts[instancePortName]
			if !found {
				return nil // Don't add config for instance NICs that aren't started.
			}

			memberRoutes = append(memberRoutes, member.instanceNICGetRoutes(nicConfig)...)

			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("Failed getting instance NIC routes on network %q: %w", member.Name(), err)
		}

		// Ensure the subnets and all active NIC routes are present in the network's address set.
		err = n.ovnnb.UpdateAddressSetAdd(context.TODO(), acl.OVNIntSwitchPortGroupAddressSetPrefix(member.ID()), memberRoutes...)
		if err != nil {
			return nil, fmt.Errorf("Failed adding switch address set entries for network %q: %w", member.Name(), err)
		}

		routes = append(routes, memberRoutes...)
	}

	return routes, nil
}

// peerRebuild re-applies every peering of our logical router with the current routes of the networks sharing it.
func (n *ovn) peerRebuild() error {
	owner, err := n.routerOwner()
	if err != nil {
		return err
	}

	opts, err := owner.peerGetLocalOpts()
	if err != nil {
		return err
	}

	// We aren't part of the created networks yet while our own creation is in progress.
	var memberChange *acl.OVNRouterMemberChange
	if n.parentID != 0 {
		memberChange = &acl.OVNRouterMemberChange{RouterNetworkID: owner.ID(), NetworkID: n.ID()}
	}

	// Have the ACLs of our peers match the networks sharing our logical router before routing them.
	err = owner.peerACLsRebuild(memberChange)
	if err != nil {
		return err
	}

	return owner.forPeers(func(targetOVNNet *ovn) error {
		return owner.peerSetup(owner.ovnnb, targetOVNNet, *opts)
	})
}

// peerACLsRebuild re-applies the ACLs of our peers that refer to the networks sharing our logical router.
func (n *ovn) peerACLsRebuild(memberChange *acl.OVNRouterMemberChange) error {
	return n.forPeers(func(targetOVNNet *ovn) error {
		err := acl.OVNReapplyPeerACLs(n.state, n.logger, n.ovnnb, targetOVNNet.Project(), targetOVNNet.Name(), memberChange)
		if err != nil {
			n.logger.Error("Failed re-applying ACLs of peer network", logger.Ctx{"peerProject": targetOVNNet.Project(), "peerNetwork": targetOVNNet.Name(), "err": err})

			return errors.New("Failed re-applying the ACLs of a peer network")
		}

		return nil
	})
}

// peerGetLocalOpts returns peering options prefilled with local router config and the routes to the local networks.
// It can then be modified with the target peering network options.
func (n *ovn) peerGetLocalOpts() (*networkOVN.OVNRouterPeering, error) {
	localRouterPortMAC, err := n.getRouterMAC()
	if err != nil {
		return nil, fmt.Errorf("Failed getting router MAC address: %w", err)
	}

	targetRouterRoutes, err := n.peerRoutes()
	if err != nil {
		return nil, err
	}

	opts := networkOVN.OVNRouterPeering{
		LocalRouter:        n.getRouterName(),
		LocalRouterPortMAC: localRouterPortMAC,
		TargetRouterRoutes: targetRouterRoutes,
	}

	routerIntPortIPv4, routerIntPortIPv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil, fmt.Errorf("Failed parsing local router's peering port IPv4 net: %w", err)
	}

	if routerIntPortIPv4 != nil && routerIntPortIPv4Net != nil {
		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv4Net.IP = routerIntPortIPv4
		routerIntPortIPv4Net.Mask = net.CIDRMask(32, 32)
		opts.LocalRouterPortIPs = append(opts.LocalRouterPortIPs, *routerIntPortIPv4Net)
	}

	routerIntPortIPv6, routerIntPortIPv6Net, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return nil, fmt.Errorf("Failed parsing local router's peering port IPv6 net: %w", err)
	}

	if routerIntPortIPv6 != nil && routerIntPortIPv6Net != nil {
		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv6Net.IP = routerIntPortIPv6
		routerIntPortIPv6Net.Mask = net.CIDRMask(128, 128)
		opts.LocalRouterPortIPs = append(opts.LocalRouterPortIPs, *routerIntPortIPv6Net)
	}

	return &opts, err
}

// peerSetup applies the network peering configuration to both networks.
// Accepts an OVN client, a target OVN network, and a set of OVNRouterPeering options pre-filled with local config.
func (n *ovn) peerSetup(ovnnb *networkOVN.NB, targetOVNNet *ovn, opts networkOVN.OVNRouterPeering) error {
	targetRouterMAC, err := targetOVNNet.getRouterMAC()
	if err != nil {
		return fmt.Errorf("Failed getting target router MAC address: %w", err)
	}

	// Populate config based on target network.
	opts.LocalRouterPort = n.getLogicalRouterPeerPortName(targetOVNNet.ID())
	opts.TargetRouter = targetOVNNet.getRouterName()
	opts.TargetRouterPort = targetOVNNet.getLogicalRouterPeerPortName(n.ID())
	opts.TargetRouterPortMAC = targetRouterMAC

	// Routes to the networks sharing the target router.
	opts.LocalRouterRoutes, err = targetOVNNet.peerRoutes()
	if err != nil {
		return err
	}

	routerIntPortIPv4, routerIntPortIPv4Net, err := targetOVNNet.parseRouterIntPortIPv4Net()
	if err != nil {
		return fmt.Errorf("Failed parsing target router's peering port IPv4 net: %w", err)
	}

	if routerIntPortIPv4 != nil && routerIntPortIPv4Net != nil {
		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv4Net.IP = routerIntPortIPv4
		routerIntPortIPv4Net.Mask = net.CIDRMask(32, 32)
		opts.TargetRouterPortIPs = append(opts.TargetRouterPortIPs, *routerIntPortIPv4Net)
	}

	routerIntPortIPv6, routerIntPortIPv6Net, err := targetOVNNet.parseRouterIntPortIPv6Net()
	if err != nil {
		return fmt.Errorf("Failed parsing target router's peering port IPv6 net: %w", err)
	}

	if routerIntPortIPv6 != nil && routerIntPortIPv6Net != nil {
		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv6Net.IP = routerIntPortIPv6
		routerIntPortIPv6Net.Mask = net.CIDRMask(128, 128)
		opts.TargetRouterPortIPs = append(opts.TargetRouterPortIPs, *routerIntPortIPv6Net)
	}

	err = targetOVNNet.logicalRouterPolicySetup(n.ovnnb)
	if err != nil {
		return fmt.Errorf("Failed applying target router security policy: %w", err)
	}

	err = n.ovnnb.CreateLogicalRouterPeering(context.TODO(), opts)
	if err != nil {
		return fmt.Errorf("Failed applying OVN network peering: %w", err)
	}

	return nil
}

// PeerUpdate updates a network peering.
func (n *ovn) PeerUpdate(peerName string, req api.NetworkPeerPut) error {
	reverter := revert.New()
	defer reverter.Fail()

	var curPeer *api.NetworkPeer
	var dbCurPeer *dbCluster.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		dbCurPeer, err = dbCluster.GetNetworkPeer(ctx, tx.Tx(), n.id, peerName)
		if err != nil {
			return fmt.Errorf("Failed getting network peer DB object: %w", err)
		}

		curPeer, err = dbCurPeer.ToAPI(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed converting network peer DB object to API object: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	err = n.peerValidate(peerName, &req)
	if err != nil {
		return err
	}

	curPeerEtagHash, err := localUtil.EtagHash(curPeer.Etag())
	if err != nil {
		return err
	}

	newPeer := api.NetworkPeer{
		Name:           curPeer.Name,
		NetworkPeerPut: req,
	}

	newPeerEtagHash, err := localUtil.EtagHash(newPeer.Etag())
	if err != nil {
		return err
	}

	if curPeerEtagHash == newPeerEtagHash {
		return nil // Nothing has changed.
	}

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Update the description field from the input.
		dbCurPeer.Description = newPeer.Description

		// Update the main peer object.
		err = dbCluster.UpdateNetworkPeer(ctx, tx.Tx(), n.id, dbCurPeer.Name, *dbCurPeer)
		if err != nil {
			return fmt.Errorf("Failed to update network peer: %w", err)
		}

		// Update the peer configuration.
		err = dbCluster.CheckLimits(ctx, tx.Tx(), "networks_peers", "network_peer", dbCurPeer.ID, newPeer.Config, nil)
		if err != nil {
			return err
		}

		err = dbCluster.UpdateNetworkPeerConfig(ctx, tx.Tx(), dbCurPeer.ID, newPeer.Config)
		if err != nil {
			return fmt.Errorf("Failed to update network peer config: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	reverter.Success()
	return nil
}

// localPeerDelete deletes a network peering with another local network.
func (n *ovn) localPeerDelete(peer *api.NetworkPeer) error {
	targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
	if err != nil {
		return fmt.Errorf("Failed loading target network: %w", err)
	}

	targetOVNNet, ok := targetNet.(*ovn)
	if !ok {
		return errors.New("Target network is not ovn interface type")
	}

	opts := networkOVN.OVNRouterPeering{
		LocalRouter:      n.getRouterName(),
		LocalRouterPort:  n.getLogicalRouterPeerPortName(targetOVNNet.ID()),
		TargetRouter:     targetOVNNet.getRouterName(),
		TargetRouterPort: targetOVNNet.getLogicalRouterPeerPortName(n.ID()),
	}

	err = n.ovnnb.DeleteLogicalRouterPeering(context.TODO(), opts)
	if err != nil {
		return fmt.Errorf("Failed deleting OVN network peering: %w", err)
	}

	err = n.logicalRouterPolicySetup(n.ovnnb, targetOVNNet.ID())
	if err != nil {
		return fmt.Errorf("Failed applying local router security policy: %w", err)
	}

	err = targetOVNNet.logicalRouterPolicySetup(n.ovnnb, n.ID())
	if err != nil {
		return fmt.Errorf("Failed applying target router security policy: %w", err)
	}

	return nil
}

// remotePeerDelete deletes a network peering with an OVN-IC.
func (n *ovn) remotePeerDelete(peer *api.NetworkPeer) error {
	ctx := context.TODO()

	// Load the integration.
	var integration *api.NetworkIntegration
	err := n.state.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		entry, err := dbCluster.GetNetworkIntegration(ctx, tx.Tx(), peer.TargetIntegration)
		if err != nil {
			return err
		}

		integration, err = entry.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load network integration %q: %w", peer.TargetIntegration, err)
	}

	// Get ICNB.
	icnb, err := networkOVN.NewICNB(integration.Config["ovn.northbound_connection"], integration.Config["ovn.ca_cert"], integration.Config["ovn.client_cert"], integration.Config["ovn.client_key"])
	if err != nil {
		return err
	}

	// Get the OVN AZ name.
	azName, err := n.ovnnb.GetName(ctx)
	if err != nil {
		return err
	}

	// Determine the transit switch name.
	pattern := integration.Config["ovn.transit.pattern"]
	if pattern == "" {
		pattern = "ts-incus-{{ integrationName }}-{{ projectName }}-{{ networkName }}"
	}

	tsNameRendered, err := internalUtil.RenderTemplate(pattern, pongo2.Context{
		"projectName":     n.project,
		"networkName":     n.name,
		"integrationName": integration.Name,
		"peerName":        peer.Name,
	})
	if err != nil {
		return err
	}

	tsName := networkOVN.OVNSwitch(tsNameRendered)

	// Delete logical switch port
	err = n.ovnnb.DeleteLogicalSwitchPort(ctx, tsName, networkOVN.OVNSwitchPort(fmt.Sprintf("%s-%s", tsName, azName)))
	if err != nil {
		return err
	}

	// Determine logical router port name.
	lrpName := networkOVN.OVNRouterPort(tsName)

	// Delete logical router port
	err = n.ovnnb.DeleteLogicalRouterPort(ctx, n.getRouterName(), lrpName)
	if err != nil {
		return err
	}

	// Determine the chassis group name.
	cgName := networkOVN.OVNChassisGroup(tsName)

	// Delete chassis group.
	err = n.ovnnb.DeleteChassisGroup(ctx, cgName)
	if err != nil && !errors.Is(err, networkOVN.ErrNotManaged) {
		return err
	}

	// Delete transit switch if empty, its local mirror is gone once the transit switch was removed.
	icSwitch, err := n.ovnnb.GetLogicalSwitch(ctx, tsName)
	if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
		return err
	}

	if icSwitch != nil && len(icSwitch.Ports) == 0 {
		err = icnb.DeleteTransitSwitch(ctx, string(tsName), false)
		if err != nil && !errors.Is(err, networkOVN.ErrNotManaged) {
			return err
		}
	} else {
		// Get the OVN AZ name.
		azName, err := n.ovnnb.GetName(ctx)
		if err != nil {
			return err
		}

		// Release peering addresses.
		err = icnb.DeleteTransitSwitchAllocation(ctx, string(tsName), azName)
		if err != nil && !errors.Is(err, networkOVN.ErrNotFound) {
			return err
		}
	}

	return nil
}

// PeerDelete deletes a network peering.
func (n *ovn) PeerDelete(peerName string) error {
	var peerID int64
	var targetNetID sql.NullInt64
	var peer *api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbPeer, err := dbCluster.GetNetworkPeer(ctx, tx.Tx(), n.id, peerName)
		if err != nil {
			return fmt.Errorf("Failed getting network peer DB object: %w", err)
		}

		peerID = dbPeer.ID
		targetNetID = dbPeer.TargetNetworkID
		peer, err = dbPeer.ToAPI(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed converting network peer DB object to API object: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	isUsed, err := n.peerIsUsed(peer.Name)
	if err != nil {
		return err
	}

	if isUsed {
		return errors.New("Cannot delete a peer that is in use")
	}

	if peer.Status == api.NetworkStatusCreated {
		switch peer.Type {
		case "local":
			err := n.localPeerDelete(peer)
			if err != nil {
				return err
			}

		case "remote":
			err := n.remotePeerDelete(peer)
			if err != nil {
				return err
			}
		}
	}

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Deactivate the mutual peer on the target network.
		if peer.Type == "local" && targetNetID.Valid {
			peers, err := dbCluster.GetNetworkPeers(ctx, tx.Tx(), dbCluster.NetworkPeerFilter{TargetNetworkID: &n.id})
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			for _, peer := range peers {
				if peer.NetworkID != targetNetID.Int64 {
					continue
				}

				peer.TargetNetworkID = sql.NullInt64{}

				err = dbCluster.UpdateNetworkPeer(ctx, tx.Tx(), peer.NetworkID, peer.Name, peer)
				if err != nil {
					return err
				}
			}
		}

		// Delete the peer.
		err := dbCluster.DeleteNetworkPeer(ctx, tx.Tx(), n.id, peerID)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// forPeers runs f for each target peer network that this network is connected to.
func (n *ovn) forPeers(f func(targetOVNNet *ovn) error) error {
	var peers map[int64]*api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Use generated function to get peers.
		netID := n.ID()
		filter := dbCluster.NetworkPeerFilter{NetworkID: &netID}
		dbPeers, err := dbCluster.GetNetworkPeers(ctx, tx.Tx(), filter)
		if err != nil {
			return fmt.Errorf("Failed loading network peer DB objects: %w", err)
		}

		// Convert DB objects to API objects and build the map.
		peers = make(map[int64]*api.NetworkPeer, len(dbPeers))
		for _, dbPeer := range dbPeers {
			peer, err := dbPeer.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed converting network peer DB object to API object: %w", err)
			}

			peers[dbPeer.ID] = peer
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, peer := range peers {
		// Skip partially defined peers.
		if peer.Status != api.NetworkStatusCreated {
			continue
		}

		// Skip remote peers (no local networks to load).
		if peer.Type == "remote" {
			continue
		}

		targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
		if err != nil {
			return fmt.Errorf("Failed loading target network: %w", err)
		}

		targetOVNNet, ok := targetNet.(*ovn)
		if !ok {
			return errors.New("Target network is not ovn interface type")
		}

		err = f(targetOVNNet)
		if err != nil {
			return err
		}
	}

	return nil
}

// loadBalancerHealthEvent fires a lifecycle event when the health of a load balancer changes.
func (n *ovn) loadBalancerHealthEvent(lb ovnNB.LoadBalancer, listenAddress string, online bool) {
	n.loadBalancerHealthLock.Lock()

	if n.loadBalancerHealth == nil {
		n.loadBalancerHealth = map[string]bool{}
	}

	// Skip firing an event for the initial state observed.
	prevOnline, found := n.loadBalancerHealth[listenAddress]
	n.loadBalancerHealth[listenAddress] = online

	n.loadBalancerHealthLock.Unlock()

	if !found || prevOnline == online {
		return
	}

	// Only fire the event on the current cluster leader so that a health change isn't reported once per member.
	if n.state.ServerClustered {
		isLeader, err := n.state.Cluster.IsLeader(context.TODO())
		if err != nil || !isLeader {
			return
		}
	}

	status := "unhealthy"
	if online {
		status = "healthy"
	}

	eventContext := map[string]any{"status": status}

	// Include the status of the service monitors for the load balancer's backends.
	if lb.Protocol != nil {
		serviceMonitors := []map[string]any{}

		for listenAddr, targets := range lb.Vips {
			_, portStr, err := net.SplitHostPort(listenAddr)
			if err != nil {
				continue
			}

			port, err := strconv.Atoi(portStr)
			if err != nil {
				continue
			}

			for target := range strings.SplitSeq(targets, ",") {
				host, _, err := net.SplitHostPort(target)
				if err != nil {
					continue
				}

				monitorStatus, err := n.ovnsb.GetServiceHealth(context.TODO(), lb, host, port)
				if err != nil {
					continue
				}

				serviceMonitors = append(serviceMonitors, map[string]any{
					"address":  host,
					"port":     port,
					"protocol": *lb.Protocol,
					"status":   monitorStatus,
				})
			}
		}

		eventContext["service_monitors"] = serviceMonitors
	}

	n.state.Events.SendLifecycle(n.project, lifecycle.NetworkLoadBalancerHealthChanged.Event(n, listenAddress, nil, eventContext))
}

// loadBalancerBGPSetupPrefixes exports external load balancer addresses as prefixes.
func (n *ovn) loadBalancerBGPSetupPrefixes() error {
	// Don't export anything for an isolated network.
	if n.UplinkName() == "none" {
		return n.state.BGP.RemovePrefixByOwner(fmt.Sprintf("network_%d_load_balancer", n.id))
	}

	listenAddresses := []string{}

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		networkID := n.ID()

		dbLoadBalancers, err := dbCluster.GetNetworkLoadBalancers(ctx, tx.Tx(), dbCluster.NetworkLoadBalancerFilter{
			NetworkID: &networkID,
		})
		if err != nil {
			return err
		}

		for _, lb := range dbLoadBalancers {
			listenAddresses = append(listenAddresses, lb.ListenAddress)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed loading network forwards: %w", err)
	}

	listenAddressesByFamily := map[uint][]string{
		4: make([]string, 0),
		6: make([]string, 0),
	}

	for _, listenAddress := range listenAddresses {
		if strings.Contains(listenAddress, ":") {
			listenAddressesByFamily[6] = append(listenAddressesByFamily[6], listenAddress)
		} else {
			listenAddressesByFamily[4] = append(listenAddressesByFamily[4], listenAddress)
		}
	}

	// Use load balancer specific owner string (different from the network prefixes) so that these can be
	// reapplied independently of the network's own prefixes.
	bgpOwner := fmt.Sprintf("network_%d_load_balancer", n.id)

	// Clear existing address load balancer prefixes for network.
	err = n.state.BGP.RemovePrefixByOwner(bgpOwner)
	if err != nil {
		return err
	}

	// Add the new prefixes.
	for _, ipVersion := range []uint{4, 6} {
		nextHopAddr := n.bgpNextHopAddress(ipVersion)
		natEnabled := util.IsTrue(n.config[fmt.Sprintf("ipv%d.nat", ipVersion)])
		_, netSubnet, _ := net.ParseCIDR(n.config[fmt.Sprintf("ipv%d.address", ipVersion)])

		routeSubnetSize := 128
		if ipVersion == 4 {
			routeSubnetSize = 32
		}

		// Export external forward listen addresses.
		for _, listenAddress := range listenAddressesByFamily[ipVersion] {
			listenAddr := net.ParseIP(listenAddress)

			// Don't export internal address forwards (those inside the NAT enabled network's subnet).
			if natEnabled && netSubnet != nil && netSubnet.Contains(listenAddr) {
				continue
			}

			// Check health of load-balancer (if enabled).
			online := false
			for _, protocol := range []string{"tcp", "udp"} {
				lb, err := n.ovnnb.GetLoadBalancer(context.TODO(), networkOVN.OVNLoadBalancer(fmt.Sprintf("incus-net%d-lb-%s-%s", n.id, listenAddr.String(), protocol)))
				if err != nil {
					continue
				}

				lbOnline, err := n.ovnsb.CheckLoadBalancerOnline(context.TODO(), *lb)
				if err != nil {
					continue
				}

				if lbOnline {
					online = true
					break
				}
			}

			if !online {
				continue
			}

			_, ipRouteSubnet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", listenAddr.String(), routeSubnetSize))
			if err != nil {
				return err
			}

			err = n.state.BGP.AddPrefix(*ipRouteSubnet, nextHopAddr, bgpOwner, n.bgpCommunities())
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// getTunnels fetches tunnels from a network configuration.
func (n *ovn) getTunnels(config map[string]string) []string {
	tunnels := []string{}

	for k := range config {
		if !strings.HasPrefix(k, "tunnel.") {
			continue
		}

		fields := strings.Split(k, ".")
		if !slices.Contains(tunnels, fields[1]) {
			tunnels = append(tunnels, fields[1])
		}
	}

	return tunnels
}

// getTunnelsFromChangedKeys fetches tunnels from a string slice.
func (n *ovn) getTunnelsFromChangedKeys(keys []string) []string {
	tunnels := make(map[string]string)
	for _, v := range keys {
		tunnels[v] = ""
	}

	return n.getTunnels(tunnels)
}

// getTunnelFullName returns a full name of a tunnel.
func (n *ovn) getTunnelFullName(tunnel string, idx int) string {
	return fmt.Sprintf("%s-%s-%d", n.name, tunnel, idx)
}

// getTunnelLspName returns a name of a lsp for a tunnel.
func (n *ovn) getTunnelLspName(tunnel string) string {
	return fmt.Sprintf("tunnel-%s", tunnel)
}

// updateTunnels updates the tunnel configuration by removing and recreating all necessary objects.
// When the 'reinitialize' flag is set, it removes and recreates all tunnels from the configuration,
// not just those referenced in changedKeys.
func (n *ovn) updateTunnels(newConfig map[string]string, changedKeys []string, reinitialize bool) error {
	err := n.deleteTunnels(changedKeys, false, reinitialize)
	if err != nil {
		return err
	}

	// Work out whether there are any tunnels to create or remove from OVN.
	hasTunnels := len(n.getTunnels(newConfig)) > 0
	if reinitialize {
		hasTunnels = hasTunnels || len(n.getTunnels(n.config)) > 0
	} else {
		hasTunnels = hasTunnels || len(n.getTunnelsFromChangedKeys(changedKeys)) > 0
	}

	if !hasTunnels {
		return nil
	}

	chassisName, err := n.getActiveChassisName()
	if err != nil {
		return err
	}

	if chassisName == n.state.ServerName || chassisName == n.state.OS.Hostname {
		err := n.deleteTunnels(changedKeys, true, reinitialize)
		if err != nil {
			return err
		}

		err = n.createTunnels(newConfig)
		if err != nil {
			return err
		}
	}

	return nil
}

// createTunnels creates tunnels specified in the config.
func (n *ovn) createTunnels(newConfig map[string]string) error {
	var err error

	tunnels := n.getTunnels(newConfig)
	// Configure tunnels.
	for _, tunnel := range tunnels {
		getConfig := func(key string) string {
			return newConfig[fmt.Sprintf("tunnel.%s.%s", tunnel, key)]
		}

		tunProtocol := getConfig("protocol")

		// Configure the tunnel.
		switch tunProtocol {
		case "gre":
			remotes := getConfig("remote")
			tunLocal := net.ParseIP(getConfig("local"))

			for idx, remote := range strings.Split(remotes, ",") {
				tunRemote := net.ParseIP(strings.TrimSpace(remote))
				tunName := n.getTunnelFullName(tunnel, idx)
				// Skip partial configs.
				if tunLocal == nil || tunRemote == nil {
					return nil
				}

				gretap := &ip.Gretap{
					Link:   ip.Link{Name: tunName},
					Local:  tunLocal,
					Remote: tunRemote,
				}

				err := gretap.Add()
				if err != nil {
					return err
				}

				err = gretap.SetUp()
				if err != nil {
					return err
				}

				err = n.createOVNTunnel(tunName)
				if err != nil {
					return err
				}
			}
		case "vxlan":
			tunName := n.getTunnelFullName(tunnel, 0)
			tunGroup := net.ParseIP(getConfig("group"))
			tunInterface := getConfig("interface")

			vxlan := &ip.Vxlan{
				Link: ip.Link{Name: tunName},
			}

			if tunGroup == nil {
				tunGroup = net.IPv4(239, 0, 0, 1) // 239.0.0.1
			}

			devName := tunInterface
			if devName == "" {
				_, devName, err = DefaultGatewaySubnetV4()
				if err != nil {
					return err
				}
			}

			vxlan.Group = tunGroup
			vxlan.DevName = devName

			tunPort := getConfig("port")
			if tunPort != "" {
				vxlan.DstPort, err = strconv.Atoi(tunPort)
				if err != nil {
					return err
				}
			}

			tunID := getConfig("id")
			if tunID == "" {
				vxlan.VxlanID = 1
			} else {
				vxlan.VxlanID, err = strconv.Atoi(tunID)
				if err != nil {
					return err
				}
			}

			tunTTL := getConfig("ttl")
			if tunTTL == "" {
				vxlan.TTL = 1
			} else {
				vxlan.TTL, err = strconv.Atoi(tunTTL)
				if err != nil {
					return err
				}
			}

			err := vxlan.Add()
			if err != nil {
				return err
			}

			err = vxlan.SetUp()
			if err != nil {
				return err
			}

			err = n.createOVNTunnel(tunName)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// createOVNTunnel creates OVN objects needed for a tunnel.
func (n *ovn) createOVNTunnel(tunName string) error {
	reverter := revert.New()
	defer reverter.Fail()

	lspName := networkOVN.OVNSwitchPort(n.getTunnelLspName(tunName))
	err := n.ovnnb.CreateLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), lspName, &networkOVN.OVNSwitchPortOpts{
		IPV4:        "none",
		IPV6:        "none",
		Promiscuous: true,
	}, true)
	if err != nil {
		return fmt.Errorf("Failed to create logical switch port for %s: %w", tunName, err)
	}

	reverter.Add(func() {
		_ = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), lspName)
	})

	integrationBridge := n.state.GlobalConfig.NetworkOVNIntegrationBridge()

	vswitch, err := n.state.OVS()
	if err != nil {
		return fmt.Errorf("Failed to connect to OVS: %w", err)
	}

	err = vswitch.CreateBridgePort(context.TODO(), integrationBridge, tunName, true)
	if err != nil {
		return err
	}

	reverter.Add(func() { _ = vswitch.DeleteBridgePort(context.TODO(), integrationBridge, tunName) })

	// Link OVS port to OVN logical port.
	err = vswitch.AssociateInterfaceOVNSwitchPort(context.TODO(), tunName, string(lspName))
	if err != nil {
		return err
	}

	reverter.Success()
	return nil
}

// deleteTunnels removes tunnels from the system and OVN (if needed).
// When the 'deleteAll' flag is set, it removes all tunnels specified in the
// configuration, not just those listed in changedKeys.
func (n *ovn) deleteTunnels(config []string, withOVN bool, deleteAll bool) error {
	var tunnels []string

	if deleteAll {
		tunnels = n.getTunnels(n.config)
	} else {
		tunnels = n.getTunnelsFromChangedKeys(config)
	}

	for _, tunnel := range tunnels {
		err := n.deleteLinkTunnel(tunnel)
		if err != nil {
			return err
		}

		if withOVN {
			err = n.deleteOVNTunnel(tunnel)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// deleteLinkTunnel removes tunnel-related interfaces from the system.
func (n *ovn) deleteLinkTunnel(tunnel string) error {
	idx := 0
	for {
		tunName := n.getTunnelFullName(tunnel, idx)

		l, err := ip.LinkByName(tunName)
		if err != nil {
			// If interface doesn't exist assume there is no more valid tunnels.
			return nil
		}

		err = l.Delete()
		if err != nil {
			return err
		}

		idx += 1
	}
}

// deleteOVNTunnel removes tunnel-related objects from OVN.
func (n *ovn) deleteOVNTunnel(tunnel string) error {
	idx := 0
	for {
		tunName := n.getTunnelFullName(tunnel, idx)

		integrationBridge := n.state.GlobalConfig.NetworkOVNIntegrationBridge()

		vswitch, err := n.state.OVS()
		if err != nil {
			return fmt.Errorf("Failed to connect to OVS: %w", err)
		}

		ports, err := vswitch.GetBridgePorts(context.TODO(), integrationBridge)
		if err != nil {
			return err
		}

		if !slices.Contains(ports, tunName) {
			// If logical port doesn't exist assume there is no more valid ports.
			return nil
		}

		err = vswitch.DeleteBridgePort(context.TODO(), integrationBridge, tunName)
		if err != nil {
			return err
		}

		lspName := networkOVN.OVNSwitchPort(n.getTunnelLspName(tunName))
		err = n.ovnnb.DeleteLogicalSwitchPort(context.TODO(), n.getIntSwitchName(), lspName)
		if err != nil {
			return err
		}

		idx += 1
	}
}

// getActiveChassisName retrieves the active chassis name.
func (n *ovn) getActiveChassisName() (string, error) {
	if n.UplinkName() == "none" {
		return "", nil
	}

	// Get the current active chassis.
	chassis, err := n.ovnsb.GetLogicalRouterPortActiveChassisHostname(context.TODO(), n.getRouterExtPortName())
	if err != nil {
		return "", err
	}

	return chassis, nil
}
