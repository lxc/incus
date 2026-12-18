package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	ovsModel "github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ovnNB "github.com/lxc/incus/v7/internal/server/network/ovn/schema/ovn-nb"
	ovnSB "github.com/lxc/incus/v7/internal/server/network/ovn/schema/ovn-sb"
)

// GetLogicalRouterPortActiveChassisHostname gets the hostname of the chassis managing the logical router port.
func (o *SB) GetLogicalRouterPortActiveChassisHostname(ctx context.Context, ovnRouterPort OVNRouterPort) (string, error) {
	// Look for the port binding.
	pb := &ovnSB.PortBinding{
		LogicalPort: fmt.Sprintf("cr-%s", ovnRouterPort),
	}

	err := o.client.Get(ctx, pb)
	if err != nil {
		return "", err
	}

	if pb.Chassis == nil {
		return "", errors.New("No chassis found")
	}

	// Get the associated chassis.
	chassis := &ovnSB.Chassis{
		UUID: *pb.Chassis,
	}

	err = o.client.Get(ctx, chassis)
	if err != nil {
		return "", err
	}

	return chassis.Hostname, nil
}

// GetLogicalSwitchPortChassis gets the name of the chassis the logical switch port is bound to, empty if unbound.
func (o *SB) GetLogicalSwitchPortChassis(ctx context.Context, portName OVNSwitchPort) (string, error) {
	// Look for the port binding.
	pb := &ovnSB.PortBinding{
		LogicalPort: string(portName),
	}

	err := o.client.Get(ctx, pb)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", nil
		}

		return "", err
	}

	if pb.Chassis == nil {
		return "", nil
	}

	// Get the associated chassis.
	chassis := &ovnSB.Chassis{
		UUID: *pb.Chassis,
	}

	err = o.client.Get(ctx, chassis)
	if err != nil {
		return "", err
	}

	return chassis.Name, nil
}

// WaitForDatapaths waits for northd to have created the datapaths of the named logical switches and routers.
func (o *SB) WaitForDatapaths(ctx context.Context, names ...string) error {
	missing := names

	for {
		if ctx.Err() != nil {
			return fmt.Errorf("OVN northd didn't create a datapath for %s (check the ovn-northd log)", strings.Join(missing, ", "))
		}

		datapaths := []ovnSB.DatapathBinding{}

		err := o.client.WhereCache(func(dp *ovnSB.DatapathBinding) bool {
			return slices.Contains(names, dp.ExternalIDs["name"])
		}).List(ctx, &datapaths)
		if err != nil {
			return err
		}

		missing = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
			return slices.ContainsFunc(datapaths, func(dp ovnSB.DatapathBinding) bool {
				return dp.ExternalIDs["name"] == name
			})
		})

		if len(missing) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// DeleteMACBindings deletes the dynamic MAC bindings for the provided IPs on the specified logical port.
func (o *SB) DeleteMACBindings(ctx context.Context, portName OVNRouterPort, ips ...net.IP) error {
	if len(ips) == 0 {
		return nil
	}

	var operations []ovsdb.Operation
	for _, ip := range ips {
		mb := ovnSB.MACBinding{}
		ops, err := o.client.WhereAll(
			&mb,
			ovsModel.Condition{Field: &mb.LogicalPort, Function: ovsdb.ConditionEqual, Value: string(portName)},
			ovsModel.Condition{Field: &mb.IP, Function: ovsdb.ConditionEqual, Value: ip.String()},
		).Delete()
		if err != nil {
			return err
		}

		operations = append(operations, ops...)
	}

	// Apply the changes.
	reply, err := o.client.Transact(ctx, operations...)
	if err != nil {
		return err
	}

	_, err = ovsdb.CheckOperationResults(reply, operations)
	if err != nil {
		return err
	}

	return nil
}

// GetServiceHealth returns the current health record for a particular load-balancer backend and port.
func (o *SB) GetServiceHealth(ctx context.Context, lb ovnNB.LoadBalancer, address string, port int) (string, error) {
	// Invalid load balancers have no health record.
	if lb.Protocol == nil {
		return "unknown", nil
	}

	// Get the logical port of the backend as its address is only unique within its own network.
	var logicalPort string
	for k, v := range lb.IPPortMappings {
		// IPv6 addresses are stored bracketed in the mappings but not in the service monitor.
		if strings.Trim(k, "[]") != address {
			continue
		}

		logicalPort, _, _ = strings.Cut(v, ":")
		break
	}

	if logicalPort == "" {
		return "unknown", nil
	}

	services := []ovnSB.ServiceMonitor{}

	err := o.client.WhereCache(func(srv *ovnSB.ServiceMonitor) bool {
		return srv.LogicalPort == logicalPort && srv.Protocol != nil && *srv.Protocol == *lb.Protocol && srv.IP == address && srv.Port == port && srv.Status != nil
	}).List(ctx, &services)
	if err != nil {
		return "", err
	}

	if len(services) != 1 {
		return "unknown", nil
	}

	return *services[0].Status, nil
}

// CheckLoadBalancerOnline checks all backends for a particular load-balancer.
func (o *SB) CheckLoadBalancerOnline(ctx context.Context, lb ovnNB.LoadBalancer) (bool, error) {
	// Invalid load balancers should be kept offline.
	if lb.Protocol == nil {
		return false, nil
	}

	// Load-balancers with no service checks should be kept online.
	if len(lb.HealthCheck) == 0 {
		return true, nil
	}

	for _, v := range lb.Vips {
		for backend := range strings.SplitSeq(v, ",") {
			host, port, err := net.SplitHostPort(backend)
			if err != nil {
				return false, err
			}

			portInt, err := strconv.Atoi(port)
			if err != nil {
				return false, err
			}

			status, err := o.GetServiceHealth(ctx, lb, host, portInt)
			if err != nil {
				return false, err
			}

			if status == "online" {
				return true, nil
			}
		}
	}

	return false, nil
}
