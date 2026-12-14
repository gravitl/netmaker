package types

import (
	"encoding/json"

	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
)

// LegacyNode - pre-host node record format. Some installs still have
// these records in the nodes table; used only during the v1.6.0 migration
// to detect and skip them.
type LegacyNode struct {
	ID                      string                      `json:"id,omitempty"            bson:"id,omitempty"            yaml:"id,omitempty"            validate:"required,min=5,id_unique"`
	Address                 string                      `json:"address"                 bson:"address"                 yaml:"address"                 validate:"omitempty,ipv4"`
	Address6                string                      `json:"address6"                bson:"address6"                yaml:"address6"                validate:"omitempty,ipv6"`
	LocalAddress            string                      `json:"localaddress"            bson:"localaddress"            yaml:"localaddress"            validate:"omitempty"`
	Interfaces              []schema.Iface              `json:"interfaces"                                             yaml:"interfaces"`
	Name                    string                      `json:"name"                    bson:"name"                    yaml:"name"                    validate:"omitempty,max=62,in_charset"`
	NetworkSettings         models.Network              `json:"networksettings"         bson:"networksettings"         yaml:"networksettings"         validate:"-"`
	ListenPort              int32                       `json:"listenport"              bson:"listenport"              yaml:"listenport"              validate:"omitempty,numeric,min=1024,max=65535"`
	LocalListenPort         int32                       `json:"locallistenport"         bson:"locallistenport"         yaml:"locallistenport"         validate:"numeric,min=0,max=65535"`
	PublicKey               string                      `json:"publickey"               bson:"publickey"               yaml:"publickey"               validate:"required,base64"`
	Endpoint                string                      `json:"endpoint"                bson:"endpoint"                yaml:"endpoint"                validate:"required,ip"`
	AllowedIPs              []string                    `json:"allowedips"              bson:"allowedips"              yaml:"allowedips"`
	PersistentKeepalive     int32                       `json:"persistentkeepalive"     bson:"persistentkeepalive"     yaml:"persistentkeepalive"     validate:"omitempty,numeric,max=1000"`
	IsHub                   string                      `json:"ishub"                   bson:"ishub"                   yaml:"ishub"                   validate:"checkyesorno"`
	AccessKey               string                      `json:"accesskey"               bson:"accesskey"               yaml:"accesskey"`
	Interface               string                      `json:"interface"               bson:"interface"               yaml:"interface"`
	LastModified            int64                       `json:"lastmodified"            bson:"lastmodified"            yaml:"lastmodified" swaggertype:"primitive,integer" format:"int64"`
	ExpirationDateTime      int64                       `json:"expdatetime"             bson:"expdatetime"             yaml:"expdatetime" swaggertype:"primitive,integer" format:"int64"`
	LastPeerUpdate          int64                       `json:"lastpeerupdate"          bson:"lastpeerupdate"          yaml:"lastpeerupdate" swaggertype:"primitive,integer" format:"int64"`
	LastCheckIn             int64                       `json:"lastcheckin"             bson:"lastcheckin"             yaml:"lastcheckin" swaggertype:"primitive,integer" format:"int64"`
	MacAddress              string                      `json:"macaddress"              bson:"macaddress"              yaml:"macaddress"`
	Password                string                      `json:"password"                bson:"password"                yaml:"password"                validate:"required,min=6"`
	Network                 string                      `json:"network"                 bson:"network"                 yaml:"network"                 validate:"network_exists"`
	IsRelayed               string                      `json:"isrelayed"               bson:"isrelayed"               yaml:"isrelayed"`
	IsPending               string                      `json:"ispending"               bson:"ispending"               yaml:"ispending"`
	IsRelay                 string                      `json:"isrelay"                 bson:"isrelay"                 yaml:"isrelay"                 validate:"checkyesorno"`
	IsDocker                string                      `json:"isdocker"                bson:"isdocker"                yaml:"isdocker"                validate:"checkyesorno"`
	IsK8S                   string                      `json:"isk8s"                   bson:"isk8s"                   yaml:"isk8s"                   validate:"checkyesorno"`
	IsEgressGateway         string                      `json:"isegressgateway"         bson:"isegressgateway"         yaml:"isegressgateway"         validate:"checkyesorno"`
	IsIngressGateway        string                      `json:"isingressgateway"        bson:"isingressgateway"        yaml:"isingressgateway"        validate:"checkyesorno"`
	EgressGatewayRanges     []string                    `json:"egressgatewayranges"     bson:"egressgatewayranges"     yaml:"egressgatewayranges"`
	EgressGatewayNatEnabled string                      `json:"egressgatewaynatenabled" bson:"egressgatewaynatenabled" yaml:"egressgatewaynatenabled"`
	EgressGatewayRequest    models.EgressGatewayRequest `json:"egressgatewayrequest"    bson:"egressgatewayrequest"    yaml:"egressgatewayrequest"`
	RelayAddrs              []string                    `json:"relayaddrs"              bson:"relayaddrs"              yaml:"relayaddrs"`
	FailoverNode            string                      `json:"failovernode"            bson:"failovernode"            yaml:"failovernode"`
	IngressGatewayRange     string                      `json:"ingressgatewayrange"     bson:"ingressgatewayrange"     yaml:"ingressgatewayrange"`
	IngressGatewayRange6    string                      `json:"ingressgatewayrange6"    bson:"ingressgatewayrange6"    yaml:"ingressgatewayrange6"`
	// IsStatic - refers to if the Endpoint is set manually or dynamically
	IsStatic        string             `json:"isstatic"                bson:"isstatic"                yaml:"isstatic"                validate:"checkyesorno"`
	UDPHolePunch    string             `json:"udpholepunch"            bson:"udpholepunch"            yaml:"udpholepunch"            validate:"checkyesorno"`
	DNSOn           string             `json:"dnson"                   bson:"dnson"                   yaml:"dnson"                   validate:"checkyesorno"`
	IsServer        string             `json:"isserver"                bson:"isserver"                yaml:"isserver"                validate:"checkyesorno"`
	Action          string             `json:"action"                  bson:"action"                  yaml:"action"`
	IPForwarding    string             `json:"ipforwarding"            bson:"ipforwarding"            yaml:"ipforwarding"            validate:"checkyesorno"`
	OS              string             `json:"os"                      bson:"os"                      yaml:"os"`
	MTU             int32              `json:"mtu"                     bson:"mtu"                     yaml:"mtu"`
	Version         string             `json:"version"                 bson:"version"                 yaml:"version"`
	Server          string             `json:"server"                  bson:"server"                  yaml:"server"`
	TrafficKeys     models.TrafficKeys `json:"traffickeys"             bson:"traffickeys"             yaml:"traffickeys"`
	FirewallInUse   string             `json:"firewallinuse"           bson:"firewallinuse"           yaml:"firewallinuse"`
	InternetGateway string             `json:"internetgateway"         bson:"internetgateway"         yaml:"internetgateway"`
	Connected       string             `json:"connected"               bson:"connected"               yaml:"connected"               validate:"checkyesorno"`
	// == PRO ==
	DefaultACL string `json:"defaultacl,omitempty"    bson:"defaultacl,omitempty"    yaml:"defaultacl,omitempty"    validate:"checkyesornoorunset"`
	OwnerID    string `json:"ownerid,omitempty"       bson:"ownerid,omitempty"       yaml:"ownerid,omitempty"`
	Failover   string `json:"failover"                bson:"failover"                yaml:"failover"                validate:"checkyesorno"`
}

// IsLegacyNode - checks if a node record is legacy or not.
func IsLegacyNode(record string) bool {
	var currentNode models.Node
	var legacyNode LegacyNode
	currentNodeErr := json.Unmarshal([]byte(record), &currentNode)
	legacyNodeErr := json.Unmarshal([]byte(record), &legacyNode)
	return currentNodeErr != nil && legacyNodeErr == nil
}
