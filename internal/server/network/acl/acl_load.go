package acl

import (
	"context"
	"fmt"
	"slices"

	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
)

// LoadByName loads and initializes a Network ACL from the database by project and name.
func LoadByName(s *state.State, projectName string, name string) (NetworkACL, error) {
	var id int
	var aclInfo *api.NetworkACL

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		id, aclInfo, err = cluster.GetNetworkACLAPI(ctx, tx.Tx(), projectName, name)

		return err
	})
	if err != nil {
		return nil, err
	}

	var acl NetworkACL = &common{} // Only a single driver currently.
	acl.init(s, int64(id), projectName, aclInfo)

	return acl, nil
}

// Create validates supplied record and creates new Network ACL record in the database.
func Create(s *state.State, projectName string, aclInfo *api.NetworkACLsPost) error {
	var acl NetworkACL = &common{} // Only a single driver currently.
	acl.init(s, -1, projectName, nil)

	err := acl.validateName(aclInfo.Name)
	if err != nil {
		return err
	}

	err = acl.validateConfig(&aclInfo.NetworkACLPut)
	if err != nil {
		return err
	}

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Insert DB record.

		acl := cluster.NetworkACL{
			Project:     projectName,
			Name:        aclInfo.Name,
			Description: aclInfo.Description,
			Ingress:     aclInfo.Ingress,
			Egress:      aclInfo.Egress,
		}

		id, err := cluster.CreateNetworkACL(ctx, tx.Tx(), acl)
		if err != nil {
			return err
		}

		if aclInfo.Config != nil {
			err := cluster.CheckLimits(ctx, tx.Tx(), "networks_acls", "network_acl", -1, aclInfo.Config, nil)
			if err != nil {
				return err
			}

			err = cluster.CreateNetworkACLConfig(ctx, tx.Tx(), id, aclInfo.Config)
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// Exists checks the ACL name(s) provided exists in the project.
// If multiple names are provided, also checks that duplicate names aren't specified in the list.
func Exists(s *state.State, projectName string, name ...string) error {
	var existingACLNames []string

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		acls, err := cluster.GetNetworkACLs(ctx, tx.Tx(), cluster.NetworkACLFilter{Project: &projectName})
		if err != nil {
			return err
		}

		existingACLNames = make([]string, len(acls))
		for i, acl := range acls {
			existingACLNames[i] = acl.Name
		}

		return nil
	})
	if err != nil {
		return err
	}

	checkedACLNames := make(map[string]struct{}, len(name))

	for _, aclName := range name {
		if !slices.Contains(existingACLNames, aclName) {
			return fmt.Errorf("Network ACL %q does not exist", aclName)
		}

		_, found := checkedACLNames[aclName]
		if found {
			return fmt.Errorf("Network ACL %q specified multiple times", aclName)
		}

		checkedACLNames[aclName] = struct{}{}
	}

	return nil
}

// UsedBy finds all networks, profiles and instance NICs that use any of the specified ACLs and executes usageFunc
// once for each resource using one or more of the ACLs with info about the resource and matched ACLs being used.
func UsedBy(s *state.State, aclProjectName string, usageFunc func(ctx context.Context, tx *db.ClusterTx, matchedACLNames []string, usageType any, nicName string, nicConfig map[string]string) error, matchACLNames ...string) error {
	if len(matchACLNames) <= 0 {
		return nil
	}

	var profiles []cluster.Profile
	profileDevices := map[int]map[string]cluster.Device{}
	profileProjects := map[string]*api.Project{}

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Find networks using the ACLs. Cheapest to do.
		networkNames, err := tx.GetCreatedNetworkNamesByProject(ctx, aclProjectName)
		if err != nil && !response.IsNotFoundError(err) {
			return fmt.Errorf("Failed loading networks for project %q: %w", aclProjectName, err)
		}

		for _, networkName := range networkNames {
			_, network, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, networkName)
			if err != nil {
				return fmt.Errorf("Failed to get network config for %q: %w", networkName, err)
			}

			netACLNames := util.SplitNTrimSpace(network.Config["security.acls"], ",", -1, true)
			matchedACLNames := []string{}
			for _, netACLName := range netACLNames {
				if slices.Contains(matchACLNames, netACLName) {
					matchedACLNames = append(matchedACLNames, netACLName)
				}
			}

			if len(matchedACLNames) > 0 {
				// Call usageFunc with a list of matched ACLs and info about the network.
				err := usageFunc(ctx, tx, matchedACLNames, network, "", nil)
				if err != nil {
					return err
				}
			}
		}

		// Look for profiles. Next cheapest to do.
		// Only profiles in the default project may belong to a different project than the ACL.
		var profileFilters []cluster.ProfileFilter
		if aclProjectName != api.ProjectDefaultName {
			profileFilters = append(profileFilters, cluster.ProfileFilter{Project: &aclProjectName})
		}

		allProfiles, err := cluster.GetProfiles(ctx, tx.Tx(), profileFilters...)
		if err != nil {
			return err
		}

		// Load the projects to resolve the effective network project of each profile NIC.
		projects, err := cluster.GetProjects(ctx, tx.Tx())
		if err != nil {
			return err
		}

		for _, p := range projects {
			apiProject, err := p.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			profileProjects[p.Name] = apiProject
		}

		// Get all the profile devices.
		profileDevicesByID, err := cluster.GetAllProfileDevices(ctx, tx.Tx())
		if err != nil {
			return err
		}

		for _, profile := range allProfiles {
			devices := map[string]cluster.Device{}
			for _, dev := range profileDevicesByID[profile.ID] {
				devices[dev.Name] = dev
			}

			profiles = append(profiles, profile)
			profileDevices[profile.ID] = devices
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, profile := range profiles {
		// Iterate through each of the instance's devices, looking for NICs that are using any of the ACLs.
		for devName, devConfig := range deviceConfig.NewDevices(cluster.DevicesToAPI(profileDevices[profile.ID])) {
			matchedACLNames := isInUseByDevice(devConfig, matchACLNames...)
			if len(matchedACLNames) > 0 {
				// Skip NICs whose effective network project (accounting for shared networks) doesn't match this Network ACL's project.
				if project.NetworkProjectForNameFromRecord(profileProjects[profile.Project], devConfig["network"]) != aclProjectName {
					continue
				}

				// Call usageFunc with a list of matched ACLs and info about the instance NIC.
				err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
					return usageFunc(ctx, tx, matchedACLNames, profile, devName, devConfig)
				})
				if err != nil {
					return err
				}
			}
		}
	}

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		acls, err := cluster.GetNetworkACLs(ctx, tx.Tx(), cluster.NetworkACLFilter{Project: &aclProjectName})
		if err != nil {
			return err
		}

		for _, acl := range acls {
			matchedACLNames := []string{}

			// Ingress rules can specify ACL names in their Source subjects.
			for _, rule := range acl.Ingress {
				for _, subject := range util.SplitNTrimSpace(rule.Source, ",", -1, true) {
					// Look for new matching ACLs, but ignore our own ACL reference in our own rules.
					if slices.Contains(matchACLNames, subject) && !slices.Contains(matchedACLNames, subject) && subject != acl.Name {
						matchedACLNames = append(matchedACLNames, subject)
					}
				}
			}

			// Egress rules can specify ACL names in their Destination subjects.
			for _, rule := range acl.Egress {
				for _, subject := range util.SplitNTrimSpace(rule.Destination, ",", -1, true) {
					// Look for new matching ACLs, but ignore our own ACL reference in our own rules.
					if slices.Contains(matchACLNames, subject) && !slices.Contains(matchedACLNames, subject) && subject != acl.Name {
						matchedACLNames = append(matchedACLNames, subject)
					}
				}
			}

			if len(matchedACLNames) > 0 {
				// Call usageFunc with a list of matched ACLs and info about the ACL.
				// The record already has the rules, the config isn't needed.
				aclInfo := &api.NetworkACL{
					NetworkACLPost: api.NetworkACLPost{Name: acl.Name},
					NetworkACLPut: api.NetworkACLPut{
						Description: acl.Description,
						Ingress:     acl.Ingress,
						Egress:      acl.Egress,
					},
				}

				err = usageFunc(ctx, tx, matchedACLNames, aclInfo, "", nil)
				if err != nil {
					return err
				}
			}
		}

		// Find instances using the ACLs. Most expensive to do.
		err = tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			devices := db.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)

			// Iterate through each of the instance's devices, looking for NICs that are using any of the ACLs.
			for devName, devConfig := range devices {
				matchedACLNames := isInUseByDevice(devConfig, matchACLNames...)
				if len(matchedACLNames) > 0 {
					// Skip NICs whose effective network project (accounting for shared networks) doesn't match this Network ACL's project.
					if project.NetworkProjectForNameFromRecord(&p, devConfig["network"]) != aclProjectName {
						continue
					}

					// Call usageFunc with a list of matched ACLs and info about the instance NIC.
					err := usageFunc(ctx, tx, matchedACLNames, inst, devName, devConfig)
					if err != nil {
						return err
					}
				}
			}

			return nil
		})
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// isInUseByDevice returns any of the supplied matching ACL names found referenced by the NIC device.
func isInUseByDevice(d deviceConfig.Device, matchACLNames ...string) []string {
	matchedACLNames := []string{}

	// Only NICs linked to managed networks, routed NICs and bridged NICs can use network ACLs.
	if d["type"] != "nic" || (d["network"] == "" && !IsRoutedNIC(d) && d["nictype"] != "bridged") {
		return matchedACLNames
	}

	for _, nicACLName := range util.SplitNTrimSpace(d["security.acls"], ",", -1, true) {
		if slices.Contains(matchACLNames, nicACLName) {
			matchedACLNames = append(matchedACLNames, nicACLName)
		}
	}

	return matchedACLNames
}

// IsRoutedNIC returns whether the NIC device config is a routed NIC, which applies ACLs without a network.
func IsRoutedNIC(d map[string]string) bool {
	return d["type"] == "nic" && d["nictype"] == "routed" && d["network"] == ""
}

// NetworkACLUsage info about a network and what ACL it uses.
// For routed NICs, Type is "routed" and Name is only set for profile devices.
type NetworkACLUsage struct {
	ID              int64
	Name            string
	Type            string
	Config          map[string]string
	InstanceProject string
	InstanceName    string
	DeviceName      string
}

// NetworkUsage populates the provided aclNets map with networks that are using any of the specified ACLs.
func NetworkUsage(s *state.State, aclProjectName string, aclNames []string, aclNets map[string]NetworkACLUsage) error {
	supportedNetTypes := []string{"bridge", "ovn"}

	// Find all networks and instance/profile NICs that use any of the specified Network ACLs.
	err := UsedBy(s, aclProjectName, func(ctx context.Context, tx *db.ClusterTx, matchedACLNames []string, usageType any, devName string, nicConfig map[string]string) error {
		routedNIC := IsRoutedNIC(nicConfig)

		var networkID int64
		var network *api.Network

		if nicConfig["network"] != "" {
			var err error

			networkID, network, _, err = tx.GetNetworkInAnyState(ctx, aclProjectName, nicConfig["network"])
			if err != nil {
				return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
			}

			// NICs on a managed routed network apply ACLs the same way as those without a network.
			routedNIC = network.Type == "routed"
		}

		switch u := usageType.(type) {
		case cluster.Profile:
			// A routed NIC in a profile is recorded for validation, it is applied through the instances using it.
			if routedNIC {
				key := fmt.Sprintf("routed/profile/%s/%s/%s", u.Project, u.Name, devName)
				aclNets[key] = NetworkACLUsage{
					Name:            u.Name,
					Type:            "routed",
					Config:          nicConfig,
					InstanceProject: u.Project,
					DeviceName:      devName,
				}

				return nil
			}

			// Bridged NICs that aren't linked to a managed network are tracked through the instances using the profile.
			if nicConfig["network"] == "" {
				return nil
			}

			if slices.Contains(supportedNetTypes, network.Type) {
				_, found := aclNets[network.Name]
				if !found {
					aclNets[network.Name] = NetworkACLUsage{
						ID:     networkID,
						Name:   network.Name,
						Type:   network.Type,
						Config: network.Config,
					}
				}
			}

		case db.InstanceArgs:
			if routedNIC {
				key := fmt.Sprintf("routed/%s/%s/%s", u.Project, u.Name, devName)
				aclNets[key] = NetworkACLUsage{
					Type:            "routed",
					Config:          nicConfig,
					InstanceProject: u.Project,
					InstanceName:    u.Name,
					DeviceName:      devName,
				}

				return nil
			}

			// Bridged NICs that aren't linked to a managed network have no network record, record the NIC usage only.
			if nicConfig["network"] == "" {
				key := fmt.Sprintf("%s/%s/%s/%s", nicConfig["parent"], u.Project, u.Name, devName)

				_, found := aclNets[key]
				if !found {
					aclNets[key] = NetworkACLUsage{
						Name:            nicConfig["parent"],
						Type:            "bridge",
						InstanceProject: u.Project,
						InstanceName:    u.Name,
						DeviceName:      devName,
					}
				}

				return nil
			}

			if slices.Contains(supportedNetTypes, network.Type) {
				if network.Type == "bridge" && devName != "" {
					// Use different key for the usage by bridge NICs to avoid overwriting the usage by the bridge network itself.
					key := fmt.Sprintf("%s/%s/%s/%s", network.Name, u.Project, u.Name, devName)

					_, found := aclNets[key]

					if !found {
						aclNets[key] = NetworkACLUsage{
							ID:              networkID,
							Name:            network.Name,
							Type:            network.Type,
							Config:          network.Config,
							InstanceProject: u.Project,
							InstanceName:    u.Name,
							DeviceName:      devName,
						}
					}
				} else {
					_, found := aclNets[network.Name]

					if !found {
						aclNets[network.Name] = NetworkACLUsage{
							ID:     networkID,
							Name:   network.Name,
							Type:   network.Type,
							Config: network.Config,
						}
					}
				}
			}

		case *api.Network:
			if slices.Contains(supportedNetTypes, u.Type) {
				_, found := aclNets[u.Name]
				if !found {
					networkID, network, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, u.Name)
					if err != nil {
						return fmt.Errorf("Failed to load network %q: %w", u.Name, err)
					}

					aclNets[u.Name] = NetworkACLUsage{
						ID:     networkID,
						Name:   network.Name,
						Type:   network.Type,
						Config: network.Config,
					}
				}
			}

		case *api.NetworkACL:
			return nil // Nothing to do for ACL rules referencing us.
		default:
			return fmt.Errorf("Unrecognised usage type %T", u)
		}

		return nil
	}, aclNames...)
	if err != nil {
		return err
	}

	return nil
}
