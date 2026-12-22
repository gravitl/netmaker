package models

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gravitl/netmaker/schema"
)

// ExtClient - struct for external clients
type ExtClient struct {
	ID              string   `json:"id"`
	TenantID        string   `json:"tenant_id"`
	ClientID        string   `json:"clientid" bson:"clientid"`
	PrivateKey      string   `json:"privatekey" bson:"privatekey"`
	PublicKey       string   `json:"publickey" bson:"publickey"`
	// EnableStaticPQC enables server-managed WireGuard PSK for this config client.
	EnableStaticPQC bool `json:"enable_static_pqc" bson:"enable_static_pqc"`
	// StaticPSKEnc is sealed at-rest material; stripped from list/get responses.
	StaticPSKEnc string `json:"-" bson:"-"`
	// StaticPSKVersion increments on generate/regenerate.
	StaticPSKVersion int `json:"static_psk_version,omitempty" bson:"static_psk_version,omitempty"`
	// StaticPSKUpdatedAt is when the sealed PSK was last written.
	StaticPSKUpdatedAt *time.Time `json:"static_psk_updated_at,omitempty" bson:"static_psk_updated_at,omitempty"`
	Network            string     `json:"network" bson:"network"`
	DNS             string   `json:"dns" bson:"dns"`
	Address         string   `json:"address" bson:"address"`
	Address6        string   `json:"address6" bson:"address6"`
	ExtraAllowedIPs []string `json:"extraallowedips" bson:"extraallowedips"`
	AllowedIPs      []string `json:"allowed_ips"`
	// IncludeNetworkEgressRanges controls whether this client's config lists the
	// network's egress ranges. Nil keeps the historical behavior and includes them.
	IncludeNetworkEgressRanges *bool  `json:"include_network_egress_ranges,omitempty" bson:"include_network_egress_ranges,omitempty"`
	IngressGatewayID           string `json:"ingressgatewayid" bson:"ingressgatewayid"`
	IngressGatewayEndpoint     string `json:"ingressgatewayendpoint" bson:"ingressgatewayendpoint"`
	// SelectedInternetEgressID is the internet egress this config file uses for full-tunnel exit (empty = none).
	SelectedInternetEgressID          string              `json:"selected_internet_egress_id" bson:"selected_internet_egress_id"`
	LastModified                      int64               `json:"lastmodified" bson:"lastmodified" swaggertype:"primitive,integer" format:"int64"`
	Enabled                           bool                `json:"enabled" bson:"enabled"`
	OwnerID                           string              `json:"ownerid" bson:"ownerid"`
	DeniedACLs                        map[string]struct{} `json:"deniednodeacls" bson:"acls,omitempty"`
	RemoteAccessClientID              string              `json:"remote_access_client_id"`
	PostUp                            string              `json:"postup" bson:"postup"`
	PostDown                          string              `json:"postdown" bson:"postdown"`
	Tags                              map[TagID]struct{}  `json:"tags"`
	OS                                string              `json:"os"`
	OSFamily                          string              `json:"os_family" yaml:"os_family"`
	OSVersion                         string              `json:"os_version" yaml:"os_version"`
	KernelVersion                     string              `json:"kernel_version" yaml:"kernel_version"`
	ClientVersion                     string              `json:"client_version"`
	DeviceID                          string              `json:"device_id"`
	DeviceName                        string              `json:"device_name"`
	PublicEndpoint                    string              `json:"public_endpoint"`
	Country                           string              `json:"country"`
	Location                          string              `json:"location"`
	PostureChecksViolations           []Violation         `json:"posture_check_violations"`
	PostureCheckVolationSeverityLevel schema.Severity     `json:"posture_check_violation_severity_level"`
	LastEvaluationCycleID             string              `json:"-"`
	LastEvaluatedAt                   time.Time           `json:"last_evaluated_at"`
	JITExpiresAt                      *time.Time          `json:"jit_expires_at,omitempty" bson:"jit_expires_at,omitempty"`
	Status                            schema.NodeStatus   `json:"status" bson:"status"`
	Mutex                             *sync.Mutex         `json:"-"`
}

// IncludesNetworkEgressRanges reports whether this client's config should list
// network egress ranges. An unset flag includes them.
func (extPeer ExtClient) IncludesNetworkEgressRanges() bool {
	return extPeer.IncludeNetworkEgressRanges == nil || *extPeer.IncludeNetworkEgressRanges
}

func (extPeer *ExtClient) AddressIPNet4() net.IPNet {
	return net.IPNet{IP: net.ParseIP(extPeer.Address), Mask: net.CIDRMask(32, 32)}
}

func (extPeer *ExtClient) AddressIPNet6() net.IPNet {
	return net.IPNet{IP: net.ParseIP(extPeer.Address6), Mask: net.CIDRMask(128, 128)}
}

// CustomExtClient - struct for CustomExtClient params
type CustomExtClient struct {
	ClientID        string   `json:"clientid,omitempty"`
	PublicKey       string   `json:"publickey,omitempty"`
	DNS             string   `json:"dns,omitempty"`
	ExtraAllowedIPs []string `json:"extraallowedips,omitempty"`
	Enabled         bool     `json:"enabled,omitempty"`
	// IncludeNetworkEgressRanges, when set, is stored on the client. Nil leaves
	// the stored value unchanged. False skips network egress ranges in the config.
	IncludeNetworkEgressRanges *bool               `json:"include_network_egress_ranges,omitempty"`
	DeniedACLs                 map[string]struct{} `json:"deniednodeacls" bson:"acls,omitempty"`
	RemoteAccessClientID       string              `json:"remote_access_client_id"` // unique ID (MAC address) of RAC machine
	// PostUp/PostDown are pointers so update payloads can distinguish omit
	// (nil → leave unchanged) from an explicit empty string (clear the script).
	PostUp                     *string       `json:"postup,omitempty" bson:"postup" validate:"omitempty,max=1024"`
	PostDown                   *string       `json:"postdown,omitempty" bson:"postdown" validate:"omitempty,max=1024"`
	Tags                       ExtClientTags `json:"tags,omitempty"`
	DeviceID                   string        `json:"device_id"`
	DeviceName                 string        `json:"device_name"`
	IsAlreadyConnectedToInetGw bool          `json:"is_already_connected_to_inet_gw"`
	PublicEndpoint             string        `json:"public_endpoint"`
	OS                         string        `json:"os"`
	OSFamily                   string        `json:"os_family" yaml:"os_family"`
	OSVersion                  string        `json:"os_version"                      yaml:"os_version"`
	KernelVersion              string        `json:"kernel_version" yaml:"kernel_version"`
	ClientVersion              string        `json:"client_version"`
	Country                    string        `json:"country"`
	Location                   string        `json:"location"` //format: lat,long
	UseInternetEgress          *bool         `json:"use_internet_egress,omitempty"`
	SelectedInternetEgressID   string        `json:"selected_internet_egress_id,omitempty"`
	// EnableStaticPQC, when set, toggles STATIC PSK for the ExtClient.
	// Nil leaves the stored value unchanged on update.
	EnableStaticPQC *bool `json:"enable_static_pqc,omitempty"`
}

// ExtClientTags is the tag set stored on an extclient. JSON requests send a list of tag IDs.
type ExtClientTags map[TagID]struct{}

func (t *ExtClientTags) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if data[0] == '[' {
		var ids []string
		if err := json.Unmarshal(data, &ids); err != nil {
			return err
		}
		set := make(ExtClientTags, len(ids))
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			set[TagID(id)] = struct{}{}
		}
		*t = set
		return nil
	}
	var set map[TagID]struct{}
	if err := json.Unmarshal(data, &set); err != nil {
		return err
	}
	*t = set
	return nil
}

func (t ExtClientTags) Map() map[TagID]struct{} {
	if t == nil {
		return nil
	}
	return map[TagID]struct{}(t)
}

func ConvertToStaticNode(ext ExtClient) Node {
	if ext.Tags == nil {
		ext.Tags = make(map[TagID]struct{})
	}
	return Node{
		CommonNode: CommonNode{
			Network:  ext.Network,
			Address:  ext.AddressIPNet4(),
			Address6: ext.AddressIPNet6(),
		},
		Tags:                               ext.Tags,
		IsStatic:                           true,
		StaticNode:                         ext,
		IsUserNode:                         ext.RemoteAccessClientID != "" || ext.DeviceID != "",
		Mutex:                              ext.Mutex,
		CountryCode:                        ext.Country,
		Location:                           ext.Location,
		PostureChecksViolations:            ext.PostureChecksViolations,
		PostureCheckViolationSeverityLevel: ext.PostureCheckVolationSeverityLevel,
		LastEvaluatedAt:                    ext.LastEvaluatedAt,
	}
}
