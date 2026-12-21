package main

import (
	"net/http"
	"strings"
	"sync"

	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
)

// instanceSensitivePrefixes are the instance config keys (also found in profiles) that commonly hold secrets.
var instanceSensitivePrefixes = []string{"cloud-init.", "environment.", "systemd.credential.", "systemd.credential-binary.", "user."}

// instanceConfigDropSensitive returns a copy of the instance config without the keys that commonly hold secrets.
func instanceConfigDropSensitive(config map[string]string) map[string]string {
	if config == nil {
		return nil
	}

	filtered := make(map[string]string, len(config))
	for k, v := range config {
		sensitive := false
		for _, prefix := range instanceSensitivePrefixes {
			if strings.HasPrefix(k, prefix) {
				sensitive = true
				break
			}
		}

		if !sensitive {
			filtered[k] = v
		}
	}

	return filtered
}

// instanceDropSensitive drops the sensitive config keys from an instance.
func instanceDropSensitive(inst *api.Instance) {
	inst.Config = instanceConfigDropSensitive(inst.Config)
	inst.ExpandedConfig = instanceConfigDropSensitive(inst.ExpandedConfig)
}

// instanceSnapshotDropSensitive drops the sensitive config keys from an instance snapshot.
func instanceSnapshotDropSensitive(snap *api.InstanceSnapshot) {
	snap.Config = instanceConfigDropSensitive(snap.Config)
	snap.ExpandedConfig = instanceConfigDropSensitive(snap.ExpandedConfig)
}

// canViewSensitive returns whether the requestor gets to see the sensitive config keys of the object.
// Those allowed to edit the object always do, so that they never write back a partial config.
func canViewSensitive(s *state.State, r *http.Request, object auth.Object) (bool, error) {
	for _, entitlement := range []auth.Entitlement{auth.EntitlementCanViewSensitive, auth.EntitlementCanEdit} {
		err := s.Authorizer.CheckPermission(r.Context(), r, object, entitlement)
		if err == nil {
			return true, nil
		}

		if !api.StatusErrorCheck(err, http.StatusForbidden) {
			return false, err
		}
	}

	return false, nil
}

// sensitiveViewChecker is the list version of canViewSensitive.
func sensitiveViewChecker(s *state.State, r *http.Request, objectType auth.ObjectType) (auth.PermissionChecker, error) {
	canView, err := s.Authorizer.GetPermissionChecker(r.Context(), r, auth.EntitlementCanViewSensitive, objectType)
	if err != nil {
		return nil, err
	}

	// Only look up the editors if some objects need it.
	var canEdit auth.PermissionChecker

	canEditOnce := sync.OnceFunc(func() {
		var err error

		canEdit, err = s.Authorizer.GetPermissionChecker(r.Context(), r, auth.EntitlementCanEdit, objectType)
		if err != nil {
			logger.Warn("Failed getting the permission checker", logger.Ctx{"err": err, "object_type": objectType})
			canEdit = func(auth.Object) bool { return false }
		}
	})

	return func(object auth.Object) bool {
		if canView(object) {
			return true
		}

		canEditOnce()

		return canEdit(object)
	}, nil
}
