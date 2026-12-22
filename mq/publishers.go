package mq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"golang.org/x/exp/slog"
)

var (
	peerUpdateSignals  sync.Map
	peerUpdateReplaces sync.Map
	peerUpdatePending  sync.Map
)

// pendingPeerUpdate - what a tenant's worker publishes when its debounce
// window closes: every host, or only the hosts that were queued.
type pendingPeerUpdate struct {
	mu    sync.Mutex
	full  bool
	hosts map[uuid.UUID]struct{}
}

func pendingPeerUpdateFor(tenantID string) *pendingPeerUpdate {
	p, _ := peerUpdatePending.LoadOrStore(tenantID, &pendingPeerUpdate{hosts: make(map[uuid.UUID]struct{})})
	return p.(*pendingPeerUpdate)
}

// take - returns and clears the pending update.
func (p *pendingPeerUpdate) take() (full bool, hostIDs []uuid.UUID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	full = p.full
	if !full {
		for id := range p.hosts {
			hostIDs = append(hostIDs, id)
		}
	}
	p.full = false
	p.hosts = make(map[uuid.UUID]struct{})
	return full, hostIDs
}

const (
	peerUpdateDebounce     = 500 * time.Millisecond
	peerUpdateMaxWait      = 3 * time.Second
	maxConcurrentPublishes = 5
)

var metricsHTTPClient = &http.Client{Timeout: 30 * time.Second}

func peerUpdateSignalFor(tenantID string) chan struct{} {
	ch, _ := peerUpdateSignals.LoadOrStore(tenantID, make(chan struct{}, 1))
	return ch.(chan struct{})
}

func peerUpdateReplaceFor(tenantID string) *atomic.Bool {
	b, _ := peerUpdateReplaces.LoadOrStore(tenantID, new(atomic.Bool))
	return b.(*atomic.Bool)
}

// PublishPeerUpdate --- queues a peer update for a tenant that will be coalesced with other
// rapid-fire updates via a debounce window (500ms) capped by a max-wait (3s).
func PublishPeerUpdate(ctx context.Context, replacePeers bool) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}
	tenantID := scope.ID(ctx)
	if replacePeers {
		peerUpdateReplaceFor(tenantID).Store(true)
	}
	p := pendingPeerUpdateFor(tenantID)
	p.mu.Lock()
	p.full = true
	p.mu.Unlock()
	select {
	case peerUpdateSignalFor(tenantID) <- struct{}{}:
	default:
	}
	return nil
}

// PublishPeerUpdateToHosts --- queues a peer update for only the given hosts,
// coalesced like PublishPeerUpdate. For changes that alter only these host's
// own peer configs (e.g. an auto relay pairing), not anyone's peer list.
// If a full update is queued in the same window, it covers these hosts.
func PublishPeerUpdateToHosts(ctx context.Context, hostIDs ...uuid.UUID) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}
	tenantID := scope.ID(ctx)
	p := pendingPeerUpdateFor(tenantID)
	p.mu.Lock()
	for _, id := range hostIDs {
		if id != uuid.Nil {
			p.hosts[id] = struct{}{}
		}
	}
	p.mu.Unlock()
	select {
	case peerUpdateSignalFor(tenantID) <- struct{}{}:
	default:
	}
	return nil
}

// StartPeerUpdateWorker --- runs a background goroutine for a given tenant that coalesces peer
// update signals using a resettable debounce timer capped by an absolute
// max-wait deadline. This ensures rapid-fire PublishPeerUpdate calls result
// in a single broadcast, while guaranteeing peers never wait longer than
// peerUpdateMaxWait from the first signal.
func StartPeerUpdateWorker(ctx context.Context) {
	tenantID := scope.ID(ctx)
	signal := peerUpdateSignalFor(tenantID)
	replace := peerUpdateReplaceFor(tenantID)
	pending := pendingPeerUpdateFor(tenantID)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-signal:
				maxWait := time.After(peerUpdateMaxWait)
				debounce := time.After(peerUpdateDebounce)
			wait:
				for {
					select {
					case <-ctx.Done():
						return
					case <-maxWait:
						break wait
					case <-debounce:
						break wait
					case <-signal:
						debounce = time.After(peerUpdateDebounce)
					}
				}
			drain:
				for {
					select {
					case <-signal:
					default:
						break drain
					}
				}
				// take after the drain: anything queued later comes with a
				// signal that is still in the channel, for the next round
				replacePeers := replace.Swap(false)
				full, hostIDs := pending.take()
				var err error
				switch {
				case full || replacePeers:
					logic.RefreshHostPeerInfoCache(ctx)
					err = publishPeerUpdateImmediate(ctx, replacePeers)
				case len(hostIDs) > 0:
					err = publishPeerUpdateToHosts(ctx, hostIDs, "")
				default:
					continue
				}
				if err != nil {
					slog.Error("error publishing peer update", "tenant", tenantID, "error", err)
				} else {
					publishServerSync(ctx, logic.SyncTypePeerUpdate)
				}
			}
		}
	}()
}

// warmPeerCaches pre-computes HostPeerInfo and HostPeerUpdate caches for a tenant so that
// pull requests arriving before the first debounced broadcast are served
// instantly from cache instead of triggering expensive on-demand computation.
func warmPeerCaches(ctx context.Context) {
	hosts, g := logic.RefreshHostPeerInfoCache(ctx)
	if hosts == nil || g == nil {
		return
	}
	for i := range hosts {
		peerUpdate, err := g.PeerUpdateForHost(ctx, "", &hosts[i], nil, nil, nil)
		if err != nil {
			slog.Error("warmPeerCaches: failed to compute peer update", "host", hosts[i].ID, "error", err)
			continue
		}
		logic.StoreHostPeerUpdate(ctx, hosts[i].ID.String(), peerUpdate)
	}
	slog.Info("peer update caches warmed", "tenant", scope.ID(ctx), "hosts", len(hosts))
}

// publishPeerUpdateToHosts --- loads the peer graph once and publishes a peer
// update to only the given hosts. clearThrottleHostID is set as
// ClearAutoRelayThrottleHostID on each update (peer host to drop from throttle).
func publishPeerUpdateToHosts(ctx context.Context, hostIDs []uuid.UUID, clearThrottleHostID string) error {
	g, err := logic.LoadPeerGraph(ctx)
	if err != nil {
		return err
	}
	sem := make(chan struct{}, maxConcurrentPublishes)
	var wg sync.WaitGroup
	for _, hostID := range hostIDs {
		host, err := g.Host(ctx, hostID)
		if err != nil {
			slog.Error("failed to get host for peer update", "host", hostID.String(), "error", err)
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(host *schema.Host) {
			defer func() { <-sem; wg.Done() }()
			if err := PublishSingleHostPeerUpdate(ctx, g, host, nil, nil, nil, false, false, clearThrottleHostID, nil); err != nil {
				slog.Error("failed to publish peer update to host", "host", host.ID.String(), "error", err)
			}
		}(host)
	}
	wg.Wait()
	return nil
}

// publishPeerUpdateImmediate --- determines and publishes a peer update to all the hosts in a given tenant.
func publishPeerUpdateImmediate(ctx context.Context, replacePeers bool) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}

	if logic.GetManageDNS(ctx) {
		sendDNSSync(ctx)
	}

	hosts, err := (&schema.Host{}).ListAll(ctx)
	if err != nil {
		logger.Log(1, "err getting all hosts", err.Error())
		return err
	}
	allNodes, err := logic.GetAllNodes(ctx)
	if err != nil {
		return err
	}
	g := logic.NewPeerGraph(hosts, allNodes)

	sem := make(chan struct{}, maxConcurrentPublishes)
	var wg sync.WaitGroup
	for _, host := range hosts {
		host := host
		sem <- struct{}{}
		wg.Add(1)
		go func(host schema.Host) {
			defer func() { <-sem; wg.Done() }()
			if err := PublishSingleHostPeerUpdate(ctx, g, &host, nil, nil, nil, replacePeers, false, "", nil); err != nil {
				id := host.Name
				if host.ID != uuid.Nil {
					id = host.ID.String()
				}
				slog.Error("failed to publish peer update to host", id, ": ", err)
			}
		}(host)
	}
	wg.Wait()

	return nil
}

// PublishPeerUpdateToHostForAutoRelay publishes immediately to one host.
// When clearAutoRelayThrottle is true, that host wipes its entire signal throttle cache.
func PublishPeerUpdateToHostForAutoRelay(ctx context.Context, clearAutoRelayThrottle bool, hostID uuid.UUID) error {
	if !servercfg.IsMessageQueueBackend() || hostID == uuid.Nil {
		return nil
	}
	g, err := logic.LoadPeerGraph(ctx)
	if err != nil {
		return err
	}
	host, err := g.Host(ctx, hostID)
	if err != nil {
		return err
	}
	return PublishSingleHostPeerUpdate(ctx, g, host, nil, nil, nil, false, clearAutoRelayThrottle, "", nil)
}

// PublishPeerUpdateToHostsForAutoRelay publishes immediately to the given hosts
// with ClearAutoRelayThrottleHostID set so each peer drops that host from its
// local throttle cache (used after reset-all / single-peer clear).
func PublishPeerUpdateToHostsForAutoRelay(ctx context.Context, clearAutoRelayThrottleHostID uuid.UUID, hostIDs ...uuid.UUID) error {
	if !servercfg.IsMessageQueueBackend() || len(hostIDs) == 0 {
		return nil
	}
	clearID := ""
	if clearAutoRelayThrottleHostID != uuid.Nil {
		clearID = clearAutoRelayThrottleHostID.String()
	}
	return publishPeerUpdateToHosts(ctx, hostIDs, clearID)
}

// PublishDeletedNodePeerUpdate --- determines and publishes a peer update
// to all the hosts with a deleted node to account for
func PublishDeletedNodePeerUpdate(ctx context.Context, delHost *schema.Host, delNode *models.Node) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}

	hosts, err := (&schema.Host{}).ListAll(ctx)
	if err != nil {
		logger.Log(1, "err getting all hosts", err.Error())
		return err
	}
	allNodes, err := logic.GetAllNodes(ctx)
	if err != nil {
		return err
	}
	g := logic.NewPeerGraph(hosts, allNodes)
	var delHosts []schema.Host
	if delHost != nil {
		delHosts = []schema.Host{*delHost}
	}
	for _, host := range hosts {
		host := host
		if err = PublishSingleHostPeerUpdate(ctx, g, &host, delHosts, delNode, nil, false, false, "", nil); err != nil {
			logger.Log(1, "failed to publish peer update to host", host.ID.String(), ": ", err.Error())
		}
	}
	return err
}

// PublishDeletedNodesPeerUpdate publishes a single peer update to every host
// after a batch of node deletions, instead of a full fanout per deleted node.
// Each of deletedHosts is sent as a removed peer unless it is still a peer
// through another node.
func PublishDeletedNodesPeerUpdate(ctx context.Context, deletedHosts []schema.Host) error {
	if !servercfg.IsMessageQueueBackend() || len(deletedHosts) == 0 {
		return nil
	}
	hosts, err := (&schema.Host{}).ListAll(ctx)
	if err != nil {
		logger.Log(1, "err getting all hosts", err.Error())
		return err
	}
	allNodes, err := logic.GetAllNodes(ctx)
	if err != nil {
		return err
	}
	g := logic.NewPeerGraph(hosts, allNodes)
	for _, host := range hosts {
		host := host
		if err = PublishSingleHostPeerUpdate(ctx, g, &host, deletedHosts, nil, nil, false, false, "", nil); err != nil {
			logger.Log(1, "failed to publish peer update to host", host.ID.String(), ": ", err.Error())
		}
	}
	return err
}

// PublishDeletedClientPeerUpdate --- determines and publishes a peer update
// to all the hosts with a deleted ext client to account for
func PublishDeletedClientPeerUpdate(ctx context.Context, delClient *models.ExtClient) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}

	hosts, err := (&schema.Host{}).ListAll(ctx)
	if err != nil {
		logger.Log(1, "err getting all hosts", err.Error())
		return err
	}
	nodes, err := logic.GetAllNodes(ctx)
	if err != nil {
		return err
	}
	g := logic.NewPeerGraph(hosts, nodes)
	for _, host := range hosts {
		host := host
		if host.OS != models.OS_Types.IoT {
			if err = PublishSingleHostPeerUpdate(ctx, g, &host, nil, nil, []models.ExtClient{*delClient}, false, false, "", nil); err != nil {
				logger.Log(1, "failed to publish peer update to host", host.ID.String(), ": ", err.Error())
			}
		}
	}
	return err
}

// PublishSingleHostPeerUpdate --- determines and publishes a peer update to one host
func PublishSingleHostPeerUpdate(ctx context.Context, g *logic.PeerGraph, host *schema.Host, deletedHosts []schema.Host, deletedNode *models.Node, deletedClients []models.ExtClient, replacePeers bool, clearAutoRelayThrottle bool, clearAutoRelayThrottleHostID string, wg *sync.WaitGroup) error {
	if wg != nil {
		defer wg.Done()
	}
	peerUpdate, err := g.PeerUpdateForHost(ctx, "", host, deletedHosts, deletedNode, deletedClients)
	if err != nil && !errors.Is(err, logic.ErrIncompletePeerUpdate) {
		return err
	}

	for _, nodeID := range host.Nodes {

		node, err := g.Node(nodeID)
		if err == nil && node.Connected && logic.InternetExitRoutingNodeID(&node) != "" {
			replacePeers = false
		}
	}
	peerUpdate.OldPeerUpdateFields = models.OldPeerUpdateFields{
		NodePeers:         peerUpdate.NodePeers,
		OldPeers:          peerUpdate.Peers,
		EndpointDetection: peerUpdate.ServerConfig.EndpointDetection,
	}
	peerUpdate.ReplacePeers = replacePeers
	peerUpdate.ClearAutoRelayThrottle = clearAutoRelayThrottle
	peerUpdate.ClearAutoRelayThrottleHostID = clearAutoRelayThrottleHostID
	if deletedNode == nil && len(deletedClients) == 0 && len(deletedHosts) == 0 && err == nil {
		// Do not cache one-shot throttle-clear flags.
		cached := peerUpdate
		cached.ClearAutoRelayThrottle = false
		cached.ClearAutoRelayThrottleHostID = ""
		logic.StoreHostPeerUpdate(ctx, host.ID.String(), cached)
	} else {
		logic.InvalidateHostPeerUpdate(ctx, host.ID.String())
	}
	data, err := json.Marshal(&peerUpdate)
	if err != nil {
		return err
	}
	slog.Debug("publishing peer update to host", "name", host.Name, "id", host.ID.String(), "owner", host.OwnerUsername, "peers", len(peerUpdate.Peers), "clear_auto_relay_throttle", clearAutoRelayThrottle, "clear_auto_relay_throttle_host_id", clearAutoRelayThrottleHostID)
	return publish(host, fmt.Sprintf("peers/host/%s/%s", host.ID.String(), servercfg.GetServer()), data)
}

// PublishPeerUpdatesToExitClientHosts pushes a peer update to each unique host among
// the given exit-node clients (no global mesh update). Used to fail-open full-tunnel
// routes before a routing node is removed.
func PublishPeerUpdatesToExitClientHosts(ctx context.Context, clientNodes []models.Node) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}
	g, err := logic.LoadPeerGraph(ctx)
	if err != nil {
		return err
	}
	seenHosts := map[string]struct{}{}
	for i := range clientNodes {
		hostID := clientNodes[i].HostID.String()
		if hostID == "" || hostID == uuid.Nil.String() {
			continue
		}
		if _, ok := seenHosts[hostID]; ok {
			continue
		}
		seenHosts[hostID] = struct{}{}
		host, err := g.Host(ctx, clientNodes[i].HostID)
		if err != nil {
			slog.Error("exit-client peer update: failed to get host", "host", hostID, "error", err)
			continue
		}
		if err := PublishSingleHostPeerUpdate(ctx, g, host, nil, nil, nil, false, false, "", nil); err != nil {
			slog.Error("exit-client peer update: publish failed", "host", host.Name, "error", err)
		}
	}
	return nil
}

// PublishPeerUpdatesForExitClientsFirst pushes a peer update to each unique host among
// exit-node clients synchronously, then queues a global peer update. Call this when an
// exit becomes unavailable (routing node disconnect or internet egress disabled) so
// clients drop full-tunnel routes before the rest of the mesh updates.
func PublishPeerUpdatesForExitClientsFirst(ctx context.Context, clientNodes []models.Node) error {
	if err := PublishPeerUpdatesToExitClientHosts(ctx, clientNodes); err != nil {
		_ = PublishPeerUpdate(ctx, false)
		return err
	}
	return PublishPeerUpdate(ctx, false)
}

func ReassignAutoAssignedClients(ctx context.Context, gwNodeIDs ...string) {
	if !servercfg.IsPro {
		return
	}
	// displace from every gw first, so all nodes are listed once and each peer
	// update reflects the whole batch
	var displacedNodes []models.Node
	for _, gwNodeID := range gwNodeIDs {
		displacedNodes = append(displacedNodes, logic.DisplaceAutoRelayedNodes(ctx, gwNodeID)...)
	}
	if len(displacedNodes) == 0 {
		return
	}
	g, err := logic.LoadPeerGraph(ctx)
	if err != nil {
		slog.Error("reassign auto-assigned clients: failed to load peer graph", "gws", gwNodeIDs, "error", err)
	}
	for i := range displacedNodes {
		node := displacedNodes[i]
		host := &schema.Host{ID: node.HostID}
		if err := host.Get(ctx); err != nil {
			slog.Error("reassign auto-assigned clients: failed to get host for displaced node", "node", node.ID, "error", err)
			continue
		}

		if g != nil {
			if err := PublishSingleHostPeerUpdate(ctx, g, host, nil, nil, nil, false, false, "", nil); err != nil {
				slog.Error("reassign auto-assigned clients: failed to publish peer update", "host", host.ID, "error", err)
			}
		}
		if err := HostUpdate(&models.HostUpdate{Action: models.CheckAutoAssignGw, Host: *host, Node: node}); err != nil {
			slog.Error("reassign auto-assigned clients: failed to send gateway check", "host", host.ID, "error", err)
		}
	}
}

// NodeUpdate -- publishes a node update
func NodeUpdate(node *models.Node) error {
	host := &schema.Host{ID: node.HostID}
	if err := host.Get(db.WithContext(context.TODO())); err != nil {
		return nil
	}
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}
	logger.Log(3, "publishing node update to "+node.ID.String())

	//if len(node.NetworkSettings.AccessKeys) > 0 {
	//node.NetworkSettings.AccessKeys = []models.AccessKey{} // not to be sent (don't need to spread access keys around the network; we need to know how to reach other nodes, not become them)
	//}

	data, err := json.Marshal(node)
	if err != nil {
		logger.Log(2, "error marshalling node update ", err.Error())
		return err
	}
	if err = publish(host, fmt.Sprintf("node/update/%s/%s", node.Network, node.ID), data); err != nil {
		logger.Log(2, "error publishing node update to peer ", node.ID.String(), err.Error())
		return err
	}

	return nil
}

// HostUpdate -- publishes a host update to clients
func HostUpdate(hostUpdate *models.HostUpdate) error {
	if !servercfg.IsMessageQueueBackend() {
		return nil
	}
	logger.Log(3, "publishing host update to "+hostUpdate.Host.ID.String())

	data, err := json.Marshal(hostUpdate)
	if err != nil {
		logger.Log(2, "error marshalling node update ", err.Error())
		return err
	}
	if err = publish(&hostUpdate.Host, fmt.Sprintf("host/update/%s/%s", hostUpdate.Host.ID.String(), servercfg.GetServer()), data); err != nil {
		logger.Log(2, "error publishing host update to", hostUpdate.Host.ID.String(), err.Error())
		return err
	}

	return nil
}

// ServerStartNotify - notifies all non server nodes to pull changes after a restart
func ServerStartNotify() error {
	nodes, err := logic.GetAllNodes(db.WithContext(context.Background()))
	if err != nil {
		return err
	}
	for i := range nodes {
		nodes[i].Action = schema.NODE_FORCE_UPDATE
		if err = NodeUpdate(&nodes[i]); err != nil {
			logger.Log(1, "error when notifying node", nodes[i].ID.String(), "of a server startup")
		}
	}
	return nil
}

// publishNodeDeleted tells the node itself that it has been deleted.
func publishNodeDeleted(node models.Node) {
	node.PendingDelete = true
	node.Action = schema.NODE_DELETE
	if err := NodeUpdate(&node); err != nil {
		slog.Error("error publishing node update to node", "node", node.ID, "error", err)
	}
}

// PublishMqUpdatesForDeletedNode - published all the required updates for deleted host and node
func PublishMqUpdatesForDeletedNode(ctx context.Context, delHost *schema.Host, node models.Node, sendNodeUpdate bool) {
	// notify of peer change
	node.PendingDelete = true
	node.Action = schema.NODE_DELETE
	if sendNodeUpdate {
		publishNodeDeleted(node)
	}
	if err := PublishDeletedNodePeerUpdate(ctx, delHost, &node); err != nil {
		logger.Log(1, "error publishing peer update ", err.Error())
	}
}

// PushAllMetricsToExporter fetches all node metrics from the database
// and POSTs them as a batch to the exporter's HTTP API.
// Called periodically by a ticker instead of on every individual metrics MQTT message.
func PushAllMetricsToExporter(ctx context.Context) {
	if !servercfg.IsMetricsExporter() {
		return
	}
	baseURL := servercfg.GetMetricsExporterURL()
	healthResp, err := metricsHTTPClient.Get(baseURL + "/api/health")
	if err != nil {
		slog.Warn("metrics export: exporter not reachable, skipping", "error", err)
		return
	}
	healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		slog.Warn("metrics export: exporter unhealthy, skipping", "status", healthResp.StatusCode)
		return
	}
	metricRecords, err := (&schema.MetricsRecord{}).List(ctx)
	if err != nil {
		slog.Error("metrics export: failed to fetch records", "error", err)
		return
	}
	batch := make([]models.Metrics, 0, len(metricRecords))
	for _, r := range metricRecords {
		batch = append(batch, r.Value.Data())
	}
	if len(batch) == 0 {
		return
	}
	body, err := json.Marshal(batch)
	if err != nil {
		slog.Error("metrics export: failed to marshal batch", "error", err)
		return
	}
	url := baseURL + "/api/v1/metrics"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		slog.Error("metrics export: failed to create request", "error", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	metricsUser := os.Getenv("METRICS_USERNAME")
	if metricsUser == "" {
		metricsUser = "netmaker"
	}
	req.SetBasicAuth(metricsUser, os.Getenv("METRICS_SECRET"))
	resp, err := metricsHTTPClient.Do(req)
	if err != nil {
		slog.Error("metrics export: POST failed", "url", url, "error", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Error("metrics export: unexpected status", "url", url, "status", resp.StatusCode)
	}
}

// sendPeers - retrieve networks, send peer ports to all peers
func sendPeers() {
	peer_force_send++
	if peer_force_send == 5 {
		servercfg.SetHost()
		peer_force_send = 0
		// Only run timer checkpoint on master pod in HA setup
		if servercfg.IsMasterPod() {
			err := logic.TimerCheckpoint() // run telemetry & log dumps if 24 hours has passed..
			if err != nil {
				logger.Log(3, "error occurred on timer,", err.Error())
			}
		}
	}
}

func SendDNSSyncByNetwork(ctx context.Context, network string) error {

	k, err := logic.GetDNS(ctx, network)
	k = append(k, logic.EgressDNs(ctx, network)...)
	if err == nil && len(k) > 0 {
		err = PushSyncDNS(k)
		if err != nil {
			slog.Warn("error publishing dns entry data for network ", network, err.Error())
		}
	}

	return err
}

func sendDNSSync(ctx context.Context) error {
	networks, err := (&schema.Network{}).ListAll(db.WithContext(ctx))
	if err == nil && len(networks) > 0 {
		for _, v := range networks {
			k, err := logic.GetDNS(ctx, v.Name)
			k = append(k, logic.EgressDNs(ctx, v.Name)...)
			if err == nil && len(k) > 0 {
				err = PushSyncDNS(k)
				if err != nil {
					slog.Warn("error publishing dns entry data for network ", v.Name, err.Error())
				}
			}
		}
		return nil
	}
	return err
}

func PushSyncDNS(dnsEntries []models.DNSEntry) error {
	logger.Log(2, "----> Pushing Sync DNS")
	data, err := json.Marshal(dnsEntries)
	if err != nil {
		return errors.New("failed to marshal DNS entries: " + err.Error())
	}
	if mqclient == nil || !mqclient.IsConnectionOpen() {
		return errors.New("cannot publish ... mqclient not connected")
	}
	if token := mqclient.Publish(fmt.Sprintf("host/dns/sync/%s/%s", dnsEntries[0].Network, servercfg.GetServer()), 0, true, data); !token.WaitTimeout(MQ_TIMEOUT*time.Second) || token.Error() != nil {
		var err error
		if token.Error() == nil {
			err = errors.New("connection timeout")
		} else {
			err = token.Error()
		}
		return err
	}
	// todo(nm-341): is this good for multi-tenancy?
	if !servercfg.DeployedByOperator() {
		if token := mqclient.Publish(fmt.Sprintf("host/dns/sync/%s", dnsEntries[0].Network), 0, true, data); !token.WaitTimeout(MQ_TIMEOUT*time.Second) || token.Error() != nil {
			var err error
			if token.Error() == nil {
				err = errors.New("connection timeout")
			} else {
				err = token.Error()
			}
			return err
		}
	}

	return nil
}

func PublishIntegrationUpsert(id string) error {
	if token := mqclient.Publish(fmt.Sprintf("integration/%s/%s/upsert", servercfg.GetServer(), id), 0, true, []byte{}); !token.WaitTimeout(MQ_TIMEOUT*time.Second) || token.Error() != nil {
		var err error
		if token.Error() == nil {
			err = errors.New("connection timeout")
		} else {
			err = token.Error()
		}
		return err
	}

	return nil
}

func PublishIntegrationDelete(id string) error {
	if token := mqclient.Publish(fmt.Sprintf("integration/%s/%s/delete", servercfg.GetServer(), id), 0, true, []byte{}); !token.WaitTimeout(MQ_TIMEOUT*time.Second) || token.Error() != nil {
		var err error
		if token.Error() == nil {
			err = errors.New("connection timeout")
		} else {
			err = token.Error()
		}
		return err
	}

	return nil
}

// PublishForceLogoutUserDevices tells each host registered by username to clear
// its desktop session (JWT) and disconnect. Hosts remain enrolled on the server.
func PublishForceLogoutUserDevices(ctx context.Context, username string) {
	hosts, err := (&schema.Host{}).ListAll(ctx, dbtypes.WithFilter("owner_username", username))
	if err != nil {
		slog.Error("failed to list user devices for force logout", "user", username, "error", err)
		return
	}
	for i := range hosts {
		if err := HostUpdate(&models.HostUpdate{Action: models.ForceLogout, Host: hosts[i]}); err != nil {
			slog.Error("failed to send force logout to user device",
				"host", hosts[i].ID.String(), "user", username, "error", err)
		}
	}
}

// DisconnectAndForceLogoutUserDevices marks the user's host-backed devices
// disconnected on every network, notifies peers, then force-logs out Desktop
// last so the client applies Connected=false before clearing the session.
func DisconnectAndForceLogoutUserDevices(ctx context.Context, username string) {
	disconnected := logic.DisconnectUserDeviceNodes(ctx, username, func(string) bool { return true })
	PublishDisconnectedUserDeviceNodes(ctx, disconnected)
	PublishForceLogoutUserDevices(ctx, username)
}

// PublishDisconnectedUserDeviceNodes notifies peers that user device nodes are
// offline (JIT ended) and asks each device to pull its new state. Nodes remain enrolled.
func PublishDisconnectedUserDeviceNodes(ctx context.Context, disconnected []logic.UserDeviceNode) {
	pulled := make(map[uuid.UUID]struct{})
	for i := range disconnected {
		d := disconnected[i]
		if err := NodeUpdate(&d.Node); err != nil {
			slog.Error("failed to publish node update for disconnected user device",
				"node", d.Node.ID.String(), "error", err)
		}
		go logic.SetPeerMetricsDisconnected(ctx, d.Node.ID.String())
		if _, ok := pulled[d.Host.ID]; ok {
			continue
		}
		pulled[d.Host.ID] = struct{}{}
		if err := HostUpdate(&models.HostUpdate{Action: models.RequestPull, Host: d.Host}); err != nil {
			slog.Error("failed to request pull from disconnected user device", "host", d.Host.ID.String(), "error", err)
		}
	}
	if err := PublishPeerUpdate(ctx, false); err != nil {
		slog.Error("failed to publish peer update for disconnected user devices", "error", err)
	}
}

// PublishDeletedUserDeviceNodes notifies peers about deleted user device nodes
// and asks each affected device to pull its new state.
func PublishDeletedUserDeviceNodes(ctx context.Context, deleted []logic.UserDeviceNode) {
	pulled := make(map[uuid.UUID]struct{})
	var deletedHosts []schema.Host
	for i := range deleted {
		d := deleted[i]
		publishNodeDeleted(d.Node)
		if _, ok := pulled[d.Host.ID]; ok {
			continue
		}
		pulled[d.Host.ID] = struct{}{}
		deletedHosts = append(deletedHosts, d.Host)
		if err := HostUpdate(&models.HostUpdate{Action: models.RequestPull, Host: d.Host}); err != nil {
			slog.Error("failed to request pull from user device", "host", d.Host.ID.String(), "error", err)
		}
	}
	// One peer update for all deletions instead of a full fanout per node.
	if err := PublishDeletedNodesPeerUpdate(ctx, deletedHosts); err != nil {
		slog.Error("failed to publish peer update for deleted user device nodes", "error", err)
	}
}

// PublishDeletedUserDevices notifies peers about deleted user devices and
// tells each device it has been deleted.
func PublishDeletedUserDevices(ctx context.Context, devices []logic.UserDevice) {
	var deletedHosts []schema.Host
	for i := range devices {
		d := devices[i]
		if len(d.Nodes) > 0 {
			deletedHosts = append(deletedHosts, d.Host)
		}
		if servercfg.GetBrokerType() == servercfg.EmqxBrokerType {
			if err := GetEmqxHandler().DeleteEmqxUser(d.Host.ID.String()); err != nil {
				slog.Error("failed to remove host credentials from EMQX", "id", d.Host.ID, "error", err)
			}
		}
		if err := HostUpdate(&models.HostUpdate{Action: models.DeleteHost, Host: d.Host}); err != nil {
			slog.Error("failed to send delete host update", "host", d.Host.ID.String(), "error", err)
		}
	}
	// One peer update for all deletions instead of a full fanout per node.
	if err := PublishDeletedNodesPeerUpdate(ctx, deletedHosts); err != nil {
		slog.Error("failed to publish peer update for deleted user devices", "error", err)
	}
}
