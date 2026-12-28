package request

import (
	"github.com/lxc/incus/v7/shared/api"
)

// NetworkPut is the network update sent to other cluster members.
type NetworkPut struct {
	api.NetworkPut `yaml:",inline"`

	// Config before the update, without the member specific keys.
	OldConfig map[string]string `json:"old_config" yaml:"old_config"`
}

// StoragePoolPut is the storage pool update sent to other cluster members.
type StoragePoolPut struct {
	api.StoragePoolPut `yaml:",inline"`

	// Config before the update, without the member specific keys.
	OldConfig map[string]string `json:"old_config" yaml:"old_config"`
}
