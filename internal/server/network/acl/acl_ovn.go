package acl

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/network/ovn"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

// OVN ACL rule priorities.
const (
	ovnACLPriorityPortGroupDefaultAction  = 0
	ovnACLPriorityNICDefaultActionIngress = 100
)

// ovnACLNameMaxLength is the longest ACL name (the label of its log entries) that OVN accepts.
const ovnACLNameMaxLength = 63

// Egress rules are from-lport and ingress rules are to-lport, which OVN evaluates as separate tables.
// Traffic between two NICs has to pass both, so the priorities only compare within a direction.
const (
	ovnACLPriorityNICDefaultActionEgress  = 111
	ovnACLPrioritySwitchAllow             = 200
	ovnACLPriorityPortGroupAllow          = 300
	ovnACLPriorityReversedPortGroupDrop   = 300
	ovnACLPriorityPortGroupReject         = 400
	ovnACLPriorityReversedPortGroupReject = 400
	ovnACLPriorityPortGroupDrop           = 500
	ovnACLPriorityReversedPortGroupAllow  = 500
)

// ovnACLPriorityPortGroupFromLportAllow needs to be >10 higher than the port group priorities it overrides.
const ovnACLPriorityPortGroupFromLportAllow = 600

// ovnACLPortGroupPrefix prefix used when naming ACL related port groups in OVN.
const ovnACLPortGroupPrefix = "incus_acl"

// DirectionalPortGroups defines the OVN port group names for traffic
// matching in each direction, including both normal and reversed flows.
type DirectionalPortGroups struct {
	Prefix          string
	All             ovn.OVNPortGroup
	Ingress         ovn.OVNPortGroup
	Egress          ovn.OVNPortGroup
	IngressReversed ovn.OVNPortGroup
	EgressReversed  ovn.OVNPortGroup
}

// PortGroups returns all port group names as a slice.
func (p *DirectionalPortGroups) PortGroups() []ovn.OVNPortGroup {
	return []ovn.OVNPortGroup{
		p.All,
		p.Ingress,
		p.IngressReversed,
		p.Egress,
		p.EgressReversed,
	}
}

// CreatePortGroups creates directional port groups for ingress and egress rules.
func (p *DirectionalPortGroups) CreatePortGroups(l logger.Logger, client *ovn.NB, reverter *revert.Reverter, projectID int64, aclName string) error {
	for _, portGroupName := range p.PortGroups() {
		// Check if port group exists.
		portGroupUUID, _, err := client.GetPortGroupInfo(context.TODO(), portGroupName)
		if err != nil {
			return fmt.Errorf("Failed getting port group UUID for security ACL %q setup: %w", aclName, err)
		}

		if portGroupUUID == "" {
			l.Debug("Creating empty referenced ACL OVN port group", logger.Ctx{"networkACL": aclName, "portGroup": portGroupName})

			err := client.CreatePortGroup(context.TODO(), projectID, portGroupName, []ovn.OVNPortGroup{}, "")
			if errors.Is(err, ovn.ErrExists) {
				continue // Created concurrently by another instance start.
			}

			if err != nil {
				return fmt.Errorf("Failed creating port group %q for referenced security ACL %q setup: %w", portGroupName, aclName, err)
			}

			reverter.Add(func() {
				_ = client.DeletePortGroup(context.TODO(), portGroupName)
			})
		}
	}

	return nil
}

// AddToChangeSet adds all ports from the specified port groups to the given changeSet.
func (p *DirectionalPortGroups) AddToChangeSet(portUUID ovn.OVNSwitchPortUUID, changeSet map[ovn.OVNPortGroup][]ovn.OVNSwitchPortUUID) {
	for _, portGroup := range p.PortGroups() {
		OVNPortGroupInstanceNICSchedule(portUUID, changeSet, portGroup)
	}
}

// Remove deletes the specified port groups from the given map of port groups.
func (p *DirectionalPortGroups) Remove(removeACLPortGroups map[ovn.OVNPortGroup]struct{}) {
	for _, portGroup := range p.PortGroups() {
		delete(removeACLPortGroups, portGroup)
	}
}

// Exist checks whether all port groups in the set exist.
// It returns two values:
//   - exists:  false if any port group does not exist.
//   - hasACLs: false if any existing port group has no ACLs.
func (p *DirectionalPortGroups) Exist(client *ovn.NB) (bool, bool, error) {
	hasACLs := true
	for _, portGroup := range p.PortGroups() {
		portGroupUUID, portGroupHasACLs, err := client.GetPortGroupInfo(context.TODO(), portGroup)
		if err != nil {
			return false, false, fmt.Errorf("Failed getting port group %q UUID setup: %w", portGroup, err)
		}

		if portGroupUUID == "" {
			return false, false, nil
		}

		if !portGroupHasACLs {
			hasACLs = false
		}
	}

	return true, hasACLs, nil
}

// OVNACLPortGroupNamePrefix returns the port groups name prefix for a Network ACL ID.
func OVNACLPortGroupNamePrefix(networkACLID int64) string {
	// OVN doesn't match port groups that have a "-" in them. So use an "_" for the separator.
	// This is because OVN port group names must match: [a-zA-Z_.][a-zA-Z_.0-9]*.
	return fmt.Sprintf("%s%d", ovnACLPortGroupPrefix, networkACLID)
}

// OVNACLPortGroupMatchesID indicates whether the port group belongs to the Network ACL ID.
func OVNACLPortGroupMatchesID(portGroup ovn.OVNPortGroup, networkACLID int64) bool {
	prefix := OVNACLPortGroupNamePrefix(networkACLID)

	// Match the ID as a whole (bare prefix or prefix and separator), so that ACL 1 doesn't match ACL 10.
	return string(portGroup) == prefix || strings.HasPrefix(string(portGroup), prefix+"_")
}

// OVNACLDirectionalPortGroups returns the port group names of all kinds for a Network ACL ID.
func OVNACLDirectionalPortGroups(networkACLID int64) *DirectionalPortGroups {
	prefix := OVNACLPortGroupNamePrefix(networkACLID)

	return &DirectionalPortGroups{
		Prefix:          prefix,
		All:             ovn.OVNPortGroup(fmt.Sprintf("%s_all", prefix)),
		Ingress:         ovn.OVNPortGroup(fmt.Sprintf("%s_ingress", prefix)),
		IngressReversed: ovn.OVNPortGroup(fmt.Sprintf("%s_ingress_reversed", prefix)),
		Egress:          ovn.OVNPortGroup(fmt.Sprintf("%s_egress", prefix)),
		EgressReversed:  ovn.OVNPortGroup(fmt.Sprintf("%s_egress_reversed", prefix)),
	}
}

// OVNACLNetworkPortGroupName returns the port group name for a Network ACL ID and Network ID.
func OVNACLNetworkPortGroupName(networkACLID int64, networkID int64) ovn.OVNPortGroup {
	// OVN doesn't match port groups that have a "-" in them. So use an "_" for the separator.
	// This is because OVN port group names must match: [a-zA-Z_.][a-zA-Z_.0-9]*.
	return ovn.OVNPortGroup(fmt.Sprintf("%s%d_net%d", ovnACLPortGroupPrefix, networkACLID, networkID))
}

// OVNIntSwitchPortGroupName returns the port group name for a Network ID.
func OVNIntSwitchPortGroupName(networkID int64) ovn.OVNPortGroup {
	return ovn.OVNPortGroup(fmt.Sprintf("incus_net%d", networkID))
}

// OVNIntSwitchPortGroupAddressSetPrefix returns the internal switch routes address set prefix for a Network ID.
func OVNIntSwitchPortGroupAddressSetPrefix(networkID int64) ovn.OVNAddressSet {
	return ovn.OVNAddressSet(fmt.Sprintf("%s_routes", OVNIntSwitchPortGroupName(networkID)))
}

// OVNNetworkPrefix returns the prefix used for OVN entities related to a Network ID.
func OVNNetworkPrefix(networkID int64) string {
	return fmt.Sprintf("incus-net%d", networkID)
}

// OVNIntSwitchName returns the internal logical switch name for a Network ID.
func OVNIntSwitchName(networkID int64) ovn.OVNSwitch {
	return ovn.OVNSwitch(fmt.Sprintf("%s-ls-int", OVNNetworkPrefix(networkID)))
}

// OVNIntSwitchRouterPortName returns OVN logical internal switch router port name.
func OVNIntSwitchRouterPortName(networkID int64) ovn.OVNSwitchPort {
	return ovn.OVNSwitchPort(fmt.Sprintf("%s-lsp-router", OVNIntSwitchName(networkID)))
}

// PortGroupActionPriority returns the priority for the specific action.
func PortGroupActionPriority(action string, reversed bool) int {
	if reversed {
		switch action {
		case "allow":
			return ovnACLPriorityReversedPortGroupAllow
		case "reject":
			return ovnACLPriorityReversedPortGroupReject
		case "drop":
			return ovnACLPriorityReversedPortGroupDrop
		}
	} else {
		switch action {
		case "allow":
			return ovnACLPriorityPortGroupAllow
		case "reject":
			return ovnACLPriorityPortGroupReject
		case "drop":
			return ovnACLPriorityPortGroupDrop
		}
	}

	return 0
}

// ovnEnsureACLsMu serializes the local ACL port group setup.
var ovnEnsureACLsMu sync.Mutex

// OVNEnsureACLs ensures that the requested aclNames exist as OVN port groups (creates & applies ACL rules if not),
// If reapplyRules is true then the current ACL rules in the database are applied to the existing port groups
// rather than just new ones. Any ACLs referenced in the requested ACLs rules are also created as empty OVN port
// groups if needed. If a requested ACL exists, but has no ACL rules applied, then the current rules are loaded out
// of the database and applied. For each network provided in aclNets, the network specific port group for each ACL
// is checked for existence (it is created & applies network specific ACL rules if not).
// Returns a revert fail function that can be used to undo this function if a subsequent step fails.
func OVNEnsureACLs(s *state.State, l logger.Logger, client *ovn.NB, aclProjectName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, aclNames []string, reapplyRules bool) (revert.Hook, error) {
	return ovnEnsureACLs(s, l, client, aclProjectName, aclNameIDs, aclNets, aclNames, reapplyRules, nil, false)
}

// OVNEnsureACLsTransitional re-applies the ACLs with their egress rules in both directions.
// This is only for upgrading NICs that still have a to-lport egress default rule, see OVNUpgradeInstanceNICDefaultRules.
func OVNEnsureACLsTransitional(s *state.State, l logger.Logger, client *ovn.NB, aclProjectName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, aclNames []string) (revert.Hook, error) {
	return ovnEnsureACLs(s, l, client, aclProjectName, aclNameIDs, aclNets, aclNames, true, nil, true)
}

// OVNRouterMemberChange is a child network joining or leaving a logical router ahead of the database.
type OVNRouterMemberChange struct {
	RouterNetworkID int64
	NetworkID       int64
	Leaving         bool
}

// ovnEnsureACLs is OVNEnsureACLs with an optional pending change to the networks behind a peer.
// If legacyEgress is true, the pre-split to-lport egress rules are kept next to the from-lport ones.
func ovnEnsureACLs(s *state.State, l logger.Logger, client *ovn.NB, aclProjectName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, aclNames []string, reapplyRules bool, memberChange *OVNRouterMemberChange, legacyEgress bool) (revert.Hook, error) {
	// Concurrent instance starts would otherwise race on creating the same port groups.
	ovnEnsureACLsMu.Lock()
	defer ovnEnsureACLsMu.Unlock()

	reverter := revert.New()
	defer reverter.Fail()

	var err error
	var projectID int64
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectID, err = cluster.GetProjectID(ctx, tx.Tx(), aclProjectName)
		if err != nil {
			return fmt.Errorf("Failed getting project ID for project %q: %w", aclProjectName, err)
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	// Map each peer to the target network and the child networks sharing its logical router.
	peerTargetNetIDs := make(map[cluster.NetworkPeerConnection][]int64)
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get created networks for the project.
		networks, err := tx.GetCreatedNetworksByProject(ctx, aclProjectName)
		if err != nil {
			return fmt.Errorf("Failed getting created networks for project %q: %w", aclProjectName, err)
		}

		for netID, network := range networks {
			// Filter for OVN networks in Go.
			if network.Type != "ovn" {
				continue
			}

			// Get peers for the current OVN network.
			peerFilter := cluster.NetworkPeerFilter{NetworkID: &netID}
			dbPeers, err := cluster.GetNetworkPeers(ctx, tx.Tx(), peerFilter)
			if err != nil {
				return fmt.Errorf("Failed loading network peers for network ID %d: %w", netID, err)
			}

			for _, dbPeer := range dbPeers {
				// Only include peers with a valid target network ID.
				if !dbPeer.TargetNetworkID.Valid {
					continue
				}

				peerKey := cluster.NetworkPeerConnection{
					NetworkName: network.Name,
					PeerName:    dbPeer.Name,
				}

				targetNetID := dbPeer.TargetNetworkID.Int64
				peerTargetNetIDs[peerKey] = []int64{targetNetID}

				targetNetName, targetProjectName, err := tx.GetNetworkNameAndProjectWithID(ctx, int(targetNetID))
				if err != nil {
					return fmt.Errorf("Failed getting target network of peer %q: %w", dbPeer.Name, err)
				}

				projectChildren, err := project.NetworkChildren(ctx, tx, targetProjectName, targetNetName)
				if err != nil {
					return fmt.Errorf("Failed getting the child networks of %q: %w", targetNetName, err)
				}

				for _, childNetworks := range projectChildren {
					for childNetID := range childNetworks {
						if memberChange != nil && memberChange.NetworkID == childNetID {
							continue
						}

						peerTargetNetIDs[peerKey] = append(peerTargetNetIDs[peerKey], childNetID)
					}
				}

				// A joining child isn't marked as created yet and a leaving one still is.
				if memberChange != nil && !memberChange.Leaving && memberChange.RouterNetworkID == targetNetID {
					peerTargetNetIDs[peerKey] = append(peerTargetNetIDs[peerKey], memberChange.NetworkID)
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("Failed getting peer connection mappings: %w", err)
	}

	// First check all ACL Names map to IDs in supplied aclNameIDs.
	for _, aclName := range aclNames {
		_, found := aclNameIDs[aclName]
		if !found {
			return nil, fmt.Errorf("Cannot find security ACL ID for %q", aclName)
		}
	}

	// Next check which OVN port groups need creating and which exist already.
	type aclStatus struct {
		name       string
		aclInfo    *api.NetworkACL
		addACLNets map[string]NetworkACLUsage
	}

	existingACLPortGroups := []aclStatus{}
	createACLPortGroups := []aclStatus{}

	for _, aclName := range aclNames {
		dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[aclName])

		// Check if port group exists and has ACLs.
		dPortGroupExists, portGroupHasACLs, err := dPortGroups.Exist(client)
		if err != nil {
			return nil, fmt.Errorf("Failed getting port group UUID for security ACL %q setup: %w", aclName, err)
		}

		if !dPortGroupExists {
			var aclInfo *api.NetworkACL

			err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				// Load the config we'll need to create the port group with ACL rules.
				_, aclInfo, err = cluster.GetNetworkACLAPI(ctx, tx.Tx(), aclProjectName, aclName)

				return err
			})
			if err != nil {
				return nil, fmt.Errorf("Failed loading Network ACL %q: %w", aclName, err)
			}

			createACLPortGroups = append(createACLPortGroups, aclStatus{name: aclName, aclInfo: aclInfo})
		} else {
			var aclInfo *api.NetworkACL
			addACLNets := make(map[string]NetworkACLUsage)

			// Check each per-ACL-per-network port group exists.
			for _, aclNet := range aclNets {
				netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclName], aclNet.ID)
				netPortGroupUUID, _, err := client.GetPortGroupInfo(context.TODO(), netPortGroupName)
				if err != nil {
					return nil, fmt.Errorf("Failed getting port group UUID for security ACL %q setup: %w", aclName, err)
				}

				if netPortGroupUUID == "" {
					addACLNets[aclNet.Name] = aclNet
				}
			}

			// If we are being asked to forcefully reapply the rules, or if the port group exists but
			// doesn't have any rules, then we load the current rule set from the database to apply.
			// Note: An empty ACL list on a port group means it has only been partially setup, as
			// even Network ACLs with no rules should have at least 1 OVN ACL applied because of
			// the default rule we add. We also need to reapply the rules if we are adding any
			// new per-ACL-per-network port groups.
			if reapplyRules || !portGroupHasACLs || len(addACLNets) > 0 {
				err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
					_, aclInfo, err = cluster.GetNetworkACLAPI(ctx, tx.Tx(), aclProjectName, aclName)

					return err
				})
				if err != nil {
					return nil, fmt.Errorf("Failed loading Network ACL %q: %w", aclName, err)
				}
			}

			// Storing non-nil aclInfo in the aclStatus struct will trigger rule applying.
			existingACLPortGroups = append(existingACLPortGroups, aclStatus{name: aclName, aclInfo: aclInfo, addACLNets: addACLNets})
		}
	}

	// Build a list of referenced ACLs in the rules of ACLs we need to create.
	// We will create port groups (without ACL rules) for any missing referenced ACL OVN port groups so that
	// when we add the rules for the new ACL port groups this doesn't trigger an OVN log error about missing
	// port groups.
	referencedACLs := make(map[string]struct{})
	for _, aclStatus := range createACLPortGroups {
		ovnAddReferencedACLs(aclStatus.aclInfo, referencedACLs)
	}

	// Also add referenced ACLs in existing ACL rulesets that are about to have their rules applied.
	for _, aclStatus := range existingACLPortGroups {
		if aclStatus.aclInfo == nil {
			continue
		}

		ovnAddReferencedACLs(aclStatus.aclInfo, referencedACLs)
	}

	// Remove any references for our creation ACLs as we don't want to try and create them twice.
	for _, aclStatus := range createACLPortGroups {
		delete(referencedACLs, aclStatus.name)
	}

	// Create any missing port groups for the referenced ACLs before creating the requested ACL port groups.
	// This way the referenced port groups will exist for any rules that referenced them in the creation ACLs.
	// Note: We only create the empty port group, we do not add the ACL rules, so it is expected that any
	// future direct assignment of these referenced ACLs will trigger the ACL rules being added if needed.
	for aclName := range referencedACLs {
		dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[aclName])
		err = dPortGroups.CreatePortGroups(l, client, reverter, projectID, aclName)
		if err != nil {
			return nil, err
		}
	}

	// Create the needed port groups and then apply ACL rules to new port groups.
	for _, aclStatus := range createACLPortGroups {
		dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[aclStatus.name])
		err = dPortGroups.CreatePortGroups(l, client, reverter, projectID, aclStatus.name)
		if err != nil {
			return nil, err
		}

		// Create any per-ACL-per-network port groups needed.
		for _, aclNet := range aclNets {
			netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclStatus.name], aclNet.ID)
			l.Debug("Creating ACL OVN network port group", logger.Ctx{"networkACL": aclStatus.name, "portGroup": netPortGroupName})

			// Create OVN network specific port group and link it to switch by adding the router port.
			err = client.CreatePortGroup(context.TODO(), projectID, netPortGroupName, dPortGroups.PortGroups(), OVNIntSwitchName(aclNet.ID), OVNIntSwitchRouterPortName(aclNet.ID))
			if errors.Is(err, ovn.ErrExists) {
				continue // Created concurrently by another instance start.
			}

			if err != nil {
				return nil, fmt.Errorf("Failed creating port group %q for security ACL %q and network %q setup: %w", netPortGroupName, aclStatus.name, aclNet.Name, err)
			}

			reverter.Add(func() { _ = client.DeletePortGroup(context.TODO(), netPortGroupName) })
		}

		// Now apply our ACL rules to port group (and any per-ACL-per-network port groups needed).
		aclStatus.aclInfo.Project = aclProjectName
		err = ovnApplyToPortGroup(s, l, client, aclStatus.aclInfo, aclStatus.name, aclNameIDs, aclNets, peerTargetNetIDs, legacyEgress)
		if err != nil {
			return nil, fmt.Errorf("Failed applying ACL rules to directional port groups %s for security ACL %q setup: %w", dPortGroups.Prefix, aclStatus.name, err)
		}
	}

	// Create any missing per-ACL-per-network port groups for existing ACL port groups, and apply the ACL rules
	// to them and the main ACL port group (if needed).
	for _, aclStatus := range existingACLPortGroups {
		dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[aclStatus.name])

		// Create any missing per-ACL-per-network port groups.
		for _, aclNet := range aclStatus.addACLNets {
			netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclStatus.name], aclNet.ID)
			l.Debug("Creating ACL OVN network port group", logger.Ctx{"networkACL": aclStatus.name, "portGroup": netPortGroupName})

			// Create OVN network specific port group and link it to switch by adding the router port.
			err := client.CreatePortGroup(context.TODO(), projectID, netPortGroupName, dPortGroups.PortGroups(), OVNIntSwitchName(aclNet.ID), OVNIntSwitchRouterPortName(aclNet.ID))
			if errors.Is(err, ovn.ErrExists) {
				continue // Created concurrently by another instance start.
			}

			if err != nil {
				return nil, fmt.Errorf("Failed creating port group %q for security ACL %q and network %q setup: %w", netPortGroupName, aclStatus.name, aclNet.Name, err)
			}

			reverter.Add(func() { _ = client.DeletePortGroup(context.TODO(), netPortGroupName) })
		}

		// If aclInfo has been loaded, then we should use it to apply ACL rules to the existing port group
		// (and any per-ACL-per-network port groups needed).
		if aclStatus.aclInfo != nil {
			l.Debug("Applying ACL rules to OVN port group", logger.Ctx{"networkACL": aclStatus.name, "directionalPortGroup": dPortGroups.Prefix})
			aclStatus.aclInfo.Project = aclProjectName
			err := ovnApplyToPortGroup(s, l, client, aclStatus.aclInfo, aclStatus.name, aclNameIDs, aclNets, peerTargetNetIDs, legacyEgress)
			if err != nil {
				return nil, fmt.Errorf("Failed applying ACL rules to directional port groups %s for security ACL %q setup: %w", dPortGroups.Prefix, aclStatus.name, err)
			}
		}
	}

	cleanup := reverter.Clone().Fail
	reverter.Success()

	return cleanup, nil
}

// OVNReapplyPeerACLs re-applies the ACLs of a project that have a rule referring to a peer of networkName.
// Such rules are expanded to the networks behind the peer's logical router, so this is needed when those change.
func OVNReapplyPeerACLs(s *state.State, l logger.Logger, client *ovn.NB, aclProjectName string, networkName string, memberChange *OVNRouterMemberChange) error {
	var acls []cluster.NetworkACL

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		acls, err = cluster.GetNetworkACLs(ctx, tx.Tx(), cluster.NetworkACLFilter{Project: &aclProjectName})

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed getting network ACLs for project %q: %w", aclProjectName, err)
	}

	aclNameIDs := make(map[string]int64, len(acls))
	for _, acl := range acls {
		aclNameIDs[acl.Name] = int64(acl.ID)
	}

	peerPrefix := fmt.Sprintf("@%s/", networkName)
	usesPeer := func(rules []api.NetworkACLRule) bool {
		for _, rule := range rules {
			subjects := slices.Concat(util.SplitNTrimSpace(rule.Source, ",", -1, true), util.SplitNTrimSpace(rule.Destination, ",", -1, true))
			if slices.ContainsFunc(subjects, func(subject string) bool { return strings.HasPrefix(subject, peerPrefix) }) {
				return true
			}
		}

		return false
	}

	for _, acl := range acls {
		if !usesPeer(acl.Ingress) && !usesPeer(acl.Egress) {
			continue
		}

		// ACLs without rules in OVN get expanded when they are first applied.
		portGroupsExist, portGroupsHaveACLs, err := OVNACLDirectionalPortGroups(int64(acl.ID)).Exist(client)
		if err != nil {
			return err
		}

		if !portGroupsExist || !portGroupsHaveACLs {
			continue
		}

		// Network specific rules are applied to each OVN network using the ACL.
		aclNets := map[string]NetworkACLUsage{}
		err = NetworkUsage(s, aclProjectName, []string{acl.Name}, aclNets)
		if err != nil {
			return fmt.Errorf("Failed getting ACL network usage: %w", err)
		}

		for aclNetName, aclNet := range aclNets {
			if aclNet.Type != "ovn" {
				delete(aclNets, aclNetName)
			}
		}

		_, err = ovnEnsureACLs(s, l, client, aclProjectName, aclNameIDs, aclNets, []string{acl.Name}, true, memberChange, false)
		if err != nil {
			return fmt.Errorf("Failed ensuring ACL %q is configured in OVN: %w", acl.Name, err)
		}
	}

	return nil
}

// OVNValidateACLPeers returns an error if any of the ACLs has a rule for a peer of a network other than the one specified.
func OVNValidateACLPeers(s *state.State, projectName string, networkName string, aclNames ...string) error {
	return s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		for _, aclName := range aclNames {
			_, aclInfo, err := cluster.GetNetworkACLAPI(ctx, tx.Tx(), projectName, aclName)
			if err != nil {
				return fmt.Errorf("Failed loading ACL %q: %w", aclName, err)
			}

			if ovnRulesNeedOtherNetworkPeer(networkName, append(aclInfo.Ingress, aclInfo.Egress...)...) {
				return fmt.Errorf("ACL %q requiring a peer of another network cannot be applied to network %q", aclName, networkName)
			}
		}

		return nil
	})
}

// ovnRulesNeedOtherNetworkPeer returns whether any enabled rule has a peer of another network as a subject.
func ovnRulesNeedOtherNetworkPeer(networkName string, rules ...api.NetworkACLRule) bool {
	for _, rule := range rules {
		if rule.State == "disabled" {
			continue
		}

		subjects := util.SplitNTrimSpace(rule.Source, ",", -1, true)
		subjects = append(subjects, util.SplitNTrimSpace(rule.Destination, ",", -1, true)...)

		for _, subject := range subjects {
			// Only peer subjects (@<network>/<peer>) are tied to a network.
			after, ok := strings.CutPrefix(subject, "@")
			if !ok {
				continue
			}

			peerNetworkName, _, ok := strings.Cut(after, "/")
			if ok && peerNetworkName != networkName {
				return true
			}
		}
	}

	return false
}

// ovnAddReferencedACLs adds to the referencedACLNames any ACLs referenced by the rules in the supplied ACL.
func ovnAddReferencedACLs(info *api.NetworkACL, referencedACLNames map[string]struct{}) {
	addACLNamesFrom := func(ruleSubjects []string) {
		for _, subject := range ruleSubjects {
			_, found := referencedACLNames[subject]
			if found {
				continue // Skip subjects already seen.
			}

			if slices.Contains(append(ruleSubjectInternalAliases, ruleSubjectExternalAliases...), subject) {
				continue // Skip special reserved subjects that are not ACL names.
			}

			if validate.IsNetworkAddress(subject) == nil || validate.IsNetworkAddressCIDR(subject) == nil || validate.IsNetworkRange(subject) == nil {
				continue // Skip if the subject is an IP address, IP CIDR or IP range.
			}

			if strings.HasPrefix(subject, "$") {
				continue // Skip address set references.
			}

			// Anything else must be a referenced ACL name.
			// Record newly seen referenced ACL into authoritative list.
			referencedACLNames[subject] = struct{}{}
		}
	}

	for _, rule := range info.Ingress {
		addACLNamesFrom(util.SplitNTrimSpace(rule.Source, ",", -1, true))
	}

	for _, rule := range info.Egress {
		addACLNamesFrom(util.SplitNTrimSpace(rule.Destination, ",", -1, true))
	}
}

// replaceAddressSetNames performs replacements of address set names with OVN identifiers.
func replaceAddressSetNames(subject string, addressSetIDs map[string]int) string {
	subjects := util.SplitNTrimSpace(subject, ",", -1, true)
	for i, subj := range subjects {
		after, ok := strings.CutPrefix(subj, "$")
		if ok {
			setID, found := addressSetIDs[after]
			if found {
				subjects[i] = fmt.Sprintf("$incus_set%d", setID)
			}
		}
	}

	return strings.Join(subjects, ",")
}

// ovnApplyToPortGroup applies the rules in the specified ACL to the specified port group.
// If legacyEgress is true, the pre-split to-lport egress rules are kept next to the from-lport ones.
func ovnApplyToPortGroup(s *state.State, l logger.Logger, client *ovn.NB, aclInfo *api.NetworkACL, aclName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, peerTargetNetIDs map[cluster.NetworkPeerConnection][]int64, legacyEgress bool) error {
	directionalPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[aclName])
	// Create slice for port group rules that has the capacity for ingress and egress rules, plus default rule.
	ingressPGRules := make([]ovn.OVNACLRule, 0)
	egressPGRules := make([]ovn.OVNACLRule, 0)
	revIngressPGRules := make([]ovn.OVNACLRule, 0)
	revEgressPGRules := make([]ovn.OVNACLRule, 0)
	allPGRules := make([]ovn.OVNACLRule, 0)
	networkRules := make([]ovn.OVNACLRule, 0)
	networkPeersNeeded := make([]cluster.NetworkPeerConnection, 0)
	// First gather used address sets
	addressSetNamesSet := make(map[string]struct{})

	extractAddressSets := func(rules []api.NetworkACLRule) {
		for _, rule := range rules {
			for _, subj := range util.SplitNTrimSpace(rule.Source, ",", -1, true) {
				if strings.HasPrefix(subj, "$") {
					addressSetNamesSet[subj] = struct{}{}
				}
			}
			for _, subj := range util.SplitNTrimSpace(rule.Destination, ",", -1, true) {
				if strings.HasPrefix(subj, "$") {
					addressSetNamesSet[subj] = struct{}{}
				}
			}
		}
	}

	extractAddressSets(aclInfo.Ingress)
	extractAddressSets(aclInfo.Egress)

	addressSetNames := make([]string, 0, len(addressSetNamesSet))
	for setName := range addressSetNamesSet {
		addressSetNames = append(addressSetNames, setName)
	}

	// Map address set names to ID
	addressSetIDs := make(map[string]int, len(addressSetNames))
	if len(addressSetNames) > 0 {
		for _, setName := range addressSetNames {
			err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				set, err := cluster.GetNetworkAddressSet(ctx, tx.Tx(), aclInfo.Project, strings.TrimPrefix(setName, "$"))
				if err != nil {
					return err
				}

				addressSetIDs[set.Name] = set.ID
				return nil
			})
			if err != nil {
				return fmt.Errorf("Failed fetching address set %s IDs in project %s err: %w", strings.TrimPrefix(setName, "$"), aclInfo.Project, err)
			}
		}
	}
	// convertACLRules converts the ACL rules to OVN ACL rules.
	convertACLRules := func(portGroupName ovn.OVNPortGroup, direction string, reversed bool, legacy bool, rules ...api.NetworkACLRule) error {
		for ruleIndex, rule := range rules {
			if rule.State == "disabled" {
				continue
			}

			// Replace address set subjects
			rule.Source = replaceAddressSetNames(rule.Source, addressSetIDs)
			rule.Destination = replaceAddressSetNames(rule.Destination, addressSetIDs)

			ovnACLRule, isAllRule, networkSpecific, networkPeers, err := ovnRuleCriteriaToOVNACLRule(s, direction, &rule, portGroupName, aclNameIDs, peerTargetNetIDs, reversed, legacy)
			if err != nil {
				return err
			}

			// Don't log twice when the legacy egress rules are kept.
			if rule.State == "logged" && !legacy {
				ovnACLRule.Log = true
				ovnACLRule.LogName = fmt.Sprintf("%s-%s-%d", portGroupName, direction, ruleIndex)
			}

			if networkSpecific {
				networkRules = append(networkRules, ovnACLRule)
			} else if isAllRule {
				allPGRules = append(allPGRules, ovnACLRule)
			} else if direction == "ingress" && !reversed {
				ingressPGRules = append(ingressPGRules, ovnACLRule)
			} else if direction == "ingress" && reversed {
				revIngressPGRules = append(revIngressPGRules, ovnACLRule)
			} else if direction == "egress" && !reversed {
				egressPGRules = append(egressPGRules, ovnACLRule)
			} else {
				revEgressPGRules = append(revEgressPGRules, ovnACLRule)
			}

			networkPeersNeeded = append(networkPeersNeeded, networkPeers...)
		}

		return nil
	}

	err := convertACLRules(directionalPortGroups.Ingress, "ingress", false, false, aclInfo.Ingress...)
	if err != nil {
		return fmt.Errorf("Failed converting ACL %q ingress rules for port group %q: %w", aclInfo.Name, directionalPortGroups.Ingress, err)
	}

	err = convertACLRules(directionalPortGroups.Egress, "egress", false, false, aclInfo.Egress...)
	if err != nil {
		return fmt.Errorf("Failed converting ACL %q egress rules for port group %q: %w", aclInfo.Name, directionalPortGroups.Egress, err)
	}

	err = convertACLRules(directionalPortGroups.IngressReversed, "ingress", true, false, aclInfo.Ingress...)
	if err != nil {
		return fmt.Errorf("Failed converting ACL %q reverted ingress rules for port group %q: %w", aclInfo.Name, directionalPortGroups.IngressReversed, err)
	}

	err = convertACLRules(directionalPortGroups.EgressReversed, "egress", true, false, aclInfo.Egress...)
	if err != nil {
		return fmt.Errorf("Failed converting ACL %q reverted egress rules for port group %q: %w", aclInfo.Name, directionalPortGroups.EgressReversed, err)
	}

	// Keep the legacy egress rules for NICs that still have a to-lport egress default rule.
	if legacyEgress {
		err = convertACLRules(directionalPortGroups.Egress, "egress", false, true, aclInfo.Egress...)
		if err != nil {
			return fmt.Errorf("Failed converting ACL %q legacy egress rules for port group %q: %w", aclInfo.Name, directionalPortGroups.Egress, err)
		}

		err = convertACLRules(directionalPortGroups.EgressReversed, "egress", true, true, aclInfo.Egress...)
		if err != nil {
			return fmt.Errorf("Failed converting ACL %q legacy reverted egress rules for port group %q: %w", aclInfo.Name, directionalPortGroups.EgressReversed, err)
		}
	}

	egressPGRules = addPortGroupFromLportAllow(directionalPortGroups.Egress, egressPGRules)
	revEgressPGRules = addPortGroupFromLportAllow(directionalPortGroups.EgressReversed, revEgressPGRules)

	allPGRules = addPortGroupDefaultAction(directionalPortGroups.All, allPGRules, legacyEgress)
	ingressPGRules = addPortGroupDefaultAction(directionalPortGroups.Ingress, ingressPGRules, legacyEgress)
	egressPGRules = addPortGroupDefaultAction(directionalPortGroups.Egress, egressPGRules, legacyEgress)
	revIngressPGRules = addPortGroupDefaultAction(directionalPortGroups.IngressReversed, revIngressPGRules, legacyEgress)
	revEgressPGRules = addPortGroupDefaultAction(directionalPortGroups.EgressReversed, revEgressPGRules, legacyEgress)

	// Check ACL is only being applied to networks that have the required peers.
	for _, aclNet := range aclNets {
		for _, peer := range networkPeersNeeded {
			if peer.NetworkName != aclNet.Name {
				return fmt.Errorf(`ACL requiring peer "%s/%s" cannot be applied to network %q`, peer.NetworkName, peer.PeerName, aclNet.Name)
			}
		}
	}

	// Clear all existing ACL rules from port group then add the new rules to the port group.
	err = client.UpdatePortGroupACLRules(context.TODO(), directionalPortGroups.All, nil, allPGRules...)
	if err != nil {
		return fmt.Errorf("Failed applying ACL %q rules to port group %q: %w", aclInfo.Name, directionalPortGroups.All, err)
	}

	err = client.UpdatePortGroupACLRules(context.TODO(), directionalPortGroups.Ingress, nil, ingressPGRules...)
	if err != nil {
		return fmt.Errorf("Failed applying ACL %q rules to port group %q: %w", aclInfo.Name, directionalPortGroups.Ingress, err)
	}

	err = client.UpdatePortGroupACLRules(context.TODO(), directionalPortGroups.Egress, nil, egressPGRules...)
	if err != nil {
		return fmt.Errorf("Failed applying ACL %q rules to port group %q: %w", aclInfo.Name, directionalPortGroups.Egress, err)
	}

	err = client.UpdatePortGroupACLRules(context.TODO(), directionalPortGroups.IngressReversed, nil, revIngressPGRules...)
	if err != nil {
		return fmt.Errorf("Failed applying ACL %q rules to port group %q: %w", aclInfo.Name, directionalPortGroups.IngressReversed, err)
	}

	err = client.UpdatePortGroupACLRules(context.TODO(), directionalPortGroups.EgressReversed, nil, revEgressPGRules...)
	if err != nil {
		return fmt.Errorf("Failed applying ACL %q rules to port group %q: %w", aclInfo.Name, directionalPortGroups.EgressReversed, err)
	}

	// Now apply the network specific rules to all networks requested (even if networkRules is empty).
	for _, aclNet := range aclNets {
		netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclInfo.Name], aclNet.ID)
		l.Debug("Applying network specific ACL rules to network OVN port group", logger.Ctx{"networkACL": aclInfo.Name, "network": aclNet.Name, "portGroup": netPortGroupName})

		// Setup per-network dynamic replacements for @internal/@external subject selectors.
		matchReplace := map[string]string{
			fmt.Sprintf("$%s", ruleSubjectInternal): fmt.Sprintf("$%s", OVNIntSwitchPortGroupAddressSetPrefix(aclNet.ID)),
			fmt.Sprintf("$%s", ruleSubjectExternal): fmt.Sprintf("$%s", OVNIntSwitchPortGroupAddressSetPrefix(aclNet.ID)),
		}

		err = client.UpdatePortGroupACLRules(context.TODO(), netPortGroupName, matchReplace, networkRules...)
		if err != nil {
			return fmt.Errorf("Failed applying ACL %q rules to port group %q for network %q: %w", aclInfo.Name, netPortGroupName, aclNet.Name, err)
		}
	}

	return nil
}

// ovnRuleCriteriaToOVNACLRule converts an ACL rule into an OVNACLRule for an OVN port group or network.
// Returns a bool indicating if any of the rule subjects are network specific.
// Egress rules are from-lport rules matching on the sending port and ingress rules to-lport ones on the receiving port.
// If legacy is true, egress rules are converted to the pre-split to-lport rules matching on source addresses.
func ovnRuleCriteriaToOVNACLRule(s *state.State, direction string, rule *api.NetworkACLRule, portGroupName ovn.OVNPortGroup, aclNameIDs map[string]int64, peerTargetNetIDs map[cluster.NetworkPeerConnection][]int64, reversed bool, legacy bool) (ovn.OVNACLRule, bool, bool, []cluster.NetworkPeerConnection, error) {
	networkSpecific := false
	isAllRule := false
	networkPeersNeeded := make([]cluster.NetworkPeerConnection, 0)
	portGroupRule := ovn.OVNACLRule{
		Direction: "to-lport", // Use this by default so that outport is available to Match.
	}

	// Populate Action and Priority based on rule's Action.
	switch rule.Action {
	case "allow":
		portGroupRule.Action = "allow-related"
		portGroupRule.Priority = PortGroupActionPriority("allow", reversed)
	case "allow-stateless":
		portGroupRule.Action = "allow-stateless"
		portGroupRule.Priority = PortGroupActionPriority("allow", reversed)
	case "reject":
		portGroupRule.Action = "reject"
		portGroupRule.Priority = PortGroupActionPriority("reject", reversed)
	case "drop":
		portGroupRule.Action = "drop"
		portGroupRule.Priority = PortGroupActionPriority("drop", reversed)
	}

	var matchParts []string

	// Add directional port filter so we only apply this rule to the ports in the port group.
	switch direction {
	case "ingress":
		matchParts = []string{fmt.Sprintf("outport == @%s", portGroupName)}
	case "egress":
		if legacy {
			matchParts = []string{ovnPortGroupSourceMatch(portGroupName)}
		} else {
			// Port groups expand to locally bound ports, which is where from-lport rules are evaluated.
			portGroupRule.Direction = "from-lport"
			matchParts = []string{fmt.Sprintf("inport == @%s", portGroupName)}
		}

	default:
		matchParts = []string{fmt.Sprintf("(%s || outport == @%s)", ovnPortGroupSourceMatch(portGroupName), portGroupName)}
	}

	// Add subject filters.
	if rule.Source != "" {
		match, allRule, netSpecificMatch, networkPeers, err := ovnRuleSubjectToOVNACLMatch(s, "src", aclNameIDs, peerTargetNetIDs, util.SplitNTrimSpace(rule.Source, ",", -1, false)...)
		if err != nil {
			return ovn.OVNACLRule{}, false, false, nil, err
		}

		if netSpecificMatch {
			networkSpecific = true
		}

		if allRule {
			isAllRule = true
		}

		matchParts = append(matchParts, match)
		networkPeersNeeded = append(networkPeersNeeded, networkPeers...)
	}

	if rule.Destination != "" {
		match, allRule, netSpecificMatch, networkPeers, err := ovnRuleSubjectToOVNACLMatch(s, "dst", aclNameIDs, peerTargetNetIDs, util.SplitNTrimSpace(rule.Destination, ",", -1, false)...)
		if err != nil {
			return ovn.OVNACLRule{}, false, false, nil, err
		}

		if netSpecificMatch {
			networkSpecific = true
		}

		if allRule {
			isAllRule = true
		}

		matchParts = append(matchParts, match)
		networkPeersNeeded = append(networkPeersNeeded, networkPeers...)
	}

	// Add protocol filters.
	if slices.Contains([]string{"tcp", "udp"}, rule.Protocol) {
		matchParts = append(matchParts, rule.Protocol)

		if rule.SourcePort != "" {
			matchParts = append(matchParts, ovnRulePortToOVNACLMatch(rule.Protocol, "src", util.SplitNTrimSpace(rule.SourcePort, ",", -1, false)...))
		}

		if rule.DestinationPort != "" {
			matchParts = append(matchParts, ovnRulePortToOVNACLMatch(rule.Protocol, "dst", util.SplitNTrimSpace(rule.DestinationPort, ",", -1, false)...))
		}
	} else if slices.Contains([]string{"icmp4", "icmp6"}, rule.Protocol) {
		matchParts = append(matchParts, rule.Protocol)

		if rule.ICMPType != "" {
			matchParts = append(matchParts, fmt.Sprintf("%s.type == %s", rule.Protocol, rule.ICMPType))
		}

		if rule.ICMPCode != "" {
			matchParts = append(matchParts, fmt.Sprintf("%s.code == %s", rule.Protocol, rule.ICMPCode))
		}
	}

	// Populate the Match field with the generated match parts.
	portGroupRule.Match = fmt.Sprintf("(%s)", strings.Join(matchParts, ") && ("))

	return portGroupRule, isAllRule, networkSpecific, networkPeersNeeded, nil
}

// ovnRulePortToOVNACLMatch converts protocol (tcp/udp), direction (src/dst) and port criteria list into an OVN
// match statement.
func ovnRulePortToOVNACLMatch(protocol string, direction string, portCriteria ...string) string {
	fieldParts := make([]string, 0, len(portCriteria))

	for _, portCriterion := range portCriteria {
		criterionParts := strings.SplitN(portCriterion, "-", 2)
		if len(criterionParts) > 1 {
			fieldParts = append(fieldParts, fmt.Sprintf("(%s.%s >= %s && %s.%s <= %s)", protocol, direction, criterionParts[0], protocol, direction, criterionParts[1]))
		} else {
			fieldParts = append(fieldParts, fmt.Sprintf("%s.%s == %s", protocol, direction, criterionParts[0]))
		}
	}

	return strings.Join(fieldParts, " || ")
}

// ovnRuleSubjectToOVNACLMatch converts direction (src/dst) and subject criteria list into an OVN match statement.
// Returns a bool indicating if any of the subjects are network specific.
func ovnRuleSubjectToOVNACLMatch(s *state.State, direction string, aclNameIDs map[string]int64, peerTargetNetIDs map[cluster.NetworkPeerConnection][]int64, subjectCriteria ...string) (string, bool, bool, []cluster.NetworkPeerConnection, error) {
	fieldParts := make([]string, 0, len(subjectCriteria))
	networkSpecific := false
	allRule := false
	networkPeersNeeded := make([]cluster.NetworkPeerConnection, 0)

	// For each criterion check if value looks like an IP range or IP CIDR, and if not use it as an ACL name.
	for _, subjectCriterion := range subjectCriteria {
		if validate.IsNetworkRange(subjectCriterion) == nil {
			criterionParts := strings.SplitN(subjectCriterion, "-", 2)
			if len(criterionParts) <= 1 {
				return "", false, false, nil, fmt.Errorf("Invalid IP range %q", subjectCriterion)
			}

			// Use the parsed addresses as OVN refuses IPv4-mapped ones in an ip4 match.
			start := net.ParseIP(criterionParts[0])
			end := net.ParseIP(criterionParts[1])
			if start != nil && end != nil {
				protocol := "ip4"
				if start.To4() == nil {
					protocol = "ip6"
				}

				fieldParts = append(fieldParts, fmt.Sprintf("(%s.%s >= %s && %s.%s <= %s)", protocol, direction, start.String(), protocol, direction, end.String()))
			}
		} else {
			// Try parsing subject as single IP or CIDR.
			// Use the parsed value as OVN refuses CIDRs with host bits set and IPv4-mapped addresses.
			var subject string

			ip := net.ParseIP(subjectCriterion)
			if ip != nil {
				subject = ip.String()
			} else {
				_, ipNet, err := net.ParseCIDR(subjectCriterion)
				if err == nil {
					ip = ipNet.IP
					subject = ipNet.String()
				}
			}

			if ip != nil {
				protocol := "ip4"
				if ip.To4() == nil {
					protocol = "ip6"
				}

				fieldParts = append(fieldParts, fmt.Sprintf("%s.%s == %s", protocol, direction, subject))
			} else {
				// If not valid IP subnet, check if subject is ACL name or address set or network peer name.
				if slices.Contains(ruleSubjectInternalAliases, subjectCriterion) {
					// Use pseudo address set name for special reserved selector types.
					// These will be expanded later for each network specific rule.
					fieldParts = append(fieldParts, fmt.Sprintf("(ip4.%s == $%s_ip4 || ip6.%s == $%s_ip6)", direction, ruleSubjectInternal, direction, ruleSubjectInternal))
					networkSpecific = true
				} else if slices.Contains(ruleSubjectExternalAliases, subjectCriterion) {
					// Use pseudo address set name for special reserved selector types.
					// These will be expanded later for each network specific rule.
					fieldParts = append(fieldParts, fmt.Sprintf("((ip4 && ip4.%s != $%s_ip4) || (ip6 && ip6.%s != $%s_ip6))", direction, ruleSubjectExternal, direction, ruleSubjectExternal))
					networkSpecific = true
				} else if strings.HasPrefix(subjectCriterion, "$") {
					// Check if subject is an address set if so we use it as it is.
					fieldParts = append(fieldParts, fmt.Sprintf("ip6.%s == %s_ip6 || ip4.%s == %s_ip4", direction, subjectCriterion, direction, subjectCriterion))
				} else {
					after, ok := strings.CutPrefix(subjectCriterion, "@")
					if ok {
						// Subject is a network peer name. Convert to address set criteria.
						peerParts := strings.SplitN(after, "/", 2)
						if len(peerParts) != 2 {
							return "", false, false, nil, fmt.Errorf("Cannot parse subject as peer %q", subjectCriterion)
						}

						peer := cluster.NetworkPeerConnection{
							NetworkName: peerParts[0],
							PeerName:    peerParts[1],
						}

						networkIDs, found := peerTargetNetIDs[peer]
						if !found {
							return "", false, false, nil, fmt.Errorf("Cannot find network ID for peer %q", subjectCriterion)
						}

						// Match the target network and any child network sharing its logical router.
						for _, networkID := range networkIDs {
							addrSetPrefix := OVNIntSwitchPortGroupAddressSetPrefix(networkID)

							fieldParts = append(fieldParts, fmt.Sprintf("ip6.%s == $%s_ip6 || ip4.%s == $%s_ip4", direction, addrSetPrefix, direction, addrSetPrefix))
						}

						networkPeersNeeded = append(networkPeersNeeded, peer)
					} else {
						// Treat bare name as an ACL name.
						aclID, found := aclNameIDs[subjectCriterion]
						if !found {
							return "", false, false, nil, fmt.Errorf("Cannot find security ACL ID for %q", subjectCriterion)
						}

						portGroupName := OVNACLDirectionalPortGroups(aclID).All
						fieldParts = append(fieldParts, fmt.Sprintf("(ip4.%s == $%s_ip4 || ip6.%s == $%s_ip6)", direction, portGroupName, direction, portGroupName))
						allRule = true
					}
				}
			}
		}
	}

	return strings.Join(fieldParts, " || "), allRule, networkSpecific, networkPeersNeeded, nil
}

// OVNApplyUplinkBaselineRules keeps chassis other than the active gateway from answering neighbor requests coming from the uplink.
func OVNApplyUplinkBaselineRules(client *ovn.NB, switchName ovn.OVNSwitch, providerPortName ovn.OVNSwitchPort, routerPortName ovn.OVNRouterPort) error {
	err := client.UpdateLogicalSwitchACLRules(context.TODO(), switchName, ovn.OVNACLRule{
		Direction: "from-lport",
		Action:    "drop",
		Priority:  ovnACLPrioritySwitchAllow,
		Match:     fmt.Sprintf(`inport == "%s" && (arp.op == 1 || nd_ns) && !is_chassis_resident("cr-%s")`, providerPortName, routerPortName),
	})
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to logical switch %q: %w", switchName, err)
	}

	return nil
}

// ovnBaselineRouterSolicitationMatch returns the match for IPv6 router solicitations to the router.
func ovnBaselineRouterSolicitationMatch(routerPortName ovn.OVNSwitchPort) string {
	return fmt.Sprintf(`outport == "%s" && ip6.dst == ff02::2 && nd_rs`, routerPortName)
}

// ovnBaselineDHCPMatch returns the match for broadcast and multicast DHCP requests to the router.
func ovnBaselineDHCPMatch(routerPortName ovn.OVNSwitchPort) string {
	return fmt.Sprintf(`outport == "%s" && ((ip4.dst == 255.255.255.255 && udp.dst == 67) || (ip6.dst == ff02::1:2 && udp.dst == 547))`, routerPortName)
}

// ovnBaselineRouterDHCPRule returns the rule allowing unicast DHCP to an internal router IP.
func ovnBaselineRouterDHCPRule(routerPortName ovn.OVNSwitchPort, routerIP net.IP) ovn.OVNACLRule {
	ipVersion := 4
	dhcpPort := 67
	if routerIP.To4() == nil {
		ipVersion = 6
		dhcpPort = 547
	}

	return ovn.OVNACLRule{
		Direction: "to-lport",
		Action:    "allow",
		Priority:  ovnACLPrioritySwitchAllow,
		Match:     fmt.Sprintf(`outport == "%s" && ip%d.dst == %s && udp.dst == %d`, routerPortName, ipVersion, routerIP, dhcpPort),
	}
}

// ovnBaselineEgressRules returns the from-lport counterparts of the baseline rules for traffic sent by the NICs.
func ovnBaselineEgressRules(routerPortName ovn.OVNSwitchPort, rules []ovn.OVNACLRule) []ovn.OVNACLRule {
	egressRules := make([]ovn.OVNACLRule, 0, len(rules))

	for _, rule := range rules {
		// Skip the rules for traffic coming from the router.
		if rule.Direction != "to-lport" || strings.HasPrefix(rule.Match, "inport == ") {
			continue
		}

		// The outport isn't known yet when the from-lport rules are evaluated.
		rule.Direction = "from-lport"
		rule.Match = strings.TrimPrefix(rule.Match, fmt.Sprintf(`outport == "%s" && `, routerPortName))
		egressRules = append(egressRules, rule)
	}

	return egressRules
}

// OVNUpgradeNetworkBaselineRules narrows the DHCP and router solicitation baseline rules of an existing switch.
// It also adds the from-lport baseline rules if missing.
func OVNUpgradeNetworkBaselineRules(client *ovn.NB, switchName ovn.OVNSwitch, routerPortName ovn.OVNSwitchPort, intRouterIPs []net.IP) error {
	rules, err := client.GetLogicalSwitchACLRules(context.TODO(), switchName)
	if err != nil {
		return err
	}

	// The from-lport rules are derived from the to-lport ones.
	existingRules := len(rules)
	rules = slices.DeleteFunc(rules, func(rule ovn.OVNACLRule) bool { return rule.Direction != "to-lport" })

	oldRouterSolicitationMatch := fmt.Sprintf(`outport == "%s" && nd_rs`, routerPortName)
	oldDHCPMatch := fmt.Sprintf(`outport == "%s" && ((ip4 && udp.dst == 67) || (ip6 && udp.dst == 547))`, routerPortName)

	changed := false
	for i, rule := range rules {
		switch rule.Match {
		case oldRouterSolicitationMatch:
			rules[i].Match = ovnBaselineRouterSolicitationMatch(routerPortName)
			changed = true
		case oldDHCPMatch:
			rules[i].Match = ovnBaselineDHCPMatch(routerPortName)
			changed = true

			for _, intRouterIP := range intRouterIPs {
				rules = append(rules, ovnBaselineRouterDHCPRule(routerPortName, intRouterIP))
			}
		}
	}

	rules = append(rules, ovnBaselineEgressRules(routerPortName, rules)...)

	if !changed && len(rules) == existingRules {
		return nil
	}

	err = client.UpdateLogicalSwitchACLRules(context.TODO(), switchName, rules...)
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to logical switch %q: %w", switchName, err)
	}

	return nil
}

// OVNApplyNetworkBaselineRules applies preset baseline logical switch rules to a allow access to network services.
func OVNApplyNetworkBaselineRules(client *ovn.NB, switchName ovn.OVNSwitch, routerPortName ovn.OVNSwitchPort, intRouterIPs []*net.IPNet, dnsIPs []net.IP) error {
	rules := []ovn.OVNACLRule{
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "(arp || nd)", // Neighbor discovery.  // codespell:ignore nd
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     fmt.Sprintf(`inport == "%s" && nd_ra`, routerPortName), // IPv6 router adverts from router.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     ovnBaselineRouterSolicitationMatch(routerPortName), // IPv6 router solicitation to router.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "icmp6 && icmp6.type == 143 && ip.ttl == 1 && ip6.dst == ff02::16", // IPv6 ICMP Multicast Listener Discovery reports.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "igmp && ip.ttl == 1 && ip4.mcast", // IPv4 IGMP.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     ovnBaselineDHCPMatch(routerPortName), // DHCP broadcast/multicast to router.
		},
		// These 3 rules allow packets sent by the ACL when matching a reject rule. It is very important
		// that they are allowed when no stateful rules are in use, otherwise a bug in OVN causes it to
		// enter an infinite loop rejecting its own generated reject packets, causing more to be generated,
		// and OVN will use 100% CPU.
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "icmp6 && icmp6.type == {1,2,3,4} && ip.ttl == 255", // IPv6 ICMP error messages for ACL reject.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "icmp4 && icmp4.type == {3,11,12} && ip.ttl == 255", // IPv4 ICMP error messages for ACL reject.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     fmt.Sprintf("tcp && tcp.flags == %#.03x", ovn.TCPRST|ovn.TCPACK), // TCP RST|ACK messages for ACL reject.
		},
	}

	// Add rules to allow ping to/from and unicast DHCP to internal router IPs.
	for _, intRouterIP := range intRouterIPs {
		ipVersion := 4
		icmpPingType := 8
		icmpPingReplyType := 0
		if intRouterIP.IP.To4() == nil {
			ipVersion = 6
			icmpPingType = 128
			icmpPingReplyType = 129
		}

		rules = append(
			rules,
			ovn.OVNACLRule{
				Direction: "to-lport",
				Action:    "allow",
				Priority:  ovnACLPrioritySwitchAllow,
				Match:     fmt.Sprintf(`outport == "%s" && icmp%d.type == %d && ip%d.dst == %s`, routerPortName, ipVersion, icmpPingType, ipVersion, intRouterIP.IP),
			},
			ovn.OVNACLRule{
				Direction: "to-lport",
				Action:    "allow",
				Priority:  ovnACLPrioritySwitchAllow,
				Match:     fmt.Sprintf(`inport == "%s" && icmp%d.type == %d && ip%d.src == %s`, routerPortName, ipVersion, icmpPingReplyType, ipVersion, intRouterIP.IP),
			},
			ovnBaselineRouterDHCPRule(routerPortName, intRouterIP.IP),
		)
	}

	// Add rules to allow DNS to DNS IPs.
	for _, dnsIP := range dnsIPs {
		ipVersion := 4
		if dnsIP.To4() == nil {
			ipVersion = 6
		}

		rules = append(
			rules,
			ovn.OVNACLRule{
				Direction: "to-lport",
				Action:    "allow",
				Priority:  ovnACLPrioritySwitchAllow,
				Match:     fmt.Sprintf(`outport == "%s" && ip%d.dst == %s && (udp.dst == 53 || tcp.dst == 53)`, routerPortName, ipVersion, dnsIP),
			},
		)
	}

	// Traffic sent by the NICs also has to get past their egress rules.
	rules = append(rules, ovnBaselineEgressRules(routerPortName, rules)...)

	err := client.UpdateLogicalSwitchACLRules(context.TODO(), switchName, rules...)
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to logical switch %q: %w", switchName, err)
	}

	return nil
}

// OVNPortGroupDeleteIfUnused deletes unused port groups. Accepts optional ignoreUsageType and ignoreUsageNicName
// arguments, allowing the used by logic to ignore an instance/profile NIC or network (useful if config not
// applied to database yet). Also accepts optional list of ACLs to explicitly consider in use by OVN.
// The combination of ignoring the specified usage type and explicit keep ACLs allows the caller to ensure that
// the desired ACLs are considered unused by the usage type even if the referring config has not yet been removed
// from the database.
func OVNPortGroupDeleteIfUnused(s *state.State, l logger.Logger, client *ovn.NB, aclProjectName string, ignoreUsageType any, ignoreUsageNicName string, keepACLs ...string) error {
	var aclNameIDs map[string]int64
	var aclNames []string
	var projectID int64

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all the ACLs.
		acls, err := cluster.GetNetworkACLs(ctx, tx.Tx(), cluster.NetworkACLFilter{Project: &aclProjectName})
		if err != nil {
			return err
		}

		// Convert acls to aclNames slice for use with UsedBy.
		aclNames = make([]string, 0, len(acls))
		aclNameIDs = make(map[string]int64)
		for _, acl := range acls {
			aclNames = append(aclNames, acl.Name)
			aclNameIDs[acl.Name] = int64(acl.ID)
		}

		// Get project ID.
		projectID, err = cluster.GetProjectID(ctx, tx.Tx(), aclProjectName)
		if err != nil {
			return fmt.Errorf("Failed getting project ID for project %q: %w", aclProjectName, err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Get list of OVN port groups associated to this project.
	portGroups, err := client.GetPortGroupsByProject(context.TODO(), projectID)
	if err != nil {
		return fmt.Errorf("Failed getting port groups for project %q: %w", aclProjectName, err)
	}

	// hasKeeperPrefix indicates if the port group provided belongs to one of the keepACLs.
	// This will include ACL network port groups too.
	hasKeeperPrefix := func(portGroup ovn.OVNPortGroup) bool {
		for _, keepACLName := range keepACLs {
			if OVNACLPortGroupMatchesID(portGroup, aclNameIDs[keepACLName]) {
				return true
			}
		}

		return false
	}

	// Filter project port group list by ACL related ones, and store them in a map keyed by port group name.
	// This contains the initial candidates for removal. But any found to be in use will be removed from list.
	removeACLPortGroups := make(map[ovn.OVNPortGroup]struct{})
	for _, portGroup := range portGroups {
		// If port group is related to an ACL and is not related to one of keepACLs, then add it as a
		// candidate for removal.
		if strings.HasPrefix(string(portGroup), ovnACLPortGroupPrefix) && !hasKeeperPrefix(portGroup) {
			removeACLPortGroups[portGroup] = struct{}{}
		}
	}

	// Add keepACLs to ovnUsedACLs to indicate they are explicitly in use by OVN. This is important because it
	// also ensures that indirectly referred ACLs in the rulesets of these ACLs will also be kept even if not
	// found to be in use in the database yet.
	ovnUsedACLs := make(map[string]struct{}, len(keepACLs))
	for _, keepACLName := range keepACLs {
		ovnUsedACLs[keepACLName] = struct{}{}
	}

	// Map to record ACLs being referenced by other ACLs. Need to check later if they are in use with OVN ACLs.
	aclUsedACLS := make(map[string][]string)

	// Find all ACLs that are either directly referred to by OVN entities (networks, instance/profile NICs)
	// or indirectly by being referred to by a ruleset of another ACL that is itself in use by OVN entities.
	// For the indirectly referred to ACLs, store a list of the ACLs that are referring to it.
	err = UsedBy(s, aclProjectName, func(ctx context.Context, tx *db.ClusterTx, matchedACLNames []string, usageType any, nicName string, nicConfig map[string]string) error {
		switch u := usageType.(type) {
		case db.InstanceArgs:
			ignoreInst, isIgnoreInst := ignoreUsageType.(instance.Instance)

			if isIgnoreInst && ignoreUsageNicName == "" {
				return errors.New("ignoreUsageNicName should be specified when providing an instance in ignoreUsageType")
			}

			// If an ignore instance was provided, then skip the device that the ACLs were just removed
			// from. In case DB record is not updated until the update process has completed otherwise
			// we would still consider it using the ACL.
			if isIgnoreInst && ignoreInst.Name() == u.Name && ignoreInst.Project().Name == u.Project && ignoreUsageNicName == nicName {
				return nil
			}

			// NICs that aren't linked to a managed network can't be using an OVN network.
			if nicConfig["network"] == "" {
				return nil
			}

			netID, network, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, nicConfig["network"])
			if err != nil {
				return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
			}

			if network.Type == "ovn" {
				for _, matchedACLName := range matchedACLNames {
					ovnUsedACLs[matchedACLName] = struct{}{} // Record as in use by OVN entity.

					// Delete entries (if exist) for ACL and per-ACL-per-network port groups.
					dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[matchedACLName])
					dPortGroups.Remove(removeACLPortGroups)
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[matchedACLName], netID))
				}
			}

		case *api.Network:
			ignoreNet, isIgnoreNet := ignoreUsageType.(*api.Network)

			if isIgnoreNet && ignoreUsageNicName != "" {
				return errors.New("ignoreUsageNicName should be empty when providing a network in ignoreUsageType")
			}

			// If an ignore network was provided, then skip the network that the ACLs were just removed
			// from. In case DB record is not updated until the update process has completed otherwise
			// we would still consider it using the ACL.
			if isIgnoreNet && ignoreNet.Name == u.Name {
				return nil
			}

			if u.Type == "ovn" {
				netID, _, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, u.Name)
				if err != nil {
					return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
				}

				for _, matchedACLName := range matchedACLNames {
					ovnUsedACLs[matchedACLName] = struct{}{} // Record as in use by OVN entity.

					// Delete entries (if exist) for ACL and per-ACL-per-network port groups.
					dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[matchedACLName])
					dPortGroups.Remove(removeACLPortGroups)
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[matchedACLName], netID))
				}
			}

		case cluster.Profile:
			ignoreProfile, isIgnoreProfile := ignoreUsageType.(cluster.Profile)

			if isIgnoreProfile && ignoreUsageNicName == "" {
				return errors.New("ignoreUsageNicName should be specified when providing a profile in ignoreUsageType")
			}

			// If an ignore profile was provided, then skip the device that the ACLs were just removed
			// from. In case DB record is not updated until the update process has completed otherwise
			// we would still consider it using the ACL.
			if isIgnoreProfile && ignoreProfile.Name == u.Name && ignoreProfile.Project == u.Project && ignoreUsageNicName == nicName {
				return nil
			}

			// NICs that aren't linked to a managed network can't be using an OVN network.
			if nicConfig["network"] == "" {
				return nil
			}

			netID, network, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, nicConfig["network"])
			if err != nil {
				return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
			}

			if network.Type == "ovn" {
				for _, matchedACLName := range matchedACLNames {
					ovnUsedACLs[matchedACLName] = struct{}{} // Record as in use by OVN entity.

					// Delete entries (if exist) for ACL and per-ACL-per-network port groups.
					dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[matchedACLName])
					dPortGroups.Remove(removeACLPortGroups)
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[matchedACLName], netID))
				}
			}

		case *api.NetworkACL:
			// Record which ACLs this ACL's ruleset refers to.
			for _, matchedACLName := range matchedACLNames {
				if aclUsedACLS[matchedACLName] == nil {
					aclUsedACLS[matchedACLName] = make([]string, 0, 1)
				}

				if !slices.Contains(aclUsedACLS[matchedACLName], u.Name) {
					// Record as in use by another ACL entity.
					aclUsedACLS[matchedACLName] = append(aclUsedACLS[matchedACLName], u.Name)
				}
			}

		default:
			return fmt.Errorf("Unrecognised usage type %T", u)
		}

		return nil
	}, aclNames...)
	if err != nil && !errors.Is(err, db.ErrInstanceListStop) {
		return fmt.Errorf("Failed getting ACL usage: %w", err)
	}

	// usedByOvn checks if any of the aclNames are in use by an OVN entity (network or instance/profile NIC).
	usedByOvn := func(aclNames ...string) bool {
		for _, aclName := range aclNames {
			_, found := ovnUsedACLs[aclName]
			if found {
				return true
			}
		}

		return false
	}

	// Check each ACL referenced in the rulesets of other ACLs whether any of the ACLs they were referenced
	// from are in use by ACLs that are also being used by OVN. If not then we don't need to keep the
	// referenced port group in OVN.
	for aclName, refACLs := range aclUsedACLS {
		if usedByOvn(refACLs...) {
			// Delete entry (if exists) for ACL port group.
			dPortGroups := OVNACLDirectionalPortGroups(aclNameIDs[aclName])
			dPortGroups.Remove(removeACLPortGroups)
		}
	}

	// Now remove any remaining port groups left in removeACLPortGroups.
	removePortGroups := make([]ovn.OVNPortGroup, 0, len(removeACLPortGroups))
	for removeACLPortGroup := range removeACLPortGroups {
		removePortGroups = append(removePortGroups, removeACLPortGroup)
		l.Debug("Scheduled deletion of unused ACL OVN port group", logger.Ctx{"portGroup": removeACLPortGroup})
	}

	if len(removePortGroups) > 0 {
		err = client.DeletePortGroup(context.TODO(), removePortGroups...)
		if err != nil {
			return fmt.Errorf("Failed to delete unused OVN port groups: %w", err)
		}
	}

	return nil
}

// OVNPortGroupInstanceNICSchedule adds the specified NIC port to the specified port groups in the changeSet.
func OVNPortGroupInstanceNICSchedule(portUUID ovn.OVNSwitchPortUUID, changeSet map[ovn.OVNPortGroup][]ovn.OVNSwitchPortUUID, portGroups ...ovn.OVNPortGroup) {
	for _, portGroupName := range portGroups {
		_, found := changeSet[portGroupName]
		if !found {
			changeSet[portGroupName] = []ovn.OVNSwitchPortUUID{}
		}

		changeSet[portGroupName] = append(changeSet[portGroupName], portUUID)
	}
}

// ovnInstanceNICLogPrefix shortens a log prefix that would make the NIC default rule names too long for OVN.
func ovnInstanceNICLogPrefix(logPrefix string) string {
	maxLength := ovnACLNameMaxLength - len("-ingress")
	if len(logPrefix) <= maxLength {
		return logPrefix
	}

	// Keep the start of the prefix and replace the rest with a hash of the whole.
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(logPrefix)))[:8]

	return fmt.Sprintf("%s-%s", logPrefix[:maxLength-len(hash)-1], hash)
}

// OVNApplyInstanceNICDefaultRules applies instance NIC default rules to per-network port group.
func OVNApplyInstanceNICDefaultRules(client *ovn.NB, switchPortGroup ovn.OVNPortGroup, logPrefix string, nicPortName ovn.OVNSwitchPort, ingressAction string, ingressLogged bool, egressAction string, egressLogged bool) error {
	if !slices.Contains(ValidActions, ingressAction) {
		return fmt.Errorf("Invalid ingress action %q", ingressAction)
	}

	if !slices.Contains(ValidActions, egressAction) {
		return fmt.Errorf("Invalid egress action %q", egressAction)
	}

	// Track the connections allowed by default so that their replies get past the other direction's rules.
	if ingressAction == "allow" {
		ingressAction = "allow-related"
	}

	if egressAction == "allow" {
		egressAction = "allow-related"
	}

	// The prefix holds the device name, which can be too long for an OVN ACL name.
	logPrefix = ovnInstanceNICLogPrefix(logPrefix)

	rules := []ovn.OVNACLRule{
		{
			Direction: "from-lport",
			Action:    egressAction,
			Log:       egressLogged,
			LogName:   fmt.Sprintf("%s-egress", logPrefix), // Max 63 chars.
			Priority:  ovnACLPriorityNICDefaultActionEgress,
			Match:     fmt.Sprintf(`inport == "%s"`, nicPortName), // From NIC.
		},
		{
			Direction: "to-lport",
			Action:    ingressAction,
			Log:       ingressLogged,
			LogName:   fmt.Sprintf("%s-ingress", logPrefix), // Max 63 chars.
			Priority:  ovnACLPriorityNICDefaultActionIngress,
			Match:     fmt.Sprintf(`outport == "%s"`, nicPortName), // To NIC.
		},
	}

	err := client.UpdatePortGroupPortACLRules(context.TODO(), switchPortGroup, nicPortName, rules...)
	if err != nil {
		return fmt.Errorf("Failed applying instance NIC default ACL rules for port %q: %w", nicPortName, err)
	}

	return nil
}

// ovnUpgradeInstanceNICDefaultRule converts a pre-split instance NIC default rule, returns whether it changed.
func ovnUpgradeInstanceNICDefaultRule(rule *ovn.OVNACLRule) bool {
	if rule.Direction != "to-lport" {
		return false
	}

	// The egress default rule used to be a to-lport rule matching on inport.
	if strings.HasPrefix(rule.Match, `inport == "`) {
		rule.Direction = "from-lport"
		rule.Priority = ovnACLPriorityNICDefaultActionEgress

		return true
	}

	// The ingress default rule didn't explicitly track connections.
	if rule.Action == "allow" {
		rule.Action = "allow-related"

		return true
	}

	return false
}

// OVNInstanceNICDefaultRulesNeedUpgrade returns whether a network has to-lport instance NIC egress default rules.
func OVNInstanceNICDefaultRulesNeedUpgrade(client *ovn.NB, networkID int64) (bool, error) {
	needed := false

	_, err := client.UpdatePortGroupACLRulesFunc(context.TODO(), OVNIntSwitchPortGroupName(networkID), func(rule *ovn.OVNACLRule) bool {
		// Only the egress default rules need the ACLs to be re-applied around their move.
		checkRule := *rule
		if ovnUpgradeInstanceNICDefaultRule(&checkRule) && checkRule.Direction != rule.Direction {
			needed = true
		}

		return false
	})
	if err != nil {
		return false, err
	}

	return needed, nil
}

// OVNUpgradeInstanceNICDefaultRules moves the egress default rules of a network's instance NICs to from-lport.
// The egress rules of the ACLs must be present in both directions by then (see OVNEnsureACLsTransitional).
func OVNUpgradeInstanceNICDefaultRules(client *ovn.NB, networkID int64) error {
	_, err := client.UpdatePortGroupACLRulesFunc(context.TODO(), OVNIntSwitchPortGroupName(networkID), ovnUpgradeInstanceNICDefaultRule)
	if err != nil {
		return fmt.Errorf("Failed moving the instance NIC default egress ACL rules of network %d: %w", networkID, err)
	}

	return nil
}

func ovnGetLogEntries(aclId int64) ([]string, error) {
	logPath := "/var/log/ovn/ovn-controller.log"
	if !util.PathExists(logPath) {
		return nil, nil
	}

	// Open the log file.
	logFile, err := os.Open(logPath)
	if err != nil {
		return nil, fmt.Errorf("Couldn't open OVN log file: %w", err)
	}

	defer logger.WarnOnError(logFile.Close, "Failed to close log file")

	logEntries := []string{}

	scanner := bufio.NewScanner(logFile)
	for scanner.Scan() {
		logEntry := ovnParseLogEntry(scanner.Text(), fmt.Sprintf("incus_acl%d-", aclId))
		if logEntry == "" {
			continue
		}

		logEntries = append(logEntries, logEntry)
	}

	err = scanner.Err()
	if err != nil {
		return nil, fmt.Errorf("Failed to read OVN log file: %w", err)
	}

	return logEntries, nil
}

// ovnLogEntry is the type used for the JSON encoded entries on the log endpoint (when coming from OVN).
type ovnLogEntry struct {
	Time     string `json:"time"`
	Proto    string `json:"proto"`
	Src      string `json:"src"`
	Dst      string `json:"dst"`
	SrcPort  string `json:"src_port,omitempty"`
	DstPort  string `json:"dst_port,omitempty"`
	ICMPType string `json:"icmp_type,omitempty"`
	ICMPCode string `json:"icmp_code,omitempty"`
	Action   string `json:"action"`
}

// ovnParseLogEntry takes a log line and expected ACL prefix and returns a re-formated log entry if matching.
func ovnParseLogEntry(input string, prefix string) string {
	fields := strings.Split(input, "|")

	// Skip unknown formatting.
	if len(fields) != 5 {
		return ""
	}

	// We only care about ACLs.
	if !strings.HasPrefix(fields[2], "acl_log") {
		return ""
	}

	// Parse the ACL log entry.
	aclEntry := map[string]string{}
	for _, entry := range util.SplitNTrimSpace(fields[4], ",", -1, true) {
		pair := strings.Split(entry, "=")
		if len(pair) != 2 {
			continue
		}

		aclEntry[strings.Trim(pair[0], "\"")] = strings.Trim(pair[1], "\"")
	}

	// Filter for our ACL.
	if !strings.HasPrefix(aclEntry["name"], prefix) {
		return ""
	}

	// Parse the timestamp.
	logTime, err := time.Parse(time.RFC3339, fields[0])
	if err != nil {
		return ""
	}

	// Get the protocol.
	directionFields := strings.Split(aclEntry["direction"], " ")
	if len(directionFields) != 2 {
		return ""
	}

	protocol := directionFields[1]

	// Get the source and destination addresses.
	srcAddr, ok := aclEntry["nw_src"]
	if !ok {
		srcAddr, ok = aclEntry["ipv6_src"]
		if !ok {
			return ""
		}
	}

	dstAddr, ok := aclEntry["nw_dst"]
	if !ok {
		dstAddr, ok = aclEntry["ipv6_dst"]
		if !ok {
			return ""
		}
	}

	// Prepare the core log entry.
	newEntry := ovnLogEntry{
		Time:     logTime.UTC().Format(time.RFC3339),
		Proto:    protocol,
		Src:      srcAddr,
		Dst:      dstAddr,
		ICMPType: aclEntry["icmp_type"],
		ICMPCode: aclEntry["icmp_code"],
		Action:   aclEntry["verdict"],
	}

	// Add the source and destination ports.
	srcPort, ok := aclEntry["tp_src"]
	if ok {
		newEntry.SrcPort = srcPort
	}

	dstPort, ok := aclEntry["tp_dst"]
	if ok {
		newEntry.DstPort = dstPort
	}

	out, err := json.Marshal(&newEntry)
	if err != nil {
		return ""
	}

	return string(out)
}

// addPortGroupFromLportAllow keeps the from-lport egress rules away from the requests that OVN answers itself.
func addPortGroupFromLportAllow(portGroupName ovn.OVNPortGroup, portGroupRules []ovn.OVNACLRule) []ovn.OVNACLRule {
	// OVN answers those after the from-lport rules, which would otherwise apply to them.
	return append(
		portGroupRules,
		ovn.OVNACLRule{
			Direction: "from-lport",
			Action:    "allow",
			Priority:  ovnACLPriorityPortGroupFromLportAllow,
			Match:     fmt.Sprintf("inport == @%s && (arp || nd || nd_rs)", portGroupName), // Neighbor discovery and IPv6 router solicitation.  // codespell:ignore nd
		},
		ovn.OVNACLRule{
			Direction: "from-lport",
			Action:    "allow",
			Priority:  ovnACLPriorityPortGroupFromLportAllow,
			Match:     fmt.Sprintf("inport == @%s && ((ip4.dst == 255.255.255.255 && udp.src == 68 && udp.dst == 67) || (ip6.dst == ff02::1:2 && udp.src == 546 && udp.dst == 547))", portGroupName), // DHCP requests.
		},
	)
}

// addPortGroupDefaultAction adds the failsafe default rules (one per direction) to the port group rules.
// If legacyEgress is true, the from-lport one is left out as the NICs may not have a from-lport default rule yet.
func addPortGroupDefaultAction(portGroupName ovn.OVNPortGroup, portGroupRules []ovn.OVNACLRule, legacyEgress bool) []ovn.OVNACLRule {
	// This is a failsafe to drop unmatched traffic if the per-NIC default rule has unexpectedly not kicked in.
	portGroupRules = append(portGroupRules, ovn.OVNACLRule{
		Direction: "to-lport",
		Action:    "drop",
		Priority:  ovnACLPriorityPortGroupDefaultAction, // Lowest priority to catch only unmatched traffic.
		Match:     fmt.Sprintf("outport == @%s", portGroupName),
		LogName:   string(portGroupName),
	})

	if legacyEgress {
		return portGroupRules
	}

	return append(portGroupRules, ovn.OVNACLRule{
		Direction: "from-lport",
		Action:    "drop",
		Priority:  ovnACLPriorityPortGroupDefaultAction, // Lowest priority to catch only unmatched traffic.
		Match:     fmt.Sprintf("inport == @%s", portGroupName),
		LogName:   string(portGroupName),
	})
}

// ovnPortGroupSourceMatch returns the pre-split egress match for traffic sourced from the port group's addresses.
func ovnPortGroupSourceMatch(portGroupName ovn.OVNPortGroup) string {
	return fmt.Sprintf("(ip4.src == $%s_ip4 || ip6.src == $%s_ip6)", portGroupName, portGroupName)
}
