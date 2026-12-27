package zone

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	incus "github.com/lxc/incus/v7/client"
	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/cluster"
	"github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/network"
	"github.com/lxc/incus/v7/internal/server/state"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	"github.com/lxc/incus/v7/internal/version"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

// zone represents a Network zone.
type zone struct {
	logger      logger.Logger
	state       *state.State
	id          int64
	projectName string
	info        *api.NetworkZone
}

// init initialize internal variables.
func (d *zone) init(s *state.State, id int64, projectName string, info *api.NetworkZone) {
	if info == nil {
		d.info = &api.NetworkZone{}
	} else {
		d.info = info
	}

	d.logger = logger.AddContext(logger.Ctx{"project": projectName, "networkzone": d.info.Name})
	d.id = id
	d.projectName = projectName
	d.state = s

	if d.info.Config == nil {
		d.info.Config = make(map[string]string)
	}
}

// ID returns the Network zone ID.
func (d *zone) ID() int64 {
	return d.id
}

// Project returns the project name.
func (d *zone) Project() string {
	return d.projectName
}

// Info returns copy of internal info for the Network zone.
func (d *zone) Info() *api.NetworkZone {
	// Copy internal info to prevent modification externally.
	info := api.NetworkZone{}
	info.Name = d.info.Name
	info.Description = d.info.Description
	info.Config = localUtil.CopyConfig(d.info.Config)
	info.UsedBy = nil // To indicate its not populated (use Usedby() function to populate).

	return &info
}

// networkUsesZone indicates if the network uses the zone based on its config.
func (d *zone) networkUsesZone(netConfig map[string]string) bool {
	for _, key := range []string{"dns.zone.forward", "dns.zone.reverse.ipv4", "dns.zone.reverse.ipv6"} {
		zoneNames := util.SplitNTrimSpace(netConfig[key], ",", -1, true)
		if slices.Contains(zoneNames, d.info.Name) {
			return true
		}
	}

	return false
}

// usedBy returns a list of API endpoints referencing this zone.
// If firstOnly is true then search stops at first result.
func (d *zone) usedBy(firstOnly bool) ([]string, error) {
	usedBy := []string{}

	err := d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Find networks using the zone (networks can use zones from other projects).
		projectNetworks, err := tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed to load all networks: %w", err)
		}

		for netProjectName, networks := range projectNetworks {
			for _, netInfo := range networks {
				// Check if the network is using this zone.
				if !d.networkUsesZone(netInfo.Config) {
					continue
				}

				u := api.NewURL().Path(version.APIVersion, "networks", netInfo.Name).Project(netProjectName)
				usedBy = append(usedBy, u.String())
				if firstOnly {
					return nil
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Keep the order stable.
	slices.Sort(usedBy)

	return usedBy, nil
}

// UsedBy returns a list of API endpoints referencing this zone.
func (d *zone) UsedBy() ([]string, error) {
	return d.usedBy(false)
}

// isUsed returns whether or not the zone is in use.
func (d *zone) isUsed() (bool, error) {
	usedBy, err := d.usedBy(true)
	if err != nil {
		return false, err
	}

	return len(usedBy) > 0, nil
}

// Etag returns the values used for etag generation.
func (d *zone) Etag() []any {
	return []any{d.info.Name, d.info.Description, d.info.Config}
}

// validateContact checks a contact, which may be written as an e-mail address.
func validateContact(contact string) error {
	return validateDomainName(strings.Replace(contact, "@", ".", 1))
}

// validateDomainName checks that every label of a name fits on a zone file line.
func validateDomainName(name string) error {
	for label := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		if label == "*" {
			continue
		}

		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("Invalid DNS name %q", name)
		}

		for _, r := range label {
			if r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
				return fmt.Errorf("Invalid DNS name %q", name)
			}
		}
	}

	return nil
}

// validateName checks name is valid.
func (d *zone) validateName(name string) error {
	// Allow root records.
	if name == "@" {
		return nil
	}

	err := validateDomainName(name)
	if err != nil {
		return err
	}

	// Allow wildcards.
	name = strings.TrimPrefix(name, "*.")

	// Allow underscore prefix (SRV, TXT and other service records).
	name = strings.TrimPrefix(name, "_")

	return validate.IsAPIName(name, false)
}

// validateConfig checks the config and rules are valid.
func (d *zone) validateConfig(info *api.NetworkZonePut) error {
	rules := map[string]func(value string) error{}

	// Regular config keys.

	// gendoc:generate(entity=network_zone, group=common, key=dns.nameservers)
	//
	// ---
	//  type: string set
	//  required: no
	//  shortdesc: Comma-separated list of DNS server FQDNs (for NS records)
	rules["dns.nameservers"] = validate.Optional(validate.IsListOf(validateDomainName))

	// gendoc:generate(entity=network_zone, group=common, key=dns.contact)
	//
	// ---
	//  type: string
	//  required: no
	//  shortdesc: Admin contact email for DNS server
	rules["dns.contact"] = validate.Optional(validateContact)

	// gendoc:generate(entity=network_zone, group=common, key=network.nat)
	//
	// ---
	//  type: bool
	//  required: no
	//  defaultdesc: `true`
	//  shortdesc: Whether to generate records for NAT-ed subnets
	rules["network.nat"] = validate.Optional(validate.IsBool)

	// Validate peer config.
	for k := range info.Config {
		if !strings.HasPrefix(k, "peers.") {
			continue
		}

		// Validate remote name in key.
		fields := strings.Split(k, ".")
		if len(fields) != 3 {
			return fmt.Errorf("Invalid network zone configuration key %q", k)
		}

		peerKey := fields[2]

		// Add the correct validation rule for the dynamic field based on last part of key.
		switch peerKey {
		case "address":
			// gendoc:generate(entity=network_zone, group=common, key=peers.NAME.address)
			//
			// ---
			//  type: string
			//  required: no
			//  shortdesc: IP address of a DNS server
			rules[k] = validate.Optional(validate.IsNetworkAddress)
		case "key":
			// gendoc:generate(entity=network_zone, group=common, key=peers.NAME.key)
			//
			// ---
			//  type: string
			//  required: no
			//  shortdesc: TSIG key for the server
			rules[k] = validate.Optional(validate.IsAny)
		}
	}

	// gendoc:generate(entity=network_zone, group=common, key=user.*)
	//
	// ---
	//  type: string
	//  required: no
	//  shortdesc: User-provided free-form key/value pairs
	err := d.validateConfigMap(info.Config, rules)
	if err != nil {
		return err
	}

	return nil
}

// validateConfigMap checks zone config map against rules.
func (d *zone) validateConfigMap(config map[string]string, rules map[string]func(value string) error) error {
	checkedFields := map[string]struct{}{}

	// Run the validator against each field.
	for k, validator := range rules {
		checkedFields[k] = struct{}{} // Mark field as checked.
		err := validator(config[k])
		if err != nil {
			return fmt.Errorf("Invalid value for config option %q: %w", k, err)
		}
	}

	// Look for any unchecked fields, as these are unknown fields and validation should fail.
	for k := range config {
		_, checked := checkedFields[k]
		if checked {
			continue
		}

		// User keys are not validated.
		if internalInstance.IsUserConfig(k) {
			continue
		}

		return fmt.Errorf("Invalid config option %q", k)
	}

	return nil
}

// peerKeyNames returns the TSIG key names of the peers in the supplied zone config.
func peerKeyNames(zoneName string, config map[string]string) []string {
	names := []string{}

	for k, v := range config {
		fields := strings.Split(k, ".")
		if len(fields) != 3 || fields[0] != "peers" || fields[2] != "key" || v == "" {
			continue
		}

		// Same format as the DNS server uses to look up the secrets.
		names = append(names, fmt.Sprintf("%s_%s.", zoneName, fields[1]))
	}

	return names
}

// validatePeerKeyNames checks that none of the zone's TSIG key names is also used by another zone.
func validatePeerKeyNames(ctx context.Context, tx *db.ClusterTx, zoneName string, config map[string]string) error {
	keyNames := peerKeyNames(zoneName, config)
	if len(keyNames) == 0 {
		return nil
	}

	zones, err := dbCluster.GetNetworkZones(ctx, tx.Tx())
	if err != nil {
		return fmt.Errorf("Failed loading network zones: %w", err)
	}

	for _, zone := range zones {
		if zone.Name == zoneName {
			continue
		}

		zoneConfig, err := dbCluster.GetNetworkZoneConfig(ctx, tx.Tx(), zone.ID)
		if err != nil {
			return fmt.Errorf("Failed loading network zone config: %w", err)
		}

		for _, keyName := range peerKeyNames(zone.Name, zoneConfig) {
			if slices.Contains(keyNames, keyName) {
				return api.StatusErrorf(http.StatusConflict, "TSIG key name %q is already used by another network zone", keyName)
			}
		}
	}

	return nil
}

// Update applies the supplied config to the zone.
func (d *zone) Update(config *api.NetworkZonePut, clientType request.ClientType, ifMatch string) error {
	err := d.validateConfig(config)
	if err != nil {
		return err
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Update the database and notify the rest of the cluster.
	if clientType == request.ClientTypeNormal {
		oldConfig := d.info.NetworkZonePut

		// Update database.
		err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Re-check the ETag now, the zone may have been updated since it was loaded.
			if ifMatch != "" {
				zones, err := dbCluster.GetNetworkZones(ctx, tx.Tx(), dbCluster.NetworkZoneFilter{Project: &d.projectName, Name: &d.info.Name})
				if err != nil {
					return err
				}

				if len(zones) == 0 {
					return api.StatusErrorf(http.StatusNotFound, "Network zone not found")
				}

				current, err := zones[0].ToAPI(ctx, tx.Tx())
				if err != nil {
					return err
				}

				// Match what init does to the loaded zone.
				if current.Config == nil {
					current.Config = make(map[string]string)
				}

				err = localUtil.EtagCompare(ifMatch, []any{current.Name, current.Description, current.Config})
				if err != nil {
					return err
				}
			}

			// Check that the TSIG key names don't conflict with another zone.
			err := validatePeerKeyNames(ctx, tx, d.info.Name, config.Config)
			if err != nil {
				return err
			}

			dbZone := dbCluster.NetworkZone{
				ID:          int(d.id),
				Project:     d.projectName,
				Name:        d.info.Name,
				Description: config.Description,
			}

			err = dbCluster.UpdateNetworkZone(ctx, tx.Tx(), dbZone.Project, dbZone.Name, dbZone)
			if err != nil {
				return err
			}

			err = dbCluster.CheckLimits(ctx, tx.Tx(), "networks_zones", "network_zone", int64(dbZone.ID), config.Config, nil)
			if err != nil {
				return err
			}

			err = dbCluster.UpdateNetworkZoneConfig(ctx, tx.Tx(), int64(dbZone.ID), config.Config)
			if err != nil {
				return err
			}

			return nil
		})
		if err != nil {
			return err
		}

		// Apply changes internally and reinitialize.
		d.info.NetworkZonePut = *config
		d.init(d.state, d.id, d.projectName, d.info)

		reverter.Add(func() {
			_ = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				dbZone := dbCluster.NetworkZone{
					ID:          int(d.id),
					Project:     d.projectName,
					Name:        d.info.Name,
					Description: oldConfig.Description,
				}

				err := dbCluster.UpdateNetworkZone(ctx, tx.Tx(), dbZone.Project, dbZone.Name, dbZone)
				if err != nil {
					return err
				}

				err = dbCluster.UpdateNetworkZoneConfig(ctx, tx.Tx(), int64(dbZone.ID), oldConfig.Config)
				if err != nil {
					return err
				}

				return nil
			})
			d.info.NetworkZonePut = oldConfig
			d.init(d.state, d.id, d.projectName, d.info)
		})

		// Notify the online members, the others reload the TSIG entries on startup.
		notifier, err := cluster.NewNotifier(d.state, d.state.Endpoints.NetworkCert(), d.state.ServerCert(), cluster.NotifyAlive)
		if err != nil {
			return err
		}

		err = notifier(func(client incus.InstanceServer) error {
			return client.UseProject(d.projectName).UpdateNetworkZone(d.info.Name, d.info.NetworkZonePut, "")
		})
		if err != nil {
			return err
		}
	}

	// Trigger a refresh of the TSIG entries.
	err = d.state.DNS.UpdateTSIG()
	if err != nil {
		return err
	}

	// Notify the DNS peers of the zone change.
	if clientType == request.ClientTypeNormal {
		d.state.DNS.NotifyZone(d.info.Name)
	}

	reverter.Success()
	return nil
}

// Delete deletes the zone.
func (d *zone) Delete() error {
	isUsed, err := d.isUsed()
	if err != nil {
		return err
	}

	if isUsed {
		return errors.New("Cannot delete a zone that is in use")
	}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Delete the database record.
		err = dbCluster.DeleteNetworkZone(ctx, tx.Tx(), int(d.id))

		return err
	})
	if err != nil {
		return err
	}

	// Trigger a refresh of the TSIG entries.
	err = d.state.DNS.UpdateTSIG()
	if err != nil {
		return err
	}

	return nil
}

// Content returns the DNS zone content.
func (d *zone) Content() (*strings.Builder, error) {
	var err error
	records := []map[string]string{}

	// Check if we should include NAT records.
	includeNAT := util.IsTrueOrEmpty(d.info.Config["network.nat"])

	// Get all managed networks across all projects.
	var projectNetworks map[string]map[int64]api.Network
	var zoneProjects map[string]string
	inheritingProjects := []string{}

	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed to load all networks: %w", err)
		}

		// Get the projects without the network zone feature, they use the zones of the default project.
		projects, err := dbCluster.GetProjects(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed to load all projects: %w", err)
		}

		for _, dbProject := range projects {
			if dbProject.Name == api.ProjectDefaultName {
				continue
			}

			apiProject, err := dbProject.ToAPI(ctx, tx.Tx())
			if err != nil {
				return fmt.Errorf("Failed to load project %q: %w", dbProject.Name, err)
			}

			if !util.IsTrue(apiProject.Config["features.networks.zones"]) {
				inheritingProjects = append(inheritingProjects, apiProject.Name)
			}
		}

		// Get a map of zone names to project.
		zones, err := dbCluster.GetNetworkZones(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed to load all network zones: %w", err)
		}

		zoneProjects = make(map[string]string)
		for _, zone := range zones {
			zoneProjects[zone.Name] = zone.Project
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// zoneProjectInstances returns the projects whose instances a forward zone covers.
	zoneProjectInstances := func(zoneProjectName string) []string {
		if zoneProjectName == api.ProjectDefaultName {
			return append([]string{zoneProjectName}, inheritingProjects...)
		}

		return []string{zoneProjectName}
	}

	for netProjectName, networks := range projectNetworks {
		for _, netInfo := range networks {
			if !d.networkUsesZone(netInfo.Config) {
				continue
			}

			// Load the network.
			n, err := network.LoadByName(d.state, netProjectName, netInfo.Name)
			if err != nil {
				return nil, err
			}

			// Check whether what records to include.
			netConfig := n.Config()
			includeV4 := includeNAT || util.IsFalseOrEmpty(netConfig["ipv4.nat"])
			includeV6 := includeNAT || util.IsFalseOrEmpty(netConfig["ipv6.nat"])

			// Check if dealing with a reverse zone.
			isReverse4 := strings.HasSuffix(d.info.Name, localUtil.IPv4Arpa)
			isReverse6 := strings.HasSuffix(d.info.Name, localUtil.IPv6Arpa)
			isReverse := isReverse4 || isReverse6

			genRecord := func(name string, ip net.IP) map[string]string {
				// Skip names that can't be written to the zone file as they are.
				err := validateDomainName(name)
				if err != nil {
					return nil
				}

				isV4 := ip.To4() != nil

				// Skip disabled families.
				if isV4 && !includeV4 {
					return nil
				}

				if !isV4 && !includeV6 {
					return nil
				}

				record := map[string]string{}
				record["ttl"] = "300"
				if !isReverse {
					if isV4 {
						record["type"] = "A"
					} else {
						record["type"] = "AAAA"
					}

					record["name"] = name
					record["value"] = ip.String()
				} else {
					// Skip PTR records for wrong family.
					if isV4 && !isReverse4 {
						return nil
					}

					if !isV4 && !isReverse6 {
						return nil
					}

					// Get the ARPA record.
					reverseAddr := localUtil.ReverseDNS(ip)
					if reverseAddr == "" {
						return nil
					}

					record["type"] = "PTR"
					record["name"] = strings.TrimSuffix(reverseAddr, "."+d.info.Name+".")
					record["value"] = name + "."
				}

				return record
			}

			if isReverse {
				// A reverse zone holds the PTR of every record the network's forward zones publish.
				for _, forwardZoneName := range util.SplitNTrimSpace(netConfig["dns.zone.forward"], ",", -1, true) {
					forwardZoneProjectName, found := zoneProjects[forwardZoneName]
					if !found {
						continue
					}

					for _, instProjectName := range zoneProjectInstances(forwardZoneProjectName) {
						// Load the leases of the project.
						leases, err := n.Leases(instProjectName, request.ClientTypeNormal, false)
						if err != nil {
							return nil, err
						}

						// Convert leases to usable PTR records.
						for _, lease := range leases {
							// Skip leases without a hostname (recorded as "*" by dnsmasq).
							if lease.Hostname == "" || lease.Hostname == "*" {
								continue
							}

							ip := net.ParseIP(lease.Address)

							// Get the record.
							record := genRecord(fmt.Sprintf("%s.%s", lease.Hostname, forwardZoneName), ip)
							if record == nil {
								continue
							}

							records = append(records, record)
						}
					}
				}
			} else {
				for _, instProjectName := range zoneProjectInstances(d.projectName) {
					// Load the leases of the project.
					leases, err := n.Leases(instProjectName, request.ClientTypeNormal, false)
					if err != nil {
						return nil, err
					}

					// Convert leases to usable records.
					for _, lease := range leases {
						// Skip leases without a hostname (recorded as "*" by dnsmasq).
						if lease.Hostname == "" || lease.Hostname == "*" {
							continue
						}

						ip := net.ParseIP(lease.Address)

						// Get the record.
						record := genRecord(lease.Hostname, ip)
						if record == nil {
							continue
						}

						records = append(records, record)
					}
				}
			}
		}
	}

	// Add the extra records.
	extraRecords, err := d.GetRecords()
	if err != nil {
		return nil, err
	}

	for _, extraRecord := range extraRecords {
		for _, entry := range extraRecord.Entries {
			record := map[string]string{}
			if entry.TTL > 0 {
				record["ttl"] = fmt.Sprintf("%d", entry.TTL)
			} else {
				record["ttl"] = "300"
			}

			record["type"] = entry.Type
			record["name"] = extraRecord.Name
			record["value"] = entry.Value

			records = append(records, record)
		}
	}

	// Get the nameservers.
	nameservers := []string{}
	for entry := range strings.SplitSeq(d.info.Config["dns.nameservers"], ",") {
		entry = strings.TrimSuffix(strings.TrimSpace(entry), ".")
		if entry == "" {
			continue
		}

		nameservers = append(nameservers, entry)
	}

	primary := d.info.Name
	if len(nameservers) > 0 {
		primary = nameservers[0]
	}

	contact := "hostmaster." + primary
	if len(d.info.Config["dns.contact"]) > 0 {
		contact = d.info.Config["dns.contact"]
		contact = strings.TrimSuffix(strings.TrimSpace(contact), ".")
	}

	// Template the zone file.
	sb := &strings.Builder{}
	err = zoneTemplate.Execute(sb, map[string]any{
		"primary":     primary,
		"contact":     contact,
		"nameservers": nameservers,
		"zone":        d.info.Name,
		"serial":      time.Now().Unix(),
		"records":     records,
	})
	if err != nil {
		return nil, err
	}

	return sb, nil
}

// SOA returns just the DNS zone SOA record.
func (d *zone) SOA() (*strings.Builder, error) {
	// Get the nameservers.
	nameservers := []string{}
	for entry := range strings.SplitSeq(d.info.Config["dns.nameservers"], ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		nameservers = append(nameservers, entry)
	}

	primary := d.info.Name
	if len(nameservers) > 0 {
		primary = nameservers[0]
	}

	contact := "hostmaster." + primary
	if len(d.info.Config["dns.contact"]) > 0 {
		contact = d.info.Config["dns.contact"]
		contact = strings.TrimSuffix(strings.TrimSpace(contact), ".")
	}

	// Template the SOA record.
	sb := &strings.Builder{}
	err := soaTemplate.Execute(sb, map[string]any{
		"primary": primary,
		"contact": contact,
		"zone":    d.info.Name,
		"serial":  time.Now().Unix(),
	})
	if err != nil {
		return nil, err
	}

	return sb, nil
}
