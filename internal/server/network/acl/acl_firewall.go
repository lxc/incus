package acl

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/euank/go-kmsg-parser/v3/kmsgparser"
	"github.com/lxc/incus/v7/internal/server/db"
	dbCluster "github.com/lxc/incus/v7/internal/server/db/cluster"
	firewallDrivers "github.com/lxc/incus/v7/internal/server/firewall/drivers"
	"github.com/lxc/incus/v7/internal/server/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

const firewallACLLogPrefix = "incus_acl"

// FirewallApplyACLRules applies ACL rules to network firewall.
func FirewallApplyACLRules(s *state.State, l logger.Logger, aclProjectName string, aclNet NetworkACLUsage) error {
	rules, err := FirewallACLRules(s, aclNet.Name, aclProjectName, aclNet.Config)
	if err != nil {
		return err
	}

	return s.Firewall.NetworkApplyACLRules(aclNet.Name, rules)
}

// ValidateFirewallAction returns an error if the action can't be applied by the host firewall.
func ValidateFirewallAction(action string) error {
	if action == "allow-stateless" {
		return fmt.Errorf("Action %q is only supported on OVN networks", action)
	}

	return nil
}

// ValidateFirewallACLs returns an error if any of the ACLs contain a rule that can't be applied by the host firewall.
func ValidateFirewallACLs(s *state.State, projectName string, aclNames ...string) error {
	return s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		for _, aclName := range aclNames {
			_, aclInfo, err := dbCluster.GetNetworkACLAPI(ctx, tx.Tx(), projectName, aclName)
			if err != nil {
				return fmt.Errorf("Failed loading ACL %q: %w", aclName, err)
			}

			for _, rule := range append(aclInfo.Ingress, aclInfo.Egress...) {
				if rule.State == "disabled" {
					continue
				}

				err = ValidateFirewallAction(rule.Action)
				if err != nil {
					return fmt.Errorf("Invalid ACL %q: %w", aclName, err)
				}
			}
		}

		return nil
	})
}

func firewallACLLogName(aclDeviceName string, aclName string, direction string, ruleIndex int) string {
	var ruleIndexFormatted string

	if ruleIndex < 0 {
		ruleIndexFormatted = "default"
	} else {
		ruleIndexFormatted = strconv.Itoa(ruleIndex)
	}

	// 128 chars max.			https://git.netfilter.org/nftables/tree/include/linux/netfilter/nf_log.h?id=8f56db64be3f2c57a196a5eaef0286ec71782950#n13
	// Letters digits and /-_.	https://git.netfilter.org/nftables/tree/src/scanner.l?id=c97331a380f5ab2615d608763252ca84ed15378f#n131
	// We use / as a separator so it's easy to identify each part in the logs (/ is disallowed in the ACL names and device names)
	return fmt.Sprintf("%s/%s/%s/%s/%s", firewallACLLogPrefix, aclName, aclDeviceName, direction, ruleIndexFormatted)
}

// FirewallACLRules returns ACL rules for network firewall.
func FirewallACLRules(s *state.State, aclDeviceName string, aclProjectName string, config map[string]string) ([]firewallDrivers.ACLRule, error) {
	var dropRules []firewallDrivers.ACLRule
	var rejectRules []firewallDrivers.ACLRule
	var allowRules []firewallDrivers.ACLRule
	var allowStatelessRules []firewallDrivers.ACLRule

	// convertACLRules converts the ACL rules to Firewall ACL rules.
	convertACLRules := func(direction string, aclName string, rules ...api.NetworkACLRule) error {
		for ruleIndex, rule := range rules {
			if rule.State == "disabled" {
				continue
			}

			firewallACLRule := firewallDrivers.ACLRule{
				Direction:       direction,
				Action:          rule.Action,
				Source:          rule.Source,
				Destination:     rule.Destination,
				Protocol:        rule.Protocol,
				SourcePort:      rule.SourcePort,
				DestinationPort: rule.DestinationPort,
				ICMPType:        rule.ICMPType,
				ICMPCode:        rule.ICMPCode,
			}

			if rule.State == "logged" {
				firewallACLRule.Log = true
				firewallACLRule.LogName = firewallACLLogName(aclDeviceName, aclName, direction, ruleIndex)
			}

			switch rule.Action {
			case "drop":
				dropRules = append(dropRules, firewallACLRule)
			case "reject":
				rejectRules = append(rejectRules, firewallACLRule)
			case "allow":
				allowRules = append(allowRules, firewallACLRule)
			case "allow-stateless": // TODO: add NOTRACK support
				allowStatelessRules = append(allowStatelessRules, firewallACLRule)
			default:
				return fmt.Errorf("Unrecognised action %q", rule.Action)
			}
		}

		return nil
	}

	// Load ACLs specified by network.
	for _, aclName := range util.SplitNTrimSpace(config["security.acls"], ",", -1, true) {
		var aclInfo *api.NetworkACL

		err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			_, aclInfo, err = dbCluster.GetNetworkACLAPI(ctx, tx.Tx(), aclProjectName, aclName)

			return err
		})
		if err != nil {
			return nil, fmt.Errorf("Failed loading ACL %q for network %q: %w", aclName, aclDeviceName, err)
		}

		err = convertACLRules("ingress", aclName, aclInfo.Ingress...)
		if err != nil {
			return nil, fmt.Errorf("Failed converting ACL %q ingress rules for network %q: %w", aclInfo.Name, aclDeviceName, err)
		}

		err = convertACLRules("egress", aclName, aclInfo.Egress...)
		if err != nil {
			return nil, fmt.Errorf("Failed converting ACL %q egress rules for network %q: %w", aclInfo.Name, aclDeviceName, err)
		}
	}

	var rules []firewallDrivers.ACLRule
	rules = append(rules, dropRules...)
	rules = append(rules, rejectRules...)
	rules = append(rules, allowRules...)
	rules = append(rules, allowStatelessRules...)

	// Add the automatic default ACL rule for the network.
	egressAction, egressLogged := firewallACLDefaults(config, "egress")
	ingressAction, ingressLogged := firewallACLDefaults(config, "ingress")

	rules = append(rules, firewallDrivers.ACLRule{
		Direction: "egress",
		Action:    egressAction,
		Log:       egressLogged,
		LogName:   firewallACLLogName(aclDeviceName, "", "egress", -1),
	})

	rules = append(rules, firewallDrivers.ACLRule{
		Direction: "ingress",
		Action:    ingressAction,
		Log:       ingressLogged,
		LogName:   firewallACLLogName(aclDeviceName, "", "ingress", -1),
	})

	return rules, nil
}

// firewallACLDefaults returns the action and logging mode to use for the specified direction's default rule.
// If the security.acls.default.{in,e}gress.action or security.acls.default.{in,e}gress.logged settings are not
// specified in the network config, then it returns "reject" and false respectively.
func firewallACLDefaults(netConfig map[string]string, direction string) (string, bool) {
	defaults := map[string]string{
		fmt.Sprintf("security.acls.default.%s.action", direction): "reject",
		fmt.Sprintf("security.acls.default.%s.logged", direction): "false",
	}

	for k := range defaults {
		if netConfig[k] != "" {
			defaults[k] = netConfig[k]
		}
	}

	return defaults[fmt.Sprintf("security.acls.default.%s.action", direction)], util.IsTrue(defaults[fmt.Sprintf("security.acls.default.%s.logged", direction)])
}

func firewallGetLogEntries(aclName string) ([]string, error) {
	kmsgParser, err := kmsgparser.NewParser(kmsgparser.WithNoFollow())
	if err != nil {
		return nil, err
	}

	defer logger.WarnOnError(kmsgParser.Close, "Failed to close kmsg")

	logEntries := []string{}

	messages := make(chan kmsgparser.Message, 100)
	go func() {
		err := kmsgParser.Parse(messages)
		if err != nil {
			logger.Errorf("parsing error occurred: %s", err.Error())
		}
	}()

	for m := range messages {
		match, logEntry := firewallParseKmsg(m, aclName)
		if !match {
			continue
		}

		formattedLogEntry, err := json.Marshal(logEntry)
		if err != nil {
			logger.Warnf("json error occurred: %s", err.Error())
			continue
		}

		logEntries = append(logEntries, string(formattedLogEntry))
	}

	return logEntries, nil
}

// firewallLogEntry is the type used for the JSON encoded entries on the log endpoint (when coming from rhe firewall).
type firewallLogEntry struct {
	Time     string `json:"time"`
	Proto    string `json:"proto"`
	Src      string `json:"src"`
	Dst      string `json:"dst"`
	SrcPort  string `json:"src_port,omitempty"`
	DstPort  string `json:"dst_port,omitempty"`
	ICMPType string `json:"icmp_type,omitempty"`
	ICMPCode string `json:"icmp_code,omitempty"`
}

// firewallParseKmsg takes a kernel log line and expected ACL name and returns a log entry struct if matching.
func firewallParseKmsg(kmsg kmsgparser.Message, targetAclName string) (bool, firewallLogEntry) {
	if !strings.HasPrefix(kmsg.Message, firewallACLLogPrefix) {
		return false, firewallLogEntry{}
	}

	logName, netfilterString, found := strings.Cut(kmsg.Message, " ")
	if !found {
		return false, firewallLogEntry{}
	}

	parameters := strings.SplitN(logName, "/", 5)
	aclName := parameters[1]

	if aclName != targetAclName {
		return false, firewallLogEntry{}
	}

	netfilterEntry := map[string]string{}
	for _, entry := range strings.Split(netfilterString, " ") {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			// key-only parts, e.g. "SYN" for TCP or "DF" for IPv4
			continue
		}

		netfilterEntry[key] = value
	}

	return true, firewallLogEntry{
		Time:     kmsg.Timestamp.UTC().Format(time.RFC3339),
		Proto:    netfilterEntry["PROTO"],
		Src:      netfilterEntry["SRC"],
		Dst:      netfilterEntry["DST"],
		SrcPort:  netfilterEntry["SPT"],
		DstPort:  netfilterEntry["DPT"],
		ICMPType: netfilterEntry["TYPE"],
		ICMPCode: netfilterEntry["CODE"],
	}
}
