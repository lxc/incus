package device

import (
	"errors"
	"slices"

	"github.com/lxc/incus/v6/internal/server/instance"
	"github.com/lxc/incus/v6/internal/server/instance/instancetype"
	"github.com/lxc/incus/v6/internal/server/state"
)

// instanceSupported is a helper function to check instance type is supported for validation.
// Always returns true if supplied instance type is Any, to support profile validation.
func instanceSupported(instType instancetype.Type, supportedTypes ...instancetype.Type) bool {
	// If instance type is Any, then profile validation is occurring and we need to support this.
	if instType == instancetype.Any {
		return true
	}

	return slices.Contains(supportedTypes, instType)
}

// instanceCheckDevice checks that the instance currently has a device of that name and type.
func instanceCheckDevice(s *state.State, projectName string, instanceName string, deviceName string, devType string) error {
	inst, err := instance.LoadByProjectAndName(s, projectName, instanceName)
	if err != nil {
		return err
	}

	if inst.ExpandedDevices()[deviceName]["type"] != devType {
		return errors.New("Instance no longer has the device")
	}

	return nil
}
