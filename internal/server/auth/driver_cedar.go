package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"

	"github.com/cedar-policy/cedar-go"

	"github.com/lxc/incus/v7/internal/server/certificate"
	"github.com/lxc/incus/v7/shared/api"
)

const (
	cedarNamespace = "Incus::"
	cedarAction    = cedar.EntityType(cedarNamespace + "Action")
	cedarUser      = cedar.EntityType(cedarNamespace + "User")
	cedarCert      = cedar.EntityType(cedarNamespace + "Certificate")
)

// ValidateCedarPolicy validates a Cedar policy document.
func ValidateCedarPolicy(value string) error {
	_, err := cedar.NewPolicySetFromBytes("authorization.cedar.policy", []byte(value))
	if err != nil {
		return fmt.Errorf("Invalid Cedar policy: %w", err)
	}

	return nil
}

// ValidateCedarEntities validates a Cedar entities JSON document.
func ValidateCedarEntities(value string) error {
	var entities cedar.EntityMap
	err := json.Unmarshal([]byte(value), &entities)
	if err != nil {
		return fmt.Errorf("Invalid Cedar entities JSON: %w", err)
	}

	return nil
}

// Cedar represents a Cedar policy authorizer.
type Cedar struct {
	commonAuthorizer

	certificates  *certificate.Cache
	tlsIdentifier string

	mu             sync.RWMutex
	policies       *cedar.PolicySet
	staticEntities cedar.EntityMap
	resources      cedar.EntityMap
	instanceTags   map[Object][]string
}

func (c *Cedar) load(_ context.Context, certificateCache *certificate.Cache, opts Opts) error {
	c.certificates = certificateCache
	c.staticEntities = cedar.EntityMap{}
	c.resources = cedar.EntityMap{}
	c.instanceTags = map[Object][]string{}

	if opts.config == nil {
		return errors.New("Missing Cedar configuration")
	}

	policyVal, ok := opts.config["authorization.cedar.policy"]
	if !ok || policyVal == nil {
		return errors.New("Missing Cedar policy")
	}

	policyStr, ok := policyVal.(string)
	if !ok || policyStr == "" {
		return errors.New("Missing Cedar policy")
	}

	policies, err := cedar.NewPolicySetFromBytes("authorization.cedar.policy", []byte(policyStr))
	if err != nil {
		return fmt.Errorf("Failed parsing Cedar policy: %w", err)
	}

	c.policies = policies

	entitiesVal, ok := opts.config["authorization.cedar.entities"]
	if ok && entitiesVal != nil {
		entitiesStr, ok := entitiesVal.(string)
		if !ok {
			return errors.New("Invalid Cedar entities configuration")
		}

		if entitiesStr != "" {
			var staticEntities cedar.EntityMap
			err = json.Unmarshal([]byte(entitiesStr), &staticEntities)
			if err != nil {
				return fmt.Errorf("Failed parsing Cedar entities: %w", err)
			}

			c.staticEntities = staticEntities
		}
	}

	tlsIDVal, ok := opts.config["authorization.cedar.tls.identifier"]
	if ok && tlsIDVal != nil {
		tlsIDStr, ok := tlsIDVal.(string)
		if !ok {
			return errors.New("Invalid Cedar TLS identifier configuration")
		}

		c.tlsIdentifier = tlsIDStr
	}

	if c.tlsIdentifier == "" {
		c.tlsIdentifier = "name"
	}

	c.ensureServerEntityLocked()

	if opts.resourcesFunc != nil {
		resources, err := opts.resourcesFunc()
		if err != nil {
			return fmt.Errorf("Failed loading initial resources for Cedar: %w", err)
		}

		if resources != nil {
			c.syncResourcesLocked(resources)
		}
	}

	return nil
}

func cedarObjectUID(object Object) cedar.EntityUID {
	objType, id, _ := strings.Cut(object.String(), objectTypeDelimiter)
	return cedar.NewEntityUID(cedar.EntityType(cedarNamespace+objType), cedar.String(id))
}

func cedarServerUID() cedar.EntityUID {
	return cedarObjectUID(ObjectServer())
}

func (c *Cedar) ensureServerEntityLocked() {
	uid := cedarServerUID()
	c.resources[uid] = cedar.Entity{
		UID:        uid,
		Parents:    cedar.NewEntityUIDSet(),
		Attributes: cedar.NewRecord(cedar.RecordMap{}),
	}
}

func (c *Cedar) buildResourceEntity(object Object, tags []string) cedar.Entity {
	uid := cedarObjectUID(object)
	var parentUIDs []cedar.EntityUID
	attrs := cedar.RecordMap{}

	project := object.Project()
	if object.Type() == ObjectTypeProject {
		parentUIDs = append(parentUIDs, cedarServerUID())
	} else if project != "" {
		parentUIDs = append(parentUIDs, cedarObjectUID(ObjectProject(project)))
		attrs["project"] = cedar.String(project)
	} else if object.Type() != ObjectTypeServer {
		parentUIDs = append(parentUIDs, cedarServerUID())
	}

	parents := cedar.NewEntityUIDSet(parentUIDs...)

	elements := object.Elements()
	if len(elements) > 0 {
		attrs["name"] = cedar.String(elements[len(elements)-1])
	}

	if object.Type() == ObjectTypeInstance {
		tagVals := make([]cedar.Value, 0, len(tags))
		for _, tag := range tags {
			tagVals = append(tagVals, cedar.String(tag))
		}

		attrs["tags"] = cedar.NewSet(tagVals...)
	}

	return cedar.Entity{
		UID:        uid,
		Parents:    parents,
		Attributes: cedar.NewRecord(attrs),
	}
}

func (c *Cedar) addObjectLocked(object Object) {
	var tags []string
	if object.Type() == ObjectTypeInstance {
		tags = c.instanceTags[object]
	}

	entity := c.buildResourceEntity(object, tags)
	c.resources[entity.UID] = entity
}

func (c *Cedar) deleteObjectLocked(object Object) {
	delete(c.resources, cedarObjectUID(object))
	if object.Type() == ObjectTypeInstance {
		delete(c.instanceTags, object)
	}
}

func (c *Cedar) syncResourcesLocked(resources *Resources) {
	c.ensureServerEntityLocked()

	for _, obj := range resources.ProjectObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.CertificateObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.StoragePoolObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.ImageObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.ImageAliasObjects {
		c.addObjectLocked(obj)
	}

	for obj, tags := range resources.InstanceSecurityTags {
		c.instanceTags[obj] = append([]string(nil), tags...)
	}

	for _, obj := range resources.InstanceObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.NetworkObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.NetworkACLObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.NetworkAddressSetObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.NetworkIntegrationObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.NetworkZoneObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.ProfileObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.StoragePoolVolumeObjects {
		c.addObjectLocked(obj)
	}

	for _, obj := range resources.StorageBucketObjects {
		c.addObjectLocked(obj)
	}
}

func (c *Cedar) principalForRequest(details *requestDetails) cedar.EntityUID {
	username := details.username()
	protocol := details.authenticationProtocol()

	if protocol == api.AuthenticationMethodTLS {
		if c.tlsIdentifier == "name" && c.certificates != nil {
			cert := c.certificates.GetAPICertificate(username)
			if cert != nil && cert.Name != "" {
				username = cert.Name
			}
		}

		return cedar.NewEntityUID(cedarCert, cedar.String(username))
	}

	return cedar.NewEntityUID(cedarUser, cedar.String(username))
}

func toCedarValue(v any) (cedar.Value, bool) {
	switch val := v.(type) {
	case string:
		return cedar.String(val), true
	case bool:
		return cedar.Boolean(val), true
	case int:
		return cedar.Long(val), true
	case int64:
		return cedar.Long(val), true
	case float64:
		return cedar.Long(int64(val)), true
	case []string:
		items := make([]cedar.Value, 0, len(val))
		for _, item := range val {
			items = append(items, cedar.String(item))
		}

		return cedar.NewSet(items...), true
	case []any:
		items := make([]cedar.Value, 0, len(val))
		for _, item := range val {
			cv, ok := toCedarValue(item)
			if ok {
				items = append(items, cv)
			}
		}

		return cedar.NewSet(items...), true
	case map[string]any:
		rec := cedar.RecordMap{}
		for k, item := range val {
			cv, ok := toCedarValue(item)
			if ok {
				rec[cedar.String(k)] = cv
			}
		}

		return cedar.NewRecord(rec), true
	default:
		return nil, false
	}
}

func contextForRequest(details *requestDetails) cedar.Record {
	actual := details.actualDetails()

	claimsMap := cedar.RecordMap{}
	for k, v := range actual.Claims {
		cv, ok := toCedarValue(v)
		if ok {
			claimsMap[cedar.String(k)] = cv
		}
	}

	return cedar.NewRecord(cedar.RecordMap{
		"protocol":     cedar.String(actual.Protocol),
		"username":     cedar.String(actual.Username),
		"project":      cedar.String(actual.ProjectName),
		"all_projects": cedar.Boolean(actual.IsAllProjectsRequest),
		"method":       cedar.String(actual.Method),
		"path":         cedar.String(actual.Path),
		"url":          cedar.String(actual.URL),
		"claims":       cedar.NewRecord(claimsMap),
	})
}

func (c *Cedar) entitiesSnapshotLocked(object Object) cedar.EntityMap {
	combined := make(cedar.EntityMap, len(c.staticEntities)+len(c.resources)+2)
	maps.Copy(combined, c.staticEntities)
	maps.Copy(combined, c.resources)

	uid := cedarObjectUID(object)
	_, exists := combined[uid]
	if !exists {
		project := object.Project()
		if project != "" {
			projObj := ObjectProject(project)
			projUID := cedarObjectUID(projObj)
			_, projExists := combined[projUID]
			if !projExists {
				combined[projUID] = c.buildResourceEntity(projObj, nil)
			}
		}

		combined[uid] = c.buildResourceEntity(object, c.instanceTags[object])
	}

	return combined
}

// CheckPermission returns an error if the user does not have the given Entitlement on the given Object.
func (c *Cedar) CheckPermission(_ context.Context, r *http.Request, object Object, entitlement Entitlement) error {
	details, err := c.requestDetails(r)
	if err != nil {
		return api.StatusErrorf(http.StatusForbidden, "Failed to extract request details: %v", err)
	}

	if details.isInternalOrUnix() {
		return nil
	}

	req := cedar.Request{
		Principal: c.principalForRequest(details),
		Action:    cedar.NewEntityUID(cedarAction, cedar.String(entitlement)),
		Resource:  cedarObjectUID(object),
		Context:   contextForRequest(details),
	}

	c.mu.RLock()
	entities := c.entitiesSnapshotLocked(object)
	decision, _ := cedar.Authorize(c.policies, entities, req)
	c.mu.RUnlock()

	if decision == cedar.Allow {
		return nil
	}

	return api.StatusErrorf(http.StatusForbidden, "User does not have entitlement %q on object %q", entitlement, object)
}

// GetPermissionChecker returns a function that can be used to check whether a user has the required entitlement on an object.
func (c *Cedar) GetPermissionChecker(_ context.Context, r *http.Request, entitlement Entitlement, _ ObjectType) (PermissionChecker, error) {
	details, err := c.requestDetails(r)
	if err != nil {
		return nil, api.StatusErrorf(http.StatusForbidden, "Failed to extract request details: %v", err)
	}

	if details.isInternalOrUnix() {
		return func(_ Object) bool { return true }, nil
	}

	principal := c.principalForRequest(details)
	action := cedar.NewEntityUID(cedarAction, cedar.String(entitlement))
	reqCtx := contextForRequest(details)

	return func(object Object) bool {
		req := cedar.Request{
			Principal: principal,
			Action:    action,
			Resource:  cedarObjectUID(object),
			Context:   reqCtx,
		}

		c.mu.RLock()
		entities := c.entitiesSnapshotLocked(object)
		decision, _ := cedar.Authorize(c.policies, entities, req)
		c.mu.RUnlock()

		return decision == cedar.Allow
	}, nil
}

// AddProject records a project entity.
func (c *Cedar) AddProject(_ context.Context, _ int64, projectName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectProject(projectName))
	return nil
}

// DeleteProject removes a project entity.
func (c *Cedar) DeleteProject(_ context.Context, _ int64, projectName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectProject(projectName))
	return nil
}

// RenameProject renames a project entity.
func (c *Cedar) RenameProject(_ context.Context, _ int64, oldName string, newName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectProject(oldName))
	c.addObjectLocked(ObjectProject(newName))
	return nil
}

// AddCertificate records a certificate entity.
func (c *Cedar) AddCertificate(_ context.Context, fingerprint string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectCertificate(fingerprint))
	return nil
}

// DeleteCertificate removes a certificate entity.
func (c *Cedar) DeleteCertificate(_ context.Context, fingerprint string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectCertificate(fingerprint))
	return nil
}

// AddStoragePool records a storage pool entity.
func (c *Cedar) AddStoragePool(_ context.Context, storagePoolName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectStoragePool(storagePoolName))
	return nil
}

// DeleteStoragePool removes a storage pool entity.
func (c *Cedar) DeleteStoragePool(_ context.Context, storagePoolName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectStoragePool(storagePoolName))
	return nil
}

// AddImage records an image entity.
func (c *Cedar) AddImage(_ context.Context, projectName string, fingerprint string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectImage(projectName, fingerprint))
	return nil
}

// DeleteImage removes an image entity.
func (c *Cedar) DeleteImage(_ context.Context, projectName string, fingerprint string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectImage(projectName, fingerprint))
	return nil
}

// AddImageAlias records an image alias entity.
func (c *Cedar) AddImageAlias(_ context.Context, projectName string, imageAliasName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectImageAlias(projectName, imageAliasName))
	return nil
}

// DeleteImageAlias removes an image alias entity.
func (c *Cedar) DeleteImageAlias(_ context.Context, projectName string, imageAliasName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectImageAlias(projectName, imageAliasName))
	return nil
}

// RenameImageAlias renames an image alias entity.
func (c *Cedar) RenameImageAlias(_ context.Context, projectName string, oldAliasName string, newAliasName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectImageAlias(projectName, oldAliasName))
	c.addObjectLocked(ObjectImageAlias(projectName, newAliasName))
	return nil
}

// AddInstance records an instance entity.
func (c *Cedar) AddInstance(_ context.Context, projectName string, instanceName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectInstance(projectName, instanceName))
	return nil
}

// DeleteInstance removes an instance entity.
func (c *Cedar) DeleteInstance(_ context.Context, projectName string, instanceName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectInstance(projectName, instanceName))
	return nil
}

// RenameInstance renames an instance entity and preserves its security tags.
func (c *Cedar) RenameInstance(_ context.Context, projectName string, oldInstanceName string, newInstanceName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	oldObj := ObjectInstance(projectName, oldInstanceName)
	newObj := ObjectInstance(projectName, newInstanceName)
	tags := c.instanceTags[oldObj]

	c.deleteObjectLocked(oldObj)
	if len(tags) > 0 {
		c.instanceTags[newObj] = tags
	}

	c.addObjectLocked(newObj)
	return nil
}

// SetInstanceSecurityTags updates the security tags attribute on an instance entity.
func (c *Cedar) SetInstanceSecurityTags(_ context.Context, projectName string, instanceName string, tags []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	obj := ObjectInstance(projectName, instanceName)
	if len(tags) == 0 {
		delete(c.instanceTags, obj)
	} else {
		c.instanceTags[obj] = append([]string(nil), tags...)
	}

	c.addObjectLocked(obj)
	return nil
}

// AddNetwork records a network entity.
func (c *Cedar) AddNetwork(_ context.Context, projectName string, networkName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectNetwork(projectName, networkName))
	return nil
}

// DeleteNetwork removes a network entity.
func (c *Cedar) DeleteNetwork(_ context.Context, projectName string, networkName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetwork(projectName, networkName))
	return nil
}

// RenameNetwork renames a network entity.
func (c *Cedar) RenameNetwork(_ context.Context, projectName string, oldNetworkName string, newNetworkName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetwork(projectName, oldNetworkName))
	c.addObjectLocked(ObjectNetwork(projectName, newNetworkName))
	return nil
}

// AddNetworkZone records a network zone entity.
func (c *Cedar) AddNetworkZone(_ context.Context, projectName string, networkZoneName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectNetworkZone(projectName, networkZoneName))
	return nil
}

// DeleteNetworkZone removes a network zone entity.
func (c *Cedar) DeleteNetworkZone(_ context.Context, projectName string, networkZoneName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkZone(projectName, networkZoneName))
	return nil
}

// AddNetworkIntegration records a network integration entity.
func (c *Cedar) AddNetworkIntegration(_ context.Context, networkIntegrationName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectNetworkIntegration(networkIntegrationName))
	return nil
}

// DeleteNetworkIntegration removes a network integration entity.
func (c *Cedar) DeleteNetworkIntegration(_ context.Context, networkIntegrationName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkIntegration(networkIntegrationName))
	return nil
}

// RenameNetworkIntegration renames a network integration entity.
func (c *Cedar) RenameNetworkIntegration(_ context.Context, oldNetworkIntegrationName string, newNetworkIntegrationName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkIntegration(oldNetworkIntegrationName))
	c.addObjectLocked(ObjectNetworkIntegration(newNetworkIntegrationName))
	return nil
}

// AddNetworkACL records a network ACL entity.
func (c *Cedar) AddNetworkACL(_ context.Context, projectName string, networkACLName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectNetworkACL(projectName, networkACLName))
	return nil
}

// DeleteNetworkACL removes a network ACL entity.
func (c *Cedar) DeleteNetworkACL(_ context.Context, projectName string, networkACLName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkACL(projectName, networkACLName))
	return nil
}

// RenameNetworkACL renames a network ACL entity.
func (c *Cedar) RenameNetworkACL(_ context.Context, projectName string, oldNetworkACLName string, newNetworkACLName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkACL(projectName, oldNetworkACLName))
	c.addObjectLocked(ObjectNetworkACL(projectName, newNetworkACLName))
	return nil
}

// AddNetworkAddressSet records a network address set entity.
func (c *Cedar) AddNetworkAddressSet(_ context.Context, projectName string, networkAddressSetName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectNetworkAddressSet(projectName, networkAddressSetName))
	return nil
}

// DeleteNetworkAddressSet removes a network address set entity.
func (c *Cedar) DeleteNetworkAddressSet(_ context.Context, projectName string, networkAddressSetName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkAddressSet(projectName, networkAddressSetName))
	return nil
}

// RenameNetworkAddressSet renames a network address set entity.
func (c *Cedar) RenameNetworkAddressSet(_ context.Context, projectName string, oldNetworkAddressSetName string, newNetworkAddressSetName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectNetworkAddressSet(projectName, oldNetworkAddressSetName))
	c.addObjectLocked(ObjectNetworkAddressSet(projectName, newNetworkAddressSetName))
	return nil
}

// AddProfile records a profile entity.
func (c *Cedar) AddProfile(_ context.Context, projectName string, profileName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectProfile(projectName, profileName))
	return nil
}

// DeleteProfile removes a profile entity.
func (c *Cedar) DeleteProfile(_ context.Context, projectName string, profileName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectProfile(projectName, profileName))
	return nil
}

// RenameProfile renames a profile entity.
func (c *Cedar) RenameProfile(_ context.Context, projectName string, oldProfileName string, newProfileName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectProfile(projectName, oldProfileName))
	c.addObjectLocked(ObjectProfile(projectName, newProfileName))
	return nil
}

// AddStoragePoolVolume records a storage volume entity.
func (c *Cedar) AddStoragePoolVolume(_ context.Context, projectName string, storagePoolName string, storageVolumeType string, storageVolumeName string, storageVolumeLocation string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectStorageVolume(projectName, storagePoolName, storageVolumeType, storageVolumeName, storageVolumeLocation))
	return nil
}

// DeleteStoragePoolVolume removes a storage volume entity.
func (c *Cedar) DeleteStoragePoolVolume(_ context.Context, projectName string, storagePoolName string, storageVolumeType string, storageVolumeName string, storageVolumeLocation string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectStorageVolume(projectName, storagePoolName, storageVolumeType, storageVolumeName, storageVolumeLocation))
	return nil
}

// RenameStoragePoolVolume renames a storage volume entity.
func (c *Cedar) RenameStoragePoolVolume(_ context.Context, projectName string, storagePoolName string, storageVolumeType string, oldStorageVolumeName string, newStorageVolumeName string, storageVolumeLocation string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectStorageVolume(projectName, storagePoolName, storageVolumeType, oldStorageVolumeName, storageVolumeLocation))
	c.addObjectLocked(ObjectStorageVolume(projectName, storagePoolName, storageVolumeType, newStorageVolumeName, storageVolumeLocation))
	return nil
}

// AddStorageBucket records a storage bucket entity.
func (c *Cedar) AddStorageBucket(_ context.Context, projectName string, storagePoolName string, storageBucketName string, storageBucketLocation string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addObjectLocked(ObjectStorageBucket(projectName, storagePoolName, storageBucketName, storageBucketLocation))
	return nil
}

// DeleteStorageBucket removes a storage bucket entity.
func (c *Cedar) DeleteStorageBucket(_ context.Context, projectName string, storagePoolName string, storageBucketName string, storageBucketLocation string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteObjectLocked(ObjectStorageBucket(projectName, storagePoolName, storageBucketName, storageBucketLocation))
	return nil
}

// GetInstanceAccess returns the list of entities who have access to the instance.
func (c *Cedar) GetInstanceAccess(_ context.Context, _ string, _ string) (*api.Access, error) {
	return &api.Access{}, nil
}

// GetProjectAccess returns the list of entities who have access to the project.
func (c *Cedar) GetProjectAccess(_ context.Context, _ string) (*api.Access, error) {
	return &api.Access{}, nil
}
