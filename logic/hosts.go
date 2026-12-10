package logic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"

	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/utils"
)

var (
	hostPortMutex = &sync.Mutex{}
)

var (
	// ErrHostExists error indicating that host exists when trying to create new host
	ErrHostExists        = errors.New("host already exists")
	ErrInvalidHostID     = errors.New("invalid host id")
	ErrHostLimitExceeded = errors.New("host limit reached for this tenant, please upgrade your license")
)

var HostLimitExceeded = func(ctx context.Context) bool {
	return false
}

var CheckPostureViolations = func(ctx context.Context, d models.PostureCheckDeviceInfo, network schema.NetworkID) (v []models.Violation, level schema.Severity) {
	return []models.Violation{}, schema.SeverityUnknown
}

// EmitNewPostureViolationEvents records audit events for newly observed posture
// failures. No-op in community; wired by pro.
var EmitNewPostureViolationEvents = func(ctx context.Context, oldVi, newVi []models.Violation, d models.PostureCheckDeviceInfo, network schema.NetworkID) {
}

var CheckPostureViolationsForHost = func(ctx context.Context, host *schema.Host, tags map[models.TagID]struct{}, network schema.NetworkID, skipAutoUpdate bool) ([]models.Violation, schema.Severity) {
	if host == nil {
		return []models.Violation{}, schema.SeverityUnknown
	}
	return CheckPostureViolations(ctx, models.PostureCheckDeviceInfo{
		ClientLocation: host.CountryCode,
		ClientVersion:  host.Version,
		OS:             host.OS,
		OSFamily:       host.OSFamily,
		OSVersion:      host.OSVersion,
		KernelVersion:  host.KernelVersion,
		AutoUpdate:     host.AutoUpdate,
		SkipAutoUpdate: skipAutoUpdate,
		Tags:           tags,
		HostID:         host.ID.String(),
	}, network)
}

var GetPostureCheckDeviceInfoByNode = func(ctx context.Context, node *models.Node) (d models.PostureCheckDeviceInfo) {
	return
}

// SyncHostMDMState refreshes MDM posture state for a host (no-op in community).
var SyncHostMDMState = func(ctx context.Context, hostID string) error {
	return nil
}

// SyncHostEDRState refreshes EDR posture state for a host (no-op in community).
var SyncHostEDRState = func(ctx context.Context, hostID string) error {
	return nil
}

// CheckUIHostReadAccess verifies a dashboard user may read the given host.
// Overridden in Pro to enforce network-scoped host access.
var CheckUIHostReadAccess = func(r *http.Request, host *schema.Host) error {
	return nil
}

const (
	maxPort = 1<<16 - 1
	minPort = 1025
)

// GetAllHostsWithStatus - returns all hosts with at least one
// node with given status.
func GetAllHostsWithStatus(ctx context.Context, status schema.NodeStatus) ([]schema.Host, error) {
	hosts, err := (&schema.Host{}).ListAll(ctx)
	if err != nil {
		return nil, err
	}

	var validHosts []schema.Host
	for _, host := range hosts {
		if len(host.Nodes) == 0 {
			continue
		}

		for _, nodeID := range host.Nodes {
			node := &schema.Node{
				ID: nodeID,
			}
			err = node.Get(ctx)
			if err != nil {
				continue
			}

			node.Status = GetNodeCheckInStatus(node)
			if node.Status == status {
				validHosts = append(validHosts, host)
				break
			}
		}
	}

	return validHosts, nil
}

// GetAllHostsAPI - get's all the hosts in an API usable format
func GetAllHostsAPI(hosts []schema.Host) []models.ApiHost {
	var apiHosts []models.ApiHost
	for i := range hosts {
		newApiHost := models.NewApiHostFromSchemaHost(&hosts[i], true)
		apiHosts = append(apiHosts, *newApiHost)
	}
	return apiHosts[:]
}

// DoesHostExistInTheNetworkAlready checks if the host is in the network already.
// Must be called before creating the node.
// TODO: create (*orchestrator.NodeOrchestrator).ValidateCreateNode and move this there.
func DoesHostExistInTheNetworkAlready(h *schema.Host, network *schema.Network) bool {
	node := &schema.Node{
		HostID:    h.ID.String(),
		NetworkID: network.ID,
	}
	err := node.GetByHostAndNetwork(db.WithContext(context.TODO()))
	return err == nil
}

// CreateHost - creates a host if not exist
func CreateHost(ctx context.Context, h *schema.Host) error {
	_host := &schema.Host{ID: h.ID}
	err := _host.Get(ctx)
	if err == nil {
		return ErrHostExists
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to check host existence: %w", err)
	}

	if h.TenantID == "" {
		h.TenantID = scope.ID(ctx)
	}
	h.Nodes = nil
	h.Name = ToDNSLabel(h.Name)

	if HostLimitExceeded(scope.WithContext(ctx, scope.TenantScope, h.TenantID)) {
		return ErrHostLimitExceeded
	}

	// encrypt that password so we never see it
	hash, err := bcrypt.GenerateFromPassword([]byte(h.HostPass), 5)
	if err != nil {
		return err
	}
	h.HostPass = string(hash)
	h.AutoUpdate = AutoUpdateEnabled(ctx)
	h.IsDefault = false
	h.Debug = false
	h.Verbosity = 0
	h.EnableFlowLogs = false

	if GetServerSettings(ctx).ManageDNS {
		h.DNS = "yes"
	} else {
		h.DNS = "no"
	}
	h.ManageSSH = GetServerSettings(ctx).ManageSSH

	checkForZombieHosts(ctx, h)
	return h.Upsert(ctx)
}

// UpdateHost - updates host data by field
func UpdateHost(ctx context.Context, newHost, currentHost *schema.Host) {
	// unchangeable fields via API here
	newHost.DaemonInstalled = currentHost.DaemonInstalled
	newHost.OS = currentHost.OS
	newHost.OSFamily = currentHost.OSFamily
	newHost.OSVersion = currentHost.OSVersion
	newHost.KernelVersion = currentHost.KernelVersion
	newHost.CreatedAt = currentHost.CreatedAt
	newHost.IPForwarding = currentHost.IPForwarding
	newHost.HostPass = currentHost.HostPass
	newHost.MacAddress = currentHost.MacAddress
	newHost.Debug = currentHost.Debug
	newHost.Nodes = currentHost.Nodes
	newHost.PublicKey = currentHost.PublicKey
	newHost.TrafficKeyPublic = currentHost.TrafficKeyPublic
	newHost.EntraDeviceID = currentHost.EntraDeviceID
	newHost.SerialNumber = currentHost.SerialNumber
	newHost.HardwareUUID = currentHost.HardwareUUID
	// changeable fields
	if len(newHost.Version) == 0 {
		newHost.Version = currentHost.Version
	}

	if len(newHost.Name) == 0 {
		newHost.Name = currentHost.Name
	} else {
		newHost.Name = ToDNSLabel(newHost.Name)
		if len(newHost.Name) == 0 {
			newHost.Name = currentHost.Name
		}
	}

	if newHost.MTU == 0 {
		newHost.MTU = currentHost.MTU
	}

	if newHost.ListenPort == 0 {
		newHost.ListenPort = currentHost.ListenPort
	}

	// WgPublicListenPort is already resolved in ConvertAPIHostToNMHost (clear on
	// listen-port change / dynamic flip, or track ListenPort when static).
	if newHost.IsStaticPort {
		newHost.WgPublicListenPort = newHost.ListenPort
	}

	if newHost.PersistentKeepalive == 0 {
		newHost.PersistentKeepalive = currentHost.PersistentKeepalive
	}

	if strings.TrimSpace(newHost.DNS) == "" {
		newHost.DNS = currentHost.DNS
	}

	if !GetFeatureFlags(ctx).EnableFlowLogs || !GetServerSettings(ctx).EnableFlowLogs {
		newHost.EnableFlowLogs = false
	}
	if newHost.IsDefault && !currentHost.IsDefault {
		newHost.IsStaticPort = true
		newHost.IsStatic = true
	}
}

// UpdateHostFromClient - used for updating host on server with update recieved from client
func UpdateHostFromClient(ctx context.Context, newHost, currHost *schema.Host) (isEndpointChanged, sendPeerUpdate bool) {
	var peerUpdateReasons []string
	if newHost.PublicKey != currHost.PublicKey {
		currHost.PublicKey = newHost.PublicKey
		sendPeerUpdate = true
		peerUpdateReasons = append(peerUpdateReasons, "public_key")
	}
	if newHost.IsStaticPort || !currHost.IsStaticPort {
		if newHost.ListenPort != 0 && currHost.ListenPort != newHost.ListenPort {
			currHost.ListenPort = newHost.ListenPort
			currHost.IsStaticPort = newHost.IsStaticPort
			sendPeerUpdate = true
			peerUpdateReasons = append(peerUpdateReasons, "listen_port")
		}
		if newHost.WgPublicListenPort != 0 && currHost.WgPublicListenPort != newHost.WgPublicListenPort {
			currHost.WgPublicListenPort = newHost.WgPublicListenPort
			currHost.IsStaticPort = newHost.IsStaticPort
			sendPeerUpdate = true
			peerUpdateReasons = append(peerUpdateReasons, "wg_public_listen_port")
		}
	}
	if !currHost.IsStatic {
		if !currHost.EndpointIP.Equal(newHost.EndpointIP) {
			currHost.EndpointIP = newHost.EndpointIP
			sendPeerUpdate = true
			isEndpointChanged = true
			peerUpdateReasons = append(peerUpdateReasons, "endpoint_ip")
		}
		if !currHost.EndpointIPv6.Equal(newHost.EndpointIPv6) {
			currHost.EndpointIPv6 = newHost.EndpointIPv6
			sendPeerUpdate = true
			isEndpointChanged = true
			peerUpdateReasons = append(peerUpdateReasons, "endpoint_ipv6")
		}
	}

	for i := range newHost.Interfaces {
		newHost.Interfaces[i].AddressString = newHost.Interfaces[i].Address.String()
	}
	utils.SortIfacesByName(newHost.Interfaces)
	if isEndpointChanged {
		for _, nodeID := range currHost.Nodes {
			node, err := GetNodeByID(nodeID)
			if err != nil {
				slog.Error("failed to get node:", "id", node.ID, "error", err)
				continue
			}
			if len(node.AutoRelayedPeers) > 0 {
				_, _ = ResetAutoRelayedPeer(ctx, &node)
			}
		}
	}

	currHost.DaemonInstalled = newHost.DaemonInstalled
	currHost.Debug = newHost.Debug
	currHost.Verbosity = newHost.Verbosity
	currHost.Version = newHost.Version
	// IsStaticPort is admin-configured via the UI/API. Do not let a client
	// check-in overwrite it — that races with dashboard toggles and makes
	// enable/disable appear not to stick.
	currHost.IsStatic = newHost.IsStatic
	currHost.Interfaces = newHost.Interfaces
	currHost.MTU = newHost.MTU
	if newHost.Location != "" {
		currHost.Location = newHost.Location
	}
	if newHost.CountryCode != "" {
		currHost.CountryCode = newHost.CountryCode
	}
	if newHost.Interface != "" {
		currHost.Interface = newHost.Interface
	}
	// MDM device-matching identifiers: only overwrite if the netclient reported
	// a non-empty value, so we don't clobber a previously reported identifier
	// when a later check-in omits the field.
	if newHost.EntraDeviceID != "" {
		currHost.EntraDeviceID = newHost.EntraDeviceID
	}
	if newHost.SerialNumber != "" {
		currHost.SerialNumber = newHost.SerialNumber
	}
	if newHost.HardwareUUID != "" {
		currHost.HardwareUUID = newHost.HardwareUUID
	}
	if isEndpointChanged || currHost.Location == "" || currHost.CountryCode == "" {
		var nodeIP net.IP
		if currHost.EndpointIP != nil {
			nodeIP = currHost.EndpointIP
		} else if currHost.EndpointIPv6 != nil {
			nodeIP = currHost.EndpointIPv6
		}

		if nodeIP != nil {
			info, err := utils.GetGeoInfo(nodeIP)
			if err == nil {
				currHost.Location = info.Location
				currHost.CountryCode = info.CountryCode
			}
		}
	}
	if len(newHost.Name) > 0 {
		if sanitized := ToDNSLabel(newHost.Name); len(sanitized) > 0 {
			currHost.Name = sanitized
		}
	}
	if len(newHost.NatType) > 0 && newHost.NatType != currHost.NatType {
		currHost.NatType = newHost.NatType
		sendPeerUpdate = true
		peerUpdateReasons = append(peerUpdateReasons, "nat_type")
	}
	// Gateway reports self-signed uplink cert fingerprint after LoadOrCreateServerTLS.
	if newHost.TcpProxyCertFingerprint != "" && newHost.TcpProxyCertFingerprint != currHost.TcpProxyCertFingerprint {
		currHost.TcpProxyCertFingerprint = newHost.TcpProxyCertFingerprint
		sendPeerUpdate = true
		peerUpdateReasons = append(peerUpdateReasons, "tcp_proxy_cert_fingerprint")
	}

	if sendPeerUpdate {
		slog.Debug("UpdateHostFromClient: sendPeerUpdate",
			"host", currHost.Name,
			"id", currHost.ID.String(),
			"reasons", peerUpdateReasons,
			"isEndpointChanged", isEndpointChanged,
		)
	}
	return
}

// UpdateHostNode -  handles updates from client nodes
func UpdateHostNode(ctx context.Context, h *schema.Host, newNode *models.Node) (publishDeletedNodeUpdate, publishPeerUpdate bool) {
	currentNode, err := GetNodeByID(newNode.ID.String())
	if err != nil {
		return
	}
	wasConnected := currentNode.Connected
	if !currentNode.Connected && newNode.Connected {
		currentNode.Status = schema.OnlineSt
	}
	if currentNode.Connected && !newNode.Connected {
		currentNode.Status = schema.Disconnected
	}
	currentNode.Connected = newNode.Connected
	currentNode.SetLastCheckIn()
	UpsertNode(&currentNode)
	if !newNode.Connected {
		publishDeletedNodeUpdate = true
		go SetPeerMetricsDisconnected(ctx, newNode.ID.String())
	}
	publishPeerUpdate = true
	_, _ = ResetAutoRelayedPeer(ctx, &currentNode)
	if !wasConnected && newNode.Connected {
		if err := EnsureAutoExitNode(ctx, h, &currentNode); err != nil {
			slog.Warn("auto exit node assignment failed", "node", currentNode.ID.String(), "network", currentNode.Network, "error", err)
		}
	}

	return
}

// DisplaceAutoRelayedNodes removes auto-assigned nodes from a disconnected gateway
// and returns the displaced nodes that need re-assignment, as stored after the
// removal (i.e. no longer relayed).
func DisplaceAutoRelayedNodes(ctx context.Context, nodeID string) []models.Node {
	gwNode := &schema.Node{
		ID: nodeID,
	}
	err := gwNode.Get(ctx)
	if err != nil || !gwNode.IsGateway || len(gwNode.RelayedClients) == 0 {
		return nil
	}
	relayedClientIDs := make([]string, 0, len(gwNode.RelayedClients))
	for relayedClientID := range gwNode.RelayedClients {
		relayedClientIDs = append(relayedClientIDs, relayedClientID)
	}
	relayedNodes, err := (&schema.Node{}).ListByIDs(ctx, relayedClientIDs)
	if err != nil {
		return nil
	}
	var displacedNodeIDs []string
	for _, relayedNode := range relayedNodes {
		if relayedNode.AutoAssignGateway &&
			relayedNode.RelayedByNodeID != nil && *relayedNode.RelayedByNodeID == gwNode.ID {
			displacedNodeIDs = append(displacedNodeIDs, relayedNode.ID)
		}
	}
	if len(displacedNodeIDs) == 0 {
		return nil
	}

	err = gwNode.UnassignGatewayForClients(ctx, displacedNodeIDs)
	if err != nil {
		slog.Error("failed to unassign auto-assigned nodes from gw", "gw", nodeID, "error", err)
		return nil
	}
	// re-read so callers see the cleared relay state, not the pre-removal snapshot
	displacedNodesByID, err := GetNodesByIDs(ctx, displacedNodeIDs)
	if err != nil {
		return nil
	}
	displacedNodes := make([]models.Node, 0, len(displacedNodesByID))
	for _, displacedNode := range displacedNodesByID {
		// skip nodes that moved to another gw before the unassign
		if displacedNode.IsRelayed {
			continue
		}
		displacedNodes = append(displacedNodes, displacedNode)
	}
	return displacedNodes
}

// RemoveHost - removes a given host from server
func RemoveHost(ctx context.Context, h *schema.Host, forceDelete bool) error {
	hostNodes, err := (&schema.Node{}).ListAll(
		ctx,
		dbtypes.WithFilter("host_id", h.ID.String()),
	)
	if err != nil {
		return err
	}
	if !forceDelete && len(hostNodes) > 0 {
		return fmt.Errorf("host still has associated nodes")
	}
	for _, hostNode := range hostNodes {
		node := ConvertSchemaNodeToModelsNode(&hostNode)
		FailOpenAndDetachExitRoutingNode(ctx, node)
		cleanupNodeReferences(ctx, node)
		err = DeleteNodeByID(ctx, node)
		if err != nil {
			slog.Error("failed to delete node", "node", node.ID, "host", h.ID, "error", err)
		}
	}
	mdmState := &schema.DeviceMDMState{HostID: h.ID.String()}
	if err := mdmState.DeleteByHostID(ctx); err != nil {
		slog.Error("failed to delete mdm state for host", "host", h.ID, "error", err)
	}
	edrState := &schema.DeviceEDRState{HostID: h.ID.String()}
	if err := edrState.DeleteByHostID(ctx); err != nil {
		slog.Error("failed to delete edr state for host", "host", h.ID, "error", err)
	}
	return h.Delete(ctx)
}

// UpdateHostNetwork - adds/deletes host from a network
func UpdateHostNetwork(h *schema.Host, network string, add bool) (*models.Node, error) {
	for _, nodeID := range h.Nodes {
		node, err := GetNodeByID(nodeID)
		if err != nil || node.PendingDelete {
			continue
		}
		if node.Network == network {
			return &node, nil
		}
	}

	return nil, errors.New("host not part of the network " + network)
}

// AssociateNodeToHost - associates a node with a host and persists both.
func AssociateNodeToHost(n *models.Node, h *schema.Host) error {
	if n == nil || h == nil {
		return errors.New("node and host are required")
	}
	if len(h.ID.String()) == 0 || h.ID == uuid.Nil {
		return ErrInvalidHostID
	}

	currentHost := &schema.Host{ID: h.ID}
	if err := currentHost.Get(db.WithContext(context.TODO())); err != nil {
		return fmt.Errorf("failed to fetch host before node association: %w", err)
	}

	n.HostID = h.ID
	if err := UpsertNode(n); err != nil {
		return err
	}

	h.Nodes = currentHost.Nodes
	if !StringSliceContains(h.Nodes, n.ID.String()) {
		h.Nodes = append(h.Nodes, n.ID.String())
	}

	return h.Upsert(db.WithContext(context.TODO()))
}

// DisassociateNodeFromHost - deletes a node and removes from host nodes
// should be the only way nodes are deleted as of 0.18
func DisassociateNodeFromHost(ctx context.Context, n *models.Node, h *schema.Host) error {
	if len(h.ID.String()) == 0 || h.ID == uuid.Nil {
		return ErrInvalidHostID
	}
	if n.HostID != h.ID {
		return fmt.Errorf("node is not associated with host")
	}
	currentHost := &schema.Host{ID: h.ID}
	if err := currentHost.Get(ctx); err != nil {
		return fmt.Errorf("failed to fetch host before node dissociation: %w", err)
	}
	h.Nodes = currentHost.Nodes
	nList := []string{}
	for i := range h.Nodes {
		if h.Nodes[i] != n.ID.String() {
			nList = append(nList, h.Nodes[i])
		}
	}
	h.Nodes = nList
	if err := DeleteNodeByID(ctx, n); err != nil {
		return err
	}
	return h.Upsert(ctx)
}

// DisassociateAllNodesFromHost - deletes all nodes of the host.
// Performs reference cleanup and directly deletes each node record,
// bypassing host-association updates since the host itself is being removed.
func DisassociateAllNodesFromHost(ctx context.Context, hostIDStr string) error {
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		return err
	}

	host := &schema.Host{ID: hostID}
	if err := host.Get(ctx); err != nil {
		return err
	}
	var failedNodes []string
	for _, nodeID := range host.Nodes {
		node, err := GetNodeByID(nodeID)
		if err != nil {
			logger.Log(0, "failed to get host node, node id:", nodeID, err.Error())
			continue
		}
		FailOpenAndDetachExitRoutingNode(ctx, &node)
		cleanupNodeReferences(ctx, &node)
		if err := DeleteNodeByID(ctx, &node); err != nil {
			slog.Error("failed to delete node record", "node", node.ID, "host", hostIDStr, "error", err)
			failedNodes = append(failedNodes, nodeID)
			continue
		}
		logger.Log(3, "deleted node", node.ID.String(), "of host", host.ID.String())
	}
	host.Nodes = failedNodes
	if err = host.Upsert(ctx); err != nil {
		slog.Error("failed to upsert host after node cleanup", "host", hostIDStr, "error", err)
	}
	if len(failedNodes) > 0 {
		slog.Warn("some nodes could not be deleted during host cleanup", "host", hostIDStr, "failed_count", len(failedNodes), "failed_nodes", failedNodes)
	}
	return nil
}

// GetDefaultHosts - retrieve all hosts marked as default from DB
func GetDefaultHosts(ctx context.Context) []schema.Host {
	defaultHostList := []schema.Host{}
	hosts, err := (&schema.Host{}).ListAll(db.WithContext(ctx))
	if err != nil {
		return defaultHostList
	}
	for i := range hosts {
		if hosts[i].IsDefault && !IsUserOwnedHost(&hosts[i]) {
			defaultHostList = append(defaultHostList, hosts[i])
		}
	}
	return defaultHostList[:]
}

// GetHostNetworks - fetches all the networks
func GetHostNetworks(ctx context.Context, hostID string) []string {
	currHost := &schema.Host{ID: uuid.MustParse(hostID)}
	if err := currHost.Get(ctx); err != nil {
		return nil
	}
	nets := []string{}
	for i := range currHost.Nodes {
		n, err := GetNodeByID(currHost.Nodes[i])
		if err != nil {
			return nil
		}
		nets = append(nets, n.Network)
	}
	return nets
}

// HostsShareNetwork - returns true if the two hosts have at least one network in common
func HostsShareNetwork(ctx context.Context, hostID1, hostID2 string) bool {
	if hostID1 == hostID2 {
		return true
	}
	networks1 := GetHostNetworks(ctx, hostID1)
	if len(networks1) == 0 {
		return false
	}
	networks2 := GetHostNetworks(ctx, hostID2)
	shared := make(map[string]struct{}, len(networks1))
	for _, n := range networks1 {
		shared[n] = struct{}{}
	}
	for _, n := range networks2 {
		if _, ok := shared[n]; ok {
			return true
		}
	}
	return false
}

// CheckHostPorts checks host endpoints to ensures that hosts on the same server
// with the same endpoint have different listen ports
// in the case of 64535 hosts or more with same endpoint, ports will not be changed
func CheckHostPorts(ctx context.Context, h *schema.Host) (changed bool) {
	if h.IsStaticPort {
		return false
	}
	if h.EndpointIP == nil {
		return
	}

	// Get the current host from database to check if it already has a valid port assigned
	// This check happens before the mutex to avoid unnecessary locking
	currentHost := &schema.Host{ID: h.ID}
	err := currentHost.Get(ctx)
	if err == nil && currentHost.ListenPort > 0 {
		// If the host already has a port in the database, use that instead of the incoming port
		// This prevents the host from being reassigned when the client sends the old port
		if currentHost.ListenPort != h.ListenPort {
			h.ListenPort = currentHost.ListenPort
		}
	}

	// Only acquire mutex when we need to check for port conflicts
	// This reduces contention for the common case where ports are already valid
	hostPortMutex.Lock()
	defer hostPortMutex.Unlock()

	originalPort := h.ListenPort
	defer func() {
		if originalPort != h.ListenPort {
			changed = true
		}
	}()

	hosts, err := (&schema.Host{}).ListAll(db.WithContext(ctx))
	if err != nil {
		return
	}

	// Build map of ports in use by other hosts with the same endpoint
	portsInUse := make(map[int]bool)
	for _, host := range hosts {
		if host.ID.String() == h.ID.String() {
			// skip self
			continue
		}
		if host.EndpointIP == nil {
			continue
		}
		if !host.EndpointIP.Equal(h.EndpointIP) {
			continue
		}
		if host.ListenPort > 0 {
			portsInUse[host.ListenPort] = true
		}
	}

	// If current port is not in use, no change needed
	if !portsInUse[h.ListenPort] {
		return
	}

	// Find an available port
	maxIterations := maxPort - minPort + 1
	checkedPorts := make(map[int]bool)
	initialPort := h.ListenPort

	for i := 0; i < maxIterations; i++ {
		// Special case: skip port 443 by jumping to 51821
		if h.ListenPort == 443 {
			h.ListenPort = 51821
		} else {
			h.ListenPort++
		}

		// Wrap around if we exceed maxPort
		if h.ListenPort > maxPort {
			h.ListenPort = minPort
		}

		// Avoid infinite loop - if we've checked this port before, we've cycled through all
		if checkedPorts[h.ListenPort] {
			// All ports are in use, keep original port
			h.ListenPort = originalPort
			break
		}
		checkedPorts[h.ListenPort] = true

		// Re-read hosts to get the latest state (in case another host just changed its port)
		// This is important to avoid conflicts when multiple hosts are being processed
		latestHosts, err := (&schema.Host{}).ListAll(db.WithContext(ctx))
		if err == nil {
			// Update portsInUse with latest state
			for _, host := range latestHosts {
				if host.ID.String() == h.ID.String() {
					continue
				}
				if host.EndpointIP == nil {
					continue
				}
				if !host.EndpointIP.Equal(h.EndpointIP) {
					continue
				}
				if host.ListenPort > 0 {
					portsInUse[host.ListenPort] = true
				}
			}
		}

		// If this port is not in use, we found an available port
		if !portsInUse[h.ListenPort] {
			break
		}

		// If we've wrapped back to the initial port, all ports are in use
		if h.ListenPort == initialPort && i > 0 {
			h.ListenPort = originalPort
			break
		}
	}

	return
}

// HostExists - checks if given host already exists
func HostExists(h *schema.Host) bool {
	_host := &schema.Host{ID: h.ID}
	err := _host.Get(db.WithContext(context.TODO()))
	return err == nil
}

// SortApiHosts - Sorts slice of ApiHosts by their ID alphabetically with numbers first
func SortApiHosts(unsortedHosts []models.ApiHost) {
	sort.Slice(unsortedHosts, func(i, j int) bool {
		return unsortedHosts[i].ID < unsortedHosts[j].ID
	})
}
