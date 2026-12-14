package device

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lxc/incus/v7/internal/linux"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	pcidev "github.com/lxc/incus/v7/internal/server/device/pci"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

type pci struct {
	deviceCommon
}

// validateConfig checks the supplied config for correctness.
func (d *pci) validateConfig(instConf instance.ConfigReader, partialValidation bool) error {
	if !instanceSupported(instConf.Type(), instancetype.VM) {
		return ErrUnsupportedDevType
	}

	rules := map[string]func(string) error{
		// gendoc:generate(entity=devices, group=pci, key=address)
		//
		// ---
		//  type: string
		//  required: yes
		//  shortdesc: PCI address of the device
		"address": validate.IsPCIAddress,
		// gendoc:generate(entity=devices, group=pci, key=firmware)
		//
		// ---
		//  type: bool
		//  required: no
		//  default: true
		//  shortdesc: Whether to expose the device's option ROM to the VM
		"firmware": validate.Optional(validate.IsBool),
	}

	// gendoc:generate(entity=devices, group=pci, key=rebar.<N>.size)
	//
	// ---
	//  type: string
	//  required: no
	//  shortdesc: Size to set resizable BAR `N` to before passing the device to the VM (for example `8GiB`)
	rebarValidationRules(rules)

	err := d.config.Validate(rules)
	if err != nil {
		return fmt.Errorf("Failed to validate config: %w", err)
	}

	d.config["address"] = pcidev.NormaliseAddress(d.config["address"])

	return nil
}

// validateEnvironment checks if the PCI device is available.
func (d *pci) validateEnvironment() error {
	if d.inst.Type() == instancetype.VM && util.IsTrue(d.inst.ExpandedConfig()["migration.stateful"]) {
		return errors.New("PCI devices cannot be used when migration.stateful is enabled")
	}

	// If the PCI device is a network device, check its interfaces aren't in use by the host.
	ents, err := os.ReadDir(filepath.Join("/sys/bus/pci/devices", d.config["address"], "net"))
	if err == nil {
		for _, ent := range ents {
			err = networkInterfaceCheckNotInUse(ent.Name())
			if err != nil {
				return err
			}
		}
	}

	return validatePCIDevice(d.config["address"])
}

// Start is run when the device is added to the instance.
func (d *pci) Start() (*deviceConfig.RunConfig, error) {
	err := d.validateEnvironment()
	if err != nil {
		return nil, fmt.Errorf("Failed to validate environment: %w", err)
	}

	runConf := deviceConfig.RunConfig{}
	saveData := make(map[string]string)

	// Make sure that vfio-pci is loaded.
	err = linux.LoadModule(pcidev.DriverVFIOGeneric)
	if err != nil {
		return nil, fmt.Errorf("Error loading %q module: %w", pcidev.DriverVFIOGeneric, err)
	}

	// Get PCI information about the device.
	pciAddress := d.config["address"]
	devicePath := filepath.Join("/sys/bus/pci/devices", pciAddress)
	pciDev, err := pcidev.ParseUeventFile(filepath.Join(devicePath, "uevent"))
	if err != nil {
		return nil, fmt.Errorf("Failed to get PCI device info for %q: %w", pciAddress, err)
	}

	saveData["last_state.pci.slot.name"] = pciDev.SlotName
	saveData["last_state.pci.driver"] = pciDev.Driver

	pciIOMMUGroup, err := pcidev.DeviceIOMMUGroup(saveData["last_state.pci.slot.name"])
	if err != nil {
		return nil, err
	}

	// Apply any requested BAR sizes while the device can still be unbound.
	err = rebarApply(pciDev, d.config, saveData)
	if err != nil {
		return nil, err
	}

	err = pcidev.DeviceDriverOverride(pciDev, pcidev.DriverVFIOGeneric)
	if err != nil {
		return nil, fmt.Errorf("Failed to override IOMMU group driver: %w", err)
	}

	runConf.PCIDevice = append(runConf.PCIDevice,
		[]deviceConfig.RunConfigItem{
			{Key: "devName", Value: d.name},
			{Key: "firmware", Value: d.config["firmware"]},
			{Key: "pciSlotName", Value: saveData["last_state.pci.slot.name"]},
			{Key: "pciIOMMUGroup", Value: fmt.Sprintf("%d", pciIOMMUGroup)},
		}...)

	err = d.volatileSet(saveData)
	if err != nil {
		return nil, err
	}

	return &runConf, nil
}

// CanHotPlug returns whether the device can be managed whilst the instance is running.
func (d *pci) CanHotPlug() bool {
	return true
}

// Stop is run when the device is removed from the instance.
func (d *pci) Stop() (*deviceConfig.RunConfig, error) {
	runConf := deviceConfig.RunConfig{
		PostHooks: []func() error{d.postStop},
	}

	return &runConf, nil
}

// postStop is run after the device is removed from the instance.
func (d *pci) postStop() error {
	v := d.volatileGet()

	defer func() {
		reset := map[string]string{
			"last_state.pci.slot.name": "",
			"last_state.pci.driver":    "",
		}

		rebarVolatileReset(reset)
		_ = d.volatileSet(reset)
	}()

	// Unbind from vfio-pci and bind back to host driver.
	if v["last_state.pci.slot.name"] != "" {
		pciDev := pcidev.Device{
			Driver:   pcidev.DriverVFIOGeneric,
			SlotName: v["last_state.pci.slot.name"],
		}

		// Put the BARs back to their original sizes while the device is unbound.
		err := rebarRestore(pciDev, v)
		if err != nil {
			return err
		}

		err = pcidev.DeviceDriverOverride(pciDev, v["last_state.pci.driver"])
		if err != nil {
			return err
		}
	}

	return nil
}
