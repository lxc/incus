package network

import (
	"context"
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

// runBridge runs a bridge command, ignoring an error that only says the entry is already in the wanted state.
func runBridge(ignore string, args ...string) error {
	_, err := subprocess.RunCommand("bridge", args...)
	if err != nil && (ignore == "" || !strings.Contains(err.Error(), ignore)) {
		return err
	}

	return nil
}

// apply adds the VLAN, its VNI mapping and the VNI to the VTEP's VXLAN device.
func (n *evpn) apply(config map[string]string) error {
	dev := vtepDeviceName(config["network"])
	if !InterfaceExists(dev) {
		return fmt.Errorf("VTEP %q isn't started on this member", config["network"])
	}

	if config["vxlan.vlan"] == "" {
		return errors.New("No VLAN allocated yet")
	}

	err := runBridge("File exists", "vni", "add", "dev", dev, "vni", config["vxlan.vni"])
	if err != nil {
		return fmt.Errorf("Failed adding VNI %s: %w", config["vxlan.vni"], err)
	}

	err = runBridge("", "vlan", "add", "dev", dev, "vid", config["vxlan.vlan"])
	if err != nil {
		return fmt.Errorf("Failed adding VLAN %s: %w", config["vxlan.vlan"], err)
	}

	// An existing mapping (after a restart of Incus) is reported as "File exists".
	err = runBridge("File exists", "vlan", "add", "dev", dev, "vid", config["vxlan.vlan"], "tunnel_info", "id", config["vxlan.vni"])
	if err != nil {
		return fmt.Errorf("Failed mapping VLAN %s to VNI %s: %w", config["vxlan.vlan"], config["vxlan.vni"], err)
	}

	return nil
}

// remove removes the VLAN and the VNI from the VTEP's VXLAN device.
func (n *evpn) remove(config map[string]string) error {
	dev := vtepDeviceName(config["network"])
	if !InterfaceExists(dev) || config["vxlan.vlan"] == "" {
		return nil
	}

	err := runBridge("", "vlan", "del", "dev", dev, "vid", config["vxlan.vlan"])
	if err != nil {
		return fmt.Errorf("Failed removing VLAN %s: %w", config["vxlan.vlan"], err)
	}

	// "delete" in full: iproute2 before 6.x (Ubuntu 24.04) doesn't take "del" for VNIs.
	err = runBridge("", "vni", "delete", "dev", dev, "vni", config["vxlan.vni"])
	if err != nil {
		return fmt.Errorf("Failed removing VNI %s: %w", config["vxlan.vni"], err)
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
