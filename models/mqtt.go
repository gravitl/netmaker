package models

import (
	"net"

	"github.com/gravitl/netmaker/schema"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

type HostPeerInfo struct {
	NetworkPeerIDs map[schema.NetworkID]PeerMap `json:"network_peers"`
}

type PeerType int

const (
	PeerType_Node PeerType = iota
	PeerType_User
	PeerType_WireGuard
	PeerType_EgressRoute
)

type PeerIdentity struct {
	ID   string   `json:"id"`
	Type PeerType `json:"type"`
	Name string   `json:"name"`
}

// HostPeerUpdate - struct for host peer updates
type HostPeerUpdate struct {
	Host                    schema.Host                      `json:"host"`
	Nodes                   []Node                           `json:"nodes"`
	ChangeDefaultGw         bool                             `json:"change_default_gw"`
	DefaultGwIp             net.IP                           `json:"default_gw_ip"`
	DefaultGwIp6            net.IP                           `json:"default_gw_ip6"`
	IsInternetGw            bool                             `json:"is_inet_gw"`
	NodeAddrs               []net.IPNet                      `json:"nodes_addrs"`
	Server                  string                           `json:"server"`
	ServerVersion           string                           `json:"serverversion"`
	ServerAddrs             []ServerAddr                     `json:"serveraddrs"`
	NodePeers               []wgtypes.PeerConfig             `json:"node_peers"`
	Peers                   []wgtypes.PeerConfig             `json:"host_peers"`
	PeerIDs                 PeerMap                          `json:"peerids"`
	HostNetworkInfo         HostInfoMap                      `json:"host_network_info,omitempty"`
	EgressRoutes            []EgressNetworkRoutes            `json:"egress_network_routes"`
	FwUpdate                FwUpdate                         `json:"fw_update"`
	ReplacePeers            bool                             `json:"replace_peers"`
	NameServers             []string                         `json:"name_servers"`
	DnsNameservers          []Nameserver                     `json:"dns_nameservers"`
	EgressWithDomains       []EgressDomain                   `json:"egress_with_domains"`
	AppProxyAssignments     []AppProxyAssignment             `json:"app_proxy_assignments,omitempty"`
	AutoRelayNodes          map[schema.NetworkID][]Node      `json:"auto_relay_nodes"`
	GwNodes                 map[schema.NetworkID][]Node      `json:"gw_nodes"`
	AddressIdentityMap      map[string]PeerIdentity          `json:"address_identity_map"`
	SshAuthorizedIdentities map[string]SSHAuthorizedIdentity `json:"ssh_authorized_identities"`
	// ClearAutoRelayThrottle tells netclient to wipe its entire local auto-relay
	// signal throttle cache (reset-all on this host).
	ClearAutoRelayThrottle bool `json:"clear_auto_relay_throttle"`
	// ClearAutoRelayThrottleHostID is a peer host ID to remove from the local
	// throttle cache (single-connection reset or peers of a reset-all host).
	ClearAutoRelayThrottleHostID string `json:"clear_auto_relay_throttle_host_id,omitempty"`
	ServerConfig
	OldPeerUpdateFields
}

type SSHAuthorizedIdentity struct {
	OsUsers []string `json:"os_users"`
}

type EgressDomain struct {
	ID          string                   `json:"id"`
	Node        Node                     `json:"node"`
	Host        schema.Host              `json:"host"`
	Domain      string                   `json:"domain"`
	ResolvedIPs []string                 `json:"resolved_ips,omitempty"`
	RoutingMode schema.EgressRoutingMode `json:"routing_mode,omitempty"`
}

// AppProxyGateway is a routing node that can terminate App Proxy SOCKS.
type AppProxyGateway struct {
	NodeID     string `json:"node_id"`
	HostID     string `json:"host_id"`
	Address    string `json:"address,omitempty"`
	Address6   string `json:"address6,omitempty"`
	Port       uint16 `json:"port"`
	Metric     int    `json:"metric"`
	ProxyReady bool   `json:"proxy_ready,omitempty"`
}

// AppProxyAssignment is published to consumers and gateways for app_proxy egress.
type AppProxyAssignment struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Network  string            `json:"network"`
	Domains  []string          `json:"domains"`
	Gateways []AppProxyGateway `json:"gateways"`
	Revision uint64            `json:"revision"`
	Consumer bool              `json:"consumer,omitempty"`
}
type Nameserver struct {
	IPs            []string `json:"ips"`
	MatchDomain    string   `json:"match_domain"`
	IsSearchDomain bool     `json:"is_search_domain"`
	IsFallback     bool     `json:"is_fallback"`
	IsADDomain     bool     `json:"is_ad_domain"`
}

type OldPeerUpdateFields struct {
	NodePeers         []wgtypes.PeerConfig `json:"peers" bson:"peers" yaml:"peers"`
	OldPeers          []wgtypes.PeerConfig `json:"Peers"`
	EndpointDetection bool                 `json:"endpoint_detection"`
}

type FwRule struct {
	SrcIP           net.IPNet `json:"src_ip"`
	DstIP           net.IPNet `json:"dst_ip"`
	AllowedProtocol Protocol  `json:"allowed_protocols"` // tcp, udp, etc.
	AllowedPorts    []string  `json:"allowed_ports"`
	Allow           bool      `json:"allow"`
}

// IngressInfo - struct for ingress info
type IngressInfo struct {
	IngressID     string      `json:"ingress_id"`
	Network       net.IPNet   `json:"network"`
	Network6      net.IPNet   `json:"network6"`
	StaticNodeIps []net.IP    `json:"static_node_ips"`
	Rules         []FwRule    `json:"rules"`
	EgressRanges  []net.IPNet `json:"egress_ranges"`
	EgressRanges6 []net.IPNet `json:"egress_ranges6"`
}

// EgressInfo - struct for egress info
type EgressInfo struct {
	EgressID      string               `json:"egress_id" yaml:"egress_id"`
	Network       net.IPNet            `json:"network" yaml:"network"`
	EgressGwAddr  net.IPNet            `json:"egress_gw_addr" yaml:"egress_gw_addr"`
	Network6      net.IPNet            `json:"network6" yaml:"network6"`
	EgressGwAddr6 net.IPNet            `json:"egress_gw_addr6" yaml:"egress_gw_addr6"`
	EgressGWCfg   EgressGatewayRequest `json:"egress_gateway_cfg" yaml:"egress_gateway_cfg"`
	EgressFwRules map[string]AclRule   `json:"egress_fw_rules"`
}

// EgressNetworkRoutes - struct for egress network routes for adding routes to peer's interface
type EgressNetworkRoutes struct {
	PeerKey                string              `json:"peer_key"`
	EgressGwAddr           net.IPNet           `json:"egress_gw_addr" yaml:"egress_gw_addr"`
	EgressGwAddr6          net.IPNet           `json:"egress_gw_addr6" yaml:"egress_gw_addr6"`
	NodeAddr               net.IPNet           `json:"node_addr"`
	NodeAddr6              net.IPNet           `json:"node_addr6"`
	EgressRanges           []string            `json:"egress_ranges"`
	EgressRangesWithMetric []EgressRangeMetric `json:"egress_ranges_metric"`
	Network                string              `json:"network"`
}

// PeerRouteInfo - struct for peer info for an ext. client
type PeerRouteInfo struct {
	PeerAddr net.IPNet `json:"peer_addr" yaml:"peer_addr"`
	PeerKey  string    `json:"peer_key" yaml:"peer_key"`
	Allow    bool      `json:"allow" yaml:"allow"`
	ID       string    `json:"id,omitempty" yaml:"id,omitempty"`
}

// ExtClientInfo - struct for ext. client and it's peers
type ExtClientInfo struct {
	IngGwAddr   net.IPNet                `json:"ingress_gw_addr" yaml:"ingress_gw_addr"`
	Network     net.IPNet                `json:"network" yaml:"network"`
	Masquerade  bool                     `json:"masquerade" yaml:"masquerade"`
	ExtPeerAddr net.IPNet                `json:"ext_peer_addr" yaml:"ext_peer_addr"`
	ExtPeerKey  string                   `json:"ext_peer_key" yaml:"ext_peer_key"`
	Peers       map[string]PeerRouteInfo `json:"peers" yaml:"peers"`
}

// KeyUpdate - key update struct
type KeyUpdate struct {
	Network   string `json:"network" bson:"network"`
	Interface string `json:"interface" bson:"interface"`
}

// FwUpdate - struct for firewall updates
type FwUpdate struct {
	AllowAll        bool                   `json:"allow_all"`
	AllowedNetworks []AclRule              `json:"networks"`
	IsEgressGw      bool                   `json:"is_egress_gw"`
	IsIngressGw     bool                   `json:"is_ingress_gw"`
	EgressInfo      map[string]EgressInfo  `json:"egress_info"`
	IngressInfo     map[string]IngressInfo `json:"ingress_info"`
	AclRules        map[string]AclRule     `json:"acl_rules"`
}

// AutoRelayMeReq - struct for autorelay req
type AutoRelayMeReq struct {
	NodeID        string `json:"node_id"`
	AutoRelayGwID string `json:"auto_relay_gw_id"`
}
