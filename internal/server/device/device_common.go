package device

import (
	"fmt"
	"net"
	"os"
	"strings"

	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/network"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/logger"
)

// deviceCommon represents the common struct for all devices.
type deviceCommon struct {
	logger      logger.Logger
	inst        instance.Instance
	name        string
	config      deviceConfig.Device
	state       *state.State
	volatileGet func() map[string]string
	volatileSet func(map[string]string) error
	instType    instancetype.Type // Set by loadConfig, for a device without an instance.
}

// loadConfig stores the daemon state, the unvalidated config and the instance type, without an instance.
func (d *deviceCommon) loadConfig(s *state.State, instType instancetype.Type, conf deviceConfig.Device) {
	d.config = conf
	d.state = s
	d.instType = instType
}

// init stores the Instance, daemon state, device name and config into device.
// It also needs to be provided with volatile get and set functions for the device to allow
// persistent data to be accessed. This is implemented as part of deviceCommon so that the majority
// of devices don't need to implement it and can just embed deviceCommon.
func (d *deviceCommon) init(inst instance.Instance, s *state.State, name string, conf deviceConfig.Device, volatileGet VolatileGetter, volatileSet VolatileSetter) error {
	logCtx := logger.Ctx{"driver": conf["type"], "device": name}
	if inst != nil {
		logCtx["project"] = inst.Project().Name
		logCtx["instance"] = inst.Name()
	}

	d.logger = logger.AddContext(logCtx)
	d.inst = inst
	d.name = name
	d.config = conf
	d.state = s
	d.volatileGet = volatileGet
	d.volatileSet = volatileSet

	return nil
}

// Name returns the name of the device.
func (d *deviceCommon) Name() string {
	return d.name
}

// Config returns the config for the device.
func (d *deviceCommon) Config() deviceConfig.Device {
	return d.config
}

// configOrVolatile returns a device config value, falling back to the volatile state when unset.
func (d *deviceCommon) configOrVolatile(key string) string {
	value := d.config[key]
	if value == "" {
		value = d.volatileGet()[key]
	}

	return value
}

// Add returns nil error as majority of devices don't need to do any host-side setup.
func (d *deviceCommon) Add() error {
	return nil
}

// Register returns nil error as majority of devices don't need to do any event registration.
func (d *deviceCommon) Register() error {
	return nil
}

// CanHotPlug returns whether the device can be managed whilst the instance is running,
// Returns true if instance type is container, as majority of devices can be started/stopped when
// instance is running. If instance type is VM then returns false as this is not currently supported.
func (d *deviceCommon) CanHotPlug() bool {
	return d.inst.Type() == instancetype.Container
}

// CanMigrate returns whether the device can be migrated to any other cluster member.
func (d *deviceCommon) CanMigrate() bool {
	return false
}

// UpdatableFields returns an empty list of updatable fields as most devices do not support updates.
func (d *deviceCommon) UpdatableFields(oldDevice Type) []string {
	return []string{}
}

// PreStartCheck indicates if the device is available for starting.
func (d *deviceCommon) PreStartCheck() error {
	return nil
}

// Update returns an ErrCannotUpdate error as most devices do not support updates.
func (d *deviceCommon) Update(oldDevices deviceConfig.Devices, isRunning bool) error {
	return ErrCannotUpdate
}

// Remove returns nil error as majority of devices don't need to do any host-side cleanup on delete.
func (d *deviceCommon) Remove(cleanupDependencies bool) error {
	return nil
}

// generateHostName generates the name to use for the host side NIC interface based on the
// instances.nic.host_name setting.
// Accepts prefix argument to use with random interface generation.
// Accepts optional hwaddr MAC address to use for generating the interface name in mac mode.
// In mac mode the interface prefix is always "inc".
func (d *deviceCommon) generateHostName(prefix string, hwaddr string) (string, error) {
	hostNameMode := d.state.GlobalConfig.InstancesNICHostname()

	// Handle instances.nic.host_name mac mode if a MAC address has been supplied.
	if hostNameMode == "mac" && hwaddr != "" {
		mac, err := net.ParseMAC(hwaddr)
		if err != nil {
			return "", fmt.Errorf("Failed parsing MAC address %q: %w", hwaddr, err)
		}

		return network.MACDevName(mac), nil
	}

	// Handle instances.nic.host_name random mode or where no MAC address supplied.
	return network.RandomDevName(prefix), nil
}

// generateAndPersistHostName sets and persists saveData["host_name"] before the interface is
// created, so an unclean shutdown can't leak an interface whose name was never recorded.
// Any stale interface of that name from a previous such event is removed for reuse.
func (d *deviceCommon) generateAndPersistHostName(saveData map[string]string, prefix string) error {
	if saveData["host_name"] == "" {
		var err error
		saveData["host_name"], err = d.generateHostName(prefix, d.config["hwaddr"])
		if err != nil {
			return err
		}
	}

	// Only an interface this device recorded earlier may be removed.
	stale := d.volatileGet()["host_name"] == saveData["host_name"]

	err := d.volatileSet(map[string]string{"host_name": saveData["host_name"]})
	if err != nil {
		return err
	}

	if stale && network.InterfaceExists(saveData["host_name"]) {
		err = network.InterfaceRemove(saveData["host_name"])
		if err != nil {
			return fmt.Errorf("Failed to remove stale interface %q: %w", saveData["host_name"], err)
		}
	}

	return nil
}

// staleHostInterface returns the recorded host interface if an unclean stop left it behind.
func (d *deviceCommon) staleHostInterface() string {
	hostName := d.volatileGet()["host_name"]
	if hostName == "" || !network.InterfaceExists(hostName) {
		return ""
	}

	// An interface with a carrier is still in use, the name may come from another instance's backup.
	carrier, err := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/carrier", hostName))
	if err == nil && strings.TrimSpace(string(carrier)) == "1" {
		return ""
	}

	return hostName
}

// removeStaleHostInterface removes the recorded host interface if an unclean stop left it behind.
func (d *deviceCommon) removeStaleHostInterface() {
	hostName := d.staleHostInterface()
	if hostName == "" {
		return
	}

	err := network.InterfaceRemove(hostName)
	if err != nil {
		d.logger.Warn("Failed removing left over host interface", logger.Ctx{"interface": hostName, "err": err})
		return
	}

	_ = d.volatileSet(map[string]string{"host_name": ""})
}

// setNICLink sets the link status (connected/disconnected) for the given NIC.
func (d *deviceCommon) setNICLink() error {
	runConf := deviceConfig.RunConfig{}
	runConf.NetworkInterface = []deviceConfig.RunConfigItem{
		{Key: "devName", Value: d.name},
		{Key: "connected", Value: d.config["connected"]},
	}

	return d.inst.DeviceEventHandler(&runConf)
}
