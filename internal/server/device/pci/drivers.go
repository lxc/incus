package pci

const (
	// DriverVFIOGeneric represents the generic VFIO driver.
	DriverVFIOGeneric = "vfio-pci"

	// DriverVFIOMLX5 represents the VFIO driver of the `mlx5` family.
	DriverVFIOMLX5 = "mlx5_vfio_pci"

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
