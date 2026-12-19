package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

// evpn represents a layer 2 VXLAN network on a VTEP: a VLAN of the VTEP's bridge mapped to a VNI. Instances use
// it with network=NAME; the VLAN is set by Incus and never seen by the instance. A routing daemon announces the
// VNI with BGP EVPN.
type evpn struct {
	common
}

// DBType returns the network type DB ID.
func (n *evpn) DBType() db.NetworkType {
	return db.NetworkTypeEVPN
}

// Validate network config.
func (n *evpn) Validate(config map[string]string, clientType request.ClientType) error {
	rules := map[string]func(value string) error{
		// gendoc:generate(entity=network_evpn, group=common, key=network)
		//
		// ---
		//  type: string
		//  shortdesc: The VTEP network the VXLAN uses
		"network": validate.Required(validate.IsNotEmpty),

		// gendoc:generate(entity=network_evpn, group=common, key=vxlan.vni)
		//
		// ---
		//  type: int
		//  shortdesc: VXLAN network identifier
		"vxlan.vni": validate.Required(validate.IsInRange(1, 16777215)),

		// gendoc:generate(entity=network_evpn, group=common, key=vxlan.vlan)
		//
		// ---
		//  type: int
		//  default: the lowest free VLAN on the VTEP
		//  shortdesc: VLAN of the VXLAN on the VTEP's bridge, only used on the host
		"vxlan.vlan": validate.Optional(validate.IsInRange(2, 4094)),

		// gendoc:generate(entity=network_evpn, group=common, key=evpn.route_target)
		// For example to match the route target a switch uses for this VNI.
		// ---
		//  type: string
		//  default: `<evpn.route_target.asn of the VTEP>:<vxlan.vni>`
		//  shortdesc: Route target (`<asn>:<number>`) of the EVPN instance
		"evpn.route_target": validate.Optional(evpnValidateRouteTarget),

		// gendoc:generate(entity=network_evpn, group=common, key=user.*)
		//
		// ---
		//  type: string
		//  shortdesc: User-provided free-form key/value pairs
	}

	err := n.validate(config, rules)
	if err != nil {
		return err
	}

	// The VTEP has to exist, and the VNI and VLAN must be free on it.
	if n.state == nil {
		return nil
	}

	others, err := n.siblings(config["network"])
	if err != nil {
		return err
	}

	for name, other := range others {
		if other["vxlan.vni"] == config["vxlan.vni"] {
			return fmt.Errorf("VNI %s is already used by network %q", config["vxlan.vni"], name)
		}

		if config["vxlan.vlan"] != "" && other["vxlan.vlan"] == config["vxlan.vlan"] {
			return fmt.Errorf("VLAN %s is already used by network %q", config["vxlan.vlan"], name)
		}
	}

	return nil
}

// siblings returns the config of the other EVPN networks on a VTEP by name, and checks that the VTEP exists.
func (n *evpn) siblings(vtepName string) (map[string]map[string]string, error) {
	var ret map[string]map[string]string

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		ret, err = n.siblingsTx(ctx, tx, vtepName)

		return err
	})

	return ret, err
}

// siblingsTx is siblings within an existing transaction.
func (n *evpn) siblingsTx(ctx context.Context, tx *db.ClusterTx, vtepName string) (map[string]map[string]string, error) {
	ret := map[string]map[string]string{}

	_, vtepInfo, _, err := tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, vtepName)
	if err != nil {
		return nil, fmt.Errorf("Failed loading VTEP network %q: %w", vtepName, err)
	}

	if vtepInfo.Type != "vtep" {
		return nil, fmt.Errorf("Network %q isn't a VTEP", vtepName)
	}

	names, err := tx.GetNetworks(ctx, api.ProjectDefaultName)
	if err != nil {
		return nil, err
	}

	for _, name := range names {
		if name == n.name {
			continue
		}

		_, info, _, err := tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, name)
		if err != nil {
			// A network created or deleted in the meantime.
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				continue
			}

			return nil, err
		}

		if info.Type == "evpn" && info.Config["network"] == vtepName {
			ret[name] = info.Config
		}
	}

	return ret, nil
}

// allocateVLAN stores the lowest VLAN no other EVPN network on the VTEP uses, when none is set.
//
// The VLAN is a global key, so the allocation is cluster-wide. Reading the other networks and storing the VLAN
// happen in one transaction: when another member stores a VLAN in between, the database refuses the write as
// busy and the transaction runs again with the new state, so two networks can't end up with the same VLAN.
func (n *evpn) allocateVLAN() error {
	if n.config["vxlan.vlan"] != "" {
		return nil
	}

	var vlan string

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		vlan = ""

		others, err := n.siblingsTx(ctx, tx, n.config["network"])
		if err != nil {
			return err
		}

		used := make(map[string]bool, len(others))
		for _, other := range others {
			used[other["vxlan.vlan"]] = true
		}

		for id := 2; id <= 4094; id++ {
			if used[strconv.Itoa(id)] {
				continue
			}

			vlan = strconv.Itoa(id)

			break
		}

		if vlan == "" {
			return errors.New("No free VLAN left on the VTEP")
		}

		config := util.CloneMap(n.config)
		config["vxlan.vlan"] = vlan

		return tx.UpdateNetwork(ctx, n.project, n.name, n.description, config)
	})
	if err != nil {
		return err
	}

	n.config["vxlan.vlan"] = vlan

	return nil
}

// Create allocates the VLAN.
func (n *evpn) Create(clientType request.ClientType) error {
	n.logger.Debug("Create", logger.Ctx{"clientType": clientType, "config": n.config})

	return n.allocateVLAN()
}

// runBridge runs a bridge command.
func runBridge(args ...string) error {
	_, err := subprocess.RunCommand("bridge", args...)

	return err
}

// vxlanState is what the kernel has on a VTEP's VXLAN device: the VLANs on the port, the VLAN to VNI mappings
// and the VNIs.
type vxlanState struct {
	vlans    map[int64]bool
	mappings map[int64]int64
	vnis     map[int64]bool
}

// mappedVLAN returns the VLAN mapped to a VNI, or 0.
func (s vxlanState) mappedVLAN(vni int64) int64 {
	for vlan, id := range s.mappings {
		if id == vni {
			return vlan
		}
	}

	return 0
}

// bridgeJSON runs a bridge command with JSON output for a device and decodes the entry of that device.
func bridgeJSON(dev string, out any, args ...string) error {
	stdout, err := subprocess.RunCommand("bridge", append(append([]string{"-j"}, args...), "dev", dev)...)
	if err != nil {
		return err
	}

	return json.Unmarshal([]byte(stdout), out)
}

// loadVXLANState reads the VLANs, the VLAN to VNI mappings and the VNIs of a VXLAN device. iproute2 prints a run
// of consecutive entries as one entry with an end.
func loadVXLANState(dev string) (*vxlanState, error) {
	ret := &vxlanState{vlans: map[int64]bool{}, mappings: map[int64]int64{}, vnis: map[int64]bool{}}

	var vlans []struct {
		Vlans []struct {
			VLAN    int64 `json:"vlan"`
			VLANEnd int64 `json:"vlanEnd"`
		} `json:"vlans"`
	}

	err := bridgeJSON(dev, &vlans, "vlan", "show")
	if err != nil {
		return nil, fmt.Errorf("Failed reading the VLANs of %q: %w", dev, err)
	}

	for _, entry := range vlans {
		for _, v := range entry.Vlans {
			for vlan := v.VLAN; vlan <= max(v.VLAN, v.VLANEnd); vlan++ {
				ret.vlans[vlan] = true
			}
		}
	}

	var tunnels []struct {
		Tunnels []struct {
			VLAN     int64 `json:"vlan"`
			VLANEnd  int64 `json:"vlanEnd"`
			TunID    int64 `json:"tunid"`
			TunIDEnd int64 `json:"tunidEnd"`
		} `json:"tunnels"`
	}

	err = bridgeJSON(dev, &tunnels, "vlan", "tunnelshow")
	if err != nil {
		return nil, fmt.Errorf("Failed reading the VLAN to VNI mappings of %q: %w", dev, err)
	}

	for _, entry := range tunnels {
		for _, t := range entry.Tunnels {
			for i := int64(0); t.VLAN+i <= max(t.VLAN, t.VLANEnd); i++ {
				ret.mappings[t.VLAN+i] = t.TunID + i
			}
		}
	}

	var vnis []struct {
		VNIs []struct {
			VNI    int64 `json:"vni"`
			VNIEnd int64 `json:"vniEnd"`
		} `json:"vnis"`
	}

	err = bridgeJSON(dev, &vnis, "vni", "show")
	if err != nil {
		return nil, fmt.Errorf("Failed reading the VNIs of %q: %w", dev, err)
	}

	for _, entry := range vnis {
		for _, v := range entry.VNIs {
			for vni := v.VNI; vni <= max(v.VNI, v.VNIEnd); vni++ {
				ret.vnis[vni] = true
			}
		}
	}

	return ret, nil
}

// vlanVNI returns the VLAN and the VNI of a network config as numbers.
func vlanVNI(config map[string]string) (int64, int64, error) {
	if config["vxlan.vlan"] == "" {
		return 0, 0, errors.New("No VLAN allocated yet")
	}

	vlan, err := strconv.ParseInt(config["vxlan.vlan"], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("Invalid VLAN %q: %w", config["vxlan.vlan"], err)
	}

	vni, err := strconv.ParseInt(config["vxlan.vni"], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("Invalid VNI %q: %w", config["vxlan.vni"], err)
	}

	return vlan, vni, nil
}

// apply adds the VNI, the VLAN and its VNI mapping to the VTEP's VXLAN device. A mapping that is already there
// (after a restart of Incus) is kept. A VLAN or VNI mapped to something else is refused, and on failure what
// apply added is removed again.
func (n *evpn) apply(config map[string]string) error {
	dev := vtepDeviceName(config["network"])
	if !InterfaceExists(dev) {
		return fmt.Errorf("VTEP %q isn't started on this member", config["network"])
	}

	vlan, vni, err := vlanVNI(config)
	if err != nil {
		return err
	}

	state, err := loadVXLANState(dev)
	if err != nil {
		return err
	}

	mapped, ok := state.mappings[vlan]
	if ok && mapped == vni {
		return nil
	}

	if ok {
		return fmt.Errorf("VLAN %d on %q is already mapped to VNI %d", vlan, dev, mapped)
	}

	other := state.mappedVLAN(vni)
	if other != 0 {
		return fmt.Errorf("VNI %d on %q is already mapped to VLAN %d", vni, dev, other)
	}

	reverter := revert.New()
	defer reverter.Fail()

	if !state.vnis[vni] {
		err = runBridge("vni", "add", "dev", dev, "vni", config["vxlan.vni"])
		if err != nil {
			return fmt.Errorf("Failed adding VNI %d: %w", vni, err)
		}

		reverter.Add(func() { _ = runBridge("vni", "delete", "dev", dev, "vni", config["vxlan.vni"]) })
	}

	if !state.vlans[vlan] {
		err = runBridge("vlan", "add", "dev", dev, "vid", config["vxlan.vlan"])
		if err != nil {
			return fmt.Errorf("Failed adding VLAN %d: %w", vlan, err)
		}

		reverter.Add(func() { _ = runBridge("vlan", "del", "dev", dev, "vid", config["vxlan.vlan"]) })
	}

	err = runBridge("vlan", "add", "dev", dev, "vid", config["vxlan.vlan"], "tunnel_info", "id", config["vxlan.vni"])
	if err != nil {
		return fmt.Errorf("Failed mapping VLAN %d to VNI %d: %w", vlan, vni, err)
	}

	reverter.Success()

	return nil
}

// remove removes the network's VLAN and VNI from the VTEP's VXLAN device. It only removes a VLAN mapped to the
// network's VNI, and the VNI when no other VLAN uses it, so a network whose create failed half way or never
// reached this member can always be removed, and something else's entries are left alone.
func (n *evpn) remove(config map[string]string) error {
	dev := vtepDeviceName(config["network"])
	if !InterfaceExists(dev) || config["vxlan.vlan"] == "" {
		return nil
	}

	vlan, vni, err := vlanVNI(config)
	if err != nil {
		return err
	}

	state, err := loadVXLANState(dev)
	if err != nil {
		return err
	}

	mapped, ok := state.mappings[vlan]
	if ok && mapped != vni {
		n.logger.Warn("Not removing a VLAN mapped to another VNI", logger.Ctx{"vlan": vlan, "vni": mapped})
	} else if ok || state.vlans[vlan] {
		err = runBridge("vlan", "del", "dev", dev, "vid", config["vxlan.vlan"])
		if err != nil {
			return fmt.Errorf("Failed removing VLAN %d: %w", vlan, err)
		}

		delete(state.mappings, vlan)
	}

	other := state.mappedVLAN(vni)
	if other != 0 {
		n.logger.Warn("Not removing a VNI mapped to another VLAN", logger.Ctx{"vni": vni, "vlan": other})
	} else if state.vnis[vni] {
		// "delete" in full: iproute2 before 6.x (Ubuntu 24.04) doesn't take "del" for VNIs.
		err = runBridge("vni", "delete", "dev", dev, "vni", config["vxlan.vni"])
		if err != nil {
			return fmt.Errorf("Failed removing VNI %d: %w", vni, err)
		}
	}

	return nil
}

// Start starts the network.
func (n *evpn) Start() error {
	n.logger.Debug("Start")

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { n.setUnavailable() })

	err := n.apply(n.config)
	if err != nil {
		return err
	}

	reverter.Success()

	n.setAvailable()

	return nil
}

// Stop removes the VLAN and VNI from the VTEP.
func (n *evpn) Stop() error {
	n.logger.Debug("Stop")

	return n.remove(n.config)
}

// Delete deletes a network.
func (n *evpn) Delete(clientType request.ClientType) error {
	n.logger.Debug("Delete", logger.Ctx{"clientType": clientType})

	err := n.Stop()
	if err != nil {
		return err
	}

	return n.delete(clientType)
}

// Rename renames a network.
func (n *evpn) Rename(newName string) error {
	n.logger.Debug("Rename", logger.Ctx{"newName": newName})

	return n.rename(newName)
}

// Update updates the network.
func (n *evpn) Update(newNetwork api.NetworkPut, targetNode string, clientType request.ClientType) error {
	n.logger.Debug("Update", logger.Ctx{"clientType": clientType, "newNetwork": newNetwork})

	dbUpdateNeeded, changedKeys, oldNetwork, err := n.configChanged(newNetwork)
	if err != nil {
		return err
	}

	if !dbUpdateNeeded {
		return nil
	}

	if slices.Contains(changedKeys, "network") {
		return errors.New("Moving an EVPN network to another VTEP isn't supported")
	}

	if n.Status() == api.NetworkStatusPending || n.LocalStatus() == api.NetworkStatusPending {
		return n.update(newNetwork, targetNode, clientType, cluster.NotifyAll)
	}

	reverter := revert.New()
	defer reverter.Fail()

	reverter.Add(func() { _ = n.update(oldNetwork, targetNode, clientType, cluster.NotifyAll) })

	// Keep the allocated VLAN unless a new one is set.
	if newNetwork.Config["vxlan.vlan"] == "" {
		newNetwork.Config["vxlan.vlan"] = oldNetwork.Config["vxlan.vlan"]
	}

	if slices.ContainsFunc(changedKeys, func(k string) bool { return k == "vxlan.vni" || k == "vxlan.vlan" }) {
		err = n.remove(oldNetwork.Config)
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = n.apply(oldNetwork.Config) })

		err = n.apply(newNetwork.Config)
		if err != nil {
			return err
		}
	}

	err = n.update(newNetwork, targetNode, clientType, cluster.NotifyAll)
	if err != nil {
		return err
	}

	reverter.Success()

	return nil
}

// handleDependencyChange adds the VLAN again when the VTEP recreated its VXLAN device.
func (n *evpn) handleDependencyChange(netName string, netConfig map[string]string, changedKeys []string) error {
	err := n.apply(n.config)
	if err != nil {
		return err
	}

	n.setAvailable()

	return nil
}

// evpnValidateRouteTarget checks an <asn>:<number> route target: a 2 byte AS number leaves 32 bits for the number,
// a 4 byte one 16 bits.
func evpnValidateRouteTarget(value string) error {
	asn, number, found := strings.Cut(value, ":")
	if !found {
		return fmt.Errorf("Route target %q isn't <asn>:<number>", value)
	}

	asnValue, err := strconv.ParseUint(asn, 10, 32)
	if err != nil || asnValue == 0 {
		return fmt.Errorf("Route target %q has an invalid AS number", value)
	}

	numberBits := 32
	if asnValue > 65535 {
		numberBits = 16
	}

	_, err = strconv.ParseUint(number, 10, numberBits)
	if err != nil {
		return fmt.Errorf("Route target %q has an invalid number, it must fit %d bits with this AS number", value, numberBits)
	}

	return nil
}
