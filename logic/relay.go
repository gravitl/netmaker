package logic

import (
	"context"
	"errors"
	"net"

	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"
)

// listEgressByNetwork lists egresses for RelayedAllowedIPs; tests may override.
var listEgressByNetwork = func(ctx context.Context, network string) ([]schema.Egress, error) {
	e := schema.Egress{Network: network}
	return e.ListByNetwork(ctx)
}

// SetRelayedNodes- sets and saves node as relayed
func SetRelayedNodes(setRelayed bool, relay string, relayed []string) []models.Node {
	var returnnodes []models.Node
	validRelayed := make([]string, 0, len(relayed))
	for _, id := range relayed {
		node, err := GetNodeByID(id)
		if err != nil {
			logger.Log(0, "setRelayedNodes.GetNodebyID", err.Error())
			continue
		}
		node.IsRelayed = setRelayed
		if setRelayed {
			node.RelayedBy = relay
			validRelayed = append(validRelayed, id)
		} else {
			node.RelayedBy = ""
			node.UseTcpUplink = false
		}
		node.SetLastModified()
		if err := UpsertNode(&node); err != nil {
			logger.Log(0, "setRelayedNodes.Insert", err.Error())
			continue
		}
		returnnodes = append(returnnodes, node)
	}
	relayNode, err := GetNodeByID(relay)
	if err != nil {
		return returnnodes
	}
	if setRelayed {
		relayNode.RelayedNodes = validRelayed
	} else {
		relayNode.RelayedNodes = []string{}
	}
	_ = UpsertNode(&relayNode)
	return returnnodes
}

// ValidateRelay - checks if relay is valid
func ValidateRelay(ctx context.Context, relay models.RelayRequest, update bool) error {
	node, err := GetNodeByID(relay.NodeID)
	if err != nil {
		return err
	}
	if err := ErrUserOwnedNodeInfrastructureRole(&node); err != nil {
		return err
	}
	if !update && node.IsRelay {
		return errors.New("node is already acting as a relay")
	}
	for _, relayedNodeID := range relay.RelayedNodes {
		relayedNode, err := GetNodeByID(relayedNodeID)
		if err != nil {
			// Stale RelayedClients keys (deleted/unassigned nodes) must not block
			// gateway updates — skip and let PruneStaleRelayedClients clean them.
			if errors.Is(err, gorm.ErrRecordNotFound) {
				slog.Warn("ValidateRelay: skipping missing relayed node", "id", relayedNodeID, "relay", relay.NodeID)
				continue
			}
			return err
		}
		if relayedNode.Network != node.Network {
			return errors.New("relayed node (" + relayedNodeID + ") does not belong to the relay's network")
		}
		if relayedNode.IsIngressGateway {
			return errors.New("cannot relay an ingress gateway (" + relayedNodeID + ")")
		}
		if relayedNode.IsInternetGateway || NodeIsInternetEgressRouter(ctx, relayedNode.ID.String(), relayedNode.Network) {
			return errors.New("cannot relay an internet gateway (" + relayedNodeID + ")")
		}
		// Exit clients are relayed only via exit-node selection (background AssignGateway).
		// Allow them when they are already exit-relayed by THIS node (idempotent gateway
		// / reconnect updates). Reject only when trying to manually attach them here.
		if relayedNode.SelectedInternetEgressID != "" {
			exitID := InternetExitRoutingNodeID(&relayedNode)
			if relayedNode.RelayedBy != relay.NodeID && exitID != relay.NodeID {
				return errors.New("cannot manually relay an exit node client (" + relayedNodeID + ")")
			}
			continue
		}
		if relayedNode.IsAutoRelay {
			return errors.New("cannot relay a auto relay node (" + relayedNodeID + ")")
		}
		if len(relayedNode.AutoRelayedPeers) > 0 {
			_, _ = ResetAutoRelayedPeer(ctx, &relayedNode)
		}
	}
	return nil
}

// isActiveRelayedClient reports whether client is still assigned to gatewayID.
func isActiveRelayedClient(gatewayID string, client *models.Node) bool {
	if client == nil || gatewayID == "" {
		return false
	}
	if client.RelayedBy == gatewayID {
		return true
	}
	// Exit clients may still be relayed via the exit routing node even when
	// RelayedBy was briefly cleared; keep them if this gateway is their exit router.
	return InternetExitRoutingNodeID(client) == gatewayID
}

// PruneStaleRelayedClients drops RelayedNodes / InetNodeReq entries that no longer
// belong on this gateway (missing nodes, or nodes no longer RelayedBy it) and
// persists when anything changed. Returns true if pruned.
func PruneStaleRelayedClients(node *models.Node) bool {
	if node == nil || (!node.IsGw && !node.IsRelay && len(node.RelayedNodes) == 0 && len(node.InetNodeReq.InetNodeClientIDs) == 0) {
		return false
	}
	gatewayID := node.ID.String()
	changed := false
	alive := make([]string, 0, len(node.RelayedNodes))
	for _, id := range node.RelayedNodes {
		client, err := GetNodeByID(id)
		if err != nil || !isActiveRelayedClient(gatewayID, &client) {
			slog.Warn("pruning stale relayed_clients entry", "gateway", gatewayID, "stale", id)
			changed = true
			continue
		}
		alive = append(alive, id)
	}
	if changed {
		node.RelayedNodes = alive
	}

	if len(node.InetNodeReq.InetNodeClientIDs) > 0 {
		aliveIGW := make([]string, 0, len(node.InetNodeReq.InetNodeClientIDs))
		for _, id := range node.InetNodeReq.InetNodeClientIDs {
			client, err := GetNodeByID(id)
			if err != nil || !isActiveRelayedClient(gatewayID, &client) {
				slog.Warn("pruning stale relayed_igw_clients entry", "gateway", gatewayID, "stale", id)
				changed = true
				continue
			}
			aliveIGW = append(aliveIGW, id)
		}
		node.InetNodeReq.InetNodeClientIDs = aliveIGW
	}

	if !changed {
		return false
	}
	if err := UpsertNode(node); err != nil {
		slog.Error("failed to persist pruned relayed clients", "gateway", node.ID, "error", err)
		return false
	}
	return true
}

// SanitizeRelayedNodesForUpdate drops missing / orphan RelayedNodes IDs from a
// gateway update payload while still allowing genuinely new assignments
// (node exists, RelayedBy empty, and ID was not already a stale map key).
func SanitizeRelayedNodesForUpdate(gatewayID string, requested []string, priorMapKeys map[string]struct{}) []string {
	out := make([]string, 0, len(requested))
	for _, id := range requested {
		client, err := GetNodeByID(id)
		if err != nil {
			slog.Warn("dropping missing relayed node from update", "gateway", gatewayID, "id", id)
			continue
		}
		if client.RelayedBy == gatewayID || InternetExitRoutingNodeID(&client) == gatewayID {
			out = append(out, id)
			continue
		}
		if client.RelayedBy == "" {
			if _, wasStaleKey := priorMapKeys[id]; wasStaleKey {
				// Orphan map key: client was removed but RelayedClients still listed it.
				continue
			}
			out = append(out, id)
			continue
		}
		// Relayed by a different gateway — do not steal via this update.
	}
	return out
}

// RemoveNodeFromAllGatewayRelays removes nodeID from RelayedClients / RelayedIGWClients
// on every node in the network. Used on delete so orphan map keys cannot linger.
func RemoveNodeFromAllGatewayRelays(ctx context.Context, networkName, nodeID string) {
	if networkName == "" || nodeID == "" {
		return
	}
	nw := &schema.Network{Name: networkName}
	if err := nw.Get(ctx); err != nil {
		return
	}
	n := &schema.Node{ID: nodeID, NetworkID: nw.ID}
	if err := n.UnassignGateway(ctx); err != nil {
		slog.Error("failed to remove node from gateway relay maps", "node", nodeID, "error", err)
	}
}

// UpdateRelayNodes - updates relay nodes
func UpdateRelayNodes(relay string, oldNodes []string, newNodes []string) []models.Node {
	_ = SetRelayedNodes(false, relay, oldNodes)
	return SetRelayedNodes(true, relay, newNodes)
}

func RelayUpdates(currentNode, newNode *models.Node) bool {
	relayUpdates := false
	if newNode.IsRelay {
		if len(newNode.RelayedNodes) != len(currentNode.RelayedNodes) {
			relayUpdates = true
		} else {
			for i, node := range newNode.RelayedNodes {
				if node != currentNode.RelayedNodes[i] {
					relayUpdates = true
				}
			}
		}
	}
	return relayUpdates
}

// UpdateRelayed - updates a relay's relayed nodes, and sends updates to the relayed nodes over MQ
func UpdateRelayed(ctx context.Context, currentNode, newNode *models.Node) {
	updatenodes := UpdateRelayNodes(currentNode.ID.String(), currentNode.RelayedNodes, newNode.RelayedNodes)
	if len(updatenodes) > 0 {
		for _, relayedNode := range updatenodes {
			node := relayedNode
			_, _ = ResetAutoRelayedPeer(ctx, &node)
		}
	}
}

// DeleteRelay - deletes a relay
func DeleteRelay(network, nodeid string) ([]models.Node, models.Node, error) {
	var returnnodes []models.Node
	node, err := GetNodeByID(nodeid)
	if err != nil {
		return returnnodes, models.Node{}, err
	}
	returnnodes = SetRelayedNodes(false, nodeid, node.RelayedNodes)
	node.IsRelay = false
	node.RelayedNodes = []string{}
	node.SetLastModified()
	if err = UpsertNode(&node); err != nil {
		return returnnodes, models.Node{}, err
	}
	return returnnodes, node, nil
}

func RelayedAllowedIPs(ctx context.Context, g *PeerGraph, peer, node *models.Node) []net.IPNet {
	var allowedIPs = []net.IPNet{}
	if peer == nil || node == nil {
		return allowedIPs
	}
	eli, _ := listEgressByNetwork(ctx, node.Network)
	acls := ListNetworkAccessAcls(ctx, schema.NetworkID(node.Network))
	GetNodeEgressInfo(node, eli, acls)
	bypass := SelectedInternetEgressBypasses(node)
	viewerIsSpecificEgress := PeerAdvertisesSpecificEgress(node)
	var defaultPolicy models.Acl
	if bypass {
		// Only needed for access-filtering when BypassEgressRoutes is on; skip the
		// DB lookup otherwise so unit tests without a store still work.
		defaultPolicy, _ = GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	}
	excludeID := node.ID.String()
	seen := map[string]struct{}{}
	add := func(relayedNodeID string) {
		if relayedNodeID == "" || relayedNodeID == excludeID {
			return
		}
		if _, ok := seen[relayedNodeID]; ok {
			return
		}
		seen[relayedNodeID] = struct{}{}
		relayedNode, err := g.Node(relayedNodeID)
		if err != nil {
			return
		}
		GetNodeEgressInfo(&relayedNode, eli, acls)
		// User devices only receive AllowedIPs for relayed nodes their owner may
		// reach. Without this, peering with a relay would expose every RelayedNode.
		if IsUserOwnedDevice(node) {
			owner := NodeOwnerUsername(node)
			if owner == "" {
				return
			}
			if ok, _ := IsUserAllowedToCommunicate(ctx, owner, relayedNode); !ok {
				return
			}
		}
		unfilteredSpecific := PeerAdvertisesSpecificEgress(&relayedNode)
		if bypass {
			// Access-filter before deciding whether this relayed node is a
			// specific-egress peer that should stay direct (not via this relay).
			AddEgressInfoToPeerByAccess(ctx, node, &relayedNode, eli, acls, defaultPolicy.Enabled)
			isAuto := false
			if node.Mutex != nil {
				node.Mutex.Lock()
			}
			_, isAuto = node.AutoRelayedPeers[relayedNode.ID.String()]
			if node.Mutex != nil {
				node.Mutex.Unlock()
			}
			specific := unfilteredSpecific || PeerAdvertisesSpecificEgress(&relayedNode)
			// Force-direct bypass peers stay off RelayedBy AllowedIPs. Relayed
			// site egress that is not force-direct belongs on this peer
			// (peer.RelayedBy) — including when the viewer uses a different
			// internet exit (GetAllowedIpsForRelayed skips those on the viewer's exit).
			if specific && canBypassForceDirectPeer(node, &relayedNode, isAuto) {
				return
			}
		}
		// Reverse of bypass: when the site keeps the bypass client as a direct
		// peer, do not also advertise that client under the exit. Relayed site
		// egress cannot keep the client direct — overlay must ride the client's
		// selected exit (this peer, when it is that exit).
		if viewerIsSpecificEgress && SelectedInternetEgressBypasses(&relayedNode) &&
			canBypassForceDirectPeer(&relayedNode, node, siteAutoRelayedByClient(&relayedNode, node)) {
			return
		}
		allowedIPs = append(allowedIPs, allowedIPsFromRelayedNode(&relayedNode)...)
	}
	for _, relayedNodeID := range peer.RelayedNodes {
		add(relayedNodeID)
	}
	// Exit clients may appear only under InetNodeClientIDs / RelayedIGWClients.
	for _, relayedNodeID := range peer.InetNodeReq.InetNodeClientIDs {
		add(relayedNodeID)
	}
	return allowedIPs
}

// peerRelaysExitClients reports whether peer has nodes relayed through it
// (gateway RelayedNodes or internet-exit clients).
func peerRelaysExitClients(peer *models.Node) bool {
	return peer != nil && (len(peer.RelayedNodes) > 0 || len(peer.InetNodeReq.InetNodeClientIDs) > 0)
}

// allowedIPsFromRelayedNode returns overlay /32,/128 addresses plus any egress
// ranges advertised by a relayed client (including a node using an exit node).
func allowedIPsFromRelayedNode(relayedNode *models.Node) []net.IPNet {
	if relayedNode == nil {
		return nil
	}
	allowed := make([]net.IPNet, 0, 2)
	if relayedNode.Address.IP != nil {
		allowed = append(allowed, net.IPNet{
			IP:   relayedNode.Address.IP,
			Mask: net.CIDRMask(32, 32),
		})
	}
	if relayedNode.Address6.IP != nil {
		allowed = append(allowed, net.IPNet{
			IP:   relayedNode.Address6.IP,
			Mask: net.CIDRMask(128, 128),
		})
	}
	if relayedNode.EgressDetails.IsEgressGateway {
		allowed = append(allowed, GetEgressIPs(relayedNode)...)
	}
	return allowed
}

// peerRidesRetainedInternetExit reports whether peer is relayed (or auto-relayed)
// by a different internet-exit routing node that the viewer keeps as a direct peer.
// Those overlays must hang on that RelayedBy exit, not on the viewer's selected exit.
// Only user devices retain alternate exits; server exit clients hairpin via theirs.
func peerRidesRetainedInternetExit(ctx context.Context, viewer, peer *models.Node, relayID string, inetExitRouterIDs map[string]struct{}, defaultPolicyEnabled bool) bool {
	if viewer == nil || peer == nil || !IsUserOwnedDevice(viewer) || !nodeIsInternetExitClient(viewer) || len(inetExitRouterIDs) == 0 {
		return false
	}
	otherExitID := ""
	if peer.IsRelayed && peer.RelayedBy != "" && peer.RelayedBy != relayID {
		otherExitID = peer.RelayedBy
	}
	if otherExitID == "" {
		if viewer.Mutex != nil {
			viewer.Mutex.Lock()
		}
		autoID, isAuto := viewer.AutoRelayedPeers[peer.ID.String()]
		if viewer.Mutex != nil {
			viewer.Mutex.Unlock()
		}
		if isAuto && autoID != "" && autoID != relayID {
			otherExitID = autoID
		}
	}
	if otherExitID == "" {
		return false
	}
	if otherExitID == InternetExitRoutingNodeID(viewer) || otherExitID == viewer.RelayedBy {
		return false
	}
	if _, ok := inetExitRouterIDs[otherExitID]; !ok {
		return false
	}
	relayBy, err := getNodeByID(otherExitID)
	if err != nil {
		return false
	}
	return PeerAllowed(ctx, *viewer, relayBy, defaultPolicyEnabled)
}

// GetAllowedIpsForRelayed - returns the peerConfig for a node relayed by relay
func GetAllowedIpsForRelayed(ctx context.Context, g *PeerGraph, relayed, relay *models.Node) (allowedIPs []net.IPNet) {
	routingID := InternetExitRoutingNodeID(relayed)
	if relayed.RelayedBy != relay.ID.String() && routingID != relay.ID.String() {
		logger.Log(0, "RelayedByRelay called with invalid parameters")
		return
	}
	peers, err := GetNetworkNodes(ctx, relay.Network)
	if err != nil {
		logger.Log(0, "error getting network clients", err.Error())
		return
	}
	acls := ListNetworkAccessAcls(ctx, schema.NetworkID(relay.Network))
	eli, _ := (&schema.Egress{Network: relay.Network}).ListByNetwork(ctx)
	defaultPolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(relay.Network), schema.DevicePolicy)
	bypass := SelectedInternetEgressBypasses(relayed)
	inetExitRouterIDs := InternetEgressRoutingNodeIDsFromList(eli)
	for _, peer := range peers {
		if peer.ID == relayed.ID || peer.ID == relay.ID {
			continue
		}
		// Host-backed user devices need OwnerID for PeerAllowed / user policies.
		// GetNetworkNodes usually attaches it via Host preload; fill gaps here so
		// relayed nodes still advertise user overlays under RelayedBy.
		ensureUserDeviceOwnerID(ctx, &peer)
		// PeerAllowed (not bare IsPeerAllowed) so user devices follow user
		// policies: All Resources must not grant every mesh peer via the relay.
		if !PeerAllowed(ctx, *relayed, peer, defaultPolicy.Enabled) {
			continue
		}
		GetNodeEgressInfo(&peer, eli, acls)
		unfilteredSpecific := PeerAdvertisesSpecificEgress(&peer)
		AddEgressInfoToPeerByAccess(ctx, relayed, &peer, eli, acls, defaultPolicy.Enabled)
		// User-device exit clients keep internet exit routers as direct peers —
		// do not also advertise those overlays under RelayedBy. Server exit
		// clients and non-exit relayed nodes do not retain exits as separate
		// peers, so exit overlays must ride this relay.
		if _, ok := inetExitRouterIDs[peer.ID.String()]; ok &&
			IsUserOwnedDevice(relayed) && nodeIsInternetExitClient(relayed) {
			continue
		}
		// Peers relayed by another retained internet exit ride that exit peer —
		// do not also hang their AllowedIPs on this (viewer's) exit.
		if peerRidesRetainedInternetExit(ctx, relayed, &peer, relay.ID.String(), inetExitRouterIDs, defaultPolicy.Enabled) {
			continue
		}
		isAuto := false
		if relayed.Mutex != nil {
			relayed.Mutex.Lock()
		}
		_, isAuto = relayed.AutoRelayedPeers[peer.ID.String()]
		if relayed.Mutex != nil {
			relayed.Mutex.Unlock()
		}
		if bypass && (unfilteredSpecific || PeerAdvertisesSpecificEgress(&peer)) &&
			canBypassForceDirectPeer(relayed, &peer, isAuto) {
			continue
		}
		// Relayed site egress viewing its RelayedBy: if a bypass client is kept as
		// a direct peer of this site GW, do not also advertise it under RelayedBy.
		// When the site is itself relayed it cannot keep that client direct —
		// the client's overlay must ride RelayedBy for return traffic.
		if PeerAdvertisesSpecificEgress(relayed) && SelectedInternetEgressBypasses(&peer) &&
			canBypassForceDirectPeer(&peer, relayed, siteAutoRelayedByClient(&peer, relayed)) {
			continue
		}
		allowedIPs = append(allowedIPs, GetAllowedIPs(ctx, g, relayed, &peer, nil)...)
	}
	return
}

func getRelayedAddresses(id string) []net.IPNet {
	addrs := []net.IPNet{}
	node, err := GetNodeByID(id)
	if err != nil {
		logger.Log(0, "getRelayedAddresses: "+err.Error())
		return addrs
	}
	if node.Address.IP != nil {
		node.Address.Mask = net.CIDRMask(32, 32)
		addrs = append(addrs, node.Address)
	}
	if node.Address6.IP != nil {
		node.Address6.Mask = net.CIDRMask(128, 128)
		addrs = append(addrs, node.Address6)
	}
	return addrs
}

// skipBypassClientOverlayOnExitPeer is true when viewer is a specific-egress
// gateway that keeps clientID as a direct bypass peer. Relayed site egress does
// not keep those clients direct — their overlay must appear under the exit.
func skipBypassClientOverlayOnExitPeer(viewer *models.Node, clientID string) bool {
	if viewer == nil || !PeerAdvertisesSpecificEgress(viewer) {
		return false
	}
	client, err := GetNodeByID(clientID)
	if err != nil {
		return false
	}
	if !SelectedInternetEgressBypasses(&client) {
		return false
	}
	return canBypassForceDirectPeer(&client, viewer, siteAutoRelayedByClient(&client, viewer))
}

// ExitClientOverlayIPs returns /32 and /128 overlay addresses for clients in
// peer.RelayedNodes and peer.InetNodeReq.InetNodeClientIDs, excluding viewer.
func ExitClientOverlayIPs(peer, viewer *models.Node) []net.IPNet {
	if peer == nil {
		return nil
	}
	excludeID := ""
	if viewer != nil {
		excludeID = viewer.ID.String()
	}
	seen := map[string]struct{}{}
	var out []net.IPNet
	add := func(id string) {
		if id == "" || id == excludeID {
			return
		}
		if skipBypassClientOverlayOnExitPeer(viewer, id) {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, getRelayedAddresses(id)...)
	}
	for _, id := range peer.RelayedNodes {
		add(id)
	}
	for _, id := range peer.InetNodeReq.InetNodeClientIDs {
		add(id)
	}
	return out
}

// ExitClientOverlayIPsFromInetClients returns overlay IPs for InetNodeClientIDs
// that are not already listed in RelayedNodes (RelayedAllowedIPs covers those).
func ExitClientOverlayIPsFromInetClients(peer, viewer *models.Node) []net.IPNet {
	if peer == nil || len(peer.InetNodeReq.InetNodeClientIDs) == 0 {
		return nil
	}
	excludeID := ""
	if viewer != nil {
		excludeID = viewer.ID.String()
	}
	inRelayed := map[string]struct{}{}
	for _, id := range peer.RelayedNodes {
		inRelayed[id] = struct{}{}
	}
	var out []net.IPNet
	for _, id := range peer.InetNodeReq.InetNodeClientIDs {
		if id == "" || id == excludeID {
			continue
		}
		if _, ok := inRelayed[id]; ok {
			continue
		}
		if skipBypassClientOverlayOnExitPeer(viewer, id) {
			continue
		}
		out = append(out, getRelayedAddresses(id)...)
	}
	return out
}
