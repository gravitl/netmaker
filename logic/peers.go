package logic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"golang.org/x/exp/slices"
	"golang.org/x/exp/slog"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"gorm.io/gorm"
)

var (
	hostPeerInfoCache   map[string]map[string]models.HostPeerInfo
	hostPeerInfoCacheMu sync.RWMutex
)

var (
	hostPeerUpdateCache   map[string]map[string]models.HostPeerUpdate
	hostPeerUpdateCacheMu sync.RWMutex
)

// InvalidateHostPeerCaches clears both hostPeerInfoCache and
// hostPeerUpdateCache so they are rebuilt on next access or refresh.
func InvalidateHostPeerCaches(ctx context.Context) {
	tenantID := scope.ID(ctx)

	hostPeerInfoCacheMu.Lock()
	delete(hostPeerInfoCache, tenantID)
	hostPeerInfoCacheMu.Unlock()

	hostPeerUpdateCacheMu.Lock()
	delete(hostPeerUpdateCache, tenantID)
	hostPeerUpdateCacheMu.Unlock()
}

// InvalidateHostPeerUpdate discards a snapshot after an incomplete update or deletion.
func InvalidateHostPeerUpdate(ctx context.Context, hostID string) {
	hostPeerUpdateCacheMu.Lock()
	defer hostPeerUpdateCacheMu.Unlock()
	delete(hostPeerUpdateCache[scope.ID(ctx)], hostID)
}

// StoreHostPeerUpdate - caches a computed HostPeerUpdate for a host.
// Called as a side-effect of PublishSingleHostPeerUpdate during broadcast.
func StoreHostPeerUpdate(ctx context.Context, hostID string, peerUpdate models.HostPeerUpdate) {
	tenantID := scope.ID(ctx)
	hostPeerUpdateCacheMu.Lock()
	if hostPeerUpdateCache == nil {
		hostPeerUpdateCache = make(map[string]map[string]models.HostPeerUpdate)
	}
	if hostPeerUpdateCache[tenantID] == nil {
		hostPeerUpdateCache[tenantID] = make(map[string]models.HostPeerUpdate)
	}
	hostPeerUpdateCache[tenantID][hostID] = peerUpdate
	hostPeerUpdateCacheMu.Unlock()
}

// GetCachedHostPeerUpdate - returns a cached HostPeerUpdate if available.
func GetCachedHostPeerUpdate(ctx context.Context, hostID string) (models.HostPeerUpdate, bool) {
	tenantID := scope.ID(ctx)
	hostPeerUpdateCacheMu.RLock()
	defer hostPeerUpdateCacheMu.RUnlock()
	tenantCache, ok := hostPeerUpdateCache[tenantID]
	if !ok {
		return models.HostPeerUpdate{}, false
	}
	hpu, ok := tenantCache[hostID]
	return hpu, ok
}

// GetHostPeerInfo - returns cached peer info for a host.
// Falls back to on-demand computation if the cache is not yet populated.
func GetHostPeerInfo(ctx context.Context, host *schema.Host) (models.HostPeerInfo, error) {
	tenantID := scope.ID(ctx)
	hostID := host.ID.String()
	hostPeerInfoCacheMu.RLock()
	if tenantCache, ok := hostPeerInfoCache[tenantID]; ok {
		if info, ok := tenantCache[hostID]; ok {
			hostPeerInfoCacheMu.RUnlock()
			return info, nil
		}
	}
	hostPeerInfoCacheMu.RUnlock()
	g, err := LoadPeerGraph(ctx)
	if err != nil {
		return models.HostPeerInfo{NetworkPeerIDs: make(map[schema.NetworkID]models.PeerMap)}, err
	}
	return g.HostPeerInfo(ctx, host)
}

// RefreshHostPeerInfoCache - batch pre-computes peer info for all hosts
// and stores the results in the cache. Returns the fetched hosts and the
// peer graph built from them so callers can reuse them without redundant DB queries.
func RefreshHostPeerInfoCache(ctx context.Context) ([]schema.Host, *PeerGraph) {
	hosts, err := (&schema.Host{}).ListAll(ctx)
	if err != nil {
		slog.Error("failed to refresh host peer info cache", "error", err)
		return nil, nil
	}
	allNodes, err := GetAllNodes(ctx)
	if err != nil {
		slog.Error("failed to refresh host peer info cache", "error", err)
		return nil, nil
	}
	g := NewPeerGraph(hosts, allNodes)

	newCache := make(map[string]map[string]models.HostPeerInfo)
	for i := range hosts {
		info, err := g.HostPeerInfo(ctx, &hosts[i])
		if err != nil {
			continue
		}
		tenantID := hosts[i].TenantID
		if newCache[tenantID] == nil {
			newCache[tenantID] = make(map[string]models.HostPeerInfo)
		}
		newCache[tenantID][hosts[i].ID.String()] = info
	}

	hostPeerInfoCacheMu.Lock()
	hostPeerInfoCache = newCache
	hostPeerInfoCacheMu.Unlock()
	return hosts, g
}

// HostPeerInfo - computes peer info for a single host.
func (g *PeerGraph) HostPeerInfo(ctx context.Context, host *schema.Host) (models.HostPeerInfo, error) {
	peerInfo := models.HostPeerInfo{
		NetworkPeerIDs: make(map[schema.NetworkID]models.PeerMap),
	}
	for _, nodeID := range host.Nodes {
		nodeID := nodeID
		node, err := g.Node(nodeID)
		if err != nil {
			continue
		}

		if !node.Connected || node.PendingDelete || node.Action == schema.NODE_DELETE {
			continue
		}
		networkPeersInfo := make(models.PeerMap)
		defaultDevicePolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)

		currentPeers := g.NetworkNodes(node.Network)
		for _, peer := range currentPeers {
			peer := peer
			if peer.ID.String() == node.ID.String() {
				continue
			}

			peerHost, err := g.Host(ctx, peer.HostID)
			if err != nil {
				logger.Log(4, "no peer host", peer.HostID.String(), err.Error())
				continue
			}
			if UserDevicesAreNotPeers(host, peerHost) {
				continue
			}

			allowedToComm := PeerAllowed(ctx, node, peer, defaultDevicePolicy.Enabled)
			if peer.Action != schema.NODE_DELETE &&
				!peer.PendingDelete &&
				peer.Connected &&
				(allowedToComm) {

				networkPeersInfo[peerHost.PublicKey.String()] = models.IDandAddr{
					ID:         peer.ID.String(),
					HostID:     peerHost.ID.String(),
					Address:    peer.PrimaryAddress(),
					Address4:   peer.Address.IP.String(),
					Address6:   peer.Address6.IP.String(),
					Name:       peerHost.Name,
					Network:    peer.Network,
					ListenPort: peerHost.ListenPort,
					UserName:   peerHost.OwnerUsername,
					EnablePQC:  peerHost.EnablePQC,
				}
			}
		}
		var extPeerIDAndAddrs []models.IDandAddr
		if node.IsIngressGateway {
			_, extPeerIDAndAddrs, _, err = GetExtPeers(ctx, g, &node, &node, make(map[string]models.PeerIdentity))
			if err == nil {
				for _, extPeerIdAndAddr := range extPeerIDAndAddrs {
					networkPeersInfo[extPeerIdAndAddr.ID] = extPeerIdAndAddr
				}
			}
		}

		peerInfo.NetworkPeerIDs[schema.NetworkID(node.Network)] = networkPeersInfo
	}
	return peerInfo, nil
}

// defaultsAllowAllTraffic is true only when an enabled device policy and an
// enabled user policy are both open on every side (source and destination *).
// That is the only state in which the host accepts the whole network. A
// tag-scoped policy does not count, even when it is bidirectional and
// unrestricted in protocol and ports. The loaded ACL list is checked as well
// as the policies returned by GetDefaultPolicy, so an enabled All Nodes and
// All Users pair is not missed when the default-policy lookup disagrees.
// Extra uni / proto / port / IP-scoped policies do not defeat this: ACLs are
// allow-list only, so with both defaults open they cannot restrict further.
func defaultsAllowAllTraffic(device, user models.Acl, acls []models.Acl) bool {
	deviceOn := device.Enabled && aclOpenBothSides(device)
	userOn := user.Enabled && aclOpenBothSides(user)
	for _, acl := range acls {
		if !acl.Enabled || !aclOpenBothSides(acl) {
			continue
		}
		switch acl.RuleType {
		case schema.DevicePolicy:
			deviceOn = true
		case schema.UserPolicy:
			userOn = true
		}
	}
	return deviceOn && userOn
}

func aclOpenBothSides(acl models.Acl) bool {
	src := ConvAclTagToValueMap(acl.Src)
	dst := ConvAclTagToValueMap(acl.Dst)
	_, srcAll := src["*"]
	_, dstAll := dst["*"]
	return srcAll && dstAll
}

// PeerUpdateForHost - gets the consolidated peer update for the host from all networks
func (g *PeerGraph) PeerUpdateForHost(ctx context.Context, network string, host *schema.Host, deletedHosts []schema.Host, deletedNode *models.Node, deletedClients []models.ExtClient) (hostPeerUpdate models.HostPeerUpdate, err error) {
	if host == nil {
		return models.HostPeerUpdate{}, errors.New("host is nil")
	}

	// Route and ACL builders share the update context but cannot return lookup errors.
	var incomplete atomic.Bool
	if deletedNode == nil && len(deletedHosts) == 0 && len(deletedClients) == 0 {
		ctx = context.WithValue(ctx, extClientLookupFailedKey{}, &incomplete)
	}

	// User devices: do not calculate client-side firewall rules. Desktop netclient
	// applies default-deny inbound locally; allow rules live on infrastructure hosts.
	skipFwCalc := skipPeerUpdateAclCalc(host)
	fwAllowAll := !skipFwCalc

	// track which nodes are deleted
	// after peer calculation, if peer not in list, add delete config of peer
	hostPeerUpdate = models.HostPeerUpdate{
		Host:          *host,
		Server:        servercfg.GetServer(),
		ServerVersion: servercfg.GetVersion(),
		ServerAddrs:   []models.ServerAddr{},
		FwUpdate: models.FwUpdate{
			AllowAll:    fwAllowAll,
			EgressInfo:  make(map[string]models.EgressInfo),
			IngressInfo: make(map[string]models.IngressInfo),
			AclRules:    make(map[string]models.AclRule),
		},
		PeerIDs:                 make(models.PeerMap, 0),
		Peers:                   []wgtypes.PeerConfig{},
		NodePeers:               []wgtypes.PeerConfig{},
		HostNetworkInfo:         models.HostInfoMap{},
		ServerConfig:            GetServerInfo(ctx),
		DnsNameservers:          GetNameserversForHost(ctx, host),
		AutoRelayNodes:          make(map[schema.NetworkID][]models.Node),
		GwNodes:                 make(map[schema.NetworkID][]models.Node),
		AddressIdentityMap:      make(map[string]models.PeerIdentity),
		SshAuthorizedIdentities: make(map[string]models.SSHAuthorizedIdentity),
	}
	defer func() {
		hostPeerUpdate.EgressRoutes = deduplicateEgressRoutes(hostPeerUpdate.EgressRoutes)
	}()
	if host.DNS == "no" {
		hostPeerUpdate.ManageDNS = false
	}

	if !GetFeatureFlags(ctx).EnableFlowLogs || !GetServerSettings(ctx).EnableFlowLogs {
		host.EnableFlowLogs = false
	}

	defer func() {
		if !hostPeerUpdate.FwUpdate.AllowAll {
			if len(hostPeerUpdate.FwUpdate.AllowedNetworks) > 0 {
				hostPeerUpdate.FwUpdate.EgressInfo["allowed-network-rules"] = models.EgressInfo{
					EgressID:      "allowed-network-rules",
					EgressFwRules: make(map[string]models.AclRule),
				}
			}
			for _, aclRule := range hostPeerUpdate.FwUpdate.AllowedNetworks {
				hostPeerUpdate.FwUpdate.AclRules[aclRule.ID] = aclRule
				hostPeerUpdate.FwUpdate.EgressInfo["allowed-network-rules"].EgressFwRules[aclRule.ID] = aclRule
			}

		}
	}()

	slog.Debug("peer update for host", "hostId", host.ID.String())
	peerIndexMap := make(map[string]int)
	for _, nodeID := range host.Nodes {
		networkAllowAll := true
		nodeID := nodeID
		if nodeID == uuid.Nil.String() {
			continue
		}
		node, err := g.Node(nodeID)
		if err != nil {
			continue
		}
		// Host-backed user devices need OwnerID for PeerAllowed / user policies.
		// Node conversion usually attaches it from Host, but keep a host-side fallback.
		if IsUserOwnedHost(host) && node.OwnerID == "" {
			node.OwnerID = host.OwnerUsername
		}

		if !node.Connected || node.PendingDelete || node.Action == schema.NODE_DELETE {
			if deletedNode == nil || deletedNode.ID != node.ID {
				continue
			}
		}
		if host.EnableFlowLogs {
			nodeIdentity := nodeFlowIdentity(&node, host)
			if node.Address.IP != nil {
				hostPeerUpdate.AddressIdentityMap[node.Address.IP.String()+"/32"] = nodeIdentity
			}

			if node.Address6.IP != nil {
				hostPeerUpdate.AddressIdentityMap[node.Address6.IP.String()+"/128"] = nodeIdentity
			}
		}

		maps.Copy(hostPeerUpdate.SshAuthorizedIdentities, GetSshAuthorizedIdentitiesForNode(ctx, &node))
		hostPeerUpdate.Nodes = append(hostPeerUpdate.Nodes, node)
		acls := ListNetworkAccessAcls(ctx, schema.NetworkID(node.Network))
		eli, _ := (&schema.Egress{Network: node.Network}).ListByNetwork(ctx)
		defaultUserPolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.UserPolicy)
		defaultDevicePolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
		GetNodeEgressInfo(&node, eli, acls)
		ResolveInternetExitRoutingNode(&node)
		SuppressInternetExitIfNoACLAccess(ctx, &node, eli, acls, defaultDevicePolicy.Enabled)
		inetExitRouterIDs := InternetEgressRoutingNodeIDsFromList(eli)
		egsWithDomain := ListAllByRoutingNodeWithDomain(eli, node.ID.String())
		if len(egsWithDomain) > 0 {
			hostPeerUpdate.EgressWithDomains = append(hostPeerUpdate.EgressWithDomains, egsWithDomain...)
		}
		hostPeerUpdate = SetDefaultGw(node, hostPeerUpdate)
		if !hostPeerUpdate.IsInternetGw {
			hostPeerUpdate.IsInternetGw = IsInternetGw(node) || NodeIsInternetEgressRouter(ctx, node.ID.String(), node.Network)
		}
		hostPeerUpdate.DnsNameservers = append(hostPeerUpdate.DnsNameservers, GetEgressDomainNSForNode(ctx, &node)...)
		currentPeers := g.NetworkNodes(node.Network)
		// User hosts skip ACL/FwUpdate calc: user policies are uni user→server and
		// are emitted on the server's peer update via GetUserAclRulesForNode.
		// Both open defaults (*↔*) → AllowAll. Otherwise fine-grained rules + DROP tail.
		if !skipFwCalc {
			if defaultsAllowAllTraffic(defaultDevicePolicy, defaultUserPolicy, acls) {
				aclRule := models.AclRule{
					ID:              fmt.Sprintf("%s-allowed-network-rules", node.ID.String()),
					AllowedProtocol: schema.ALL,
					Direction:       schema.TrafficDirectionBi,
					Allowed:         true,
					IPList:          []net.IPNet{node.NetworkRange},
					IP6List:         []net.IPNet{node.NetworkRange6},
				}
				hostPeerUpdate.FwUpdate.AllowedNetworks = append(hostPeerUpdate.FwUpdate.AllowedNetworks, aclRule)
			} else {
				networkAllowAll = false
				hostPeerUpdate.FwUpdate.AllowAll = false
				rules := GetAclRulesForNode(ctx, g, &node, currentPeers)
				if len(hostPeerUpdate.FwUpdate.AclRules) == 0 {
					hostPeerUpdate.FwUpdate.AclRules = rules
				} else {
					for aclID, rule := range rules {
						hostPeerUpdate.FwUpdate.AclRules[aclID] = rule
					}
				}
			}
		}
		addedExtpeersExtraRoutes := false
		for _, peer := range currentPeers {
			if peer.ID.String() == node.ID.String() {
				// skip yourself
				continue
			}

			peerHost, err := g.Host(ctx, peer.HostID)
			if err != nil {
				logger.Log(4, "no peer host", peer.HostID.String(), err.Error())
				continue
			}
			// User devices do not peer with each other.
			if UserDevicesAreNotPeers(host, peerHost) {
				continue
			}
			if host.EnableFlowLogs {
				peerIdentity := nodeFlowIdentity(&peer, peerHost)
				if peer.Address.IP != nil {
					hostPeerUpdate.AddressIdentityMap[peer.Address.IP.String()+"/32"] = peerIdentity
				}
				if peer.Address6.IP != nil {
					hostPeerUpdate.AddressIdentityMap[peer.Address6.IP.String()+"/128"] = peerIdentity
				}
			}
			peerConfig := wgtypes.PeerConfig{
				PublicKey:                   peerHost.PublicKey.Key,
				PersistentKeepaliveInterval: &peerHost.PersistentKeepalive,
				ReplaceAllowedIPs:           true,
			}
			GetNodeEgressInfo(&peer, eli, acls)
			// Snapshot only to recover ranges the node is still allowed to use.
			// Assigning the snapshot itself would undo AddEgressInfoToPeerByAccess.
			unfilteredSpecificEgress := PeerAdvertisesSpecificEgress(&peer)
			unfilteredEgressDetails := peer.EgressDetails
			if peer.EgressDetails.IsEgressGateway {
				AddEgressInfoToPeerByAccess(ctx, &node, &peer, eli, acls, defaultDevicePolicy.Enabled)
			}
			if SelectedInternetEgressBypasses(&node) && unfilteredSpecificEgress && !PeerAdvertisesSpecificEgress(&peer) {
				if restored := authorizedEgressDetails(ctx, &node, &peer, eli, acls, unfilteredEgressDetails); restored.IsEgressGateway {
					peer.EgressDetails = restored
				}
			}
			if node.Mutex != nil {
				node.Mutex.Lock()
			}

			peerAutoRelayID, isAutoRelayPeer := node.AutoRelayedPeers[peer.ID.String()]
			if node.Mutex != nil {
				node.Mutex.Unlock()
			}

			if peer.EgressDetails.IsEgressGateway {
				peerKey := peerHost.PublicKey.String()
				bypassOn := SelectedInternetEgressBypasses(&node)
				specificEgress := PeerAdvertisesSpecificEgress(&peer)
				forceDirect := canBypassForceDirectPeer(&node, &peer, isAutoRelayPeer)
				// Bypass keeps reachable site egress as a direct peer. Relayed /
				// auto-relayed site egress is not forced direct. When RelayedBy is
				// the client's own exit, AllowedIPs ride GetAllowedIpsForRelayed on
				// that exit — skip a duplicate EgressRoutes entry. When RelayedBy
				// is a different retained internet exit, emit EgressRoutes with
				// that RelayedBy PeerKey so routes do not hang on the client's exit.
				clientExitID := InternetExitRoutingNodeID(&node)
				// Only user devices retain alternate exits as separate peers; server
				// exit clients hairpin site egress via their selected exit instead.
				ridesOtherRetainedExit := false
				if IsUserOwnedDevice(&node) && !forceDirect && peer.IsRelayed && peer.RelayedBy != "" &&
					peer.RelayedBy != node.ID.String() && peer.RelayedBy != clientExitID {
					if _, ok := inetExitRouterIDs[peer.RelayedBy]; ok {
						ridesOtherRetainedExit = true
					}
				}
				if IsUserOwnedDevice(&node) && !forceDirect && isAutoRelayPeer && peerAutoRelayID != "" &&
					peerAutoRelayID != node.ID.String() && peerAutoRelayID != clientExitID {
					if _, ok := inetExitRouterIDs[peerAutoRelayID]; ok {
						ridesOtherRetainedExit = true
					}
				}
				skipEgressRoutesViaExit := bypassOn && specificEgress && !forceDirect && !ridesOtherRetainedExit
				if !skipEgressRoutesViaExit {
					bypassDirect := bypassOn && specificEgress && forceDirect
					if !bypassDirect && isAutoRelayPeer && peerAutoRelayID != node.ID.String() {
						// get relay host
						autoRelayNode, err := g.Node(peerAutoRelayID)
						if err == nil {
							relayHost, err := g.Host(ctx, autoRelayNode.HostID)
							if err == nil {
								peerKey = relayHost.PublicKey.String()
							}
						}
					}
					if !bypassDirect && peer.IsRelayed && (peer.RelayedBy != node.ID.String()) {
						// get relay host
						relayNode, err := g.Node(peer.RelayedBy)
						if err == nil {
							relayHost, err := g.Host(ctx, relayNode.HostID)
							if err == nil {
								peerKey = relayHost.PublicKey.String()
							}
						}
					}

					hostPeerUpdate.EgressRoutes = append(hostPeerUpdate.EgressRoutes, models.EgressNetworkRoutes{
						PeerKey:                peerKey,
						EgressGwAddr:           peer.Address,
						EgressGwAddr6:          peer.Address6,
						NodeAddr:               node.Address,
						NodeAddr6:              node.Address6,
						EgressRanges:           filterConflictingEgressRoutes(node, peer),
						EgressRangesWithMetric: filterConflictingEgressRoutesWithMetric(node, peer),
						Network:                peer.Network,
					})
				}
			}
			// getExtpeersExtraRoutes only reads node, so every gateway peer produced
			// the same routes: one full extclient scan and policy prepare each, all
			// but the first collapsed again by deduplicateEgressRoutes.
			if peer.IsIngressGateway && !addedExtpeersExtraRoutes {
				hostPeerUpdate.EgressRoutes = append(hostPeerUpdate.EgressRoutes, getExtpeersExtraRoutes(ctx, g, node)...)
				addedExtpeersExtraRoutes = true
			}
			allowedToComm := PeerAllowed(ctx, node, peer, defaultDevicePolicy.Enabled)

			retainDespiteRelay := false
			if (node.IsRelayed && node.RelayedBy != peer.ID.String()) ||
				(peer.IsRelayed && peer.RelayedBy != node.ID.String()) || isAutoRelayPeer {
				// Never remove the peer that is this node's internet exit. Exit
				// clients need that WireGuard peer (with 0.0.0.0/0) even when
				// RelayedBy is temporarily empty/stale after gateway teardown;
				// otherwise netclient IGW monitor fails with "peer not found".
				//
				// When BypassEgressRoutes is enabled on the selected internet egress,
				// retain reachable specific-egress gateways as direct peers so site
				// CIDRs do not hairpin through the exit. Relayed/auto-relayed site
				// egress is not forced direct — AllowedIPs go via the client's exit
				// on both legs (client→exit and site→client's exit).
				// User-device exit clients keep ACL-allowed internet exits as
				// direct peers (probe/switch). Server exit clients do not —
				// only the selected exit stays, plus bypass site egress below.
				// A user device relayed from the UI does not keep other gateways
				// direct — those overlays ride RelayedBy. Keeping both duplicates
				// AllowedIPs and leaves peers with an empty list.
				// Relayed infra nodes do not keep exits as separate peers.
				if shouldRetainPeerDespiteRelay(&node, &peer, isAutoRelayPeer, allowedToComm, inetExitRouterIDs) {
					retainDespiteRelay = true
					// fall through to normal peer config
				} else {
					// if node is relayed and peer is not the relay, set remove to true
					if _, ok := peerIndexMap[peerHost.PublicKey.String()]; ok {
						continue
					}
					peerConfig.Remove = true
					hostPeerUpdate.Peers = append(hostPeerUpdate.Peers, peerConfig)
					peerIndexMap[peerHost.PublicKey.String()] = len(hostPeerUpdate.Peers) - 1
					continue
				}
			}

			uselocal := false
			if host.EndpointIP.String() == peerHost.EndpointIP.String() {
				// peer is on same network
				// set to localaddress
				uselocal = true
				if node.LocalAddress.IP == nil {
					// use public endpint
					uselocal = false
				}
				if node.LocalAddress.String() == peer.LocalAddress.String() {
					uselocal = false
				}
			}

			//1. check currHost has ipv4 endpoint and peerhost has ipv4 then set ipv4 endpoint for peer
			// 2. check currHost has ipv6 endpoint and peerhost has ipv6 then set ipv6 endpoint for peer

			//if host is ipv4 only or ipv4+ipv6, set the peer endpoint to ipv4 address, if host is ipv6 only, set the peer endpoint to ipv6 address
			var peerEndpoint net.IP
			if host.EndpointIP != nil && peerHost.EndpointIP != nil {
				peerEndpoint = peerHost.EndpointIP
			} else if host.EndpointIPv6 != nil && peerHost.EndpointIPv6 != nil {
				peerEndpoint = peerHost.EndpointIPv6
			}
			if host.EndpointIP == nil && peerEndpoint == nil {
				if peerHost.EndpointIP != nil {
					peerEndpoint = peerHost.EndpointIP
				}
			}
			if host.EndpointIPv6 == nil && peerEndpoint == nil {
				if peerHost.EndpointIPv6 != nil {
					peerEndpoint = peerHost.EndpointIPv6
				}
			}
			if node.IsRelay && peer.RelayedBy == node.ID.String() && InternetExitRoutingNodeID(&peer) == "" && !peer.IsStatic {
				// don't set endpoint on relayed peer
				peerEndpoint = nil
			}
			if isAutoRelayPeer && peerAutoRelayID == node.ID.String() && !peer.IsStatic {
				peerEndpoint = nil
			}

			peerConfig.Endpoint = &net.UDPAddr{
				IP:   peerEndpoint,
				Port: GetPeerListenPort(peerHost),
			}

			if uselocal {
				peerConfig.Endpoint.Port = peerHost.ListenPort
			}

			if peer.Action != schema.NODE_DELETE &&
				!peer.PendingDelete &&
				peer.Connected &&
				(allowedToComm || retainDespiteRelay) &&
				(deletedNode == nil || (peer.ID.String() != deletedNode.ID.String())) {
				peerConfig.AllowedIPs = GetAllowedIPs(ctx, g, &node, &peer, nil) // only append allowed IPs if valid connection
				if peer.IsAutoRelay {
					hostPeerUpdate.AutoRelayNodes[schema.NetworkID(peer.Network)] = append(hostPeerUpdate.AutoRelayNodes[schema.NetworkID(peer.Network)],
						peer)
				}
				if node.AutoAssignGateway && peer.IsGw {
					hostPeerUpdate.GwNodes[schema.NetworkID(peer.Network)] = append(hostPeerUpdate.GwNodes[schema.NetworkID(peer.Network)],
						peer)
				}

			}
			var nodePeer wgtypes.PeerConfig
			if _, ok := peerIndexMap[peerHost.PublicKey.String()]; !ok {
				hostPeerUpdate.Peers = append(hostPeerUpdate.Peers, peerConfig)
				peerIndexMap[peerHost.PublicKey.String()] = len(hostPeerUpdate.Peers) - 1
				hostPeerUpdate.HostNetworkInfo[peerHost.PublicKey.String()] = buildHostNetworkInfo(peerHost, &peer, nil)
				nodePeer = peerConfig
			} else {
				peerAllowedIPs := hostPeerUpdate.Peers[peerIndexMap[peerHost.PublicKey.String()]].AllowedIPs
				peerAllowedIPs = append(peerAllowedIPs, peerConfig.AllowedIPs...)
				hostPeerUpdate.Peers[peerIndexMap[peerHost.PublicKey.String()]].AllowedIPs = peerAllowedIPs
				hostPeerUpdate.Peers[peerIndexMap[peerHost.PublicKey.String()]].Remove = false
				hostPeerUpdate.Peers[peerIndexMap[peerHost.PublicKey.String()]].Endpoint = peerConfig.Endpoint
				prev := hostPeerUpdate.HostNetworkInfo[peerHost.PublicKey.String()]
				hostPeerUpdate.HostNetworkInfo[peerHost.PublicKey.String()] = buildHostNetworkInfo(peerHost, &peer, &prev)
				nodePeer = hostPeerUpdate.Peers[peerIndexMap[peerHost.PublicKey.String()]]
			}

			// PeerIDs is used for metrics and tcp_proxy_endpoint. Host-level pulls/publishes
			// pass network="" (all networks on the host); only then include every network's peers.
			if (network == "" || node.Network == network) && !peerConfig.Remove && len(peerConfig.AllowedIPs) > 0 {
				ida := models.IDandAddr{
					ID:                      peer.ID.String(),
					HostID:                  peerHost.ID.String(),
					Address:                 peer.PrimaryAddress(),
					Name:                    peerHost.Name,
					Network:                 peer.Network,
					ListenPort:              peerHost.ListenPort,
					UserName:                peerHost.OwnerUsername,
					TcpProxyEndpoint:        tcpProxyEndpointForPeer(&peer, peerHost, host),
					TcpProxyCertFingerprint: tcpProxyCertFingerprintForPeer(&peer, peerHost),
					EnablePQC:               peerHost.EnablePQC,
				}
				if prev, ok := hostPeerUpdate.PeerIDs[peerHost.PublicKey.String()]; ok && ida.TcpProxyEndpoint == "" && prev.TcpProxyEndpoint != "" {
					ida.TcpProxyEndpoint = prev.TcpProxyEndpoint
				}
				if prev, ok := hostPeerUpdate.PeerIDs[peerHost.PublicKey.String()]; ok && ida.TcpProxyCertFingerprint == "" && prev.TcpProxyCertFingerprint != "" {
					ida.TcpProxyCertFingerprint = prev.TcpProxyCertFingerprint
				}
				hostPeerUpdate.PeerIDs[peerHost.PublicKey.String()] = ida
				hostPeerUpdate.NodePeers = append(hostPeerUpdate.NodePeers, nodePeer)
			}
		}
		logInternetEgressBypassConfig(&node, hostPeerUpdate)
		var extPeers []wgtypes.PeerConfig
		var extPeerIDAndAddrs []models.IDandAddr
		var egressRoutes []models.EgressNetworkRoutes
		if node.IsIngressGateway {
			extPeers, extPeerIDAndAddrs, egressRoutes, err = GetExtPeers(ctx, g, &node, &node, hostPeerUpdate.AddressIdentityMap)
			if err == nil {
				// User devices never install client firewall rules; skip IngressInfo.
				if !skipFwCalc {
					hostPeerUpdate.FwUpdate.IsIngressGw = true
					// When the network resolved to allow-all the gateway's ACL chains are
					// set to ACCEPT, so per-client rules are redundant. Sending them anyway
					// also blackholes every extclient while netclient installs them.
					if !networkAllowAll {
						ingFwUpdate := models.IngressInfo{
							IngressID: node.ID.String(),
							Network:   node.NetworkRange,
							Network6:  node.NetworkRange6,
							Rules:     GetFwRulesOnIngressGateway(ctx, node),
						}
						ingFwUpdate.EgressRanges, ingFwUpdate.EgressRanges6 = getExtpeerEgressRanges(ctx, g, node)
						hostPeerUpdate.FwUpdate.IngressInfo[node.ID.String()] = ingFwUpdate
					}
				}
				hostPeerUpdate.EgressRoutes = append(hostPeerUpdate.EgressRoutes, egressRoutes...)
				hostPeerUpdate.Peers = append(hostPeerUpdate.Peers, extPeers...)
				for _, extPeerIdAndAddr := range extPeerIDAndAddrs {
					extPeerIdAndAddr := extPeerIdAndAddr
					if node.Network == network {
						hostPeerUpdate.PeerIDs[extPeerIdAndAddr.ID] = extPeerIdAndAddr
						hostPeerUpdate.NodePeers = append(hostPeerUpdate.NodePeers, extPeers...)
					}
				}
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				logger.Log(1, "error retrieving external clients:", err.Error())
			}
		}
		if !skipFwCalc && node.EgressDetails.IsEgressGateway && len(node.EgressDetails.EgressGatewayRequest.Ranges) > 0 {
			hostPeerUpdate.FwUpdate.IsEgressGw = true
			hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()] = models.EgressInfo{
				EgressID: node.ID.String(),
				Network:  node.PrimaryNetworkRange(),
				EgressGwAddr: net.IPNet{
					IP:   net.ParseIP(node.PrimaryAddress()),
					Mask: getCIDRMaskFromAddr(node.PrimaryAddress()),
				},
				Network6: node.NetworkRange6,
				EgressGwAddr6: net.IPNet{
					IP:   node.Address6.IP,
					Mask: getCIDRMaskFromAddr(node.Address6.IP.String()),
				},
				EgressGWCfg:   node.EgressDetails.EgressGatewayRequest,
				EgressFwRules: make(map[string]models.AclRule),
			}
			if host.EnableFlowLogs {
				for _, egressRange := range node.EgressDetails.EgressGatewayRequest.RangesWithMetric {
					if egressRange.EgressID != "" {
						hostPeerUpdate.AddressIdentityMap[egressRange.Network] = models.PeerIdentity{
							ID:   egressRange.EgressID,
							Type: models.PeerType_EgressRoute,
							Name: egressRange.EgressName,
						}
					}
				}
			}
		}
		if !skipFwCalc && node.EgressDetails.IsEgressGateway {
			if !networkAllowAll {
				egressInfo := hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()]
				if egressInfo.EgressFwRules == nil {
					egressInfo.EgressFwRules = make(map[string]models.AclRule)
				}
				egressInfo.EgressFwRules = GetEgressRulesForNode(ctx, node)
				hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()] = egressInfo
			} else if defaultDevicePolicy.Enabled && defaultUserPolicy.Enabled {
				if r, ok := GetEgressDefaultAllowAllFwRule(node); ok {
					egressInfo := hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()]
					if egressInfo.EgressFwRules == nil {
						egressInfo.EgressFwRules = make(map[string]models.AclRule)
					}
					egressInfo.EgressFwRules[r.ID] = r
					hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()] = egressInfo
				}
			}

		} else if !skipFwCalc && !networkAllowAll && (len(node.RelayedNodes) > 0 || node.IsAutoRelay) {
			// Relay / auto-relay is not itself an egress gw, so GetEgressRulesForNode
			// is never called — still publish forward + ACL-IN rules for overlays /
			// egress ranges hairpinned through this node (device-policy + host-backed
			// user-device hooks; RAC paths are left alone).
			relayedEgRules := RelayedEgressFwdAclRulesForNode(ctx, node, currentPeers)
			relayedEgRules = GetUserDeviceEgressRulesForNode(ctx, &node, currentPeers, relayedEgRules)
			if len(relayedEgRules) > 0 {
				egInfo := hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()]
				if egInfo.EgressFwRules == nil {
					egInfo.EgressFwRules = make(map[string]models.AclRule)
				}
				if egInfo.EgressID == "" {
					egInfo.EgressID = node.ID.String()
				}
				for id, rule := range relayedEgRules {
					egInfo.EgressFwRules[id] = rule
					hostPeerUpdate.FwUpdate.AclRules[id] = rule
				}
				hostPeerUpdate.FwUpdate.IsEgressGw = true
				hostPeerUpdate.FwUpdate.EgressInfo[node.ID.String()] = egInfo
			}
		}

		// Publish internet egress firewall config keyed by real egress IDs when present;
		// fall back to legacy synthetic {nodeID}-inet for node-level IGW flags.
		// User devices skip client FwUpdate entirely (default-deny is local-only).
		if !skipFwCalc {
			inetEgressesPublished := false
			for _, e := range eli {
				if !e.Status || !IsEgressInternetGateway(e) {
					continue
				}
				if _, ok := e.Nodes[node.ID.String()]; !ok {
					continue
				}
				inetEgressesPublished = true
				hostPeerUpdate.FwUpdate.IsEgressGw = true
				egressrange := ExpandEgressRouteRanges(e, exitHostHasEndpointIPv6(&node))
				rangeWithMetric := []models.EgressRangeMetric{}
				for _, rangeI := range egressrange {
					rangeWithMetric = append(rangeWithMetric, models.EgressRangeMetric{
						EgressID:    e.ID,
						EgressName:  e.Name,
						Network:     rangeI,
						RouteMetric: 256,
						Nat:         e.Nat,
						Mode:        e.Mode,
					})
				}
				inetEgressInfo := models.EgressInfo{
					EgressID: e.ID,
					Network:  node.PrimaryAddressIPNet(),
					EgressGwAddr: net.IPNet{
						IP:   net.ParseIP(node.PrimaryAddress()),
						Mask: getCIDRMaskFromAddr(node.PrimaryAddress()),
					},
					Network6: node.NetworkRange6,
					EgressGwAddr6: net.IPNet{
						IP:   node.Address6.IP,
						Mask: getCIDRMaskFromAddr(node.Address6.IP.String()),
					},
					EgressGWCfg: models.EgressGatewayRequest{
						NodeID:           node.ID.String(),
						NetID:            node.Network,
						NatEnabled:       "yes",
						Ranges:           egressrange,
						RangesWithMetric: rangeWithMetric,
					},
				}
				if !networkAllowAll {
					inetEgressInfo.EgressFwRules = getAclRuleForInetGw(ctx, node)
				}
				hostPeerUpdate.FwUpdate.EgressInfo[e.ID] = inetEgressInfo
			}
			if !inetEgressesPublished && IsInternetGw(node) {
				hostPeerUpdate.FwUpdate.IsEgressGw = true
				egressrange := []string{"0.0.0.0/0"}
				if exitHostHasEndpointIPv6(&node) {
					egressrange = append(egressrange, "::/0")
				}
				rangeWithMetric := []models.EgressRangeMetric{}
				for _, rangeI := range egressrange {
					rangeWithMetric = append(rangeWithMetric, models.EgressRangeMetric{
						Network:     rangeI,
						RouteMetric: 256,
						Nat:         true,
						Mode:        schema.DirectNAT,
					})
				}
				inetEgressInfo := models.EgressInfo{
					EgressID: fmt.Sprintf("%s-%s", node.ID.String(), "inet"),
					Network:  node.PrimaryAddressIPNet(),
					EgressGwAddr: net.IPNet{
						IP:   net.ParseIP(node.PrimaryAddress()),
						Mask: getCIDRMaskFromAddr(node.PrimaryAddress()),
					},
					Network6: node.NetworkRange6,
					EgressGwAddr6: net.IPNet{
						IP:   node.Address6.IP,
						Mask: getCIDRMaskFromAddr(node.Address6.IP.String()),
					},
					EgressGWCfg: models.EgressGatewayRequest{
						NodeID:           fmt.Sprintf("%s-%s", node.ID.String(), "inet"),
						NetID:            node.Network,
						NatEnabled:       "yes",
						Ranges:           egressrange,
						RangesWithMetric: rangeWithMetric,
					},
				}
				if !networkAllowAll {
					inetEgressInfo.EgressFwRules = getAclRuleForInetGw(ctx, node)
				}
				hostPeerUpdate.FwUpdate.EgressInfo[fmt.Sprintf("%s-%s", node.ID.String(), "inet")] = inetEgressInfo
			}
		}
	}
	// == post peer calculations ==
	// indicate removal if no allowed IPs were calculated
	for i := range hostPeerUpdate.Peers {
		peer := hostPeerUpdate.Peers[i]
		if len(peer.AllowedIPs) == 0 {
			peer.Remove = true
		}
		hostPeerUpdate.Peers[i] = peer
	}
	if host.OS != models.OS_Types.IoT {
		if deletedNode != nil && len(deletedHosts) == 0 {
			deletedNodeHost := schema.Host{ID: deletedNode.HostID}
			if err := deletedNodeHost.Get(ctx); err == nil {
				deletedHosts = []schema.Host{deletedNodeHost}
			}
		}
		for i := range deletedHosts {
			deleted := &deletedHosts[i]
			if host.ID == deleted.ID {
				continue
			}
			if _, ok := peerIndexMap[deleted.PublicKey.String()]; ok {
				continue
			}
			hostPeerUpdate.Peers = append(hostPeerUpdate.Peers, wgtypes.PeerConfig{
				PublicKey: deleted.PublicKey.Key,
				Remove:    true,
			})
		}
	}

	for i := range hostPeerUpdate.NodePeers {
		peer := hostPeerUpdate.NodePeers[i]
		if len(peer.AllowedIPs) == 0 {
			peer.Remove = true
		}
		hostPeerUpdate.NodePeers[i] = peer
	}

	if len(deletedClients) > 0 {
		for i := range deletedClients {
			deletedClient := deletedClients[i]
			key, err := wgtypes.ParseKey(deletedClient.PublicKey)
			if err == nil {
				hostPeerUpdate.Peers = append(hostPeerUpdate.Peers, wgtypes.PeerConfig{
					PublicKey: key,
					Remove:    true,
				})
			}
		}
	}
	if incomplete.Load() {
		return hostPeerUpdate, ErrIncompletePeerUpdate
	}
	return hostPeerUpdate, nil
}

// GetPeerListenPort - given a host, retrieve it's appropriate listening port
func GetPeerListenPort(host *schema.Host) int {
	peerPort := host.ListenPort
	if !host.IsStaticPort && host.WgPublicListenPort != 0 {
		peerPort = host.WgPublicListenPort
	}
	return peerPort
}

func buildHostNetworkInfo(peerHost *schema.Host, peer *models.Node, prev *models.HostNetworkInfo) models.HostNetworkInfo {
	info := models.HostNetworkInfo{
		Interfaces:   peerHost.Interfaces,
		ListenPort:   peerHost.ListenPort,
		IsStaticPort: peerHost.IsStaticPort,
		IsStatic:     peerHost.IsStatic,
		EnablePQC:    peerHost.EnablePQC,
	}
	if peer.IsGw && peerHost.TcpProxyEnabled {
		info.TcpProxyEnabled = true
		info.TcpProxyListenPort = peerHost.TcpProxyListenPort
		if info.TcpProxyListenPort <= 0 {
			info.TcpProxyListenPort = schema.DefaultTcpProxyListenPort
		}
		info.TcpProxyTLSMode = peerHost.TcpProxyTLSMode
		if info.TcpProxyTLSMode == "" {
			info.TcpProxyTLSMode = schema.TcpProxyTLSModeSelfSigned
		}
		info.TcpProxyListenAddr = peerHost.TcpProxyListenAddr
		info.TcpProxyPublicHostname = peerHost.TcpProxyPublicHostname
		// External termination uses the reverse-proxy cert; do not publish a
		// (possibly stale) self-signed fingerprint to clients.
		if info.TcpProxyTLSMode != schema.TcpProxyTLSModeProxy {
			info.TcpProxyCertFingerprint = peerHost.TcpProxyCertFingerprint
		}
	} else if prev != nil && prev.TcpProxyEnabled {
		// Preserve TCP settings from another network's gateway node on the same host.
		info.TcpProxyEnabled = prev.TcpProxyEnabled
		info.TcpProxyListenPort = prev.TcpProxyListenPort
		info.TcpProxyTLSMode = prev.TcpProxyTLSMode
		info.TcpProxyListenAddr = prev.TcpProxyListenAddr
		info.TcpProxyPublicHostname = prev.TcpProxyPublicHostname
		if prev.TcpProxyTLSMode != schema.TcpProxyTLSModeProxy {
			info.TcpProxyCertFingerprint = prev.TcpProxyCertFingerprint
		}
	}
	return info
}

func tcpProxyEndpointForPeer(peer *models.Node, peerHost *schema.Host, clientHost *schema.Host) string {
	if peer == nil || peerHost == nil || clientHost == nil || !peer.IsGw || !peerHost.TcpProxyEnabled {
		return ""
	}
	tlsMode, _ := schema.NormaliseTcpProxyTLSMode(peerHost.TcpProxyTLSMode)

	// External termination: clients dial the public reverse-proxy port
	// (default 443, overridable via TCP_PROXY_PUBLIC_PORT), not the backend
	// listen port behind Caddy/nginx/etc.
	port := servercfg.GetTcpProxyPublicPort()
	if tlsMode != schema.TcpProxyTLSModeProxy {
		port = peerHost.TcpProxyListenPort
		if port <= 0 {
			port = schema.DefaultTcpProxyListenPort
		}
	}

	hostPart := ""
	if tlsMode == schema.TcpProxyTLSModeProxy {
		if hn, err := schema.NormaliseTcpProxyPublicHostname(peerHost.TcpProxyPublicHostname); err == nil && hn != "" {
			hostPart = hn
		}
	}
	if hostPart == "" {
		var ip net.IP
		if clientHost.EndpointIP != nil && peerHost.EndpointIP != nil {
			ip = peerHost.EndpointIP
		} else if clientHost.EndpointIPv6 != nil && peerHost.EndpointIPv6 != nil {
			ip = peerHost.EndpointIPv6
		}
		if ip == nil {
			return ""
		}
		hostPart = ip.String()
	}
	return fmt.Sprintf("wss://%s/uplink/v1", net.JoinHostPort(hostPart, strconv.Itoa(port)))
}

func tcpProxyCertFingerprintForPeer(peer *models.Node, peerHost *schema.Host) string {
	if peer == nil || peerHost == nil || !peer.IsGw || !peerHost.TcpProxyEnabled {
		return ""
	}
	tlsMode, _ := schema.NormaliseTcpProxyTLSMode(peerHost.TcpProxyTLSMode)
	// External termination uses the reverse-proxy's public cert; do not pin the
	// gateway's (possibly stale) self-signed fingerprint.
	if tlsMode == schema.TcpProxyTLSModeProxy {
		return ""
	}
	return peerHost.TcpProxyCertFingerprint
}

func filterConflictingEgressRoutes(node, peer models.Node) []string {
	egressIPs := slices.Clone(peer.EgressDetails.EgressGatewayRanges)
	if !usesPeerAsInternetExit(&node, &peer) {
		egressIPs = withoutDefaultRouteStrings(egressIPs)
	}
	if node.EgressDetails.IsEgressGateway {
		// filter conflicting addrs
		nodeEgressMap := make(map[string]struct{})
		for _, rangeI := range node.EgressDetails.EgressGatewayRanges {
			nodeEgressMap[rangeI] = struct{}{}
		}
		for i := len(egressIPs) - 1; i >= 0; i-- {
			if _, ok := nodeEgressMap[egressIPs[i]]; ok {
				egressIPs = append(egressIPs[:i], egressIPs[i+1:]...)
			}
		}
	}

	return UniqueStrings(egressIPs)
}

func filterConflictingEgressRoutesWithMetric(node, peer models.Node) []models.EgressRangeMetric {
	egressIPs := slices.Clone(peer.EgressDetails.EgressGatewayRequest.RangesWithMetric)
	if !usesPeerAsInternetExit(&node, &peer) {
		filtered := make([]models.EgressRangeMetric, 0, len(egressIPs))
		for _, r := range egressIPs {
			if r.Network == IPv4Network || r.Network == IPv6Network {
				continue
			}
			filtered = append(filtered, r)
		}
		egressIPs = filtered
	}
	if node.EgressDetails.IsEgressGateway {
		// filter conflicting addrs
		nodeEgressMap := make(map[string]struct{})
		for _, rangeI := range node.EgressDetails.EgressGatewayRanges {
			nodeEgressMap[rangeI] = struct{}{}
		}
		for i := len(egressIPs) - 1; i >= 0; i-- {
			// Use virtual network range for conflict detection when virtual NAT is enabled
			checkRange := egressIPs[i].Network
			if egressIPs[i].Nat && egressIPs[i].VirtualNetwork != "" {
				checkRange = egressIPs[i].VirtualNetwork
			}
			if _, ok := nodeEgressMap[checkRange]; ok {
				egressIPs = append(egressIPs[:i], egressIPs[i+1:]...)
			}
		}
	}

	return egressIPs
}

// withoutDefaultRouteStrings strips full-tunnel CIDR strings from egress range lists.
func withoutDefaultRouteStrings(ranges []string) []string {
	if len(ranges) == 0 {
		return ranges
	}
	out := make([]string, 0, len(ranges))
	for _, r := range ranges {
		if r == IPv4Network || r == IPv6Network {
			continue
		}
		out = append(out, r)
	}
	return out
}

// GetAllowedIPs - calculates the wireguard allowedip field for a peer of a node based on the peer and node settings
func GetAllowedIPs(ctx context.Context, g *PeerGraph, node, peer *models.Node, metrics *models.Metrics) []net.IPNet {
	var allowedips []net.IPNet
	allowedips = getNodeAllowedIPs(ctx, g, peer, node)
	if usesPeerAsInternetExit(node, peer) {
		allowedips = append(allowedips, GetAllowedIpForInetNodeClient(node, peer)...)
		// Exit clients still need explicit overlay routes through the exit node for
		// mesh peers (including peers auto-relayed by this exit). 0.0.0.0/0 alone is
		// not sufficient when auto-relayed peers must accept return traffic / when
		// default-route handling is separate from overlay.
		//
		// Attach when RelayedBy matches this exit, or when the client is still
		// marked IsRelayed but RelayedBy is stale — GetAllowedIpsForRelayed accepts
		// InternetExitRoutingNodeID as well. Do not call for InternetGwID-only
		// fixtures that never entered the relayed path (unit tests without a DB).
		if node.RelayedBy == peer.ID.String() || node.IsRelayed {
			allowedips = append(allowedips, withoutDefaultRoutes(GetAllowedIpsForRelayed(ctx, g, node, peer))...)
		}
		// handle ingress gateway peers
		if peer.IsIngressGateway {
			extPeers, _, _, err := GetExtPeers(ctx, g, peer, node, make(map[string]models.PeerIdentity))
			if err != nil {
				logger.Log(2, "could not retrieve ext peers for ", peer.ID.String(), err.Error())
			}
			for _, extPeer := range extPeers {
				allowedips = append(allowedips, withoutDefaultRoutes(extPeer.AllowedIPs)...)
			}
		}
		return allowedips
	}
	// Non-exit clients must never inherit default routes from egress/relay aggregation.
	allowedips = withoutDefaultRoutes(allowedips)
	if node.IsRelayed && node.RelayedBy == peer.ID.String() {
		allowedips = append(allowedips, withoutDefaultRoutes(GetAllowedIpsForRelayed(ctx, g, node, peer))...)
	}

	// handle ingress gateway peers
	if peer.IsIngressGateway {
		extPeers, _, _, err := GetExtPeers(ctx, g, peer, node, make(map[string]models.PeerIdentity))
		if err != nil {
			logger.Log(2, "could not retrieve ext peers for ", peer.ID.String(), err.Error())
		}
		for _, extPeer := range extPeers {
			allowedips = append(allowedips, withoutDefaultRoutes(extPeer.AllowedIPs)...)
		}
	}

	return allowedips
}

// usesPeerAsInternetExit reports whether node should route full internet through peer
// via selected internet egress or legacy InternetGwID assignment.
func usesPeerAsInternetExit(node, peer *models.Node) bool {
	if node == nil || peer == nil {
		return false
	}
	routingNodeID := InternetExitRoutingNodeID(node)
	return routingNodeID != "" && routingNodeID == peer.ID.String()
}

// nodeIsInternetExitClient reports whether node is configured to use an internet
// exit (selected egress and/or legacy InternetGwID), even if RelayedBy is stale.
func nodeIsInternetExitClient(node *models.Node) bool {
	if node == nil {
		return false
	}
	return node.SelectedInternetEgressID != "" || node.InternetGwID != ""
}

// authorizedEgressDetails keeps only snapshot ranges whose egress the node may use.
// Ranges cleared by AddEgressInfoToPeerByAccess stay cleared.
func authorizedEgressDetails(ctx context.Context, node, peer *models.Node, eli []schema.Egress, acls []models.Acl, details models.EgressDetails) models.EgressDetails {
	if node == nil || peer == nil || !details.IsEgressGateway {
		return models.EgressDetails{}
	}
	allowed := make(map[string]struct{})
	for i := range eli {
		e := &eli[i]
		if !e.Status || e.Network != peer.Network {
			continue
		}
		if _, routed := e.Nodes[peer.ID.String()]; !routed && !peerTagRoutesEgress(peer, e) {
			continue
		}
		if !NodeHasEgressAccess(ctx, node, e, acls) {
			continue
		}
		allowed[e.ID] = struct{}{}
	}
	return filterEgressDetailsByEgressIDs(details, allowed)
}

func peerTagRoutesEgress(peer *models.Node, e *schema.Egress) bool {
	if peer == nil || e == nil || len(peer.Tags) == 0 || len(e.Tags) == 0 {
		return false
	}
	for tagID := range peer.Tags {
		if _, ok := e.Tags[tagID.String()]; ok {
			return true
		}
	}
	return false
}

func filterEgressDetailsByEgressIDs(details models.EgressDetails, allowed map[string]struct{}) models.EgressDetails {
	if len(allowed) == 0 {
		return models.EgressDetails{}
	}
	keep := make(map[string]struct{})
	var metrics []models.EgressRangeMetric
	for _, m := range details.EgressGatewayRequest.RangesWithMetric {
		if m.EgressID == "" {
			continue
		}
		if _, ok := allowed[m.EgressID]; !ok {
			continue
		}
		if m.Network == IPv4Network || m.Network == IPv6Network || m.Network == "" {
			continue
		}
		metrics = append(metrics, m)
		advertised := m.Network
		if m.Nat && m.VirtualNetwork != "" {
			advertised = m.VirtualNetwork
		}
		keep[advertised] = struct{}{}
	}
	if len(metrics) == 0 {
		return models.EgressDetails{}
	}
	ranges := make([]string, 0, len(details.EgressGatewayRanges))
	for _, r := range details.EgressGatewayRanges {
		if _, ok := keep[r]; ok {
			ranges = append(ranges, r)
		}
	}
	req := details.EgressGatewayRequest
	req.Ranges = ranges
	req.RangesWithMetric = metrics
	return models.EgressDetails{
		EgressGatewayNatEnabled: details.EgressGatewayNatEnabled,
		EgressGatewayRequest:    req,
		IsEgressGateway:         true,
		EgressGatewayRanges:     ranges,
	}
}

// SelectedInternetEgressBypasses reports whether the node's selected internet egress
// has BypassEgressRoutes enabled.
func SelectedInternetEgressBypasses(node *models.Node) bool {
	if node == nil {
		return false
	}
	e, err := GetSelectedInternetEgress(node)
	if err != nil || e == nil {
		return false
	}
	return InternetEgressBypassesEgressRoutes(*e)
}

// PeerAdvertisesSpecificEgress is true when peer has at least one non-default egress CIDR
// after access filtering (AddEgressInfoToPeerByAccess).
func PeerAdvertisesSpecificEgress(peer *models.Node) bool {
	if peer == nil || !peer.EgressDetails.IsEgressGateway {
		return false
	}
	for _, r := range peer.EgressDetails.EgressGatewayRanges {
		if r != IPv4Network && r != IPv6Network && r != "" {
			return true
		}
	}
	for _, r := range peer.EgressDetails.EgressGatewayRequest.RangesWithMetric {
		if r.Network != IPv4Network && r.Network != IPv6Network && r.Network != "" {
			return true
		}
	}
	return false
}

// shouldRetainPeerDespiteRelay decides whether a relayed IGW client (or its peer)
// should keep a WireGuard peer that would otherwise be removed (mesh via exit only).
// Specific egress counts only after access filtering: ranges AddEgressInfoToPeerByAccess
// cleared must not keep the peer or put those CIDRs in AllowedIPs.
// allowedToComm is PeerAllowed for this node/peer pair; inetExitRouterIDs lists
// active internet-egress routing node IDs. ACL-denied exits are never retained.
// Alternate internet exits are retained as separate peers only for user devices.
func shouldRetainPeerDespiteRelay(node, peer *models.Node, isAutoRelayPeer bool, allowedToComm bool, inetExitRouterIDs map[string]struct{}) bool {
	// Selected exit (and reverse leg) always stays — clients need 0.0.0.0/0 even
	// when RelayedBy is stale after gateway teardown.
	if usesPeerAsInternetExit(node, peer) || usesPeerAsInternetExit(peer, node) {
		return true
	}
	// User devices keep ACL-allowed internet exits as separate peers (probe/switch).
	// Server/infra exit clients do not — all mesh rides the selected exit except
	// bypass site-egress peers below. Relayed non-exit nodes never keep exits
	// as separate peers either.
	if allowedToComm && peer != nil && IsUserOwnedDevice(node) && nodeIsInternetExitClient(node) {
		if _, ok := inetExitRouterIDs[peer.ID.String()]; ok {
			return true
		}
	}
	// Reverse: exit routers keep ACL-allowed user-device exit clients so alternate
	// exits can handshake for probe/switch. Server exit clients are only kept by
	// their selected exit (usesPeerAsInternetExit above).
	if allowedToComm && node != nil && peer != nil && IsUserOwnedDevice(peer) {
		if _, ok := inetExitRouterIDs[node.ID.String()]; ok {
			if nodeIsInternetExitClient(peer) {
				return true
			}
		}
	}
	// Bypass is bidirectional for a reachable specific-egress gateway: the client
	// keeps it as a direct peer, and the gateway keeps the bypass client (otherwise
	// the client's overlay /32 only appears under the exit peer and handshakes fail).
	// Relayed/auto-relayed site egress is not forced direct — AllowedIPs go via the
	// client's selected exit on both legs.
	if SelectedInternetEgressBypasses(node) && PeerAdvertisesSpecificEgress(peer) &&
		canBypassForceDirectPeer(node, peer, isAutoRelayPeer) {
		return true
	}
	if SelectedInternetEgressBypasses(peer) && PeerAdvertisesSpecificEgress(node) &&
		canBypassForceDirectPeer(peer, node, siteAutoRelayedByClient(peer, node)) {
		return true
	}
	return false
}

// siteAutoRelayedByClient reports whether client has site in AutoRelayedPeers
// (site is reached via an auto-relay from the client's view).
func siteAutoRelayedByClient(client, site *models.Node) bool {
	if client == nil || site == nil {
		return false
	}
	if client.Mutex != nil {
		client.Mutex.Lock()
		defer client.Mutex.Unlock()
	}
	_, ok := client.AutoRelayedPeers[site.ID.String()]
	return ok
}

// canBypassForceDirectPeer reports whether a bypass exit client may keep peer as a
// direct WireGuard peer for specific egress. Relayed / auto-relayed egress peers
// are not forced direct; their AllowedIPs are advertised through the exit instead.
func canBypassForceDirectPeer(node, peer *models.Node, isAutoRelayPeer bool) bool {
	if node == nil || peer == nil || isAutoRelayPeer {
		return false
	}
	if peer.IsRelayed && peer.RelayedBy != node.ID.String() {
		return false
	}
	return true
}

// logInternetEgressBypassConfig emits a concise debug line for IGW clients describing
// exit selection, BypassEgressRoutes, and retained specific egress routes.
func logInternetEgressBypassConfig(node *models.Node, update models.HostPeerUpdate) {
	if node == nil || node.SelectedInternetEgressID == "" {
		return
	}
	bypass := false
	if e, err := GetSelectedInternetEgress(node); err == nil && e != nil {
		bypass = InternetEgressBypassesEgressRoutes(*e)
	}
	type routeLog struct {
		PeerKey string   `json:"peer_key"`
		Ranges  []string `json:"ranges"`
	}
	var retained []routeLog
	for _, r := range update.EgressRoutes {
		if r.Network != node.Network {
			continue
		}
		ranges := withoutDefaultRouteStrings(r.EgressRanges)
		if len(ranges) == 0 {
			continue
		}
		retained = append(retained, routeLog{PeerKey: r.PeerKey, Ranges: ranges})
	}
	slog.Info("internet egress route config",
		"node", node.ID.String(),
		"internet_egress_id", node.SelectedInternetEgressID,
		"exit_routing_node", InternetExitRoutingNodeID(node),
		"bypass_egress_routes", bypass,
		"default_gw", update.ChangeDefaultGw,
		"retained_specific_egress", retained,
	)
}

// isDefaultRoute reports whether ipnet is a full-tunnel default route.
func isDefaultRoute(ipnet net.IPNet) bool {
	s := ipnet.String()
	return s == IPv4Network || s == IPv6Network
}

// withoutDefaultRoutes strips 0.0.0.0/0 and ::/0. Full-tunnel routes must only be
// added via usesPeerAsInternetExit → GetAllowedIpForInetNodeClient.
func withoutDefaultRoutes(ips []net.IPNet) []net.IPNet {
	if len(ips) == 0 {
		return ips
	}
	out := make([]net.IPNet, 0, len(ips))
	for _, ip := range ips {
		if isDefaultRoute(ip) {
			continue
		}
		out = append(out, ip)
	}
	return out
}

func GetEgressIPs(peer *models.Node) []net.IPNet {
	peerHost := &schema.Host{}
	// Skip DB lookup when HostID is unset (e.g. unit tests); EndpointIP overlap
	// checks below simply no-op when peerHost is empty.
	if peer.HostID != uuid.Nil {
		peerHost.ID = peer.HostID
		err := peerHost.Get(db.WithContext(context.TODO()))
		if err != nil {
			logger.Log(0, "error retrieving host for peer", peer.ID.String(), "host id", peer.HostID.String(), err.Error())
		}
	}

	// check for internet gateway
	internetGateway := false
	if slices.Contains(peer.EgressDetails.EgressGatewayRanges, "0.0.0.0/0") || slices.Contains(peer.EgressDetails.EgressGatewayRanges, "::/0") {
		internetGateway = true
	}
	allowedips := []net.IPNet{}
	for _, iprange := range peer.EgressDetails.EgressGatewayRanges { // go through each cidr for egress gateway
		_, ipnet, err := net.ParseCIDR(iprange) // confirming it's valid cidr
		if err != nil {
			logger.Log(1, "could not parse gateway IP range. Not adding ", iprange)
			continue // if can't parse CIDR
		}
		// getting the public ip of node
		if ipnet.Contains(peerHost.EndpointIP) && !internetGateway { // ensuring egress gateway range does not contain endpoint of node
			logger.Log(2, "egress IP range of ", iprange, " overlaps with ", peerHost.EndpointIP.String(), ", omitting")
			continue // skip adding egress range if overlaps with node's ip
		}
		// TODO: Could put in a lot of great logic to avoid conflicts / bad routes
		if ipnet.Contains(peer.LocalAddress.IP) && !internetGateway { // ensuring egress gateway range does not contain public ip of node
			logger.Log(2, "egress IP range of ", iprange, " overlaps with ", peer.LocalAddress.String(), ", omitting")
			continue // skip adding egress range if overlaps with node's local ip
		}
		allowedips = append(allowedips, *ipnet)
	}
	return allowedips
}

func getNodeAllowedIPs(ctx context.Context, g *PeerGraph, peer, node *models.Node) []net.IPNet {
	var allowedips = []net.IPNet{}
	if peer.Address.IP != nil {
		allowed := net.IPNet{
			IP:   peer.Address.IP,
			Mask: net.CIDRMask(32, 32),
		}
		allowedips = append(allowedips, allowed)
	}
	if peer.Address6.IP != nil {
		allowed := net.IPNet{
			IP:   peer.Address6.IP,
			Mask: net.CIDRMask(128, 128),
		}
		allowedips = append(allowedips, allowed)
	}
	// handle egress gateway peers
	if peer.EgressDetails.IsEgressGateway {
		// hasGateway = true
		egressIPs := GetEgressIPs(peer)
		if node.EgressDetails.IsEgressGateway {
			// filter conflicting addrs
			nodeEgressMap := make(map[string]struct{})
			for _, rangeI := range node.EgressDetails.EgressGatewayRequest.RangesWithMetric {
				if rangeI.Nat {
					nodeEgressMap[rangeI.VirtualNetwork] = struct{}{}
				} else {
					nodeEgressMap[rangeI.Network] = struct{}{}
				}
			}
			for i := len(egressIPs) - 1; i >= 0; i-- {
				if _, ok := nodeEgressMap[egressIPs[i].String()]; ok {
					egressIPs = append(egressIPs[:i], egressIPs[i+1:]...)
				}
			}
		}
		// Default routes are opt-in via exit selection only (see GetAllowedIPs).
		if !usesPeerAsInternetExit(node, peer) {
			egressIPs = withoutDefaultRoutes(egressIPs)
		}
		allowedips = append(allowedips, egressIPs...)
	}
	// A relay advertises its relayed clients' overlay IPs (and non-default egress
	// ranges) to other peers. Default routes are stripped: full-tunnel is opt-in
	// via usesPeerAsInternetExit → GetAllowedIpForInetNodeClient only.
	//
	// Non-gateway internet exit nodes also relay the peers using them as an exit
	// (kept in RelayedNodes). Those clients' egress ranges must be advertised the
	// same way, or LAN routes never appear on other peers' WireGuard AllowedIPs.
	// Default routes are still stripped so 0.0.0.0/0 cannot cover the exit node's
	// public endpoint (WG routing loop / endpoint flap). Exit clients themselves
	// already receive a default route and skip this via usesPeerAsInternetExit.
	if peer.IsRelay || (!usesPeerAsInternetExit(node, peer) && peerRelaysExitClients(peer)) {
		allowedips = append(allowedips, withoutDefaultRoutes(RelayedAllowedIPs(ctx, g, peer, node))...)
		// RelayedAllowedIPs walks RelayedNodes and InetNodeClientIDs; keep overlay
		// IPs for inet-only clients as a safety net if the two lists diverge.
		allowedips = append(allowedips, ExitClientOverlayIPsFromInetClients(peer, node)...)
	}
	if peer.IsAutoRelay {
		allowedips = append(allowedips, withoutDefaultRoutes(GetAutoRelayPeerIps(ctx, g, peer, node))...)
	}
	return allowedips
}
func deduplicateEgressRoutes(routes []models.EgressNetworkRoutes) []models.EgressNetworkRoutes {
	mergedByKey := make(map[string]int, len(routes))
	result := make([]models.EgressNetworkRoutes, 0, len(routes))
	for _, r := range routes {
		key := r.PeerKey + "|" + r.Network
		if idx, exists := mergedByKey[key]; !exists {
			mergedByKey[key] = len(result)
			result = append(result, r)
		} else {
			result[idx].EgressRanges = UniqueStrings(append(result[idx].EgressRanges, r.EgressRanges...))
			result[idx].EgressRangesWithMetric = mergeUniqueEgressRangeMetrics(
				result[idx].EgressRangesWithMetric,
				r.EgressRangesWithMetric,
			)
		}
	}
	return result
}

func mergeUniqueEgressRangeMetrics(existing, incoming []models.EgressRangeMetric) []models.EgressRangeMetric {
	if len(incoming) == 0 {
		return existing
	}
	seen := make(map[models.EgressRangeMetric]struct{}, len(existing)+len(incoming))
	merged := make([]models.EgressRangeMetric, 0, len(existing)+len(incoming))
	for _, metric := range existing {
		if _, ok := seen[metric]; ok {
			continue
		}
		seen[metric] = struct{}{}
		merged = append(merged, metric)
	}
	for _, metric := range incoming {
		if _, ok := seen[metric]; ok {
			continue
		}
		seen[metric] = struct{}{}
		merged = append(merged, metric)
	}
	return merged
}

func getCIDRMaskFromAddr(addr string) net.IPMask {
	cidr := net.CIDRMask(32, 32)
	ipAddr, err := netip.ParseAddr(addr)
	if err != nil {
		return cidr
	}
	if ipAddr.Is6() {
		cidr = net.CIDRMask(128, 128)
	}
	return cidr
}
