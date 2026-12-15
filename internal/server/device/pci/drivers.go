package pci

import (
	"fmt"

	"github.com/lxc/incus/v7/internal/linux"
)

const (
	// DriverUnbound corresponds to an unbound device.
	DriverUnbound = ""

	// DriverAny represents the absence of preference for any driver (used in the VF counting logic).
	DriverAny = "(any)"

	// DriverKeep instructs to keep the bound host driver.
	DriverKeep = "(keep)"

	// DriverVFIOGeneric represents the generic VFIO driver.
	DriverVFIOGeneric = "vfio-pci"

	// DriverVFIOMLX5 represents the VFIO driver of the `mlx5` family.
	DriverVFIOMLX5 = "mlx5_vfio_pci"

	// DriverMLX4Core represents the `mlx4_core` Mellanox driver.
	DriverMLX4Core = "mlx4_core"

	// DriverMLX5Core represents the `mlx5_core` Mellanox driver.
	DriverMLX5Core = "mlx5_core"

	// DriverVDPA represents the VDPA driver.
	DriverVDPA = "vdpa"

	// DriverVhostVDPA represents the VDPA Vhost driver.
	DriverVhostVDPA = "vhost_vdpa"
)

const (
	// AccelerationSRIOV refers to a SR-IOV-accelerated NIC.
	AccelerationSRIOV = "sriov"

	// AccelerationVDPA refers to a VDPA-accelerated NIC.
	AccelerationVDPA = "vdpa"
)

// PreInit initializes the PCI device before any configuration is applied. If no error was
// encountered, returns a reverter and whether the device is still bound.
func PreInit(dev Device, requestedDriver string) (func(), bool, error) {
	if requestedDriver != DriverUnbound {
		// If we are instructed to keep the host driver, we are almost done, but some drivers still have
		// their share of quirks. Currently, we have only checked that `mlx4_core` and `mlx5_core` work.
		// We consider that untested drivers require unbinding to reset the VF.
		if requestedDriver == DriverKeep {
			switch dev.Driver {
			case DriverMLX4Core, DriverMLX5Core:
			default:
				err := DeviceUnbind(dev)
				if err != nil {
					_ = DeviceProbe(dev)
					return nil, true, err
				}

				return func() { _ = DeviceProbe(dev) }, false, nil
			}

			return nil, true, nil
		}

		// If the device is already bound to the right driver, there is nothing to do.
		if requestedDriver == dev.Driver {
			return nil, true, nil
		}

		// Load the driver.
		err := linux.LoadModule(requestedDriver)
		if err != nil {
			return nil, true, fmt.Errorf("Error loading %q module: %w", requestedDriver, err)
		}

		// The device is already unbound.
		if dev.Driver == DriverUnbound {
			return nil, false, nil
		}
	}

	return func() { _ = DeviceDriverOverride(dev, dev.Driver) }, false, DeviceUnbind(dev)
}

// PostInit finishes initializing a PCI device.
func PostInit(dev Device, requestedDriver string, bound bool) (func(), error) {
	// Erase the override, just in case.
	if requestedDriver == DriverUnbound {
		return nil, DeviceSetDriverOverride(dev, DriverUnbound)
	}

	if !bound {
		return func() { _ = DeviceUnbind(dev) }, DeviceDriverOverride(dev, requestedDriver)
	}

	return nil, nil
}
