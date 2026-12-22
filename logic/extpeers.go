package logic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/goombaio/namegenerator"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"golang.org/x/exp/slog"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

var ErrClientLimitExceeded = errors.New("client limit reached for this tenant, please upgrade your license")

// ErrExtClientNameIsID is returned when an ext client's name is a uuid, which
// would be indistinguishable from an ext client id.
var ErrExtClientNameIsID = errors.New("ext client name cannot be a uuid")

var ClientLimitExceeded = func(ctx context.Context) bool {
	return false
}

// ExtClient.GetEgressRangesOnNetwork - returns the egress ranges on network of ext client.
// Internet egress (0.0.0.0/0, ::/0) is excluded here: full-tunnel is opt-in via
// SelectedInternetEgressID and is applied only by ExtClientUsesInternetEgress /
// GetExtclientAllowedIPs (and the matching config-file path).
func GetEgressRangesOnNetwork(ctx context.Context, client *models.ExtClient) ([]string, error) {

	var result []string
	eli, _ := (&schema.Egress{Network: client.Network}).ListByNetwork(ctx)
	staticNode := models.ConvertToStaticNode(*client)
	userPolicies := ListNetworkAccessUserPolicies(ctx, schema.NetworkID(client.Network))
	defaultUserPolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(client.Network), schema.UserPolicy)

	for _, eI := range eli {
		if !eI.Status {
			continue
		}
		// Full-tunnel exit must not appear as a normal egress range in AllowedIPs.
		if IsEgressInternetGateway(eI) {
			continue
		}
		if !IsDomainBasedEgress(eI) && eI.Range == "" {
			continue
		}
		if IsDomainBasedEgress(eI) && !HasEgressDomainAns(eI) {
			continue
		}
		rangesToBeAdded := []string{}
		if IsDomainBasedEgress(eI) {
			rangesToBeAdded = append(rangesToBeAdded, AllDomainAnsFromEgress(eI)...)
		} else {
			// Use virtual NAT range if enabled, otherwise use original range
			egressRange := eI.Range
			if eI.Nat && eI.VirtualRange != "" {
				egressRange = eI.VirtualRange
			}
			rangesToBeAdded = append(rangesToBeAdded, egressRange)
		}
		if defaultUserPolicy.Enabled {
			result = append(result, rangesToBeAdded...)
		} else {
			if staticNode.IsUserNode && staticNode.StaticNode.OwnerID != "" {
				user := &schema.User{Username: staticNode.StaticNode.OwnerID}
				err := user.GetWithMembership(ctx)
				if err != nil {
					return []string{}, errors.New("user not found")
				}
				if DoesUserHaveAccessToEgress(user, &eI, userPolicies) {
					result = append(result, rangesToBeAdded...)
				}
			} else {
				result = append(result, rangesToBeAdded...)
			}
		}

	}
	// Routing only: these ranges go in the config regardless of policy, because the
	// config is a static file and cannot be re-issued when policies change. Whether
	// the traffic is permitted is enforced by the ACL rules on the gateway.
	extclients, _ := GetNetworkExtClients(ctx, client.Network)
	for _, extclient := range extclients {
		if extclient.ClientID == client.ClientID {
			continue
		}
		result = append(result, extclient.ExtraAllowedIPs...)
	}

	return UniqueIPNetStrList(result), nil
}

// UniqueIPNetList deduplicates and sorts a list of CIDR strings.
func UniqueIPNetStrList(ipnets []string) []string {
	uniqueMap := make(map[string]struct{})

	for _, cidr := range ipnets {
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			continue // skip invalid CIDR strings
		}
		key := ipnet.String() // normalized CIDR
		uniqueMap[key] = struct{}{}
	}

	// Convert map keys to slice
	uniqueList := make([]string, 0, len(uniqueMap))
	for cidr := range uniqueMap {
		uniqueList = append(uniqueList, cidr)
	}

	sort.Strings(uniqueList)
	return uniqueList
}

// DeleteExtClient deletes an existing ext client, its posture check
// violations and its references in acl policies.
func DeleteExtClient(ctx context.Context, extClient models.ExtClient) error {
	_extClient := &schema.Extclient{ID: extClient.ID}
	// fetch the extclient first, to delete its tag members once it is deleted.
	if err := _extClient.Get(ctx); err != nil {
		return err
	}
	if err := _extClient.Delete(ctx); err != nil {
		return err
	}
	err := (&schema.TagMember{
		SubjectType: schema.TagMemberSubjectTypeExtclient,
		SubjectID:   _extClient.ID,
		TenantID:    _extClient.TenantID,
		NetworkID:   _extClient.NetworkID,
	}).DeleteBySubject(ctx)
	if err != nil {
		return err
	}
	if err := _extClient.DeleteViolations(ctx); err != nil {
		slog.Error("failed to delete ext client posture check violations", "id", extClient.ID, "error", err)
	}
	releaseExtClientAddresses(ctx, extClient)
	if extClient.RemoteAccessClientID != "" {
		LogEvent(ctx, &models.Event{
			Action: schema.Disconnect,
			Source: models.Subject{
				ID:   extClient.OwnerID,
				Name: extClient.OwnerID,
				Type: schema.UserSub,
			},
			TriggeredBy: extClient.OwnerID,
			Target: models.Subject{
				ID:   extClient.Network,
				Name: extClient.Network,
				Type: schema.NetworkSub,
				Info: extClient,
			},
			NetworkID: schema.NetworkID(extClient.Network),
			Origin:    schema.ClientApp,
		})
	}
	detachedCtx := scope.WithContext(db.WithContext(context.Background()), scope.Level(ctx), scope.ID(ctx))
	go RemoveNodeFromAclPolicy(detachedCtx, models.ConvertToStaticNode(extClient))
	return nil
}

// releaseExtClientAddresses releases the addresses of a deleted extclient, so
// that they can be reallocated.
func releaseExtClientAddresses(ctx context.Context, extClient models.ExtClient) {
	network := &schema.Network{Name: extClient.Network}
	if err := network.Get(ctx); err != nil {
		slog.Error("failed to release extclient addresses", "extclient", extClient.ID, "network", extClient.Network, "error", err)
		return
	}
	for _, address := range []string{extClient.Address, extClient.Address6} {
		addr, err := netip.ParseAddr(address)
		if err != nil {
			continue
		}
		allocation := &schema.IPAllocation{
			TenantID:  network.TenantID,
			NetworkID: network.ID,
			OwnerType: schema.IPOwnerExtClient,
			OwnerID:   extClient.ID,
		}
		allocation.SetAddress(addr)
		if err := allocation.Release(ctx); err != nil {
			slog.Error("failed to release extclient address", "extclient", extClient.ID, "address", address, "error", err)
		}
	}
}

//TODO - enforce extclient-to-extclient on ingress gw
/* 1. fetch all non-user static nodes
a. check against each user node, if allowed add rule

*/

// ErrIncompletePeerUpdate marks a usable notification that must not be cached.
var ErrIncompletePeerUpdate = errors.New("failed to retrieve external clients")

type extClientLookupFailedKey struct{}

func recordExtClientListError(ctx context.Context, err error) {
	if failed, ok := ctx.Value(extClientLookupFailedKey{}).(*atomic.Bool); ok && !failed.Swap(true) {
		slog.Error("failed to retrieve external clients", "error", err)
	}
}

// GetNetworkExtClients - gets the ext clients of given network
func GetNetworkExtClients(ctx context.Context, network string) ([]models.ExtClient, error) {
	_extclients, err := (&schema.Extclient{Network: &schema.Network{Name: network}}).ListByNetwork(ctx)
	if err != nil {
		if network != "" {
			recordExtClientListError(ctx, err)
		}
		return nil, err
	}
	if len(_extclients) == 0 {
		return []models.ExtClient{}, nil
	}

	extclients := make([]models.ExtClient, 0, len(_extclients))
	withTags := WithTagMembers(ctx, schema.TagMemberSubjectTypeExtclient, _extclients[0].NetworkID)
	for i := range _extclients {
		extclients = append(extclients, *ConvertSchemaExtclientToModelsExtClientWithContext(ctx, &_extclients[i], SkipViolations(), withTags))
	}
	return extclients, nil
}

// GetNetworkExtClientsByIDs gets the ext clients on a network that match the
// given ids or names. Identifiers that match nothing are left out.
func GetNetworkExtClientsByIDs(ctx context.Context, network string, clientIDs []string) ([]models.ExtClient, error) {
	var ids, names []string
	for _, clientID := range clientIDs {
		if IsExtClientID(clientID) {
			ids = append(ids, clientID)
		} else {
			names = append(names, clientID)
		}
	}
	if len(ids) == 0 && len(names) == 0 {
		return []models.ExtClient{}, nil
	}

	table := (&schema.Extclient{}).TableName()
	byIDsOrNames := func(query *gorm.DB) *gorm.DB {
		switch {
		case len(ids) > 0 && len(names) > 0:
			return query.Where(fmt.Sprintf("(%s.id IN ? OR %s.name IN ?)", table, table), ids, names)
		case len(ids) > 0:
			return query.Where(fmt.Sprintf("%s.id IN ?", table), ids)
		default:
			return query.Where(fmt.Sprintf("%s.name IN ?", table), names)
		}
	}

	_extclients, err := (&schema.Extclient{Network: &schema.Network{Name: network}}).ListByNetwork(ctx, byIDsOrNames)
	if err != nil {
		return nil, err
	}

	extclients := make([]models.ExtClient, 0, len(_extclients))
	for i := range _extclients {
		extclients = append(extclients, *ConvertSchemaExtclientToModelsExtClientWithContext(ctx, &_extclients[i], SkipViolations()))
	}
	return extclients, nil
}

// GetExtClient - gets a single ext client on a network by its id or its name
func GetExtClient(ctx context.Context, clientid string, network string) (models.ExtClient, error) {
	_extclient := &schema.Extclient{
		Network: &schema.Network{Name: network},
	}
	if IsExtClientID(clientid) {
		_extclient.ID = clientid
	} else {
		_extclient.Name = clientid
	}
	if err := _extclient.Get(ctx); err != nil {
		return models.ExtClient{}, err
	}

	extclient := ConvertSchemaExtclientToModelsExtClientWithContext(ctx, _extclient)
	if extclient.Network != network {
		return models.ExtClient{}, gorm.ErrRecordNotFound
	}
	return *extclient, nil
}

// IsExtClientID reports whether the ext client identifier is an id, as
// opposed to a name. Names can't be uuids, see SaveExtClient.
func IsExtClientID(clientid string) bool {
	return len(clientid) == 36 && uuid.Validate(clientid) == nil
}

func GenerateNodeName(ctx context.Context, network string) (string, error) {
	nameGenerator := namegenerator.NewNameGenerator(time.Now().UTC().UnixNano())
	// Most generated names are longer than the 15 character client-id limit.
	// Those must not count as failed attempts, or a bulk create drops clients
	// once ten long names come up in a row.
	for attempt := 0; attempt < 200; attempt++ {
		name := nameGenerator.Generate()
		if len(name) > 15 {
			continue
		}
		_, err := GetExtClient(ctx, name, network)
		if err == nil {
			continue
		}
		return name, nil
	}
	return "", errors.New("couldn't generate random name, try again")
}

// SaveExtClient creates the ext client if it has no ID, else updates it.
// Posture check violations are not saved, use Extclient.UpsertViolations.
func SaveExtClient(ctx context.Context, extclient *models.ExtClient) error {
	if extclient.ID == "" {
		return CreateExtClient(ctx, extclient)
	}
	_extclient, err := convertExtClientForSave(ctx, extclient)
	if err != nil {
		return err
	}
	if err = _extclient.Update(ctx); err != nil {
		return err
	}
	return SetNetworkNodesLastModified(ctx, extclient.Network)
}

// CreateExtClient creates the ext client. Its ID is kept if set, so that
// its addresses can be allocated to the ID before it is created.
func CreateExtClient(ctx context.Context, extclient *models.ExtClient) error {
	_extclient, err := convertExtClientForSave(ctx, extclient)
	if err != nil {
		return err
	}
	if err = _extclient.Create(ctx); err != nil {
		return err
	}
	extclient.ID = _extclient.ID
	return SetNetworkNodesLastModified(ctx, extclient.Network)
}

func convertExtClientForSave(ctx context.Context, extclient *models.ExtClient) (*schema.Extclient, error) {
	if IsExtClientID(extclient.ClientID) {
		return nil, ErrExtClientNameIsID
	}
	if extclient.TenantID == "" {
		extclient.TenantID = scope.ID(ctx)
	}
	return ConvertModelsExtClientToSchemaExtclient(extclient)
}

// UpdateExtClient - updates an ext client with new values
func UpdateExtClient(old *models.ExtClient, update *models.CustomExtClient) models.ExtClient {
	new := *old
	new.ClientID = update.ClientID
	if update.PublicKey != "" && old.PublicKey != update.PublicKey {
		new.PublicKey = update.PublicKey
	}
	if update.DNS != old.DNS {
		new.DNS = update.DNS
	}
	if update.Enabled != old.Enabled {
		new.Enabled = update.Enabled
	}
	new.ExtraAllowedIPs = update.ExtraAllowedIPs
	if update.IncludeNetworkEgressRanges != nil {
		new.IncludeNetworkEgressRanges = update.IncludeNetworkEgressRanges
	}
	if update.DeniedACLs != nil && !reflect.DeepEqual(old.DeniedACLs, update.DeniedACLs) {
		new.DeniedACLs = update.DeniedACLs
	}
	// PostUp/PostDown are *string: nil leaves the stored script unchanged;
	// non-nil (including "") applies the value after normalizing newlines.
	if update.PostUp != nil {
		new.PostUp = strings.Replace(*update.PostUp, "\r\n", "\n", -1)
	}
	if update.PostDown != nil {
		new.PostDown = strings.Replace(*update.PostDown, "\r\n", "\n", -1)
	}
	if update.Location != "" && update.Location != old.Location {
		new.Location = update.Location
	}
	if update.Country != "" && update.Country != old.Country {
		new.Country = strings.ToUpper(update.Country)
	}
	if update.DeviceID != "" && old.DeviceID == "" {
		new.DeviceID = update.DeviceID
	}
	if update.OS != "" {
		new.OS = update.OS
	}
	if update.OSFamily != "" {
		new.OSFamily = update.OSFamily
	}
	if update.OSVersion != "" {
		new.OSVersion = update.OSVersion
	}
	if update.KernelVersion != "" {
		new.KernelVersion = update.KernelVersion
	}
	if update.ClientVersion != "" {
		new.ClientVersion = update.ClientVersion
	}
	if update.EnableStaticPQC != nil {
		new.EnableStaticPQC = *update.EnableStaticPQC
	}
	return new
}

// GetGatewayExtClients - gets the ext clients attached to the gateway
func GetGatewayExtClients(ctx context.Context, gatewayID string) ([]models.ExtClient, error) {
	return listExtClients(ctx, dbtypes.WithFilter(fmt.Sprintf("%s.ingress_gateway_id", (&schema.Extclient{}).TableName()), gatewayID))
}

// GetAllExtClients - gets all ext clients from DB
func GetAllExtClients(ctx context.Context) ([]models.ExtClient, error) {
	return listExtClients(ctx)
}

// GetAllExtClientsWithStatus - returns all external clients with
// given status.
func GetAllExtClientsWithStatus(ctx context.Context, status schema.NodeStatus) ([]models.ExtClient, error) {
	return listExtClients(ctx, dbtypes.WithFilter(fmt.Sprintf("%s.status", (&schema.Extclient{}).TableName()), status))
}

// listExtClients lists the ext clients of the tenant in the context matching
// the options, without their posture check violations.
func listExtClients(ctx context.Context, options ...dbtypes.Option) ([]models.ExtClient, error) {
	// the inner join skips the ext clients of deleted networks, and populates
	// the network of the rest for the conversion.
	options = append(options, func(db *gorm.DB) *gorm.DB {
		return db.InnerJoins("Network")
	})
	_extclients, err := (&schema.Extclient{}).ListAll(ctx, options...)
	if err != nil {
		recordExtClientListError(ctx, err)
		return nil, err
	}

	extclients := make([]models.ExtClient, 0, len(_extclients))
	withTags := WithTagMembers(ctx, schema.TagMemberSubjectTypeExtclient, "")
	for i := range _extclients {
		extclients = append(extclients, *ConvertSchemaExtclientToModelsExtClientWithContext(ctx, &_extclients[i], SkipViolations(), withTags))
	}
	return extclients, nil
}

// ToggleExtClientConnectivity - enables or disables an ext client
//
// Flips Enabled in place and saves. Does not go through UpdateExtClient with a
// sparse CustomExtClient (nil PostUp/PostDown would leave scripts unchanged
// now, but toggling still bypasses the full update path).
func ToggleExtClientConnectivity(ctx context.Context, client *models.ExtClient, enable bool) (models.ExtClient, error) {
	if client == nil {
		return models.ExtClient{}, errors.New("nil ext client")
	}
	if client.Enabled == enable {
		return *client, nil
	}
	updated := *client
	updated.Enabled = enable
	if err := SaveExtClient(ctx, &updated); err != nil {
		slog.Error("failed to save updated ext client during update", "id", updated.ClientID, "network", updated.Network, "error", err)
		return updated, err
	}
	return updated, nil
}

func GetExtPeers(ctx context.Context, g *PeerGraph, node, peer *models.Node, addressIdentityMap map[string]models.PeerIdentity) ([]wgtypes.PeerConfig, []models.IDandAddr, []models.EgressNetworkRoutes, error) {
	var peers []wgtypes.PeerConfig
	var idsAndAddr []models.IDandAddr
	var egressRoutes []models.EgressNetworkRoutes
	// only this gateway's ext clients matter; most gateways have none, and
	// this runs for every gateway peer of every host in a peer update
	extPeers, err := g.GatewayExtClients(ctx, node.ID.String())
	if err != nil {
		return peers, idsAndAddr, egressRoutes, err
	}
	if len(extPeers) == 0 {
		return peers, idsAndAddr, egressRoutes, nil
	}
	var skipFlowLogs bool
	if !GetFeatureFlags(ctx).EnableFlowLogs || !GetServerSettings(ctx).EnableFlowLogs {
		skipFlowLogs = true
	}
	host, err := g.Host(ctx, node.HostID)
	if err != nil {
		return peers, idsAndAddr, egressRoutes, err
	}
	defaultDevicePolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	devicePolicies := prepareDevicePolicies(ctx, ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network)))
	for _, extPeer := range extPeers {
		extPeer := extPeer
		if host.PublicKey.String() == extPeer.PublicKey ||
			extPeer.IngressGatewayID != node.ID.String() || !extPeer.Enabled {
			continue
		}
		// Host-backed user devices use user policies; leave ExtClient RAC/non-RAC as-is.
		if IsUserOwnedDevice(peer) {
			if !PeerAllowed(ctx, *peer, models.ConvertToStaticNode(extPeer), false) {
				continue
			}
		} else if extPeer.RemoteAccessClientID == "" {
			if !extclientAllowed(devicePolicies, extPeer, *peer, defaultDevicePolicy.Enabled) {
				continue
			}
		} else {
			if ok, _ := IsUserAllowedToCommunicate(ctx, extPeer.OwnerID, *peer); !ok {
				continue
			}
		}

		pubkey, err := wgtypes.ParseKey(extPeer.PublicKey)
		if err != nil {
			logger.Log(1, "error parsing ext pub key:", err.Error())
			continue
		}
		psk, err := ExtClientStaticPSKKey(ctx, &extPeer)
		if err != nil {
			logger.Log(1, "error opening static PSK for ext client", extPeer.ClientID, err.Error())
			continue
		}

		var allowedips []net.IPNet
		var peer wgtypes.PeerConfig
		var extPeerAddr4, extPeerAddr6 net.IPNet
		if extPeer.Address != "" {
			extPeerAddr4 = net.IPNet{
				IP:   net.ParseIP(extPeer.Address),
				Mask: net.CIDRMask(32, 32),
			}
			if extPeerAddr4.IP != nil && extPeerAddr4.Mask != nil {
				allowedips = append(allowedips, extPeerAddr4)
			}
		}

		if extPeer.Address6 != "" {
			extPeerAddr6 = net.IPNet{
				IP:   net.ParseIP(extPeer.Address6),
				Mask: net.CIDRMask(128, 128),
			}
			if extPeerAddr6.IP != nil && extPeerAddr6.Mask != nil {
				allowedips = append(allowedips, extPeerAddr6)
			}
		}
		for _, extraAllowedIP := range extPeer.ExtraAllowedIPs {
			_, cidr, err := net.ParseCIDR(extraAllowedIP)
			if err == nil {
				allowedips = append(allowedips, *cidr)
			}
		}
		egressRoutes = append(egressRoutes, getExtPeerEgressRoute(*node, extPeer)...)
		primaryAddr := extPeer.Address
		if primaryAddr == "" {
			primaryAddr = extPeer.Address6
		}
		peer = wgtypes.PeerConfig{
			PublicKey:         pubkey,
			ReplaceAllowedIPs: true,
			AllowedIPs:        allowedips,
			// ExtClient PSK ownership is STATIC or NONE. Always set a non-nil
			// key: real PSK when enabled, zero key to clear when disabled.
			PresharedKey: psk,
		}
		peers = append(peers, peer)
		peerInfo := models.IDandAddr{
			ID:          peer.PublicKey.String(),
			Name:        extPeer.ClientID,
			Address:     primaryAddr,
			Address4:    extPeer.Address,
			Address6:    extPeer.Address6,
			IsExtClient: true,
		}
		if extPeer.DeviceID != "" || extPeer.RemoteAccessClientID != "" {
			peerInfo.UserName = extPeer.OwnerID
		}
		idsAndAddr = append(idsAndAddr, peerInfo)

		if !skipFlowLogs {
			if extPeerAddr4.IP != nil {
				peerID := extPeer.ClientID
				peerType := models.PeerType_WireGuard
				if extPeer.RemoteAccessClientID != "" {
					peerID = extPeer.OwnerID
					peerType = models.PeerType_User
				}

				addressIdentityMap[extPeerAddr4.IP.String()+"/32"] = models.PeerIdentity{
					ID:   peerID,
					Type: peerType,
					Name: peerID,
				}
			}

			if extPeerAddr6.IP != nil {
				peerID := extPeer.ClientID
				peerType := models.PeerType_WireGuard
				if extPeer.RemoteAccessClientID != "" {
					peerID = extPeer.OwnerID
					peerType = models.PeerType_User
				}

				addressIdentityMap[extPeerAddr6.IP.String()+"/128"] = models.PeerIdentity{
					ID:   peerID,
					Type: peerType,
					Name: peerID,
				}
			}
		}

	}
	return peers, idsAndAddr, egressRoutes, nil
}

func getExtPeerEgressRoute(node models.Node, extPeer models.ExtClient) (egressRoutes []models.EgressNetworkRoutes) {
	r := models.EgressNetworkRoutes{
		PeerKey:       extPeer.PublicKey,
		EgressGwAddr:  extPeer.AddressIPNet4(),
		EgressGwAddr6: extPeer.AddressIPNet6(),
		NodeAddr:      node.Address,
		NodeAddr6:     node.Address6,
		EgressRanges:  extPeer.ExtraAllowedIPs,
		Network:       node.Network,
	}
	for _, extraAllowedIP := range extPeer.ExtraAllowedIPs {
		r.EgressRangesWithMetric = append(r.EgressRangesWithMetric, models.EgressRangeMetric{
			Network:     extraAllowedIP,
			RouteMetric: 256,
		})
	}
	egressRoutes = append(egressRoutes, r)
	return
}

// extPeerAllowed reports whether node should receive an extclient's extra
// allowed IPs. User devices follow user policies. Other nodes follow device policies.
func extPeerAllowed(ctx context.Context, policies []preparedDevicePolicy, extPeer models.ExtClient, node models.Node, defaultEnabled bool) bool {
	if IsUserOwnedDevice(&node) {
		return extClientEgressAllowed(ctx, node, models.ConvertToStaticNode(extPeer))
	}
	return extclientAllowed(policies, extPeer, node, defaultEnabled)
}

// extClientEgressAllowed reports whether node should receive an extclient's
// extra allowed IPs. User devices are not dropped by the resource-policy
// short-circuit: user policies and an allow-all resource policy still apply.
func extClientEgressAllowed(ctx context.Context, node, extNode models.Node) bool {
	if IsUserOwnedDevice(&node) {
		if PeerAllowed(ctx, node, extNode, false) {
			return true
		}
		def, err := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
		return err == nil && def.Enabled
	}
	ok, _ := IsNodeAllowedToCommunicate(ctx, extNode, node, true)
	return ok
}

func getExtpeerEgressRanges(ctx context.Context, g *PeerGraph, node models.Node) (ranges, ranges6 []net.IPNet) {
	extPeers, err := g.NetworkExtClients(ctx, node.Network)
	if err != nil {
		return
	}
	defaultDevicePolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	devicePolicies := prepareDevicePolicies(ctx, ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network)))
	for _, extPeer := range extPeers {
		if len(extPeer.ExtraAllowedIPs) == 0 {
			continue
		}
		if !extPeerAllowed(ctx, devicePolicies, extPeer, node, defaultDevicePolicy.Enabled) {
			continue
		}
		for _, allowedRange := range extPeer.ExtraAllowedIPs {
			_, ipnet, err := net.ParseCIDR(allowedRange)
			if err == nil {
				if ipnet.IP.To4() != nil {
					ranges = append(ranges, *ipnet)
				} else {
					ranges6 = append(ranges6, *ipnet)
				}

			}
		}
	}
	return
}

func getExtpeersExtraRoutes(ctx context.Context, g *PeerGraph, node models.Node) (egressRoutes []models.EgressNetworkRoutes) {
	extPeers, err := g.NetworkExtClients(ctx, node.Network)
	if err != nil {
		return
	}
	defaultDevicePolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	devicePolicies := prepareDevicePolicies(ctx, ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network)))
	for _, extPeer := range extPeers {
		if len(extPeer.ExtraAllowedIPs) == 0 || !extPeer.Enabled {
			continue
		}
		if !extPeerAllowed(ctx, devicePolicies, extPeer, node, defaultDevicePolicy.Enabled) {
			continue
		}
		egressRoutes = append(egressRoutes, getExtPeerEgressRoute(node, extPeer)...)
	}
	return
}

func GetExtclientAllowedIPs(ctx context.Context, client models.ExtClient) (allowedIPs []string) {
	gwnode, err := GetNodeByID(client.IngressGatewayID)
	if err != nil {
		logger.Log(0,
			fmt.Sprintf("failed to get ingress gateway node [%s] info: %v", client.IngressGatewayID, err))
		return
	}

	network := &schema.Network{Name: client.Network}
	err = network.Get(ctx)
	if err != nil {
		logger.Log(1, "Could not retrieve Ingress Gateway Network", client.Network)
		return
	}
	if ExtClientUsesInternetEgress(client, gwnode) {
		egressrange := "0.0.0.0/0"
		if gwnode.Address6.IP != nil && client.Address6 != "" {
			egressrange += "," + "::/0"
		}
		allowedIPs = []string{egressrange}
	} else {
		allowedIPs = []string{network.AddressRange}

		if network.AddressRange6 != "" {
			allowedIPs = append(allowedIPs, network.AddressRange6)
		}
		if client.IncludesNetworkEgressRanges() {
			if egressGatewayRanges, err := GetEgressRangesOnNetwork(ctx, &client); err == nil {
				allowedIPs = append(allowedIPs, egressGatewayRanges...)
			}
		}
	}
	return
}

func GetStaticNodesByNetwork(ctx context.Context, network schema.NetworkID, onlyWg bool) (staticNode []models.Node) {
	extClients, err := GetNetworkExtClients(ctx, network.String())
	if err != nil {
		return
	}
	SortExtClient(extClients[:])
	for _, extI := range extClients {
		if onlyWg && extI.RemoteAccessClientID != "" {
			continue
		}
		staticNode = append(staticNode, models.ConvertToStaticNode(extI))
	}

	return
}

// IsRACExtClient reports whether the ext client was created by the remote
// access / desktop client app (has a device or RAC id). Admin-managed static
// WireGuard config files have neither.
func IsRACExtClient(client models.ExtClient) bool {
	return client.DeviceID != "" || client.RemoteAccessClientID != ""
}

// IsStaticConfigExtClient reports whether the ext client is an admin-managed
// static WireGuard config file (no device / RAC id). JIT never deletes or
// disables these. On IdP sync or group/network access loss they are disabled
// (not deleted) so the config remains but cannot be used until re-enabled.
func IsStaticConfigExtClient(client models.ExtClient) bool {
	return !IsRACExtClient(client)
}

// DisableExtClient disables an ext client without deleting it. No-op if
// already disabled. Callers should publish a deleted-client peer update when
// changed is true so gateways drop the peer.
func DisableExtClient(ctx context.Context, client *models.ExtClient) (changed bool, err error) {
	if client == nil || !client.Enabled {
		return false, nil
	}
	updated, err := ToggleExtClientConnectivity(ctx, client, false)
	if err != nil {
		return false, err
	}
	*client = updated
	return true, nil
}

// CleanupOtherExtclients cleans up other clients owned by the same use for the same device and network.
func CleanupOtherExtclients(ctx context.Context, extclient *models.ExtClient) error {
	extclients, err := GetNetworkExtClients(ctx, extclient.Network)
	if err != nil {
		return err
	}

	for _, extI := range extclients {
		if extI.ClientID != extclient.ClientID && extI.DeviceID == extclient.DeviceID && extI.OwnerID == extclient.OwnerID {
			err = DeleteExtClient(ctx, extI)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func ConvertSchemaExtclientToModelsExtClient(_extclient *schema.Extclient, opts ...NodeConvertOption) *models.ExtClient {
	ctx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, _extclient.TenantID)
	return ConvertSchemaExtclientToModelsExtClientWithContext(ctx, _extclient, opts...)
}

func ConvertSchemaExtclientToModelsExtClientWithContext(ctx context.Context, _extclient *schema.Extclient, opts ...NodeConvertOption) *models.ExtClient {
	cfg := nodeConvertOpts{}
	for _, opt := range opts {
		opt(&cfg)
	}

	if _extclient.Network == nil {
		_extclient.Network = &schema.Network{
			ID: _extclient.NetworkID,
		}
		err := _extclient.Network.Get(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				_extclient.Network = &schema.Network{}
			} else {
				return &models.ExtClient{}
			}
		}
	}

	var violations []models.Violation
	if !cfg.skipViolations {
		_violations, err := _extclient.ListViolations(ctx)
		if err == nil {
			for _, _violation := range _violations {
				violations = append(violations, models.Violation{
					CheckID:   _violation.CheckID,
					Name:      _violation.Name,
					Attribute: _violation.Attribute,
					Message:   _violation.Message,
					Severity:  _violation.Severity,
				})
			}
		}
	}

	return &models.ExtClient{
		ID:                                _extclient.ID,
		TenantID:                          _extclient.TenantID,
		ClientID:                          _extclient.Name,
		PrivateKey:                        _extclient.PrivateKey,
		PublicKey:                         _extclient.PublicKey,
		EnableStaticPQC:                   _extclient.EnableStaticPQC,
		StaticPSKEnc:                      _extclient.StaticPSKEnc,
		StaticPSKVersion:                  _extclient.StaticPSKVersion,
		StaticPSKUpdatedAt:                _extclient.StaticPSKUpdatedAt,
		Network:                           _extclient.Network.Name,
		DNS:                               _extclient.DNS,
		Address:                           _extclient.Address,
		Address6:                          _extclient.Address6,
		ExtraAllowedIPs:                   _extclient.ExtraAllowedIPs,
		AllowedIPs:                        _extclient.AllowedIPs,
		IncludeNetworkEgressRanges:        _extclient.IncludeNetworkEgressRanges,
		IngressGatewayID:                  _extclient.IngressGatewayID,
		IngressGatewayEndpoint:            _extclient.IngressGatewayEndpoint,
		SelectedInternetEgressID:          _extclient.SelectedInternetEgressID,
		LastModified:                      _extclient.UpdatedAt.Unix(),
		Enabled:                           _extclient.Enabled,
		OwnerID:                           _extclient.OwnerID,
		DeniedACLs:                        _extclient.DeniedACLs.Data(),
		RemoteAccessClientID:              _extclient.RemoteAccessClientID,
		PostUp:                            _extclient.PostUp,
		PostDown:                          _extclient.PostDown,
		Tags:                              cfg.tagsOf(ctx, _extclient.Network, schema.TagMemberSubjectTypeExtclient, _extclient.ID),
		OS:                                _extclient.OS,
		OSFamily:                          _extclient.OSFamily,
		OSVersion:                         _extclient.OSVersion,
		KernelVersion:                     _extclient.KernelVersion,
		ClientVersion:                     _extclient.ClientVersion,
		DeviceID:                          _extclient.DeviceID,
		DeviceName:                        _extclient.DeviceName,
		PublicEndpoint:                    _extclient.PublicEndpoint,
		Country:                           _extclient.Country,
		Location:                          _extclient.Location,
		PostureChecksViolations:           violations,
		PostureCheckVolationSeverityLevel: _extclient.PostureCheckSeverity,
		LastEvaluationCycleID:             _extclient.PostureCheckLastEvaluationCycleID,
		LastEvaluatedAt:                   _extclient.PostureCheckLastEvaluatedAt,
		JITExpiresAt:                      _extclient.JITExpiresAt,
		Status:                            _extclient.Status,
		Mutex:                             &sync.Mutex{},
	}
}

// ConvertModelsExtClientToSchemaExtclient converts the ext client, resolving
// its network by name within its tenant. Posture check violations are not
// converted.
func ConvertModelsExtClientToSchemaExtclient(extclient *models.ExtClient) (*schema.Extclient, error) {
	ctx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, extclient.TenantID)

	network := &schema.Network{
		Name: extclient.Network,
	}
	err := network.Get(ctx)
	if err != nil {
		return nil, err
	}

	return &schema.Extclient{
		ID:                                extclient.ID,
		TenantID:                          extclient.TenantID,
		NetworkID:                         network.ID,
		Network:                           network,
		Name:                              extclient.ClientID,
		PrivateKey:                        extclient.PrivateKey,
		PublicKey:                         extclient.PublicKey,
		EnableStaticPQC:                   extclient.EnableStaticPQC,
		StaticPSKEnc:                      extclient.StaticPSKEnc,
		StaticPSKVersion:                  extclient.StaticPSKVersion,
		StaticPSKUpdatedAt:                extclient.StaticPSKUpdatedAt,
		DNS:                               extclient.DNS,
		Address:                           extclient.Address,
		Address6:                          extclient.Address6,
		IngressGatewayID:                  extclient.IngressGatewayID,
		IngressGatewayEndpoint:            extclient.IngressGatewayEndpoint,
		AllowedIPs:                        extclient.AllowedIPs,
		ExtraAllowedIPs:                   extclient.ExtraAllowedIPs,
		IncludeNetworkEgressRanges:        extclient.IncludeNetworkEgressRanges,
		PostUp:                            extclient.PostUp,
		PostDown:                          extclient.PostDown,
		SelectedInternetEgressID:          extclient.SelectedInternetEgressID,
		Enabled:                           extclient.Enabled,
		OwnerID:                           extclient.OwnerID,
		Status:                            extclient.Status,
		PostureCheckSeverity:              extclient.PostureCheckVolationSeverityLevel,
		PostureCheckLastEvaluationCycleID: extclient.LastEvaluationCycleID,
		PostureCheckLastEvaluatedAt:       extclient.LastEvaluatedAt,
		DeniedACLs:                        datatypes.NewJSONType(extclient.DeniedACLs),
		RemoteAccessClientID:              extclient.RemoteAccessClientID,
		Tags:                              datatypes.NewJSONType(extclient.Tags), // dead write: not persisted, tags are in tag_members.
		OS:                                extclient.OS,
		OSFamily:                          extclient.OSFamily,
		OSVersion:                         extclient.OSVersion,
		KernelVersion:                     extclient.KernelVersion,
		ClientVersion:                     extclient.ClientVersion,
		DeviceID:                          extclient.DeviceID,
		DeviceName:                        extclient.DeviceName,
		PublicEndpoint:                    extclient.PublicEndpoint,
		Country:                           extclient.Country,
		Location:                          extclient.Location,
		JITExpiresAt:                      extclient.JITExpiresAt,
	}, nil
}

// AttachExtClientViolations loads the current-cycle posture check violations
// of the ext clients in one query, and assigns them to the ext clients.
func AttachExtClientViolations(ctx context.Context, extclients []models.ExtClient) {
	ids := make([]string, 0, len(extclients))
	for i := range extclients {
		if extclients[i].ID != "" && extclients[i].LastEvaluationCycleID != "" {
			ids = append(ids, extclients[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	all, err := schema.ListViolationsByNodeIDs(ctx, ids)
	if err != nil {
		slog.Warn("failed to batch-load ext client posture violations", "error", err, "extclients", len(ids))
		return
	}
	bySubjectCycle := make(map[string]map[string][]models.Violation, len(ids))
	for _, v := range all {
		cycles := bySubjectCycle[v.SubjectID]
		if cycles == nil {
			cycles = make(map[string][]models.Violation)
			bySubjectCycle[v.SubjectID] = cycles
		}
		cycles[v.EvaluationCycleID] = append(cycles[v.EvaluationCycleID], models.Violation{
			CheckID:   v.CheckID,
			Name:      v.Name,
			Attribute: v.Attribute,
			Message:   v.Message,
			Severity:  v.Severity,
		})
	}
	for i := range extclients {
		cycles := bySubjectCycle[extclients[i].ID]
		if cycles == nil {
			continue
		}
		if v, ok := cycles[extclients[i].LastEvaluationCycleID]; ok {
			extclients[i].PostureChecksViolations = v
			continue
		}
		// Fallback when cycle metadata and rows disagree after a partial upsert.
		if extclients[i].PostureCheckVolationSeverityLevel != schema.SeverityUnknown {
			for _, v := range cycles {
				extclients[i].PostureChecksViolations = v
				break
			}
		}
	}
}
