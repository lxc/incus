package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cowsql/go-cowsql/cluster/membership"
	"golang.org/x/sync/errgroup"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/internal/filter"
	"github.com/lxc/incus/v7/internal/server/auth"
	"github.com/lxc/incus/v7/internal/server/cluster"
	clusterRequest "github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/warningtype"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/lifecycle"
	"github.com/lxc/incus/v7/internal/server/locking"
	"github.com/lxc/incus/v7/internal/server/network"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/internal/server/response"
	"github.com/lxc/incus/v7/internal/server/state"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	"github.com/lxc/incus/v7/internal/server/warnings"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/resources"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

// Lock to prevent concurrent networks creation.
var networkCreateLock sync.Mutex

var networksCmd = APIEndpoint{
	Path: "networks",

	Get:  APIEndpointAction{Handler: networksGet, AccessHandler: allowAuthenticated},
	Post: APIEndpointAction{Handler: networksPost, AccessHandler: allowPermission(auth.ObjectTypeProject, auth.EntitlementCanCreateNetworks)},
}

var networkCmd = APIEndpoint{
	Path: "networks/{networkName}",

	Delete: APIEndpointAction{Handler: networkDelete, AccessHandler: allowPermission(auth.ObjectTypeNetwork, auth.EntitlementCanEdit, "networkName")},
	Get:    APIEndpointAction{Handler: networkGet, AccessHandler: allowAuthenticated},
	Patch:  APIEndpointAction{Handler: networkPatch, AccessHandler: allowPermission(auth.ObjectTypeNetwork, auth.EntitlementCanEdit, "networkName")},
	Post:   APIEndpointAction{Handler: networkPost, AccessHandler: allowPermission(auth.ObjectTypeNetwork, auth.EntitlementCanEdit, "networkName")},
	Put:    APIEndpointAction{Handler: networkPut, AccessHandler: allowPermission(auth.ObjectTypeNetwork, auth.EntitlementCanEdit, "networkName")},
}

var networkLeasesCmd = APIEndpoint{
	Path: "networks/{networkName}/leases",

	Get: APIEndpointAction{Handler: networkLeasesGet, AccessHandler: allowPermission(auth.ObjectTypeNetwork, auth.EntitlementCanView, "networkName")},
}

var networkStateCmd = APIEndpoint{
	Path: "networks/{networkName}/state",

	Get: APIEndpointAction{Handler: networkStateGet, AccessHandler: allowAuthenticated},
}

// API endpoints

// swagger:operation GET /1.0/networks networks networks_get
//
//  Get the networks
//
//  Returns a list of networks (URLs).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      x-example: default
//    - in: query
//      name: all-projects
//      description: Retrieve networks from all projects
//      type: boolean
//      x-example: true
//    - in: query
//      name: filter
//      description: Collection filter
//      type: string
//      x-example: default
//  responses:
//    "200":
//      description: API endpoints
//      schema:
//        type: object
//        description: Sync response
//        properties:
//          type:
//            type: string
//            description: Response type
//            example: sync
//          status:
//            type: string
//            description: Status description
//            example: Success
//          status_code:
//            type: integer
//            description: Status code
//            example: 200
//          metadata:
//            type: array
//            description: List of endpoints
//            items:
//              type: string
//            example:
//              - /1.0/networks/mybr0
//              - /1.0/networks/mybr1
//    "400":
//      $ref: "#/responses/BadRequest"
//    "403":
//      $ref: "#/responses/Forbidden"
//    "404":
//      $ref: "#/responses/NotFound"
//    "409":
//      $ref: "#/responses/Conflict"
//    "500":
//      $ref: "#/responses/InternalServerError"

// swagger:operation GET /1.0/networks?recursion=1 networks networks_get_recursion1
//
//  Get the networks
//
//  Returns a list of networks (structs).
//
//  ---
//  produces:
//    - application/json
//  parameters:
//    - in: query
//      name: project
//      description: Project name
//      type: string
//      x-example: default
//    - in: query
//      name: all-projects
//      description: Retrieve networks from all projects
//      type: boolean
//      x-example: true
//    - in: query
//      name: filter
//      description: Collection filter
//      type: string
//      x-example: default
//  responses:
//    "200":
//      description: API endpoints
//      schema:
//        type: object
//        description: Sync response
//        properties:
//          type:
//            type: string
//            description: Response type
//            example: sync
//          status:
//            type: string
//            description: Status description
//            example: Success
//          status_code:
//            type: integer
//            description: Status code
//            example: 200
//          metadata:
//            type: array
//            description: List of networks
//            items:
//              $ref: "#/definitions/Network"
//    "400":
//      $ref: "#/responses/BadRequest"
//    "403":
//      $ref: "#/responses/Forbidden"
//    "404":
//      $ref: "#/responses/NotFound"
//    "409":
//      $ref: "#/responses/Conflict"
//    "500":
//      $ref: "#/responses/InternalServerError"

func networksGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// If a target was specified, forward the request to the relevant node.
	resp := forwardedResponseIfTargetIsRemote(s, r)
	if resp != nil {
		return resp
	}

	// Track down the project holding networks based on current project configuration.
	projectName, reqProject, err := project.NetworkProject(s.DB.Cluster, request.ProjectParam(r))
	if err != nil {
		return response.SmartError(err)
	}

	recursion := localUtil.IsRecursionRequest(r)

	// Parse filter value.
	filterStr := r.FormValue("filter")
	clauses, err := filter.Parse(filterStr, filter.QueryOperatorSet())
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid filter: %w", err))
	}

	mustLoadObjects := recursion || (clauses != nil && len(clauses.Clauses) > 0)

	allProjects := util.IsTrue(r.FormValue("all-projects"))
	unmanagedNetworkNames := []string{}

	reqProjects, err := networkRequestProjects(s, r, reqProject, allProjects)
	if err != nil {
		return response.SmartError(err)
	}

	var networkNames map[string][]string

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		if allProjects {
			// Get list of managed networks from all projects.
			networkNames, err = tx.GetNetworksAllProjects(ctx)
			if err != nil {
				return err
			}
		} else {
			// Get list of managed networks (that may or may not have network interfaces on the host).
			networks, err := tx.GetNetworks(ctx, projectName)
			if err != nil {
				return err
			}

			networkNames = map[string][]string{}
			networkNames[projectName] = networks

			// Include networks shared from the default project.
			if projectName != api.ProjectDefaultName {
				defaultNetworks, err := tx.GetNetworks(ctx, api.ProjectDefaultName)
				if err != nil {
					return err
				}

				sharedNetworks := []string{}
				for _, networkName := range defaultNetworks {
					if project.NetworkSharedFromDefault(reqProject, networkName) {
						sharedNetworks = append(sharedNetworks, networkName)
					}
				}

				if len(sharedNetworks) > 0 {
					networkNames[api.ProjectDefaultName] = sharedNetworks
				}
			}
		}

		return nil
	})
	if err != nil {
		return response.SmartError(err)
	}

	// Get list of actual network interfaces on the host as well if the effective project is Default.
	if projectName == api.ProjectDefaultName {
		if s.OS.IncusOS != nil {
			ns, err := s.OS.IncusOS.GetSystemNetwork()
			if err != nil {
				return response.InternalError(err)
			}

			// Get the interfaces.
			for _, iface := range ns.State.GetInterfaceNamesByRole("instances") {
				// Append to the list of networks if a managed network of same name doesn't exist.
				if !slices.Contains(networkNames[projectName], iface) {
					networkNames[projectName] = append(networkNames[projectName], iface)
					unmanagedNetworkNames = append(unmanagedNetworkNames, iface)
				}
			}
		} else {
			ifaces, err := net.Interfaces()
			if err != nil {
				return response.InternalError(err)
			}

			for _, iface := range ifaces {
				// Ignore veth pairs (for performance reasons).
				if strings.HasPrefix(iface.Name, "veth") {
					continue
				}

				// Append to the list of networks if a managed network of same name doesn't exist.
				if !slices.Contains(networkNames[projectName], iface.Name) {
					networkNames[projectName] = append(networkNames[projectName], iface.Name)
					unmanagedNetworkNames = append(unmanagedNetworkNames, iface.Name)
				}
			}
		}
	}

	// Load shared data once rather than per network.
	var loadedNetworks map[network.ProjectNetwork]network.Network
	var usedByData *network.UsedByData
	if mustLoadObjects {
		usedByData, err = network.LoadUsedByData(r.Context(), s)
		if err != nil {
			return response.SmartError(err)
		}

		if allProjects {
			loadedNetworks, err = network.LoadAllCreated(r.Context(), s)
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	linkResults := make([]string, 0)
	fullResults := make([]api.Network, 0)
	for projectName, networks := range networkNames {
		for _, networkName := range networks {
			if mustLoadObjects {
				// A nil entry makes doNetworkGet load the network itself.
				preloaded := loadedNetworks[network.ProjectNetwork{ProjectName: projectName, NetworkName: networkName}]

				netInfo, err := doNetworkGet(s, r, s.ServerClustered, projectName, reqProjects, networkName, preloaded, usedByData)
				if err != nil {
					continue
				}

				if clauses != nil && len(clauses.Clauses) > 0 {
					match, err := filter.Match(netInfo, *clauses)
					if err != nil {
						return response.SmartError(err)
					}

					if !match {
						continue
					}
				}

				fullResults = append(fullResults, netInfo)
			} else {
				ok, err := canAccessNetwork(s, r, projectName, reqProjects, networkName, !slices.Contains(unmanagedNetworkNames, networkName))
				if err != nil {
					return response.SmartError(err)
				}

				if !ok {
					continue
				}
			}

			linkResults = append(linkResults, fmt.Sprintf("/%s/networks/%s", version.APIVersion, networkName))
		}
	}

	if !recursion {
		return response.SyncResponse(true, linkResults)
	}

	return response.SyncResponse(true, fullResults)
}

// swagger:operation POST /1.0/networks networks networks_post
//
//	Add a network
//
//	Creates a new network.
//	When clustered, most network types require individual POST for each cluster member prior to a global POST.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    x-example: server01
//	  - in: body
//	    name: network
//	    description: Network
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworksPost"
//	responses:
//	  "201":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networksPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName, reqProject, err := project.NetworkProject(s.DB.Cluster, request.ProjectParam(r))
	if err != nil {
		return response.SmartError(err)
	}

	// Authorize against the project the network is actually created in.
	err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectProject(projectName), auth.EntitlementCanCreateNetworks)
	if err != nil {
		return response.SmartError(err)
	}

	req := api.NetworksPost{}

	// Parse the request before taking the lock, the client controls how long the read takes.
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	clientType := clusterRequest.UserAgentClientType(r.Header.Get("User-Agent"))

	// Serialize the network creations started on this member. A cluster notification is part of a creation that
	// the notifying member already serializes, and that member holds its own lock while it waits for this one:
	// taking the lock here too deadlocks two members that create networks at the same time.
	if clientType != clusterRequest.ClientTypeNotifier {
		networkCreateLock.Lock()
		defer networkCreateLock.Unlock()
	}

	// Quick checks.
	if req.Name == "" {
		return response.BadRequest(errors.New("No name provided"))
	}

	if req.Name == "none" {
		return response.BadRequest(errors.New("Invalid network name: 'none' is a reserved name"))
	}

	err = validate.IsAPIName(req.Name, false)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid network name: %w", err))
	}

	// Check if project allows access to network.
	if !project.NetworkAllowed(reqProject, req.Name, true) {
		return response.SmartError(api.StatusErrorf(http.StatusForbidden, "Network not allowed in project"))
	}

	// Prevent using the name of a network shared from the default project.
	if project.NetworkSharedFromDefault(reqProject, req.Name) {
		return response.BadRequest(fmt.Errorf("Network name %q is reserved for a network shared from the default project", req.Name))
	}

	if req.Type == "" {
		if projectName != api.ProjectDefaultName {
			req.Type = "ovn" // Only OVN networks are allowed inside network enabled projects.
		} else {
			req.Type = "bridge" // Default to bridge for non-network enabled projects.
		}
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	netType, err := network.LoadByType(req.Type)
	if err != nil {
		return response.BadRequest(err)
	}

	// Driver specific name validation.
	err = netType.ValidateName(req.Name)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid network name: %w", err))
	}

	netTypeInfo := netType.Info()
	if projectName != api.ProjectDefaultName && !netTypeInfo.Projects {
		return response.BadRequest(errors.New("Network type does not support non-default projects"))
	}

	// Check if project has limits.network and if so check we are allowed to create another network.
	if projectName != api.ProjectDefaultName && reqProject.Config != nil && reqProject.Config["limits.networks"] != "" {
		networksLimit, err := strconv.Atoi(reqProject.Config["limits.networks"])
		if err != nil {
			return response.InternalError(fmt.Errorf("Invalid project limits.network value: %w", err))
		}

		var networks []string

		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			networks, err = tx.GetNetworks(ctx, projectName)

			return err
		})
		if err != nil {
			return response.InternalError(fmt.Errorf("Failed loading project's networks for limits check: %w", err))
		}

		// Only check network limits if the new network name doesn't exist already in networks list.
		// If it does then this create request will either be for adding a target node to an existing
		// pending network or it will fail anyway as it is a duplicate.
		if !slices.Contains(networks, req.Name) && len(networks) >= networksLimit {
			return response.BadRequest(errors.New("Networks limit has been reached for project"))
		}
	}

	u := api.NewURL().Path(version.APIVersion, "networks", req.Name).Project(projectName)

	resp := response.SyncResponseLocation(true, nil, u.String())

	if isClusterNotification(r) {
		n, err := network.LoadByName(s, projectName, req.Name)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
		}

		// This is an internal request which triggers the actual creation of the network across all nodes
		// after they have been previously defined.
		err = doNetworksCreate(r.Context(), s, n, clientType)
		if err != nil {
			return response.SmartError(err)
		}

		return resp
	}

	targetNode := request.QueryParam(r, "target")
	if targetNode != "" {
		if !netTypeInfo.NodeSpecificConfig {
			return response.BadRequest(fmt.Errorf("Network type %q does not support member specific config", netType.Type()))
		}

		// A targetNode was specified, let's just define the node's network without actually creating it.
		// Check that only NodeSpecificNetworkConfig keys are specified.
		for key := range req.Config {
			if !db.IsNodeSpecificNetworkConfig(netType.Type(), key) {
				return response.BadRequest(fmt.Errorf("Config key %q may not be used as member-specific key", key))
			}
		}

		// Make sure that no description is set through the member-specific path.
		if req.Description != "" {
			return response.BadRequest(errors.New("The network description cannot be set for a specific member"))
		}

		exists := false
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			_, err := tx.GetNetworkID(ctx, projectName, req.Name)
			if err == nil {
				exists = true
			}

			return tx.CreatePendingNetwork(ctx, targetNode, projectName, req.Name, req.Description, netType.DBType(), req.Config)
		})
		if err != nil {
			if errors.Is(err, db.ErrAlreadyDefined) {
				return response.Conflict(fmt.Errorf("Network %q is already defined on member %q", req.Name, targetNode))
			}

			return response.SmartError(err)
		}

		if !exists {
			err = s.Authorizer.AddNetwork(r.Context(), projectName, req.Name)
			if err != nil {
				logger.Error("Failed to add network to authorizer", logger.Ctx{"name": req.Name, "project": projectName, "error": err})
			}

			if projectName == api.ProjectDefaultName {
				networkUpdateShares(r.Context(), s, req.Name, true)
			}
		}

		return resp
	}

	var netInfo *api.Network

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Load existing network if exists, if not don't fail.
		_, netInfo, _, err = tx.GetNetworkInAnyState(ctx, projectName, req.Name)

		return err
	})
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return response.InternalError(err)
	}

	// Check if we're clustered.
	count, err := membership.Count(d.gateway)
	if err != nil {
		return response.SmartError(err)
	}

	// No targetNode was specified and we're clustered or there is an existing partially created single node
	// network, either way finalize the config in the db and actually create the network on all cluster nodes.
	if count > 1 || (netInfo != nil && netInfo.Status != api.NetworkStatusCreated) {
		// Add pending member records for initial creation when the driver has no per-member config.
		if !netTypeInfo.NodeSpecificConfig && clientType != clusterRequest.ClientTypeJoiner && (netInfo == nil || netInfo.Status == api.NetworkStatusPending) {
			// Create pending entry for each node.
			err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
				members, err := tx.GetNodes(ctx)
				if err != nil {
					return fmt.Errorf("Failed getting cluster members: %w", err)
				}

				for _, member := range members {
					// Don't pass in any config, as these nodes don't have any node-specific
					// config and we don't want to create duplicate global config.
					err = tx.CreatePendingNetwork(ctx, member.Name, projectName, req.Name, "", netType.DBType(), nil)
					if err != nil && !errors.Is(err, db.ErrAlreadyDefined) {
						return fmt.Errorf("Failed creating pending network for member %q: %w", member.Name, err)
					}
				}

				return nil
			})
			if err != nil {
				return response.SmartError(err)
			}

			// Create the authorization entry and advertise the network as existing.
			err = s.Authorizer.AddNetwork(r.Context(), projectName, req.Name)
			if err != nil {
				logger.Error("Failed to add network to authorizer", logger.Ctx{"name": req.Name, "project": projectName, "error": err})
			}

			if projectName == api.ProjectDefaultName {
				networkUpdateShares(r.Context(), s, req.Name, true)
			}
		}

		err = networksPostCluster(r.Context(), s, projectName, netInfo, req, clientType, netType)
		if err != nil {
			return response.SmartError(err)
		}

		n, err := network.LoadByName(s, projectName, req.Name)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
		}

		requestor := request.CreateRequestor(r)
		s.Events.SendLifecycle(projectName, lifecycle.NetworkCreated.Event(n, requestor, nil))

		return resp
	}

	// Non-clustered network creation.
	if netInfo != nil {
		return response.Conflict(fmt.Errorf("Network %q already exists", req.Name))
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Populate default config.
	if clientType != clusterRequest.ClientTypeJoiner {
		err = netType.FillConfig(req.Config)
		if err != nil {
			return response.SmartError(err)
		}
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Create the database entry.
		_, err = tx.CreateNetwork(ctx, projectName, req.Name, req.Description, netType.DBType(), req.Config)

		return err
	})
	if err != nil {
		return response.SmartError(fmt.Errorf("Error inserting %q into database: %w", req.Name, err))
	}

	reverter.Add(func() {
		// The request context may be gone by the time the revert runs.
		_ = s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.DeleteNetwork(ctx, projectName, req.Name)
		})
	})

	n, err := network.LoadByName(s, projectName, req.Name)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
	}

	err = doNetworksCreate(r.Context(), s, n, clientType)
	if err != nil {
		return response.SmartError(err)
	}

	err = s.Authorizer.AddNetwork(r.Context(), projectName, req.Name)
	if err != nil {
		logger.Error("Failed to add network to authorizer", logger.Ctx{"name": req.Name, "project": projectName, "error": err})
	}

	if projectName == api.ProjectDefaultName {
		networkUpdateShares(r.Context(), s, req.Name, true)
	}

	requestor := request.CreateRequestor(r)
	s.Events.SendLifecycle(projectName, lifecycle.NetworkCreated.Event(n, requestor, nil))

	reverter.Success()
	return resp
}

// networkUpdateShares updates the authorizer's share entries for a default project network.
func networkUpdateShares(ctx context.Context, s *state.State, networkName string, add bool) {
	var projectNames []string

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		dbProjects, err := dbCluster.GetProjects(ctx, tx.Tx())
		if err != nil {
			return err
		}

		for _, dbProject := range dbProjects {
			p, err := dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			if project.NetworkSharedFromDefault(p, networkName) {
				projectNames = append(projectNames, p.Name)
			}
		}

		return nil
	})
	if err != nil {
		logger.Error("Failed loading projects for network shares", logger.Ctx{"network": networkName, "error": err})
		return
	}

	for _, projectName := range projectNames {
		if add {
			err = s.Authorizer.AddNetworkShare(ctx, projectName, networkName)
		} else {
			err = s.Authorizer.DeleteNetworkShare(ctx, projectName, networkName)
		}

		if err != nil {
			logger.Error("Failed to update network share in authorizer", logger.Ctx{"network": networkName, "project": projectName, "error": err})
		}
	}
}

// networkPartiallyCreated returns true of supplied network has properties that indicate it has had previous
// create attempts run on it but failed on one or more nodes.
func networkPartiallyCreated(netInfo *api.Network) bool {
	// If the network status is NetworkStatusErrored, this means create has been run in the past and has
	// failed on one or more nodes. Hence it is partially created.
	if netInfo.Status == api.NetworkStatusErrored {
		return true
	}

	// If the network has global config keys, then it has previously been created by having its global config
	// inserted, and this means it is partialled created.
	for key := range netInfo.Config {
		if !db.IsNodeSpecificNetworkConfig(netInfo.Type, key) {
			return true
		}
	}

	return false
}

// networksPostCluster checks that there is a pending network in the database and then attempts to setup the
// network on each node. If all nodes are successfully setup then the network's state is set to created.
// Accepts an optional existing network record, which will exist when performing subsequent re-create attempts.
func networksPostCluster(ctx context.Context, s *state.State, projectName string, netInfo *api.Network, req api.NetworksPost, clientType clusterRequest.ClientType, netType network.Type) error {
	// Check that no node-specific config key has been supplied in request.
	for key := range req.Config {
		if db.IsNodeSpecificNetworkConfig(netType.Type(), key) {
			return fmt.Errorf("Config key %q is cluster member specific", key)
		}
	}

	// If network already exists, perform quick checks.
	if netInfo != nil {
		// Check network isn't already created.
		if netInfo.Status == api.NetworkStatusCreated {
			return errors.New("The network is already created")
		}

		// Check the requested network type matches the type created when adding the local member config.
		if req.Type != netInfo.Type {
			return fmt.Errorf("Requested network type %q doesn't match type in existing database record %q", req.Type, netInfo.Type)
		}
	}

	// Check that the network is properly defined, get the node-specific configs and merge with global config.
	var nodeConfigs map[string]map[string]string
	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Check if any global config exists already, if so we should not create global config again.
		if netInfo != nil && networkPartiallyCreated(netInfo) {
			if len(req.Config) > 0 {
				return errors.New("Network already partially created. Please do not specify any global config when re-running create")
			}

			logger.Debug("Skipping global network create as global config already partially created", logger.Ctx{"project": projectName, "network": req.Name})
			return nil
		}

		// Fetch the network ID.
		networkID, err := tx.GetNetworkID(ctx, projectName, req.Name)
		if err != nil {
			return err
		}

		// Fetch the node-specific configs and check the network is defined for all nodes.
		nodeConfigs, err = tx.NetworkNodeConfigs(ctx, networkID)
		if err != nil {
			return err
		}

		// Add default values if we are inserting global config for first time.
		err = netType.FillConfig(req.Config)
		if err != nil {
			return err
		}

		// Insert the global config keys.
		err = tx.CreateNetworkConfig(networkID, 0, req.Config)
		if err != nil {
			return err
		}

		// Set the network description if provided
		err = tx.UpdateNetworkDescription(networkID, req.Description)
		if err != nil {
			return err
		}

		// Assume failure unless we succeed later on.
		return tx.NetworkErrored(projectName, req.Name)
	})
	if err != nil {
		if response.IsNotFoundError(err) {
			return errors.New("Network not pending on any node (use --target <node> first)")
		}

		return err
	}

	// Create notifier for other nodes to create the network.
	notifier, err := cluster.NewNotifier(s, s.Endpoints.NetworkCert(), s.ServerCert(), cluster.NotifyAll)
	if err != nil {
		return err
	}

	// Load the network from the database for the local member.
	n, err := network.LoadByName(s, projectName, req.Name)
	if err != nil {
		return fmt.Errorf("Failed loading network: %w", err)
	}

	netConfig := n.Config()

	err = doNetworksCreate(ctx, s, n, clientType)
	if err != nil {
		return err
	}

	logger.Debug("Created network on local cluster member", logger.Ctx{"project": projectName, "network": req.Name, "config": netConfig})

	// Remove this node's node specific config keys.
	netConfig = db.StripNodeSpecificNetworkConfig(n.Type(), netConfig)

	// Notify other nodes to create the network.
	err = notifier(func(client incus.InstanceServer) error {
		server, _, err := client.GetServer()
		if err != nil {
			return err
		}

		// Clone the network config for this node so we don't modify it and potentially end up sending
		// this node's config to another node.
		nodeConfig := util.CloneMap(netConfig)

		// Merge node specific config items into global config.
		maps.Copy(nodeConfig, nodeConfigs[server.Environment.ServerName])

		// Create fresh request based on existing network to send to node.
		nodeReq := api.NetworksPost{
			NetworkPut: api.NetworkPut{
				Config:      nodeConfig,
				Description: n.Description(),
			},
			Name: n.Name(),
			Type: n.Type(),
		}

		err = client.UseProject(n.Project()).CreateNetwork(nodeReq)
		if err != nil {
			return err
		}

		logger.Debug("Created network on cluster member", logger.Ctx{"project": n.Project(), "network": n.Name(), "member": server.Environment.ServerName, "config": nodeReq.Config})

		return nil
	})
	if err != nil {
		return err
	}

	// Mark network global status as networkCreated now that all nodes have succeeded.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.NetworkCreated(projectName, req.Name)
	})
	if err != nil {
		return err
	}

	logger.Debug("Marked network global status as created", logger.Ctx{"project": projectName, "network": req.Name})

	return nil
}

// Create the network on the system. The clusterNotification flag is used to indicate whether creation request
// is coming from a cluster notification (and if so we should not delete the database record on error).
func doNetworksCreate(ctx context.Context, s *state.State, n network.Network, clientType clusterRequest.ClientType) error {
	reverter := revert.New()
	defer reverter.Fail()

	validateConfig := n.Config()

	// Skip the ACLs during validation on cluster join as those aren't yet available in the database.
	if clientType == clusterRequest.ClientTypeJoiner {
		validateConfig = map[string]string{}

		for k, v := range n.Config() {
			if k == "security.acls" || strings.HasPrefix(k, "security.acls.") {
				continue
			}

			validateConfig[k] = v
		}
	}

	// Validate so that when run on a cluster node the full config (including node specific config) is checked.
	err := n.Validate(validateConfig, clientType)
	if err != nil {
		return err
	}

	if n.LocalStatus() == api.NetworkStatusCreated {
		logger.Debug("Skipping local network create as already created", logger.Ctx{"project": n.Project(), "network": n.Name()})
		return nil
	}

	// Run initial creation setup for the network driver.
	err = n.Create(clientType)
	if err != nil {
		return err
	}

	reverter.Add(func() { _ = n.Delete(clientType) })

	// Only start networks when not doing a cluster pre-join phase (this ensures that networks are only started
	// once the node has fully joined the clustered database and has consistent config with rest of the nodes).
	if clientType != clusterRequest.ClientTypeJoiner {
		err = n.Start()
		if err != nil {
			return err
		}
	}

	// Mark local as status as networkCreated.
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.NetworkNodeCreated(n.ID())
	})
	if err != nil {
		return err
	}

	logger.Debug("Marked network local status as created", logger.Ctx{"project": n.Project(), "network": n.Name()})

	// Notify the DNS peers of the new zone content.
	if clientType == clusterRequest.ClientTypeNormal {
		network.DNSNotifyZones(s, n.Config())
	}

	reverter.Success()
	return nil
}

// swagger:operation GET /1.0/networks/{name} networks network_get
//
//	Get the network
//
//	Gets a specific network.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    x-example: server01
//	responses:
//	  "200":
//	    description: Network
//	    schema:
//	      type: object
//	      description: Sync response
//	      properties:
//	        type:
//	          type: string
//	          description: Response type
//	          example: sync
//	        status:
//	          type: string
//	          description: Status description
//	          example: Success
//	        status_code:
//	          type: integer
//	          description: Status code
//	          example: 200
//	        metadata:
//	          $ref: "#/definitions/Network"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// If a target was specified, forward the request to the relevant node.
	resp := forwardedResponseIfTargetIsRemote(s, r)
	if resp != nil {
		return resp
	}

	networkName, err := pathVar(r, "networkName")
	if err != nil {
		return response.SmartError(err)
	}

	projectName, reqProject, err := project.NetworkProjectForName(s.DB.Cluster, request.ProjectParam(r), networkName)
	if err != nil {
		return response.SmartError(err)
	}

	allNodes := s.ServerClustered && request.QueryParam(r, "target") == ""

	n, err := doNetworkGet(s, r, allNodes, projectName, []*api.Project{reqProject}, networkName, nil, nil)
	if err != nil {
		return response.SmartError(err)
	}

	etag := []any{n.Name, n.Managed, n.Type, n.Description, n.Config}

	return response.SyncResponseETag(true, &n, etag)
}

// networkRequestProjects returns the projects through which the networks are being accessed.
// That's the requested project or, for an all-projects request, every project the caller can view.
func networkRequestProjects(s *state.State, r *http.Request, reqProject *api.Project, allProjects bool) ([]*api.Project, error) {
	if !allProjects {
		return []*api.Project{reqProject}, nil
	}

	userHasPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), r, auth.EntitlementCanView, auth.ObjectTypeProject)
	if err != nil {
		return nil, err
	}

	reqProjects := []*api.Project{}
	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbProjects, err := dbCluster.GetProjects(ctx, tx.Tx())
		if err != nil {
			return err
		}

		for _, dbProject := range dbProjects {
			if !userHasPermission(auth.ObjectProject(dbProject.Name)) {
				continue
			}

			apiProject, err := dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return err
			}

			reqProjects = append(reqProjects, apiProject)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return reqProjects, nil
}

// canAccessNetwork checks if the network can be viewed/accessed by the user through one of the request projects.
func canAccessNetwork(s *state.State, r *http.Request, projectName string, reqProjects []*api.Project, networkName string, managed bool) (bool, error) {
	// Don't allow retrieving info about the local server interfaces when not using default project.
	if projectName != api.ProjectDefaultName && !managed {
		return false, nil
	}

	var userHasProjectPermission auth.PermissionChecker

	// Check for basic access.
	if managed {
		userHasPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), r, auth.EntitlementCanView, auth.ObjectTypeNetwork)
		if err != nil {
			return false, err
		}

		if !userHasPermission(auth.ObjectNetwork(projectName, networkName)) {
			return false, nil
		}
	} else {
		userHasResourcesPermission, err := s.Authorizer.GetPermissionChecker(r.Context(), r, auth.EntitlementCanViewResources, auth.ObjectTypeServer)
		if err != nil {
			return false, err
		}

		if !userHasResourcesPermission(auth.ObjectServer()) {
			return false, nil
		}

		userHasProjectPermission, err = s.Authorizer.GetPermissionChecker(r.Context(), r, auth.EntitlementCanView, auth.ObjectTypeProject)
		if err != nil {
			return false, err
		}
	}

	// Check if a project using that network allows access to it.
	for _, reqProject := range reqProjects {
		if project.NetworkProjectForNameFromRecord(reqProject, networkName) != projectName {
			continue
		}

		// Host interfaces are only shown through a project the user can view.
		if userHasProjectPermission != nil && !userHasProjectPermission(auth.ObjectProject(reqProject.Name)) {
			continue
		}

		if project.NetworkAllowed(reqProject, networkName, managed) {
			return true, nil
		}
	}

	return false, nil
}

// doNetworkGet returns information about the specified network.
// If the network being requested is a managed network and allNodes is true then node specific config is removed.
// Otherwise if allNodes is false then the network's local status is returned.
func doNetworkGet(s *state.State, r *http.Request, allNodes bool, projectName string, reqProjects []*api.Project, networkName string, preloaded network.Network, usedByData *network.UsedByData) (api.Network, error) {
	// Ignore veth pairs (for performance reasons).
	if strings.HasPrefix(networkName, "veth") {
		return api.Network{}, api.StatusErrorf(http.StatusNotFound, "Network not found")
	}

	// Get some information.
	var netID int64
	var netInfo *api.Network

	n := preloaded

	var err error
	if n == nil {
		n, err = network.LoadByName(s, projectName, networkName)
	}

	if err == nil {
		netID = n.ID()
		netInfo = &api.Network{
			NetworkPut: api.NetworkPut{
				Description: n.Description(),
				Config:      n.Config(),
			},
			Name:      n.Name(),
			Type:      n.Type(),
			Locations: n.Locations(),
		}

		if allNodes {
			netInfo.Status = n.Status()
		} else {
			netInfo.Status = n.LocalStatus()
		}
	} else if !api.StatusErrorCheck(err, http.StatusNotFound) {
		// The driver failed to initialize, report the network as unavailable from its database record.
		loadErr := err
		err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			netID, netInfo, _, err = tx.GetNetworkInAnyState(ctx, projectName, networkName)

			return err
		})
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				return api.Network{}, err
			}

			return api.Network{}, fmt.Errorf("Failed loading network: %w", loadErr)
		}

		netInfo.Status = api.NetworkStatusUnavailable
	}

	// Validate access.
	ok, err := canAccessNetwork(s, r, projectName, reqProjects, networkName, netInfo != nil)
	if err != nil {
		return api.Network{}, err
	}

	if !ok {
		return api.Network{}, api.StatusErrorf(http.StatusNotFound, "Network not found")
	}

	// Check for a host interface through sysfs rather than a netlink dump.
	osExists := network.InterfaceExists(networkName)

	// Quick check.
	if !osExists && netInfo == nil {
		return api.Network{}, api.StatusErrorf(http.StatusNotFound, "Network not found")
	}

	linkType, _ := os.ReadFile(fmt.Sprintf("/sys/class/net/%s/type", networkName))

	// Prepare the response.
	apiNet := api.Network{}
	apiNet.Name = networkName
	apiNet.UsedBy = []string{}
	apiNet.Config = map[string]string{}
	apiNet.Project = projectName

	// Set the device type as needed.
	if netInfo != nil {
		apiNet.Managed = true
		apiNet.Description = netInfo.Description
		apiNet.Type = netInfo.Type

		err = s.Authorizer.CheckPermission(r.Context(), r, auth.ObjectNetwork(projectName, networkName), auth.EntitlementCanEdit)
		if err == nil {
			// Only allow admins to see network config as sensitive info can be stored there.
			apiNet.Config = netInfo.Config
		} else if !api.StatusErrorCheck(err, http.StatusForbidden) {
			return api.Network{}, err
		}

		// If no member is specified, we omit the node-specific fields.
		if allNodes {
			apiNet.Config = db.StripNodeSpecificNetworkConfig(netInfo.Type, apiNet.Config)
		}
	} else if strings.TrimSpace(string(linkType)) == "772" {
		// ARPHRD_LOOPBACK.
		apiNet.Type = "loopback"
	} else if network.IsNativeBridge(apiNet.Name) {
		apiNet.Type = "bridge"
	} else if util.PathExists(fmt.Sprintf("/proc/net/vlan/%s", apiNet.Name)) {
		apiNet.Type = "vlan"
	} else if util.PathExists(fmt.Sprintf("/sys/class/net/%s/device", apiNet.Name)) {
		apiNet.Type = "physical"
	} else if util.PathExists(fmt.Sprintf("/sys/class/net/%s/bonding", apiNet.Name)) {
		apiNet.Type = "bond"
	} else {
		apiNet.Type = "unknown"

		// Check for an Open vSwitch bridge when Open vSwitch is available.
		vswitch, err := s.OVS()
		if err == nil {
			_, err = vswitch.GetBridge(context.TODO(), apiNet.Name)
			if err == nil {
				apiNet.Type = "bridge"
			}
		}
	}

	// Look for instances using the interface.
	if apiNet.Type != "loopback" {
		var usedBy []string
		if usedByData != nil {
			usedBy = usedByData.UsedBy(projectName, netID, apiNet.Name, apiNet.Type, false)
		} else {
			usedBy, err = network.UsedBy(s, projectName, netID, apiNet.Name, apiNet.Type, false)
			if err != nil {
				return api.Network{}, err
			}
		}

		apiNet.UsedBy = project.FilterUsedBy(s.Authorizer, r, usedBy)
	}

	if netInfo != nil {
		apiNet.Status = netInfo.Status
		apiNet.Locations = netInfo.Locations
	}

	return apiNet, nil
}

// swagger:operation DELETE /1.0/networks/{name} networks network_delete
//
//	Delete the network
//
//	Removes the network.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkDelete(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	projectName, reqProject, err := project.NetworkProject(s.DB.Cluster, request.ProjectParam(r))
	if err != nil {
		return response.SmartError(err)
	}

	networkName, err := pathVar(r, "networkName")
	if err != nil {
		return response.SmartError(err)
	}

	// Get the existing network.
	n, err := network.LoadByName(s, projectName, networkName)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
	}

	// Check if project allows access to network.
	if !project.NetworkAllowed(reqProject, networkName, n.IsManaged()) {
		return response.SmartError(api.StatusErrorf(http.StatusNotFound, "Network not found"))
	}

	clientType := clusterRequest.UserAgentClientType(r.Header.Get("User-Agent"))

	clusterNotification := isClusterNotification(r)
	if !clusterNotification {
		// Quick checks.
		inUse, err := n.IsUsed(false)
		if err != nil {
			return response.SmartError(err)
		}

		if inUse {
			return response.BadRequest(errors.New("The network is currently in use"))
		}

		// If we are clustered, also notify all other nodes, if any.
		if s.ServerClustered {
			notifier, err := cluster.NewNotifier(s, s.Endpoints.NetworkCert(), s.ServerCert(), cluster.NotifyAll)
			if err != nil {
				return response.SmartError(err)
			}

			err = notifier(func(client incus.InstanceServer) error {
				return client.UseProject(n.Project()).DeleteNetwork(n.Name())
			})
			if err != nil {
				return response.SmartError(err)
			}
		}
	}

	// Also run the driver deletion for locally pending OVN networks on the client-facing request,
	// as their cluster-wide state would otherwise be leaked once the DB record is removed below.
	// Local-only drivers are still skipped as their deletion could touch host interfaces that were
	// never created by the daemon.
	if n.LocalStatus() != api.NetworkStatusPending || (clientType == clusterRequest.ClientTypeNormal && n.Type() == "ovn") {
		err = n.Delete(clientType)
		if err != nil {
			return response.InternalError(err)
		}
	}

	// If this is a cluster notification, we're done, any database work will be done by the node that is
	// originally serving the request.
	if clusterNotification {
		return response.EmptySyncResponse
	}

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Remove the network from the database.
		err = tx.DeleteNetwork(ctx, n.Project(), n.Name())

		return err
	})
	if err != nil {
		return response.SmartError(err)
	}

	err = s.Authorizer.DeleteNetwork(r.Context(), projectName, networkName)
	if err != nil {
		logger.Error("Failed to remove network from authorizer", logger.Ctx{"name": networkName, "project": projectName, "error": err})
	}

	// Notify the DNS peers of the zone change.
	network.DNSNotifyZones(s, n.Config())

	if projectName == api.ProjectDefaultName {
		networkUpdateShares(r.Context(), s, networkName, false)
	}

	requestor := request.CreateRequestor(r)
	s.Events.SendLifecycle(projectName, lifecycle.NetworkDeleted.Event(n, requestor, nil))

	return response.EmptySyncResponse
}

// swagger:operation POST /1.0/networks/{name} networks network_post
//
//	Rename the network
//
//	Renames an existing network.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: body
//	    name: network
//	    description: Network rename request
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworkPost"
//	responses:
//	  "201":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkPost(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// FIXME: renaming a network is currently not supported in clustering
	//        mode. The difficulty is that network.Start() depends on the
	//        network having already been renamed in the database, which is
	//        a chicken-and-egg problem for cluster notifications (the
	//        serving node should typically do the database job, so the
	//        network is not yet renamed in the db when the notified node
	//        runs network.Start).
	if s.ServerClustered {
		return response.BadRequest(errors.New("Renaming clustered network not supported"))
	}

	projectName, reqProject, err := project.NetworkProject(s.DB.Cluster, request.ProjectParam(r))
	if err != nil {
		return response.SmartError(err)
	}

	networkName, err := pathVar(r, "networkName")
	if err != nil {
		return response.SmartError(err)
	}

	req := api.NetworkPost{}

	// Parse the request.
	err = json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		return response.BadRequest(err)
	}

	// Get the existing network.
	n, err := network.LoadByName(s, projectName, networkName)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
	}

	// Check if project allows access to network.
	if !project.NetworkAllowed(reqProject, networkName, n.IsManaged()) {
		return response.SmartError(api.StatusErrorf(http.StatusNotFound, "Network not found"))
	}

	if n.Status() != api.NetworkStatusCreated {
		return response.BadRequest(errors.New("Cannot rename network when not in created state"))
	}

	// Ensure new name is supplied.
	if req.Name == "" {
		return response.BadRequest(errors.New("New network name not provided"))
	}

	// Perform generic name validation.
	err = validate.IsAPIName(req.Name, false)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid network name: %w", err))
	}

	// Perform driver-specific name validation.
	err = n.ValidateName(req.Name)
	if err != nil {
		return response.BadRequest(fmt.Errorf("Invalid network name: %w", err))
	}

	// Prevent using the name of a network shared from the default project.
	if project.NetworkSharedFromDefault(reqProject, req.Name) {
		return response.BadRequest(fmt.Errorf("Network name %q is reserved for a network shared from the default project", req.Name))
	}

	// Check network isn't in use.
	inUse, err := n.IsUsed(false)
	if err != nil {
		return response.InternalError(fmt.Errorf("Failed checking network in use: %w", err))
	}

	if inUse {
		return response.BadRequest(errors.New("Network is currently in use"))
	}

	var networks []string

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Check that the name isn't already in used by an existing managed network.
		networks, err = tx.GetNetworks(ctx, projectName)

		return err
	})
	if err != nil {
		return response.InternalError(err)
	}

	if slices.Contains(networks, req.Name) {
		return response.Conflict(fmt.Errorf("Network %q already exists", req.Name))
	}

	// Rename it.
	err = n.Rename(req.Name)
	if err != nil {
		return response.SmartError(err)
	}

	err = s.Authorizer.RenameNetwork(r.Context(), projectName, networkName, req.Name)
	if err != nil {
		logger.Error("Failed to rename network in authorizer", logger.Ctx{"old_name": networkName, "new_name": req.Name, "project": projectName, "error": err})
	}

	if projectName == api.ProjectDefaultName {
		networkUpdateShares(r.Context(), s, networkName, false)
		networkUpdateShares(r.Context(), s, req.Name, true)
	}

	requestor := request.CreateRequestor(r)
	lc := lifecycle.NetworkRenamed.Event(n, requestor, map[string]any{"old_name": networkName})
	s.Events.SendLifecycle(projectName, lc)

	return response.SyncResponseLocation(true, nil, lc.Source)
}

// swagger:operation PUT /1.0/networks/{name} networks network_put
//
//	Update the network
//
//	Updates the entire network configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    x-example: server01
//	  - in: body
//	    name: network
//	    description: Network configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworkPut"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkPut(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// If a target was specified, forward the request to the relevant node.
	resp := forwardedResponseIfTargetIsRemote(s, r)
	if resp != nil {
		return resp
	}

	projectName, reqProject, err := project.NetworkProject(s.DB.Cluster, request.ProjectParam(r))
	if err != nil {
		return response.SmartError(err)
	}

	networkName, err := pathVar(r, "networkName")
	if err != nil {
		return response.SmartError(err)
	}

	clientType := clusterRequest.UserAgentClientType(r.Header.Get("User-Agent"))

	// Apply one update at a time on this server.
	if clientType == clusterRequest.ClientTypeNormal {
		unlock, err := locking.Lock(r.Context(), fmt.Sprintf("NetworkUpdate_%s_%s", projectName, networkName))
		if err != nil {
			return response.SmartError(err)
		}

		defer unlock()
	}

	// Get the existing network.
	n, err := network.LoadByName(s, projectName, networkName)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
	}

	// Check if project allows access to network.
	if !project.NetworkAllowed(reqProject, networkName, n.IsManaged()) {
		return response.SmartError(api.StatusErrorf(http.StatusNotFound, "Network not found"))
	}

	targetNode := request.QueryParam(r, "target")

	if targetNode == "" && n.Status() != api.NetworkStatusCreated {
		return response.BadRequest(errors.New("Cannot update network global config when not in created state"))
	}

	// Duplicate config for etag modification and generation.
	etagConfig := localUtil.CopyConfig(n.Config())

	// If no target node is specified and the daemon is clustered, we omit the node-specific fields so that
	// the e-tag can be generated correctly. This is because the GET request used to populate the request
	// will also remove node-specific keys when no target is specified.
	if targetNode == "" && s.ServerClustered {
		etagConfig = db.StripNodeSpecificNetworkConfig(n.Type(), etagConfig)
	}

	// Validate the ETag.
	etag := []any{n.Name(), n.IsManaged(), n.Type(), n.Description(), etagConfig}
	err = localUtil.EtagCheck(r, etag)
	if err != nil {
		return response.PreconditionFailed(err)
	}

	// Decode the request.
	notification := clusterRequest.NetworkPut{}
	err = json.NewDecoder(r.Body).Decode(&notification)
	if err != nil {
		return response.BadRequest(err)
	}

	req := notification.NetworkPut

	// The database already holds the new config, so start from the one the notification came with.
	if clientType == clusterRequest.ClientTypeNotifier && notification.OldConfig != nil {
		n, err = network.LoadByNameWithConfig(s, projectName, networkName, notification.OldConfig)
		if err != nil {
			return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
		}
	}

	// In clustered mode, we differentiate between node specific and non-node specific config keys based on
	// whether the user has specified a target to apply the config to.
	if s.ServerClustered && clientType == clusterRequest.ClientTypeNormal {
		curConfig := n.Config()
		changedConfig := make(map[string]string, len(req.Config))
		for key, value := range req.Config {
			if curConfig[key] == value {
				continue
			}

			changedConfig[key] = value
		}

		if targetNode == "" {
			// If no target is specified, then ensure only non-node-specific config keys are changed.
			for k := range changedConfig {
				if db.IsNodeSpecificNetworkConfig(n.Type(), k) {
					return response.BadRequest(fmt.Errorf("Config key %q is cluster member specific", k))
				}
			}
		} else {
			// If a target is specified, then ensure only node-specific config keys are changed.
			for k := range changedConfig {
				if !db.IsNodeSpecificNetworkConfig(n.Type(), k) {
					return response.BadRequest(fmt.Errorf("Config key %q may not be used as member-specific key", k))
				}
			}
		}
	}

	resp = doNetworkUpdate(s, n, req, targetNode, clientType, r.Method, s.ServerClustered, localUtil.EtagIfMatch(r))

	// Send a single update event when the server is clustered.
	if !s.ServerClustered || (s.ServerClustered && clientType == clusterRequest.ClientTypeNormal) {
		requestor := request.CreateRequestor(r)
		s.Events.SendLifecycle(projectName, lifecycle.NetworkUpdated.Event(n, requestor, nil))
	}

	return resp
}

// swagger:operation PATCH /1.0/networks/{name} networks network_patch
//
//	Partially update the network
//
//	Updates a subset of the network configuration.
//
//	---
//	consumes:
//	  - application/json
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    x-example: server01
//	  - in: body
//	    name: network
//	    description: Network configuration
//	    required: true
//	    schema:
//	      $ref: "#/definitions/NetworkPut"
//	responses:
//	  "200":
//	    $ref: "#/responses/EmptySyncResponse"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "412":
//	    $ref: "#/responses/PreconditionFailed"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkPatch(d *Daemon, r *http.Request) response.Response {
	return networkPut(d, r)
}

// doNetworkUpdate loads the current local network config, merges with the requested network config, validates
// and applies the changes. Will also notify other cluster nodes of non-node specific config if needed.
func doNetworkUpdate(s *state.State, n network.Network, req api.NetworkPut, targetNode string, clientType clusterRequest.ClientType, httpMethod string, clustered bool, ifMatch string) response.Response {
	if req.Config == nil {
		req.Config = map[string]string{}
	}

	// Normally a "put" request will replace all existing config, however when clustered, we need to account
	// for the node specific config keys and not replace them when the request doesn't specify a specific node.
	if targetNode == "" && httpMethod != http.MethodPatch && clustered {
		// If non-node specific config being updated via "put" method in cluster, then merge the current
		// node-specific network config with the submitted config to allow validation.
		// This allows removal of non-node specific keys when they are absent from request config.
		for k, v := range n.Config() {
			if db.IsNodeSpecificNetworkConfig(n.Type(), k) {
				req.Config[k] = v
			}
		}
	} else if httpMethod == http.MethodPatch {
		// If config being updated via "patch" method, then merge all existing config with the keys that
		// are present in the request config.
		for k, v := range n.Config() {
			_, ok := req.Config[k]
			if !ok {
				req.Config[k] = v
			}
		}
	}

	// Validate the merged configuration.
	err := n.Validate(req.Config, clientType)
	if err != nil {
		return response.BadRequest(err)
	}

	// Keep the old configuration around for zone change notifications.
	oldDescription := n.Description()
	oldConfig := maps.Clone(n.Config())
	newConfig := maps.Clone(req.Config)

	// Record the change before applying it, so that only one of the requests sent with the same ETag goes through.
	if clientType != clusterRequest.ClientTypeNotifier {
		if clustered && targetNode == "" {
			err = cluster.RequireSameVersion(context.TODO(), s)
			if err != nil {
				return response.SmartError(err)
			}
		}

		err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			_, current, _, err := tx.GetNetworkInAnyState(ctx, n.Project(), n.Name())
			if err != nil {
				return err
			}

			etagConfig := current.Config
			if targetNode == "" && clustered {
				etagConfig = db.StripNodeSpecificNetworkConfig(current.Type, etagConfig)
			}

			err = localUtil.EtagCompare(ifMatch, []any{current.Name, current.Managed, current.Type, current.Description, etagConfig})
			if err != nil {
				return err
			}

			return tx.UpdateNetwork(ctx, n.Project(), n.Name(), req.Description, newConfig)
		})
		if err != nil {
			return response.SmartError(err)
		}
	}

	// Apply the new configuration (will also notify other cluster nodes if needed).
	err = n.Update(req, targetNode, clientType)
	if err != nil {
		if clientType != clusterRequest.ClientTypeNotifier {
			// Put the old configuration back, unless the driver did or another update got recorded since.
			_ = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				_, current, _, err := tx.GetNetworkInAnyState(ctx, n.Project(), n.Name())
				if err != nil {
					return err
				}

				if current.Description != req.Description || localUtil.CompareConfigs(current.Config, newConfig, nil) != nil {
					return nil
				}

				return tx.UpdateNetwork(ctx, n.Project(), n.Name(), oldDescription, oldConfig)
			})
		}

		return response.SmartError(err)
	}

	// Notify the DNS peers of both old and new zones.
	if clientType == clusterRequest.ClientTypeNormal {
		network.DNSNotifyZones(s, oldConfig)
		network.DNSNotifyZones(s, req.Config)
	}

	return response.EmptySyncResponse
}

// swagger:operation GET /1.0/networks/{name}/leases networks networks_leases_get
//
//	Get the DHCP leases
//
//	Returns a list of DHCP leases for the network.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    x-example: server01
//	responses:
//	  "200":
//	    description: API endpoints
//	    schema:
//	      type: object
//	      description: Sync response
//	      properties:
//	        type:
//	          type: string
//	          description: Response type
//	          example: sync
//	        status:
//	          type: string
//	          description: Status description
//	          example: Success
//	        status_code:
//	          type: integer
//	          description: Status code
//	          example: 200
//	        metadata:
//	          type: array
//	          description: List of DHCP leases
//	          items:
//	            $ref: "#/definitions/NetworkLease"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkLeasesGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	networkName, err := pathVar(r, "networkName")
	if err != nil {
		return response.SmartError(err)
	}

	projectName, reqProject, err := project.NetworkProjectForName(s.DB.Cluster, request.ProjectParam(r), networkName)
	if err != nil {
		return response.SmartError(err)
	}

	// Attempt to load the network.
	n, err := network.LoadByName(s, projectName, networkName)
	if err != nil {
		return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
	}

	// Check if project allows access to network.
	if !project.NetworkAllowed(reqProject, networkName, n.IsManaged()) {
		return response.SmartError(api.StatusErrorf(http.StatusNotFound, "Network not found"))
	}

	clientType := clusterRequest.UserAgentClientType(r.Header.Get("User-Agent"))
	leases, err := n.Leases(reqProject.Name, clientType, true)
	if err != nil {
		return response.SmartError(err)
	}

	return response.SyncResponse(true, leases)
}

func networkStartup(stateFunc func() *state.State, ready <-chan struct{}) error {
	var err error

	s := stateFunc()

	// Cleanup leftover OVS ports.
	vswitch, err := s.OVS()
	if err == nil {
		err = vswitch.RemoveStaleBridgePorts(s.ShutdownCtx)
		if err != nil {
			logger.Warn("Failed to clean up stale OVS ports", logger.Ctx{"err": err})
		}
	}

	// Load all created networks from all projects in a single transaction.
	loadedNetworks, err := network.LoadAllCreated(s.ShutdownCtx, s)
	if err != nil {
		return fmt.Errorf("Failed to load networks: %w", err)
	}

	// Build a list of networks to initialize, keyed by project and network name.
	const networkPriorityStandalone = 0 // Start networks not dependent on any other network first.
	const networkPriorityPhysical = 1   // Start networks dependent on physical interfaces second.
	const networkPriorityLogical = 2    // Start networks dependent logical networks third.
	initNetworks := []map[network.ProjectNetwork]struct{}{
		networkPriorityStandalone: make(map[network.ProjectNetwork]struct{}),
		networkPriorityPhysical:   make(map[network.ProjectNetwork]struct{}),
		networkPriorityLogical:    make(map[network.ProjectNetwork]struct{}),
	}

	// Assume all networks are networkPriorityStandalone initially.
	for pn := range loadedNetworks {
		initNetworks[networkPriorityStandalone][pn] = struct{}{}
	}

	// Get the current network warnings for the local member so that warning resolution is only
	// attempted for networks that actually have one.
	networkWarnings := make(map[int]struct{})
	resolveAllWarnings := false

	// networkWarningsMu protects concurrent access to the networkWarnings map.
	var networkWarningsMu sync.Mutex

	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		typeCode := warningtype.NetworkUnvailable
		dbWarnings, err := dbCluster.GetWarnings(ctx, tx.Tx(), dbCluster.WarningFilter{Node: &s.ServerName, TypeCode: &typeCode})
		if err != nil {
			return err
		}

		for _, dbWarning := range dbWarnings {
			if dbWarning.EntityTypeCode != dbCluster.TypeNetwork || dbWarning.Status == warningtype.StatusResolved {
				continue
			}

			networkWarnings[dbWarning.EntityID] = struct{}{}
		}

		return nil
	})
	if err != nil {
		logger.Warn("Failed loading existing network warnings", logger.Ctx{"err": err})
		resolveAllWarnings = true
	}

	// Limit the number of concurrent network starts to one per two runtime threads.
	numParallel := max(runtime.NumCPU()/2, 1)

	// initNetworksMu protects concurrent access to the initNetworks priority maps.
	var initNetworksMu sync.Mutex

	initNetwork := func(n network.Network, priority int) error {
		// Use a local error variable as this runs concurrently.
		err := n.Start()
		if err != nil {
			err = fmt.Errorf("Failed starting: %w", err)

			_ = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpsertWarning(ctx, s.ServerName, n.Project(), dbCluster.TypeNetwork, int(n.ID()), warningtype.NetworkUnvailable, err.Error())
			})

			networkWarningsMu.Lock()
			networkWarnings[int(n.ID())] = struct{}{}
			networkWarningsMu.Unlock()

			return err
		}

		logger.Info("Initialized network", logger.Ctx{"project": n.Project(), "name": n.Name()})

		// Network initialized successfully so remove it from the list so its not retried.
		pn := network.ProjectNetwork{
			ProjectName: n.Project(),
			NetworkName: n.Name(),
		}

		initNetworksMu.Lock()
		delete(initNetworks[priority], pn)
		initNetworksMu.Unlock()

		// Only resolve warnings for networks that have one.
		networkWarningsMu.Lock()
		_, resolveWarning := networkWarnings[int(n.ID())]
		delete(networkWarnings, int(n.ID()))
		networkWarningsMu.Unlock()

		if resolveWarning || resolveAllWarnings {
			_ = warnings.ResolveWarningsByNodeAndProjectAndTypeAndEntity(s.DB.Cluster, s.ServerName, n.Project(), warningtype.NetworkUnvailable, dbCluster.TypeNetwork, int(n.ID()))
		}

		return nil
	}

	loadAndInitNetwork := func(pn network.ProjectNetwork, priority int, firstPass bool) error {
		var err error
		var n network.Network

		if firstPass && loadedNetworks[pn] != nil {
			// Check if network already loaded from during first pass phase.
			n = loadedNetworks[pn]
		} else {
			n, err = network.LoadByName(s, pn.ProjectName, pn.NetworkName)
			if err != nil {
				if api.StatusErrorCheck(err, http.StatusNotFound) {
					// Network has been deleted since we began trying to start it so delete
					// entry.
					initNetworksMu.Lock()
					delete(initNetworks[priority], pn)
					initNetworksMu.Unlock()

					return nil
				}

				return fmt.Errorf("Failed loading: %w", err)
			}
		}

		netConfig := n.Config()
		err = n.Validate(netConfig, clusterRequest.ClientTypeNormal)
		if err != nil {
			return fmt.Errorf("Failed validating: %w", err)
		}

		// Update network start priority based on dependencies.
		wantedPriority := networkPriorityStandalone
		if netConfig["parent"] != "" && n.Type() != "ovn" {
			// Networks that depend on physical interfaces start after non-dependent networks.
			wantedPriority = networkPriorityPhysical
		} else if netConfig["network"] != "" || netConfig["parent"] != "" {
			// Networks that depend on other logical networks start last.
			wantedPriority = networkPriorityLogical
		}

		if priority != wantedPriority {
			initNetworksMu.Lock()
			delete(initNetworks[priority], pn)
			initNetworks[wantedPriority][pn] = struct{}{}
			initNetworksMu.Unlock()

			return nil
		}

		err = initNetwork(n, priority)
		if err != nil {
			return err
		}

		return nil
	}

	// initInPriorityOrder iterates over initNetworks in priority order and starts each
	// pending network with up to numParallel networks initializing concurrently.
	// It returns whether at least one network was successfully initialized.
	initInPriorityOrder := func(firstPass bool) bool {
		var initialized atomic.Bool

		for priority := range initNetworks {
			// No goroutines from a previous iteration are running here (group.Wait
			// has returned) so the initNetworks map can be read without holding the
			// mutex.
			pns := slices.Collect(maps.Keys(initNetworks[priority]))

			group := new(errgroup.Group)
			group.SetLimit(numParallel)

			for _, pn := range pns {
				group.Go(func() error {
					err := loadAndInitNetwork(pn, priority, firstPass)
					if err != nil {
						logger.Error("Failed initializing network", logger.Ctx{"project": pn.ProjectName, "network": pn.NetworkName, "err": err})

						return nil
					}

					initialized.Store(true)

					return nil
				})
			}

			_ = group.Wait()
		}

		return initialized.Load()
	}

	// Try initializing networks in priority order.
	_ = initInPriorityOrder(true)

	loadedNetworks = nil // Don't store loaded networks after first pass.

	remainingNetworks := 0
	for _, networks := range initNetworks {
		remainingNetworks += len(networks)
	}

	// For any remaining networks that were not successfully initialized, we now start a go routine to
	// periodically try to initialize them again in the background.
	if remainingNetworks > 0 {
		go func() {
			for {
				t := time.NewTimer(time.Duration(time.Minute))

				select {
				case <-s.ShutdownCtx.Done():
					t.Stop()
					return
				case <-t.C:
					t.Stop()

					// Refresh the state as the daemon may have finished starting since.
					s = stateFunc()

					tryInstancesStart := initInPriorityOrder(false)

					remainingNetworks := 0
					for _, networks := range initNetworks {
						remainingNetworks += len(networks)
					}

					if remainingNetworks <= 0 {
						logger.Info("All networks initialized")
					}

					// At least one remaining network was initialized, check if any instances
					// can now start.
					if tryInstancesStart {
						// Instances can't be loaded until the daemon state is ready.
						select {
						case <-s.ShutdownCtx.Done():
							return
						case <-ready:
						}

						s = stateFunc()

						instances, err := instance.LoadNodeAll(s, instancetype.Any)
						if err != nil {
							logger.Warn("Failed loading instances to start", logger.Ctx{"err": err})
						} else {
							instancesStart(s, instances)
						}
					}

					if remainingNetworks <= 0 {
						return // Our job here is done.
					}
				}
			}
		}()
	} else {
		logger.Info("All networks initialized")
	}

	return nil
}

func networkShutdown(s *state.State) {
	var err error

	// Get a list of projects.
	var projectNames []string

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNames, err = dbCluster.GetProjectNames(ctx, tx.Tx())
		return err
	})
	if err != nil {
		logger.Error("Failed shutting down networks, couldn't load projects", logger.Ctx{"err": err})
		return
	}

	for _, projectName := range projectNames {
		var networks []string

		err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get a list of managed networks.
			networks, err = tx.GetNetworks(ctx, projectName)

			return err
		})
		if err != nil {
			logger.Error("Failed shutting down networks, couldn't load networks for project", logger.Ctx{"project": projectName, "err": err})
			continue
		}

		// Bring them all down, a few at a time as with startup.
		group := new(errgroup.Group)
		group.SetLimit(max(runtime.NumCPU()/2, 1))

		for _, name := range networks {
			group.Go(func() error {
				n, err := network.LoadByName(s, projectName, name)
				if err != nil {
					logger.Error("Failed shutting down network, couldn't load network", logger.Ctx{"network": name, "project": projectName, "err": err})
					return nil
				}

				err = n.Stop()
				if err != nil {
					logger.Error("Failed to bring down network", logger.Ctx{"err": err, "project": projectName, "name": name})
				}

				return nil
			})
		}

		_ = group.Wait()
	}
}

// networkRestartOVN is used to trigger a restart of all OVN networks.
func networkRestartOVN(s *state.State) error {
	logger.Infof("Restarting OVN networks")

	// Get a list of projects.
	var projectNames []string
	var err error
	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		projectNames, err = dbCluster.GetProjectNames(ctx, tx.Tx())
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to load projects: %w", err)
	}

	// Collect all OVN networks across all projects.
	type ovnNetwork struct {
		n           network.Network
		projectName string
		networkName string
	}

	var ovnNetworks []ovnNetwork

	for _, projectName := range projectNames {
		var networkNames []string

		err := s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
			networkNames, err = tx.GetCreatedNetworkNamesByProject(ctx, projectName)

			return err
		})
		if err != nil {
			return fmt.Errorf("Failed to load networks for project %q: %w", projectName, err)
		}

		for _, networkName := range networkNames {
			// Load the network struct.
			n, err := network.LoadByName(s, projectName, networkName)
			if err != nil {
				return fmt.Errorf("Failed to load network %q in project %q: %w", networkName, projectName, err)
			}

			// Skip non-OVN networks.
			if n.DBType() != db.NetworkTypeOVN {
				continue
			}

			ovnNetworks = append(ovnNetworks, ovnNetwork{n: n, projectName: projectName, networkName: networkName})
		}
	}

	// Restart networks concurrently with one concurrent start per two runtime threads.
	numParallel := max(runtime.NumCPU()/2, 1)

	group := new(errgroup.Group)
	group.SetLimit(numParallel)

	for _, ovnNet := range ovnNetworks {
		group.Go(func() error {
			err := ovnNet.n.Start()
			if err != nil {
				return fmt.Errorf("Failed to restart network %q in project %q: %w", ovnNet.networkName, ovnNet.projectName, err)
			}

			return nil
		})
	}

	return group.Wait()
}

// swagger:operation GET /1.0/networks/{name}/state networks networks_state_get
//
//	Get the network state
//
//	Returns the current network state information.
//
//	---
//	produces:
//	  - application/json
//	parameters:
//	  - in: path
//	    name: name
//	    description: Network name
//	    type: string
//	    required: true
//	  - in: query
//	    name: project
//	    description: Project name
//	    type: string
//	    x-example: default
//	  - in: query
//	    name: target
//	    description: Cluster member name
//	    type: string
//	    x-example: server01
//	responses:
//	  "200":
//	    description: API endpoints
//	    schema:
//	      type: object
//	      description: Sync response
//	      properties:
//	        type:
//	          type: string
//	          description: Response type
//	          example: sync
//	        status:
//	          type: string
//	          description: Status description
//	          example: Success
//	        status_code:
//	          type: integer
//	          description: Status code
//	          example: 200
//	        metadata:
//	          $ref: "#/definitions/NetworkState"
//	  "400":
//	    $ref: "#/responses/BadRequest"
//	  "403":
//	    $ref: "#/responses/Forbidden"
//	  "404":
//	    $ref: "#/responses/NotFound"
//	  "409":
//	    $ref: "#/responses/Conflict"
//	  "500":
//	    $ref: "#/responses/InternalServerError"
func networkStateGet(d *Daemon, r *http.Request) response.Response {
	s := d.State()

	// If a target was specified, forward the request to the relevant node.
	resp := forwardedResponseIfTargetIsRemote(s, r)
	if resp != nil {
		return resp
	}

	networkName, err := pathVar(r, "networkName")
	if err != nil {
		return response.SmartError(err)
	}

	projectName, reqProject, err := project.NetworkProjectForName(s.DB.Cluster, request.ProjectParam(r), networkName)
	if err != nil {
		return response.SmartError(err)
	}

	n, err := network.LoadByName(s, projectName, networkName)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return response.SmartError(fmt.Errorf("Failed loading network: %w", err))
	}

	// Check if project allows access to network.
	ok, err := canAccessNetwork(s, r, projectName, []*api.Project{reqProject}, networkName, n != nil)
	if err != nil {
		return response.SmartError(err)
	}

	if !ok {
		return response.NotFound(errors.New("Network not found"))
	}

	var networkState *api.NetworkState
	if n != nil {
		networkState, err = n.State()
		if err != nil {
			return response.SmartError(err)
		}

		// Add the counters of the other cluster members.
		if n.Type() == "ovn" && s.ServerClustered && !isClusterNotification(r) {
			err = networkStateMergeClusterCounters(s, n, networkState)
			if err != nil {
				return response.SmartError(err)
			}
		}
	} else {
		networkState, err = resources.GetNetworkState(networkName)
		if err != nil {
			return response.SmartError(err)
		}
	}

	return response.SyncResponse(true, networkState)
}

// networkStateMergeClusterCounters adds the other members' counters to the state.
func networkStateMergeClusterCounters(s *state.State, n network.Network, networkState *api.NetworkState) error {
	notifier, err := cluster.NewNotifier(s, s.Endpoints.NetworkCert(), s.ServerCert(), cluster.NotifyAlive)
	if err != nil {
		return err
	}

	var mu sync.Mutex

	return notifier(func(client incus.InstanceServer) error {
		remoteState, err := client.UseProject(n.Project()).GetNetworkState(n.Name())
		if err != nil {
			return err
		}

		if remoteState.Counters == nil {
			return nil
		}

		mu.Lock()
		defer mu.Unlock()

		if networkState.Counters == nil {
			networkState.Counters = &api.NetworkStateCounters{}
		}

		networkState.Counters.BytesReceived += remoteState.Counters.BytesReceived
		networkState.Counters.BytesSent += remoteState.Counters.BytesSent
		networkState.Counters.PacketsReceived += remoteState.Counters.PacketsReceived
		networkState.Counters.PacketsSent += remoteState.Counters.PacketsSent

		return nil
	})
}
