package schema

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/scope"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	// FIREWALL_IPTABLES - indicates that iptables is the firewall in use
	FIREWALL_IPTABLES = "iptables"
	// FIREWALL_NFTABLES - indicates nftables is in use (Linux only)
	FIREWALL_NFTABLES = "nftables"
	// FIREWALL_NETNAT - indicates Windows NetNat is used for egress NAT
	FIREWALL_NETNAT = "netnat"
	// FIREWALL_NONE - indicates that no supported firewall in use
	FIREWALL_NONE = "none"
)

// Iface struct for local interfaces of a node
type Iface struct {
	Name          string    `json:"name"`
	Address       net.IPNet `json:"address"`
	AddressString string    `json:"addressString"`
}

type WgKey struct {
	wgtypes.Key
}

func (k WgKey) Value() (driver.Value, error) {
	return k.Key.String(), nil
}

func (k *WgKey) Scan(value interface{}) error {
	str, ok := value.(string)
	if !ok {
		return fmt.Errorf("expected string for WgKey, got %T", value)
	}
	key, err := wgtypes.ParseKey(str)
	if err != nil {
		return err
	}
	k.Key = key
	return nil
}

func (k WgKey) MarshalJSON() ([]byte, error) {
	return json.Marshal(k.Key)
}

func (k *WgKey) UnmarshalJSON(data []byte) error {
	var key wgtypes.Key
	err := json.Unmarshal(data, &key)
	if err != nil {
		return err
	}

	k.Key = key
	return nil
}

type AddrPort struct {
	netip.AddrPort
}

func (a AddrPort) Value() (driver.Value, error) {
	if !a.IsValid() {
		return nil, nil
	}
	return a.String(), nil
}

func (a *AddrPort) Scan(value interface{}) error {
	if value == nil {
		return nil
	}
	str, ok := value.(string)
	if !ok {
		return fmt.Errorf("expected string for AddrPort, got %T", value)
	}
	ap, err := netip.ParseAddrPort(str)
	if err != nil {
		return err
	}
	a.AddrPort = ap
	return nil
}

func (a AddrPort) MarshalJSON() ([]byte, error) {
	if !a.IsValid() {
		return json.Marshal(nil)
	}
	return json.Marshal(a.String())
}

func (a *AddrPort) UnmarshalJSON(data []byte) error {
	var s *string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	ap, err := netip.ParseAddrPort(*s)
	if err != nil {
		return err
	}
	a.AddrPort = ap
	return nil
}

type Host struct {
	ID                 uuid.UUID `gorm:"primaryKey" json:"id" yaml:"id"`
	TenantID           string    `gorm:"default:'';index" json:"tenant_id"`
	Verbosity          int       `json:"verbosity" yaml:"verbosity"`
	FirewallInUse      string    `json:"firewallinuse" yaml:"firewallinuse"`
	Version            string    `json:"version" yaml:"version"`
	IPForwarding       bool      `json:"ipforwarding" yaml:"ipforwarding"`
	DaemonInstalled    bool      `json:"daemoninstalled" yaml:"daemoninstalled"`
	AutoUpdate         bool      `json:"autoupdate" yaml:"autoupdate"`
	HostPass           string    `json:"hostpass" yaml:"hostpass"`
	Name               string    `json:"name" yaml:"name"`
	OS                 string    `json:"os" yaml:"os"`
	OSFamily           string    `json:"os_family" yaml:"os_family"`
	OSVersion          string    `json:"os_version" yaml:"os_version"`
	KernelVersion      string    `json:"kernel_version" yaml:"kernel_version"`
	Interface          string    `json:"interface" yaml:"interface"`
	Debug              bool      `json:"debug" yaml:"debug"`
	ListenPort         int       `json:"listenport" yaml:"listenport"`
	WgPublicListenPort int       `json:"wg_public_listen_port" yaml:"wg_public_listen_port"`
	// TcpProxyEnabled: host accepts TCP/WSS framed WG uplinks (gateway listen is host-level).
	TcpProxyEnabled bool `json:"tcp_proxy_enabled" yaml:"tcp_proxy_enabled"`
	// TcpProxyListenPort: listen port when TcpProxyEnabled (default 443 if enabled with port 0).
	TcpProxyListenPort int `json:"tcp_proxy_listen_port" yaml:"tcp_proxy_listen_port"`
	// TcpProxyTLSMode: selfsigned (default) or proxy. Empty means selfsigned.
	TcpProxyTLSMode string `json:"tcp_proxy_tls_mode" yaml:"tcp_proxy_tls_mode"`
	// TcpProxyListenAddr: optional bind address (e.g. 127.0.0.1). Empty means all interfaces (:port).
	TcpProxyListenAddr string `json:"tcp_proxy_listen_addr,omitempty" yaml:"tcp_proxy_listen_addr,omitempty"`
	// TcpProxyPublicHostname: public DNS name clients dial when TLS mode is proxy
	// (e.g. gateway.example.com). Empty falls back to EndpointIP.
	TcpProxyPublicHostname string `json:"tcp_proxy_public_hostname,omitempty" yaml:"tcp_proxy_public_hostname,omitempty"`
	// TcpProxyCertFingerprint: SHA-256 hex of the leaf cert when tls mode is selfsigned.
	TcpProxyCertFingerprint string                      `json:"tcp_proxy_cert_fingerprint,omitempty" yaml:"tcp_proxy_cert_fingerprint,omitempty"`
	MTU                     int                         `json:"mtu" yaml:"mtu"`
	PublicKey               WgKey                       `json:"publickey" yaml:"publickey"`
	MacAddress              net.HardwareAddr            `json:"macaddress" yaml:"macaddress"`
	TrafficKeyPublic        datatypes.JSONSlice[byte]   `json:"traffickeypublic" yaml:"traffickeypublic"`
	Nodes                   datatypes.JSONSlice[string] `json:"nodes" yaml:"nodes"`
	Interfaces              datatypes.JSONSlice[Iface]  `json:"interfaces" yaml:"interfaces"`
	DefaultInterface        string                      `json:"defaultinterface" yaml:"defaultinterface"`
	EndpointIP              net.IP                      `json:"endpointip" yaml:"endpointip"`
	EndpointIPv6            net.IP                      `json:"endpointipv6" yaml:"endpointipv6"`
	IsDocker                bool                        `json:"isdocker" yaml:"isdocker"`
	IsK8S                   bool                        `json:"isk8s" yaml:"isk8s"`
	IsStaticPort            bool                        `json:"isstaticport" yaml:"isstaticport"`
	IsStatic                bool                        `json:"isstatic" yaml:"isstatic"`
	IsDefault               bool                        `json:"isdefault" yaml:"isdefault"`
	DNS                     string                      `json:"dns_status" yaml:"dns_status"`
	NatType                 string                      `json:"nat_type,omitempty" yaml:"nat_type,omitempty"`
	TurnEndpoint            *AddrPort                   `json:"turn_endpoint,omitempty" yaml:"turn_endpoint,omitempty"`
	PersistentKeepalive     time.Duration               `json:"persistentkeepalive" swaggertype:"primitive,integer" format:"int64" yaml:"persistentkeepalive"`
	Location                string                      `json:"location" yaml:"location"` // Format: "lat,lon"
	CountryCode             string                      `json:"country_code" yaml:"country_code"`
	EnableFlowLogs          bool                        `json:"enable_flow_logs" yaml:"enable_flow_logs"`
	// ManageSSH controls whether netclient runs its embedded SSH/SCP/SFTP
	// server on this host.
	ManageSSH bool `json:"manage_ssh" yaml:"manage_ssh"`
	// EnablePQC enables experimental post-quantum WireGuard PSK negotiation on netclient.
	EnablePQC bool `json:"enable_pqc" yaml:"enable_pqc"`

	// MDM device-matching identifiers. Reported by netclient on host check-in
	// and consumed by the MDM sync worker to match a Netmaker host to its
	// upstream MDM-managed device record.
	EntraDeviceID string `json:"entra_device_id" yaml:"entra_device_id"`
	SerialNumber  string `json:"serial_number"   yaml:"serial_number"`
	HardwareUUID  string `json:"hardware_uuid"   yaml:"hardware_uuid"`

	// OwnerUsername is the Netmaker user who registered this device (desktop/netclient).
	OwnerUsername string `json:"owner_username" yaml:"owner_username"`

	// MLKEMCiphertext carries the secret this host encapsulated to the server's
	// ML-KEM key. Hosts report it in models.HostUpdate, never in this struct.
	MLKEMCiphertext []byte `gorm:"column:mlkem_ciphertext" json:"-" yaml:"-"`

	CreatedAt time.Time `json:"created_at" yaml:"created_at"`
	UpdatedAt time.Time `json:"updated_at" yaml:"updated_at"`
}

const hostsTable = "hosts_v1"

func (h *Host) TableName() string {
	return hostsTable
}

func (h *Host) Create(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Host{}).Create(h).Error
}

func (h *Host) Get(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Host{}).
		Where("id = ?", h.ID).
		First(h).
		Error
}

func (h *Host) Count(ctx context.Context, options ...dbtypes.Option) (int, error) {
	var count int64
	query := db.FromContext(ctx).Model(&Host{})

	if tenantID := scope.ID(ctx); tenantID != "" {
		options = append(options, dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", hostsTable), tenantID))
	}

	for _, option := range options {
		query = option(query)
	}

	err := query.Count(&count).Error
	return int(count), err
}

func (h *Host) ListAll(ctx context.Context, options ...dbtypes.Option) ([]Host, error) {
	var hosts []Host
	query := db.FromContext(ctx).Model(&Host{})

	if tenantID := scope.ID(ctx); tenantID != "" {
		options = append(options, dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", hostsTable), tenantID))
	}

	for _, option := range options {
		query = option(query)
	}

	err := query.Find(&hosts).Error
	return hosts, err
}

// ExcludeHostsInNetworks returns a filter that excludes hosts that have at
// least one non-pending-delete node in any of the given networks. An empty
// networkIDs is a no-op, so callers can pass it unconditionally.
func ExcludeHostsInNetworks(ctx context.Context, networkIDs ...string) dbtypes.Option {
	return func(query *gorm.DB) *gorm.DB {
		if len(networkIDs) == 0 {
			return query
		}
		sub := db.FromContext(ctx).Session(&gorm.Session{NewDB: true}).
			Model(&Node{}).
			Select("host_id").
			Where("network_id IN ?", networkIDs).
			Where("pending_delete = ?", false)
		return query.Where(fmt.Sprintf("%s.id NOT IN (?)", hostsTable), sub)
	}
}

// ListOwnerUsernames returns the distinct usernames that have registered at
// least one host (user devices).
func (h *Host) ListOwnerUsernames(ctx context.Context) ([]string, error) {
	query := db.FromContext(ctx).Model(&Host{}).
		Where(fmt.Sprintf("%s.owner_username <> ''", hostsTable))
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", hostsTable), tenantID)(query)
	}
	var usernames []string
	err := query.Distinct("owner_username").Pluck("owner_username", &usernames).Error
	return usernames, err
}

func (h *Host) ListDistinct(ctx context.Context, field string) ([]string, error) {
	query := db.FromContext(ctx).Model(&Host{}).
		Where(fmt.Sprintf("%s.%s <> ''", hostsTable, field))
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", hostsTable), tenantID)(query)
	}
	var values []string
	err := query.Distinct(field).Order(field).Pluck(field, &values).Error
	return values, err
}

// Upsert saves the whole host row, except mlkem_ciphertext. Callers often save
// a copy of the host they loaded earlier, so including the ciphertext could undo
// a newer one. Only SetMLKEMCiphertext writes it.
func (h *Host) Upsert(ctx context.Context) error {
	return db.FromContext(ctx).Omit("mlkem_ciphertext").Save(h).Error
}

// SetMLKEMCiphertext persists the host's ML-KEM ciphertext.
func (h *Host) SetMLKEMCiphertext(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Host{}).
		Where("id = ?", h.ID).
		Update("mlkem_ciphertext", h.MLKEMCiphertext).Error
}

// SetTcpProxy persists TCP proxy listen settings on the host (source of truth for gateway listen).
func (h *Host) SetTcpProxy(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Host{}).
		Where("id = ?", h.ID).
		Updates(map[string]interface{}{
			"tcp_proxy_enabled":          h.TcpProxyEnabled,
			"tcp_proxy_listen_port":      h.TcpProxyListenPort,
			"tcp_proxy_tls_mode":         h.TcpProxyTLSMode,
			"tcp_proxy_listen_addr":      h.TcpProxyListenAddr,
			"tcp_proxy_public_hostname":  h.TcpProxyPublicHostname,
			"tcp_proxy_cert_fingerprint": h.TcpProxyCertFingerprint,
		}).Error
}

func (h *Host) Delete(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Host{}).
		Where("id = ?", h.ID).
		Delete(h).
		Error
}

func (h *Host) DeleteAll(ctx context.Context) error {
	if tenantID := scope.ID(ctx); tenantID != "" {
		return db.FromContext(ctx).Exec("DELETE FROM hosts_v1 WHERE tenant_id = ?", tenantID).Error
	}
	return db.FromContext(ctx).Exec("DELETE FROM hosts_v1").Error
}
