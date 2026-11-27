package drivers

import (
	"text/template"
)

var nftablesCommonTable = template.Must(template.New("nftablesCommonTable").Parse(`
{{ range .preamble }}
{{.}}
{{ end }}
table {{.family}} {{.namespace}} {
	{{ template "nftablesContent" . }}
}
`))

var nftablesNetForwardingPolicy = template.Must(template.New("nftablesNetForwardingPolicy").Parse(`
chain fwd{{.chainSeparator}}{{.networkName}} {
	type filter hook forward priority 0; policy accept;

	{{ if .ip4Action }}
	ip version 4 oifname "{{.networkName}}" {{.ip4Action}}
	ip version 4 iifname "{{.networkName}}" {{.ip4Action}}
	{{ end }}

	{{ if .ip6Action }}
	ip6 version 6 oifname "{{.networkName}}" {{.ip6Action}}
	ip6 version 6 iifname "{{.networkName}}" {{.ip6Action}}
	{{ end }}
}
`))

var nftablesNetBridgesSet = template.Must(template.New("nftablesNetBridgesSet").Parse(`
set bridges {
	type ifname
	elements = { "{{.networkName}}" }
}
`))

var nftablesNetOutboundNAT = template.Must(template.New("nftablesNetOutboundNAT").Parse(`
set bridges {
	type ifname
}

chain pstrt{{.chainSeparator}}{{.networkName}} {
	type nat hook postrouting priority 100; policy accept;

	{{ range $ipFamily, $config := .rules }}
	{{$ipFamily}} saddr {{$config.Subnet}} oifname @bridges accept
	{{ if $config.SNATAddress }}
	{{$ipFamily}} saddr {{$config.Subnet}} {{$ipFamily}} daddr != {{$config.Subnet}} snat {{$config.SNATAddress}}
	{{ else }}
	{{$ipFamily}} saddr {{$config.Subnet}} {{$ipFamily}} daddr != {{$config.Subnet}} masquerade
	{{ end }}
	{{ end }}
}
`))

var nftablesNetICMPDHCPDNS = template.Must(template.New("nftablesNetDHCPDNS").Parse(`
chain in{{.chainSeparator}}{{.networkName}} {
	type filter hook input priority 0; policy accept;

	iifname "{{.networkName}}" tcp dport 53 accept
	iifname "{{.networkName}}" udp dport 53 accept

	{{ range .ipFamilies }}
	{{ if eq . "ip" }}
	iifname "{{$.networkName}}" icmp type {3, 11, 12} accept
	iifname "{{$.networkName}}" udp dport 67 accept
	{{ if $.udpChecksum }}
	iifname "{{$.networkName}}" ip protocol udp udp checksum set 0
	{{ end }}
	{{ else }}
	iifname "{{$.networkName}}" icmpv6 type {1, 2, 3, 4, 133, 135, 136, 143} accept
	iifname "{{$.networkName}}" udp dport 547 accept
	{{ end }}
	{{ end }}
}

chain out{{.chainSeparator}}{{.networkName}} {
	type filter hook output priority 0; policy accept;

	oifname "{{.networkName}}" tcp sport 53 accept
	oifname "{{.networkName}}" udp sport 53 accept

	{{ range .ipFamilies }}
	{{ if eq . "ip" }}
	oifname "{{$.networkName}}" icmp type {3, 11, 12} accept
	oifname "{{$.networkName}}" udp sport 67 accept
	{{ if $.udpChecksum }}
	oifname "{{$.networkName}}" ip protocol udp udp checksum set 0
	{{ end }}
	{{ else }}
	oifname "{{$.networkName}}" icmpv6 type {1, 2, 3, 4, 128, 134, 135, 136, 143} accept
	oifname "{{$.networkName}}" udp sport 547 accept
	{{ end }}
	{{ end }}
}
`))

var nftablesNetProxyNAT = template.Must(template.New("nftablesNetProxyNAT").Parse(`
add table {{.family}} {{.namespace}}
add chain {{.family}} {{.namespace}} {{.chainPrefix}}prert{{.chainSeparator}}{{.label}} {type nat hook prerouting priority -100; policy accept;}
add chain {{.family}} {{.namespace}} {{.chainPrefix}}out{{.chainSeparator}}{{.label}} {type nat hook output priority -100; policy accept;}
add chain {{.family}} {{.namespace}} {{.chainPrefix}}pstrt{{.chainSeparator}}{{.label}} {type nat hook postrouting priority 100; policy accept;}
flush chain {{.family}} {{.namespace}} {{.chainPrefix}}prert{{.chainSeparator}}{{.label}}
flush chain {{.family}} {{.namespace}} {{.chainPrefix}}out{{.chainSeparator}}{{.label}}
flush chain {{.family}} {{.namespace}} {{.chainPrefix}}pstrt{{.chainSeparator}}{{.label}}

table {{.family}} {{.namespace}} {
	chain {{.chainPrefix}}prert{{.chainSeparator}}{{.label}} {
		type nat hook prerouting priority -100; policy accept;
		{{ range .dnatRules }}
		{{ if .listenAddress }}{{.ipFamily}} daddr {{.listenAddress}} {{ else }}meta nfproto {{.nfProto}} fib daddr type local {{ end }}{{ if .protocol }}{{.protocol}} dport {{.listenPorts}}{{ end }} dnat {{.ipFamily}} to {{.targetDest}}
		{{ end }}
	}

	chain {{.chainPrefix}}out{{.chainSeparator}}{{.label}} {
		type nat hook output priority -100; policy accept;
		{{ range .dnatRules }}
		{{ if .listenAddress }}{{.ipFamily}} daddr {{.listenAddress}} {{ else }}meta nfproto {{.nfProto}} {{.ipFamily}} daddr != {{.loopbackNet}} fib daddr type local {{ end }}{{ if .protocol }}{{.protocol}} dport {{.listenPorts}}{{ end }} dnat {{.ipFamily}} to {{.targetDest}}
		{{ end }}
	}

	chain {{.chainPrefix}}pstrt{{.chainSeparator}}{{.label}} {
		type nat hook postrouting priority 100; policy accept;
		{{ range .snatRules }}
		{{ if .targetHost }}
		{{.ipFamily}} saddr {{.targetHost}} {{.ipFamily}} daddr {{.targetHost}} {{ if .protocol }}{{.protocol}} dport {{.targetPorts}}{{ end }} masquerade
		{{ else }}
		{{.ipFamily}} saddr {{.targetAddress}} {{.protocol}} sport {{.targetPorts}} snat to {{.listenAddress}}:{{.listenPorts}}
		{{ end }}
		{{ end }}
	}
}
`))

// nftablesNetACLSetup doesn't flush the acl chain, nftablesNetACLRules replaces its rules atomically.
var nftablesNetACLSetup = template.Must(template.New("nftablesNetACLSetup").Parse(`
add table {{.family}} {{.namespace}}
add chain {{.family}} {{.namespace}} acl{{.chainSeparator}}{{.networkName}}
add chain {{.family}} {{.namespace}} aclin{{.chainSeparator}}{{.networkName}} {type filter hook input priority filter; policy accept;}
add chain {{.family}} {{.namespace}} aclout{{.chainSeparator}}{{.networkName}} {type filter hook output priority filter; policy accept;}
add chain {{.family}} {{.namespace}} aclfwd{{.chainSeparator}}{{.networkName}} {type filter hook forward priority filter; policy accept;}
flush chain {{.family}} {{.namespace}} aclin{{.chainSeparator}}{{.networkName}}
flush chain {{.family}} {{.namespace}} aclout{{.chainSeparator}}{{.networkName}}
flush chain {{.family}} {{.namespace}} aclfwd{{.chainSeparator}}{{.networkName}}

table {{.family}} {{.namespace}} {
	chain aclin{{.chainSeparator}}{{.networkName}} {
		# Allow DNS to Incus host.
		iifname "{{.networkName}}" tcp dport 53 accept
		iifname "{{.networkName}}" udp dport 53 accept

		# Allow DHCPv6 to Incus host.
		iifname "{{$.networkName}}" udp dport 67 accept
		iifname "{{$.networkName}}" udp dport 547 accept

		# Allow core ICMPv4 to Incus host.
		iifname "{{$.networkName}}" icmp type {3, 11, 12} accept

		# Allow core ICMPv6 to Incus host.
		iifname "{{$.networkName}}" icmpv6 type {1, 2, 3, 4, 133, 135, 136, 143} accept

		iifname "{{.networkName}}" jump acl{{.chainSeparator}}{{.networkName}}
	}

	chain aclout{{.chainSeparator}}{{.networkName}} {
		# Allow DHCPv6 from Incus host.
		oifname "{{$.networkName}}" udp sport 67 accept
		oifname "{{$.networkName}}" udp sport 547 accept

		# Allow core ICMPv4 from Incus host.
		oifname "{{$.networkName}}" icmp type {3, 11, 12} accept

		# Allow ICMPv6 ping from host into network as dnsmasq uses this to probe IP allocations.
		oifname "{{$.networkName}}" icmpv6 type {1, 2, 3, 4, 128, 134, 135, 136, 143} accept

		oifname "{{.networkName}}" jump acl{{.chainSeparator}}{{.networkName}}
	}

	chain aclfwd{{.chainSeparator}}{{.networkName}} {
		iifname "{{.networkName}}" jump acl{{.chainSeparator}}{{.networkName}}
		oifname "{{.networkName}}" jump acl{{.chainSeparator}}{{.networkName}}
	}
}
`))

var nftablesNetACLRules = template.Must(template.New("nftablesNetACLRules").Parse(`
flush chain {{.family}} {{.namespace}} acl{{.chainSeparator}}{{.networkName}}

table {{.family}} {{.namespace}} {
	chain acl{{.chainSeparator}}{{.networkName}} {
                ct state established,related accept

		{{ range .rules }}
		{{.}}
		{{ end }}
	}
}
`))

// nftablesInstanceSrcMACFilter drops frames whose source MAC or IP addresses aren't the instance's.
// It hooks the device's own ingress, which runs before the bridge records where a frame came from, so a
// spoofed source can't be learned on this port. It is also the only filter seeing the traffic of an
// Open vSwitch port, so it carries the same source checks as the input chain of nftablesInstanceBridgeFilter.
var nftablesInstanceSrcMACFilter = template.Must(template.New("nftablesInstanceSrcMACFilter").Parse(`
chain srcmac{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook ingress device "{{.hostName}}" priority -100; policy accept;

	# MAC filtering
	ether saddr != {{.hwAddr}} drop
	ether type arp arp saddr ether != {{.hwAddr}} drop
	ether type ip6 icmpv6 type 136 @nh,528,48 != {{.hwAddrHex}} drop
	ether type ip ip frag-off & 0x2000 != 0 udp dport 67 drop
	ether type ip udp dport 67 @th,288,48 != {{.hwAddrHex}} drop

	{{ if .filterUnwantedFrames }}
	ether type != {arp, ip, ip6} drop
	{{ end }}

	# IPv4 filtering
	{{ if .ipv4NetsList }}
	ether type ip ip saddr 0.0.0.0 ip daddr 255.255.255.255 udp dport 67 accept
	ether type arp arp saddr ip != { {{.ipv4NetsList}} } drop
	ether type ip ip saddr != { {{.ipv4NetsList}} } drop
	{{ end }}
	{{ if .ipv4FilterAll }}
	ether type arp drop
	ether type ip drop
	{{ end }}

	# IPv6 filtering
	{{ if .ipv6NetsList }}
	ether type ip6 ip6 saddr fe80::/10 ip6 daddr ff02::1:2 udp dport 547 accept
	ether type ip6 ip6 saddr fe80::/10 ip6 daddr ff02::2 icmpv6 type 133 accept
	ether type ip6 icmpv6 type 134 drop
	ether type ip6 icmpv6 type 136 {{.ipv6NetsPrefixList}} drop
	ether type ip6 ip6 saddr != { {{.ipv6NetsList}} } drop
	{{ end }}
	{{ if .ipv6FilterAll }}
	ether type ip6 drop
	{{ end }}
}
`))

// nftablesInstanceBridgeFilter defines the rules needed for MAC, IPv4 and IPv6 bridge security filtering.
// To prevent instances from using IPs that are different from their assigned IPs we use ARP and NDP filtering
// to prevent neighbor advertisements that are not allowed. However in order for DHCPv4 & DHCPv6 to work back to
// the Incus host we need to allow DHCPv4 inbound and for IPv6 we need to allow IPv6 Router Solicitation and DHPCv6.
// Nftables doesn't support the equivalent of "arp saddr" and "arp saddr ether" at this time so in order to filter
// NDP advertisements that come from the genuine Ethernet MAC address but have a spoofed NDP source MAC/IP address
// we need to use manual header offset extraction. This also drops IPv6 router advertisements from instance.
// If IP filtering is enabled, this also drops unwanted ethernet frames.
var nftablesInstanceBridgeFilter = template.Must(template.New("nftablesInstanceBridgeFilter").Parse(`
chain in{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook input priority -200; policy accept;

	# MAC filtering
	{{ if .macFiltering }}
	iifname "{{.hostName}}" ether saddr != {{.hwAddr}} drop
	iifname "{{.hostName}}" meta protocol arp arp saddr ether != {{.hwAddr}} drop
	iifname "{{.hostName}}" meta protocol ip6 icmpv6 type 136 @nh,528,48 != {{.hwAddrHex}} drop
	iifname "{{.hostName}}" meta protocol ip ip frag-off & 0x2000 != 0 udp dport 67 drop
	iifname "{{.hostName}}" meta protocol ip udp dport 67 @th,288,48 != {{.hwAddrHex}} drop
	{{ end }}

	{{ if .filterUnwantedFrames }}
	iifname "{{.hostName}}" meta protocol != {arp, ip, ip6} drop
	{{ end }}

	{{ if or .aclInDropRules .aclInRejectRules .aclInAcceptRules .aclOutDropRules .aclOutAcceptRules .aclInDefaultRule .ipv4NetsList }}
	iifname "{{.hostName}}" meta protocol ip ip saddr 0.0.0.0 ip daddr 255.255.255.255 udp dport 67 accept
	{{ end }}

	# IPv4 filtering
	{{ if .ipv4NetsList }}
	iifname "{{.hostName}}" meta protocol arp arp saddr ip != { {{.ipv4NetsList}} } drop
	iifname "{{.hostName}}" meta protocol ip ip saddr != { {{.ipv4NetsList}} } drop
	{{ end }}
	{{ if .ipv4FilterAll }}
	iifname "{{.hostName}}" meta protocol arp drop
	iifname "{{.hostName}}" meta protocol ip drop
	{{ end }}

	{{ if or .aclInDropRules .aclInRejectRules .aclInAcceptRules .aclOutDropRules .aclOutAcceptRules .aclInDefaultRule .ipv6NetsList }}
	iifname "{{.hostName}}" meta protocol ip6 ip6 saddr fe80::/10 ip6 daddr ff02::1:2 udp dport 547 accept
	iifname "{{.hostName}}" meta protocol ip6 ip6 saddr fe80::/10 ip6 daddr ff02::2 icmpv6 type 133 accept
	{{ end }}

	# IPv6 filtering
	{{ if .ipv6NetsList }}
	iifname "{{.hostName}}" meta protocol ip6 icmpv6 type 134 drop
	iifname "{{.hostName}}" meta protocol ip6 icmpv6 type 136 {{.ipv6NetsPrefixList}} drop
	iifname "{{.hostName}}" meta protocol ip6 ip6 saddr != { {{.ipv6NetsList}} } drop
	{{ end }}
	{{ if .ipv6FilterAll }}
	iifname "{{.hostName}}" meta protocol ip6 drop
	{{ end }}

	{{ if or .aclInDropRules .aclInRejectRules .aclInAcceptRules .aclOutDropRules .aclOutAcceptRules .aclInDefaultRule }}
	# ACL rules can only classify ARP, IPv4 and IPv6 frames
	iifname "{{.hostName}}" meta protocol != {arp, ip, ip6} drop

	ct state established,related accept

	iifname "{{.hostName}}" meta protocol arp accept
	iifname "{{.hostName}}" ip6 nexthdr ipv6-icmp icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert } accept

	{{ if .dnsIPv4 }}
	{{ range .dnsIPv4 }}
	iifname "{{$.hostName}}" ip daddr "{{.}}" tcp dport 53 accept
	iifname "{{$.hostName}}" ip daddr "{{.}}" udp dport 53 accept
	{{ end }}
	{{ end }}

	{{ if .dnsIPv6 }}
	{{ range .dnsIPv6 }}
	iifname "{{$.hostName}}" ip6 daddr "{{.}}" tcp dport 53 accept
	iifname "{{$.hostName}}" ip6 daddr "{{.}}" udp dport 53 accept
	{{ end }}
	{{ end }}
	{{ end }}

	# ACLs
	{{ range .aclInDropRules }}
	{{.}}
	{{ end }}
	{{ range .aclInRejectRules }}
	{{.}}
	{{ end }}
	{{ range .aclInAcceptRules }}
	{{.}}
	{{ end }}

	{{.aclInDefaultRule}}
}

chain fwd{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook forward priority -200; policy accept;

	# MAC filtering
	{{ if .macFiltering }}
	iifname "{{.hostName}}" ether saddr != {{.hwAddr}} drop
	iifname "{{.hostName}}" meta protocol arp arp saddr ether != {{.hwAddr}} drop
	iifname "{{.hostName}}" meta protocol ip6 icmpv6 type 136 @nh,528,48 != {{.hwAddrHex}} drop
	iifname "{{.hostName}}" meta protocol ip ip frag-off & 0x2000 != 0 udp dport 67 drop
	iifname "{{.hostName}}" meta protocol ip udp dport 67 @th,288,48 != {{.hwAddrHex}} drop
	{{ end }}

	{{ if .filterUnwantedFrames }}
	iifname "{{.hostName}}" meta protocol != {arp, ip, ip6} drop
	{{ end }}

	# IPv4 filtering
	{{ if .ipv4NetsList }}
	iifname "{{.hostName}}" meta protocol ip ip saddr 0.0.0.0 ip daddr 255.255.255.255 udp dport 67 accept
	iifname "{{.hostName}}" meta protocol arp arp saddr ip != { {{.ipv4NetsList}} } drop
	iifname "{{.hostName}}" meta protocol ip ip saddr != { {{.ipv4NetsList}} } drop
	{{ end }}
	{{ if .ipv4FilterAll }}
	iifname "{{.hostName}}" meta protocol arp drop
	iifname "{{.hostName}}" meta protocol ip drop
	{{ end }}

	# IPv6 filtering
	{{ if .ipv6NetsList }}
	iifname "{{.hostName}}" meta protocol ip6 icmpv6 type 134 drop
	iifname "{{.hostName}}" meta protocol ip6 icmpv6 type 136 {{.ipv6NetsPrefixList}} drop
	iifname "{{.hostName}}" meta protocol ip6 ip6 saddr != { {{.ipv6NetsList}} } drop
	{{ end }}
	{{ if .ipv6FilterAll }}
	iifname "{{.hostName}}" meta protocol ip6 drop
	{{ end }}

	# Network ACLs
	{{ if or .aclInDropRules .aclInRejectRulesConverted .aclInAcceptRules .aclOutDropRules .aclOutAcceptRules .aclInDefaultRuleConverted .aclOutDefaultRule }}
	# ACL rules can only classify ARP, IPv4 and IPv6 frames
	iifname "{{.hostName}}" meta protocol != {arp, ip, ip6} drop
	oifname "{{.hostName}}" meta protocol != {arp, ip, ip6} drop

	ct state established,related accept
	{{ end }}

	{{ range .aclInDropRules}}
	{{.}}
	{{ end }}

	{{ range .aclInRejectRulesConverted}}
	{{.}}
	{{ end }}

	{{ range .aclOutDropRules}}
	{{.}}
	{{ end }}

    {{ range .aclInAcceptRules }}
	{{.}}
	{{ end }}

	{{ range .aclOutAcceptRules }}
	{{.}}
	{{ end }}

	{{ if or .aclInDropRules .aclInRejectRulesConverted .aclInAcceptRules .aclOutDropRules .aclOutAcceptRules .aclInDefaultRuleConverted .aclOutDefaultRule }}
	iifname "{{.hostName}}" meta protocol arp accept
	iifname "{{.hostName}}" ip6 nexthdr ipv6-icmp icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert } accept
	oifname "{{.hostName}}" meta protocol arp accept
	oifname "{{.hostName}}" ip6 nexthdr ipv6-icmp icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert } accept
	{{ end }}

	{{.aclInDefaultRuleConverted}}

	{{.aclOutDefaultRule}}
}

{{ if or .aclInDropRules .aclInRejectRulesConverted .aclInAcceptRules .aclOutDropRules .aclOutAcceptRules .aclInDefaultRule .aclOutDefaultRule }}
chain out{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook output priority filter; policy accept;

	# Basic connectivity
	ct state established,related accept

	oifname "{{.hostName}}" meta protocol arp accept
	oifname "{{.hostName}}" ip6 nexthdr ipv6-icmp icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert } accept

	oifname "{{.hostName}}" udp sport 67 udp dport 68 accept
	oifname "{{.hostName}}" ip6 saddr fe80::/10 udp sport 547 accept
	oifname "{{.hostName}}" ip6 saddr fe80::/10 icmpv6 type {1, 2, 3, 4, 128, 134, 135, 136, 143} accept

	# Network ACLs
	{{ range .aclOutDropRules}}
	{{.}}
	{{ end }}
	{{ range .aclOutAcceptRules}}
	{{.}}
	{{ end }}

	{{.aclOutDefaultRule}}
}
{{ end }}
`))

// nftablesRoutedFilterChains are the chains of a routed NIC's filter, see nftablesInstanceRoutedFilter.
var nftablesRoutedFilterChains = []string{"routedin", "routedout", "routedfwd"}

// nftablesInstanceRoutedFilter defines the rules that apply network ACLs to a routed NIC.
var nftablesInstanceRoutedFilter = template.Must(template.New("nftablesInstanceRoutedFilter").Parse(`
chain routedin{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook input priority filter; policy accept;

	{{.inMatch}} "{{.hostName}}" ct state established,related accept

	# Basic connectivity to the host side of the link.
	{{.inMatch}} "{{.hostName}}" icmp type {3, 11, 12} accept
	{{.inMatch}} "{{.hostName}}" icmpv6 type {1, 2, 3, 4, 133, 135, 136, 143} accept

	# Network ACLs
	{{ range .aclEgressDropRules }}
	{{.}}
	{{ end }}
	{{ range .aclEgressRejectRules }}
	{{.}}
	{{ end }}
	{{ range .aclEgressAcceptRules }}
	{{.}}
	{{ end }}

	{{.aclEgressDefaultRule}}
}

chain routedout{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook output priority filter; policy accept;

	oifname "{{.hostName}}" ct state established,related accept

	# Basic connectivity from the host side of the link.
	oifname "{{.hostName}}" icmp type {3, 11, 12} accept
	oifname "{{.hostName}}" icmpv6 type {1, 2, 3, 4, 135, 136, 143} accept

	# Network ACLs
	{{ range .aclIngressDropRules }}
	{{.}}
	{{ end }}
	{{ range .aclIngressAcceptRules }}
	{{.}}
	{{ end }}

	{{.aclIngressDefaultRule}}
}

chain routedfwd{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook forward priority filter; policy accept;

	{{.inMatch}} "{{.hostName}}" ct state established,related accept
	oifname "{{.hostName}}" ct state established,related accept

	# Network ACLs
	{{ range .aclEgressDropRules }}
	{{.}}
	{{ end }}
	{{ range .aclEgressRejectRules }}
	{{.}}
	{{ end }}
	{{ range .aclIngressDropRules }}
	{{.}}
	{{ end }}
	{{ range .aclEgressAcceptRules }}
	{{.}}
	{{ end }}
	{{ range .aclIngressAcceptRules }}
	{{.}}
	{{ end }}

	{{.aclEgressDefaultRule}}
	{{.aclIngressDefaultRule}}
}
`))

// nftablesInstanceRPFilter defines the rules to perform reverse path filtering.
var nftablesInstanceRPFilter = template.Must(template.New("nftablesInstanceRPFilter").Parse(`
chain prert{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook prerouting priority -300; policy accept;
	iif "{{.hostName}}" fib saddr . iif oif missing drop  # codespell:ignore iif
}
`))

// nftablesInstanceNetPrio defines the rules to perform setting of skb->priority.
var nftablesInstanceNetPrio = template.Must(template.New("nftablesInstanceNetPrio").Parse(`
chain egress{{.chainSeparator}}netprio{{.chainSeparator}}{{.deviceLabel}} {
	type filter hook egress device "{{.deviceName}}" priority 0 ;
	meta priority set "{{.netPrio}}"
}
`))
