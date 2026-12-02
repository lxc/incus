//go:build linux && cgo && !agent

package cluster

import (
	"context"
	"fmt"
	"net/http"

	"github.com/lxc/incus/v6/shared/api"
)

// MaxConfigKeys is the maximum number of config keys stored for an object.
const MaxConfigKeys = 1000

// MaxDevices is the maximum number of devices stored for an object.
const MaxDevices = 1000

// MaxDeviceConfigKeys is the maximum number of config keys stored for all the devices of an object.
const MaxDeviceConfigKeys = 10 * MaxDevices

// checkCount refuses a count above the limit, unless the stored object already holds as many.
func checkCount(what string, limit int, count int, old func() (int, error)) error {
	if count <= limit {
		return nil
	}

	if old != nil {
		oldCount, err := old()
		if err != nil {
			return err
		}

		if count <= oldCount {
			return nil
		}
	}

	return api.StatusErrorf(http.StatusBadRequest, "Too many %s (%d), the limit is %d", what, count, limit)
}

// configCount returns the number of keys which get stored for the config.
func configCount(config map[string]string) int {
	count := 0
	for _, value := range config {
		if value != "" {
			count++
		}
	}

	return count
}

// CheckConfigCount refuses a config exceeding MaxConfigKeys, unless it has no more keys than the old count.
func CheckConfigCount(oldCount int, config map[string]string) error {
	return checkCount("config keys", MaxConfigKeys, configCount(config), func() (int, error) { return oldCount, nil })
}

// CheckGrowth is CheckLimits comparing with the old config and devices rather than with the database.
func CheckGrowth(oldConfig map[string]string, config map[string]string, oldDevices map[string]map[string]string, devices map[string]map[string]string) error {
	err := CheckConfigCount(configCount(oldConfig), config)
	if err != nil {
		return err
	}

	err = checkCount("devices", MaxDevices, len(devices), func() (int, error) { return len(oldDevices), nil })
	if err != nil {
		return err
	}

	deviceKeys := func(devices map[string]map[string]string) int {
		keys := 0
		for _, device := range devices {
			keys += configCount(device)
		}

		return keys
	}

	return checkCount("device config keys", MaxDeviceConfigKeys, deviceKeys(devices), func() (int, error) { return deviceKeys(oldDevices), nil })
}

// CheckLimits refuses a config exceeding MaxConfigKeys or devices exceeding MaxDevices or MaxDeviceConfigKeys.
// Counts no higher than what the parent holds for the ID are accepted (use a negative ID for none).
func CheckLimits(ctx context.Context, db dbtx, parentTablePrefix string, parentColumnPrefix string, id int64, config map[string]string, devices map[string]Device) error {
	old := func(stmt string) func() (int, error) {
		if id < 0 {
			return nil
		}

		return func() (int, error) {
			return countRows(ctx, db, stmt, id)
		}
	}

	stmt := fmt.Sprintf("SELECT COUNT(*) FROM %[1]s_config WHERE %[2]s_id = ?", parentTablePrefix, parentColumnPrefix)
	err := checkCount("config keys", MaxConfigKeys, configCount(config), old(stmt))
	if err != nil {
		return err
	}

	stmt = fmt.Sprintf("SELECT COUNT(*) FROM %[1]s_devices WHERE %[2]s_id = ?", parentTablePrefix, parentColumnPrefix)
	err = checkCount("devices", MaxDevices, len(devices), old(stmt))
	if err != nil {
		return err
	}

	keys := 0
	for _, device := range devices {
		keys += configCount(device.Config)
	}

	stmt = fmt.Sprintf("SELECT COUNT(*) FROM %[1]s_devices_config JOIN %[1]s_devices ON %[1]s_devices.id = %[1]s_devices_config.%[2]s_device_id WHERE %[1]s_devices.%[2]s_id = ?", parentTablePrefix, parentColumnPrefix)

	return checkCount("device config keys", MaxDeviceConfigKeys, keys, old(stmt))
}

// countRows runs a single COUNT query.
func countRows(ctx context.Context, db dbtx, stmt string, args ...any) (int, error) {
	count := 0

	err := db.QueryRowContext(ctx, stmt, args...).Scan(&count)
	if err != nil {
		return -1, fmt.Errorf("Failed counting stored entries: %w", err)
	}

	return count, nil
}
