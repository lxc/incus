package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/validate"
)

// vtepDefaultPort is the IANA assigned VXLAN port.
const vtepDefaultPort = 4789

// vtep represents a VXLAN tunnel endpoint: a VLAN-aware bridge with a single VXLAN device (SVD) that maps the
// bridge's VLANs to VNIs. Networks of type evpn add their VLAN and VNI to it. The VXLAN device only carries the
// VNIs in its filter, so several VTEPs (for example one per tenant) can share an address and port.
//
// Forwarding and flooding entries are left to a routing daemon (BGP EVPN with BIRD or FRR).
type vtep struct {
	common
}

// vtepDeviceName returns the name of the VXLAN device of a VTEP.
func vtepDeviceName(name string) string {
	return "vx-" + name
}

// DBType returns the network type DB ID.
func (n *vtep) DBType() db.NetworkType {
	return db.NetworkTypeVTEP
}

// ValidateName validates network name.
func (n *vtep) ValidateName(name string) error {
	err := validate.IsInterfaceName(name)
	if err != nil {
		return err
	}

	if len(vtepDeviceName(name)) > 15 {
		return fmt.Errorf("Name must be at most %d characters", 15-len(vtepDeviceName("")))
	}

	return n.common.ValidateName(name)
}

// Validate network config.
func (n *vtep) Validate(config map[string]string, clientType request.ClientType) error {
	rules := map[string]func(value string) error{
		// gendoc:generate(entity=network_vtep, group=common, key=local)
		//
		// ---
		//  type: string
		//  scope: local
		//  shortdesc: Local VTEP address of this member, one of its addresses
		"local": validate.Optional(validate.IsNetworkAddress),

		// gendoc:generate(entity=network_vtep, group=common, key=port)
		//
		// ---
		//  type: int
		//  default: `4789`
		//  shortdesc: UDP port of the VXLAN device
		"port": validate.Optional(validate.IsInRange(1, 65535)),

		// gendoc:generate(entity=network_vtep, group=common, key=mtu)
		//
		// ---
		//  type: int
		//  shortdesc: MTU of the bridge and its VXLAN device
		"mtu": validate.Optional(validate.IsNetworkMTU),

		// gendoc:generate(entity=network_vtep, group=common, key=evpn.route_target.asn)
		// Every member must build the same route target for a VNI, so set this when the members use their own
		// AS numbers. A 4 byte AS number leaves 16 bits for the VNI.
		// ---
		//  type: int
		//  default: the local AS number of the EVPN daemon
		//  shortdesc: AS number of the automatic route targets (`<asn>:<vni>`) of the EVPN networks on this VTEP
		"evpn.route_target.asn": validate.Optional(validate.IsInRange(1, 4294967295)),

		// gendoc:generate(entity=network_vtep, group=common, key=user.*)
		//
		// ---
		//  type: string
		//  shortdesc: User-provided free-form key/value pairs
	}

	return n.validate(config, rules)
}

// port returns the UDP port of the VTEP.
func (n *vtep) port(config map[string]string) int {
	port, err := strconv.Atoi(config["port"])
	if err != nil || port == 0 {
		return vtepDefaultPort
	}

	return port
}

// deviceMatches reports whether the existing VXLAN device has the configured address and port.
func (n *vtep) deviceMatches(config map[string]string) bool {
	out, err := subprocess.RunCommand("ip", "-d", "-j", "link", "show", "dev", vtepDeviceName(n.name))
	if err != nil {
		return false
	}

	var links []struct {
		LinkInfo struct {
			InfoData struct {
				Local string `json:"local"`
				Port  int    `json:"port"`
			} `json:"info_data"`
		} `json:"linkinfo"`
	}

	err = json.Unmarshal([]byte(out), &links)
	if err != nil || len(links) != 1 {
		return false
	}

	data := links[0].LinkInfo.InfoData

	return data.Local == config["local"] && data.Port == n.port(config)
}

// setup creates the bridge and the VXLAN device if needed. It reports whether the VXLAN device was (re)created,
// as its VLANs, VNI mappings and VNI filter then have to be applied again.
func (n *vtep) setup(config map[string]string) (bool, error) {
	if config["local"] == "" {
		return false, errors.New(`The VTEP needs a "local" address on this member`)
	}

	dev := vtepDeviceName(n.name)

	if !InterfaceExists(n.name) {
		_, err := subprocess.RunCommand("ip", "link", "add", n.name, "type", "bridge", "vlan_filtering", "1", "vlan_default_pvid", "0")
		if err != nil {
			return false, fmt.Errorf("Failed creating bridge %q: %w", n.name, err)
		}
	}

	created := false

	if InterfaceExists(dev) && !n.deviceMatches(config) {
		err := InterfaceRemove(dev)
		if err != nil {
			return false, fmt.Errorf("Failed removing VXLAN device %q: %w", dev, err)
		}
	}

	if !InterfaceExists(dev) {
		_, err := subprocess.RunCommand("ip", "link", "add", dev, "type", "vxlan", "external", "vnifilter", "local", config["local"], "dstport", strconv.Itoa(n.port(config)), "nolearning")
		if err != nil {
			return false, fmt.Errorf("Failed creating VXLAN device %q: %w", dev, err)
		}

		created = true

		_, err = subprocess.RunCommand("ip", "link", "set", dev, "master", n.name)
		if err != nil {
			return false, fmt.Errorf("Failed adding %q to bridge %q: %w", dev, n.name, err)
		}

		// VLAN tunnelling maps VLANs to VNIs. Learning on the port moves the MAC of an instance that showed up
		// on another host (live migration) off its local port.
		_, err = subprocess.RunCommand("bridge", "link", "set", "dev", dev, "vlan_tunnel", "on", "learning", "on")
		if err != nil {
			return false, fmt.Errorf("Failed setting VLAN tunnelling on %q: %w", dev, err)
		}
	}

	if config["mtu"] != "" {
		for _, name := range []string{dev, n.name} {
			_, err := subprocess.RunCommand("ip", "link", "set", name, "mtu", config["mtu"])
			if err != nil {
				return false, fmt.Errorf("Failed setting MTU of %q: %w", name, err)
			}
		}
	}

	for _, name := range []string{dev, n.name} {
		_, err := subprocess.RunCommand("ip", "link", "set", name, "up")
		if err != nil {
			return false, fmt.Errorf("Failed bringing up %q: %w", name, err)
		}
	}

	return created, nil
}

// Create checks that the VTEP doesn't conflict with an existing interface.
func (n *vtep) Create(clientType request.ClientType) error {
	n.logger.Debug("Create", logger.Ctx{"clientType": clientType, "config": n.config})

	if InterfaceExists(n.name) {
		return fmt.Errorf("Network interface %q already exists", n.name)
	}

	return nil
}

// Start starts the network.
func (n *vtep) Start() error {
	n.logger.Debug("Start")

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { n.setUnavailable() })

	created, err := n.setup(n.config)
	if err != nil {
		return err
	}

	reverter.Success()

	n.setAvailable()

	// The EVPN networks on a new VXLAN device have to add their VLANs again.
	if created {
		n.notifyDependentNetworks([]string{"local", "port"})
	}

	return nil
}

// Stop removes the VXLAN device and the bridge.
func (n *vtep) Stop() error {
	n.logger.Debug("Stop")

	for _, name := range []string{vtepDeviceName(n.name), n.name} {
		if InterfaceExists(name) {
			err := InterfaceRemove(name)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// Delete deletes a network.
func (n *vtep) Delete(clientType request.ClientType) error {
	n.logger.Debug("Delete", logger.Ctx{"clientType": clientType})

	if n.LocalStatus() == api.NetworkStatusCreated || n.LocalStatus() == api.NetworkStatusUnavailable {
		err := n.Stop()
		if err != nil {
			return err
		}
	}

	return n.delete(clientType)
}

// Rename isn't supported, as instances attach to the bridge by its name.
func (n *vtep) Rename(newName string) error {
	return errors.New("Renaming a VTEP isn't supported")
}

// Update updates the network. Changing the address or port recreates the VXLAN device; the bridge stays, so
// attached instances stay connected.
func (n *vtep) Update(newNetwork api.NetworkPut, targetNode string, clientType request.ClientType) error {
	n.logger.Debug("Update", logger.Ctx{"clientType": clientType, "newNetwork": newNetwork})

	dbUpdateNeeded, changedKeys, oldNetwork, err := n.configChanged(newNetwork)
	if err != nil {
		return err
	}

	if !dbUpdateNeeded {
		return nil
	}

	if n.Status() == api.NetworkStatusPending || n.LocalStatus() == api.NetworkStatusPending {
		return n.update(newNetwork, targetNode, clientType, cluster.NotifyAll)
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { _ = n.update(oldNetwork, targetNode, clientType, cluster.NotifyAll) })

	err = n.update(newNetwork, targetNode, clientType, cluster.NotifyAll)
	if err != nil {
		return err
	}

	created := false
	if slices.ContainsFunc(changedKeys, func(k string) bool { return k == "local" || k == "port" || k == "mtu" }) {
		created, err = n.setup(newNetwork.Config)
		if err != nil {
			return err
		}
	}

	reverter.Success()

	if created {
		n.notifyDependentNetworks(changedKeys)
	}

	return nil
}
