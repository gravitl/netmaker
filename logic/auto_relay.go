package logic

import (
	"context"
	"errors"
	"net"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/db/expr"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"golang.org/x/exp/slog"
)

func CheckAutoRelayCtx(autoRelayNode, victimNode, peerNode models.Node) error {
	if err := ErrExitNodeBlocksAutoRelay(&victimNode); err != nil {
		return err
	}
	if err := ErrExitNodeBlocksAutoRelay(&peerNode); err != nil {
		return err
	}
	if err := ErrExitClientBlocksAutoRelayRole(&autoRelayNode); err != nil {
		return err
	}
	if peerNode.AutoRelayedPeers == nil || victimNode.AutoRelayedPeers == nil {
		return nil
	}
	autoRelayNodeIDPeerNode, peerHasAutoRelayed := peerNode.AutoRelayedPeers[victimNode.ID.String()]
	autoRelayNodeIDVictim, victimHasAutoRelayed := victimNode.AutoRelayedPeers[peerNode.ID.String()]
	if peerHasAutoRelayed && victimHasAutoRelayed && autoRelayNodeIDVictim == autoRelayNodeIDPeerNode {
		return errors.New("auto relay ctx is already set")
	}
	return nil
}

// SetAutoRelayCtx pairs victimNode and peerNode via autoRelayNode. Each side's
// AutoRelayedPeers entry is written with a single targeted JSON-key update
// (schema.Node.SetAutoRelayedPeer) rather than a full-row fetch/mutate/upsert,
// so two concurrent calls for different pairs on the same node never race or
// clobber each other's key (or any unrelated column) — no app-level lock
// needed, same as CheckAutoRelayCtx.
func SetAutoRelayCtx(ctx context.Context, autoRelayNode, victimNode, peerNode models.Node) error {
	if err := ErrExitNodeBlocksAutoRelay(&victimNode); err != nil {
		return err
	}
	if err := ErrExitNodeBlocksAutoRelay(&peerNode); err != nil {
		return err
	}
	if err := ErrExitClientBlocksAutoRelayRole(&autoRelayNode); err != nil {
		return err
	}
	if peerNode.AutoRelayedPeers == nil {
		peerNode.AutoRelayedPeers = make(map[string]string)
	}
	if victimNode.AutoRelayedPeers == nil {
		victimNode.AutoRelayedPeers = make(map[string]string)
	}
	autoRelayNodeIDPeerNode, peerHasAutoRelayed := peerNode.AutoRelayedPeers[victimNode.ID.String()]
	autoRelayNodeIDVictim, victimHasAutoRelayed := victimNode.AutoRelayedPeers[peerNode.ID.String()]
	if peerHasAutoRelayed && victimHasAutoRelayed && autoRelayNodeIDVictim == autoRelayNodeIDPeerNode {
		return errors.New("auto relay ctx is already set")
	}
	peerNode.AutoRelayedPeers[victimNode.ID.String()] = autoRelayNode.ID.String()
	victimNode.AutoRelayedPeers[peerNode.ID.String()] = autoRelayNode.ID.String()
	_peerNode := &schema.Node{ID: peerNode.ID.String()}
	if err := _peerNode.SetAutoRelayedPeer(ctx, victimNode.ID.String(), autoRelayNode.ID.String()); err != nil {
		return err
	}
	_victimNode := &schema.Node{ID: victimNode.ID.String()}
	if err := _victimNode.SetAutoRelayedPeer(ctx, peerNode.ID.String(), autoRelayNode.ID.String()); err != nil {
		return err
	}
	return nil
}

// DoesAutoRelayExist - checks if autorelay exists already in the network
func DoesAutoRelayExist(ctx context.Context, network string) (autoRelayNodes []models.Node) {
	nodes, _ := GetNetworkNodes(ctx, network)
	for _, node := range nodes {
		if node.IsAutoRelay {
			autoRelayNodes = append(autoRelayNodes, node)
		}
	}
	return
}

// ResetAutoRelayedPeer removes auto-relayed peer mappings for autoRelayedNode and
// the reverse entries on network peers. It returns the HostIDs of peers whose
// AutoRelayedPeers entry was deleted so callers can target peer updates.
func ResetAutoRelayedPeer(ctx context.Context, autoRelayedNode *models.Node) ([]uuid.UUID, error) {
	if len(autoRelayedNode.AutoRelayedPeers) == 0 {
		return nil, nil
	}
	nodes, err := GetNetworkNodes(ctx, autoRelayedNode.Network)
	if err != nil {
		return nil, err
	}
	autoRelayedNode.AutoRelayedPeers = make(map[string]string)
	err = UpsertNode(autoRelayedNode)
	if err != nil {
		return nil, err
	}
	nodeIDStr := autoRelayedNode.ID.String()
	affectedHostIDs := make([]uuid.UUID, 0)
	for _, node := range nodes {
		if node.AutoRelayedPeers == nil || node.ID == autoRelayedNode.ID {
			continue
		}
		if _, exists := node.AutoRelayedPeers[nodeIDStr]; !exists {
			continue
		}
		delete(node.AutoRelayedPeers, nodeIDStr)
		UpsertNode(&node)
		if node.HostID != uuid.Nil {
			affectedHostIDs = append(affectedHostIDs, node.HostID)
		}
	}
	return affectedHostIDs, nil
}

// removeAutoRelayedPeerPairFromMaps clears the bidirectional auto-relayed peer entries in memory.
func removeAutoRelayedPeerPairFromMaps(node, peer *models.Node) {
	if node == nil || peer == nil {
		return
	}
	if node.AutoRelayedPeers != nil {
		delete(node.AutoRelayedPeers, peer.ID.String())
	}
	if peer.AutoRelayedPeers != nil {
		delete(peer.AutoRelayedPeers, node.ID.String())
	}
}

// ClearAutoRelayedPeerPairResult reports which sides of a pair clear were
// persisted. Callers should issue peer updates for every cleared side even
// when Err is non-nil (partial failure), so hosts are not left with stale
// auto-relay state for a pairing the DB no longer contains.
type ClearAutoRelayedPeerPairResult struct {
	NodeCleared bool
	PeerCleared bool
}

// ClearAutoRelayedPeerPair removes the mutual auto-relayed peer mapping between
// node and peer. Each side is written with a targeted JSON-key remove
// (schema.Node.RemoveAutoRelayedPeer), matching SetAutoRelayCtx / SetAutoRelayedPeer,
// so concurrent pair updates on the same node never race or clobber each other's
// key (or any unrelated column). Both removes run in one DB transaction so either
// both keys are cleared or neither. On success both NodeCleared and PeerCleared
// are true; on failure both are false (the transaction rolls back). The result
// type exists so callers can still notify whichever side persisted if a future
// or fallback path reports a partial clear.
func ClearAutoRelayedPeerPair(node, peer *models.Node) (ClearAutoRelayedPeerPairResult, error) {
	if node == nil || peer == nil {
		return ClearAutoRelayedPeerPairResult{}, errors.New("node and peer are required")
	}
	removeAutoRelayedPeerPairFromMaps(node, peer)

	txCtx := db.BeginTx(db.WithContext(context.TODO()))
	tx := db.FromContext(txCtx)
	if tx.Error != nil {
		return ClearAutoRelayedPeerPairResult{}, tx.Error
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	_node := &schema.Node{ID: node.ID.String()}
	if err := _node.RemoveAutoRelayedPeer(txCtx, peer.ID.String()); err != nil {
		return ClearAutoRelayedPeerPairResult{}, err
	}
	_peer := &schema.Node{ID: peer.ID.String()}
	if err := _peer.RemoveAutoRelayedPeer(txCtx, node.ID.String()); err != nil {
		return ClearAutoRelayedPeerPairResult{}, err
	}
	if err := tx.Commit().Error; err != nil {
		return ClearAutoRelayedPeerPairResult{}, err
	}
	committed = true
	return ClearAutoRelayedPeerPairResult{NodeCleared: true, PeerCleared: true}, nil
}

func ResetAutoRelay(ctx context.Context, autoRelayNode *models.Node) error {
	autoRelayNodeID := autoRelayNode.ID.String()
	_node := &schema.Node{ID: autoRelayNodeID}
	err := _node.Get(ctx)
	if err != nil {
		return err
	}

	return db.FromContext(ctx).Model(&schema.Node{}).
		Where("network_id = ?", _node.NetworkID).
		Where(expr.WhereHasValue("auto_relayed_peers", autoRelayNodeID)).
		UpdateColumn("auto_relayed_peers", expr.RemoveByValue("auto_relayed_peers", autoRelayNodeID)).
		Error
}

// GetAutoRelayPeerIps - adds the autorelayed peerIps by the peer
func GetAutoRelayPeerIps(ctx context.Context, g *PeerGraph, peer, node *models.Node) []net.IPNet {
	allowedips := []net.IPNet{}
	relaysViaPeer := false
	for _, autoRelayID := range node.AutoRelayedPeers {
		if autoRelayID == peer.ID.String() {
			relaysViaPeer = true
			break
		}
	}
	if !relaysViaPeer {
		return allowedips
	}
	eli, _ := (&schema.Egress{Network: node.Network}).ListByNetwork(ctx)
	acls := ListNetworkAccessAcls(ctx, schema.NetworkID(node.Network))
	defaultPolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	bypass := SelectedInternetEgressBypasses(node)
	viewerIsSpecificEgress := PeerAdvertisesSpecificEgress(node)
	inetExitRouterIDs := InternetEgressRoutingNodeIDsFromList(eli)
	for autoRelayedpeerID, autoRelayID := range node.AutoRelayedPeers {
		if peer.ID.String() != autoRelayID {
			continue
		}
		autoRelayedpeer, err := g.Node(autoRelayedpeerID)
		if err == nil {
			GetNodeEgressInfo(&autoRelayedpeer, eli, acls)
			unfilteredSpecific := PeerAdvertisesSpecificEgress(&autoRelayedpeer)
			AddEgressInfoToPeerByAccess(ctx, node, &autoRelayedpeer, eli, acls, defaultPolicy.Enabled)
			// Internet exit routers and bypass site-egress gateways are direct peers;
			// duplicating their AllowedIPs on the auto-relay steals routes.
			if _, ok := inetExitRouterIDs[autoRelayedpeer.ID.String()]; ok {
				continue
			}
			if bypass && (unfilteredSpecific || PeerAdvertisesSpecificEgress(&autoRelayedpeer)) {
				continue
			}
			// Reverse: specific-egress GWs keep bypass clients as direct peers.
			if viewerIsSpecificEgress && SelectedInternetEgressBypasses(&autoRelayedpeer) {
				continue
			}
			if autoRelayedpeer.Address.IP != nil {
				allowed := net.IPNet{
					IP:   autoRelayedpeer.Address.IP,
					Mask: net.CIDRMask(32, 32),
				}
				allowedips = append(allowedips, allowed)
			}
			if autoRelayedpeer.Address6.IP != nil {
				allowed := net.IPNet{
					IP:   autoRelayedpeer.Address6.IP,
					Mask: net.CIDRMask(128, 128),
				}
				allowedips = append(allowedips, allowed)
			}
			if autoRelayedpeer.EgressDetails.IsEgressGateway {
				allowedips = append(allowedips, GetEgressIPs(&autoRelayedpeer)...)
			}
			// Advertise clients relayed by this auto-relayed peer (including exit-node
			// clients on a non-gateway exit). Include their egress ranges so LAN
			// routes remain reachable through the auto-relay; default routes are
			// stripped by getNodeAllowedIPs. RelayedAllowedIPs also applies bypass
			// filtering for specific-egress viewers/clients.
			if autoRelayedpeer.IsRelay || len(autoRelayedpeer.RelayedNodes) > 0 ||
				len(autoRelayedpeer.InetNodeReq.InetNodeClientIDs) > 0 {
				allowedips = append(allowedips, RelayedAllowedIPs(ctx, g, &autoRelayedpeer, node)...)
				allowedips = append(allowedips, ExitClientOverlayIPsFromInetClients(&autoRelayedpeer, node)...)
			}
			// handle ingress gateway peers
			if autoRelayedpeer.IsIngressGateway {
				extPeers, _, _, err := GetExtPeers(ctx, g, &autoRelayedpeer, node, make(map[string]models.PeerIdentity))
				if err != nil {
					logger.Log(2, "could not retrieve ext peers for ", peer.ID.String(), err.Error())
				}
				for _, extPeer := range extPeers {
					allowedips = append(allowedips, extPeer.AllowedIPs...)
				}
			}
		}
	}
	return allowedips
}

func CreateAutoRelay(node models.Node) error {
	host := &schema.Host{
		ID: node.HostID,
	}
	err := host.Get(db.WithContext(context.TODO()))
	if err != nil {
		return err
	}
	if err := ErrUserOwnedNodeInfrastructureRole(&node); err != nil {
		return err
	}
	if err := ErrUserOwnedHostInfrastructureRole(host); err != nil {
		return err
	}
	if host.OS != models.OS_Types.Linux {
		return errors.New("only linux nodes are allowed to be set as autoRelay")
	}
	if node.IsRelayed {
		return errors.New("relayed node cannot be set as autoRelay")
	}
	if err := ErrExitClientBlocksAutoRelayRole(&node); err != nil {
		return err
	}
	node.IsAutoRelay = true
	err = UpsertNode(&node)
	if err != nil {
		slog.Error("failed to upsert node", "node", node.ID.String(), "error", err)
		return err
	}
	return nil
}
