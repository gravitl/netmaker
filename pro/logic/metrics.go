package logic

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/netclient/ncutils"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"golang.org/x/exp/slog"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// metricsCacheMap maps tenant ID -> *sync.Map of node ID -> models.Metrics
var metricsCacheMap sync.Map

// getTenantMetricsCache returns the metrics cache map for the given tenant, creating it if necessary
func getTenantMetricsCache(tenantID string) *sync.Map {
	v, _ := metricsCacheMap.LoadOrStore(tenantID, &sync.Map{})
	return v.(*sync.Map)
}

func getMetricsFromCache(ctx context.Context, key string) (metrics models.Metrics, ok bool) {
	v, ok := getTenantMetricsCache(scope.ID(ctx)).Load(key)
	if !ok {
		return metrics, false
	}
	return v.(models.Metrics), true
}

func storeMetricsInCache(ctx context.Context, key string, metrics models.Metrics) {
	getTenantMetricsCache(scope.ID(ctx)).Store(key, metrics)
}

// metricsReadCopy returns a shallow copy of m with Connectivity deep-cloned so callers never
// share the cached map with MQTT / UpdateMetrics / metrics monitor goroutines that mutate it.
func metricsReadCopy(m *models.Metrics) *models.Metrics {
	if m == nil {
		return nil
	}
	out := *m
	if out.Connectivity != nil {
		out.Connectivity = maps.Clone(out.Connectivity)
	}
	return &out
}

func deleteMetricsFromCache(ctx context.Context, key string) {
	getTenantMetricsCache(scope.ID(ctx)).Delete(key)
}

func LoadNodeMetricsToCache(ctx context.Context) error {
	slog.Info("loading metrics to cache")
	records, err := (&schema.MetricsRecord{}).List(ctx)
	if err != nil {
		return err
	}
	if removeDeletedPeers(ctx, records) {
		// reloaded, rather than edited in memory, so that only what is stored
		// gets cached.
		records, err = (&schema.MetricsRecord{}).List(ctx)
		if err != nil {
			return err
		}
	}
	for _, r := range records {
		if servercfg.CacheEnabled() {
			storeMetricsInCache(ctx, r.Key, r.Value.Data())
		}
	}
	slog.Info("metrics loading done")
	return nil
}

// livePeerIDs returns the IDs that can be keys of a metrics record's
// connectivity: those of the nodes and of the ext clients.
func livePeerIDs(ctx context.Context) (map[string]struct{}, error) {
	nodes, err := logic.GetAllNodes(ctx)
	if err != nil {
		return nil, err
	}
	clients, err := logic.GetAllExtClients(ctx)
	if err != nil {
		return nil, err
	}
	live := make(map[string]struct{}, len(nodes)+len(clients))
	for i := range nodes {
		live[nodes[i].ID.String()] = struct{}{}
	}
	for i := range clients {
		live[clients[i].ClientID] = struct{}{}
	}
	return live, nil
}

// removeDeletedPeers removes the peers that no longer exist from the
// connectivity of the metrics records, e.g. nodes deleted before their removal
// from the metrics of their peers was reliable. Each peer is removed with
// RemovePeer, so that metrics saved meanwhile aren't overwritten. Reports
// whether any was removed.
func removeDeletedPeers(ctx context.Context, records []schema.MetricsRecord) bool {
	live, err := livePeerIDs(ctx)
	if err != nil {
		slog.Error("failed to list peers, skipping removal of deleted peers from metrics", "error", err)
		return false
	}
	deleted := make(map[string]struct{})
	for _, r := range records {
		for id := range r.Value.Data().Connectivity {
			if _, ok := live[id]; !ok {
				deleted[id] = struct{}{}
			}
		}
	}
	for id := range deleted {
		if err := (&schema.MetricsRecord{}).RemovePeer(ctx, id); err != nil {
			slog.Error("failed to remove deleted peer from metrics", "peer", id, "error", err)
		}
	}
	return len(deleted) > 0
}

// GetMetrics - gets the metrics
func GetMetrics(ctx context.Context, nodeid string) (*models.Metrics, error) {
	var metrics models.Metrics
	if servercfg.CacheEnabled() {
		if m, ok := getMetricsFromCache(ctx, nodeid); ok {
			return metricsReadCopy(&m), nil
		}
	}
	r := &schema.MetricsRecord{Key: nodeid}
	if err := r.Get(ctx); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &metrics, nil
		}
		return &metrics, err
	}
	metrics = r.Value.Data()
	if servercfg.CacheEnabled() {
		storeMetricsInCache(ctx, nodeid, metrics)
		return metricsReadCopy(&metrics), nil
	}
	return &metrics, nil
}

// UpdateMetrics - updates the metrics of a given client
func UpdateMetrics(ctx context.Context, nodeid string, metrics *models.Metrics) error {
	metrics.UpdatedAt = time.Now()
	r := &schema.MetricsRecord{Key: nodeid, Value: datatypes.NewJSONType(*metrics)}
	if err := r.Upsert(ctx); err != nil {
		return err
	}
	if servercfg.CacheEnabled() {
		storeMetricsInCache(ctx, nodeid, *metrics)
	}
	return nil
}

// DeleteMetrics - deletes metrics of a given node
func DeleteMetrics(ctx context.Context, nodeid string) error {
	if err := (&schema.MetricsRecord{Key: nodeid}).Delete(ctx); err != nil {
		return err
	}
	if servercfg.CacheEnabled() {
		deleteMetricsFromCache(ctx, nodeid)
	}
	return nil
}

// DeleteNodeMetricsFromPeers - removes a deleted node's entry from all peers' connectivity maps
func DeleteNodeMetricsFromPeers(ctx context.Context, nodeID string) {
	// a single update, so that removals of nodes deleted together can't undo
	// each other, as a read, edit and write of each peer's metrics would.
	if err := (&schema.MetricsRecord{}).RemovePeer(ctx, nodeID); err != nil {
		slog.Error("failed to remove deleted node from peer metrics", "deleted_node", nodeID, "error", err)
		return
	}
	if servercfg.CacheEnabled() {
		// the cached metrics that list the node are reloaded on their next read.
		getTenantMetricsCache(scope.ID(ctx)).Range(func(key, value any) bool {
			if _, ok := value.(models.Metrics).Connectivity[nodeID]; ok {
				deleteMetricsFromCache(ctx, key.(string))
			}
			return true
		})
	}
}

// SetPeerMetricsDisconnected - marks a node as disconnected in all peers' connectivity maps
func SetPeerMetricsDisconnected(ctx context.Context, nodeID string) {
	peers, err := logic.GetAllNodes(ctx)
	if err != nil {
		slog.Error("failed to fetch nodes for peer metrics disconnect update", "error", err)
		return
	}
	for _, peer := range peers {
		peerID := peer.ID.String()
		if peerID == nodeID {
			nodeMetrics, err := GetMetrics(ctx, nodeID)
			if err != nil || nodeMetrics.Connectivity == nil {
				continue
			}
			for peerID, metric := range nodeMetrics.Connectivity {
				metric.Connected = false
				metric.Latency = 999
				nodeMetrics.Connectivity[peerID] = metric

			}
			if err := UpdateMetrics(ctx, nodeID, nodeMetrics); err != nil {
				slog.Error("failed to set peer metric disconnected",
					"peer", peerID, "disconnected_node", nodeID, "error", err)
			}

			continue
		}
		peerMetrics, err := GetMetrics(ctx, peerID)
		if err != nil || peerMetrics.Connectivity == nil {
			continue
		}
		if metric, exists := peerMetrics.Connectivity[nodeID]; exists && metric.Connected {
			metric.Connected = false
			metric.Latency = 999
			peerMetrics.Connectivity[nodeID] = metric
			if err := UpdateMetrics(ctx, peerID, peerMetrics); err != nil {
				slog.Error("failed to set peer metric disconnected",
					"peer", peerID, "disconnected_node", nodeID, "error", err)
			}
		}
	}
}

// MQUpdateMetricsFallBack - called when mq fallback thread is triggered on client
func MQUpdateMetricsFallBack(ctx context.Context, nodeid string, newMetrics models.Metrics) {

	currentNode, err := logic.GetNodeByID(nodeid)
	if err != nil {
		slog.Error("error getting node", "id", nodeid, "error", err)
		return
	}
	if !currentNode.Connected {
		return
	}
	updateNodeMetrics(ctx, &currentNode, &newMetrics)
	if err = logic.UpdateMetrics(ctx, nodeid, &newMetrics); err != nil {
		slog.Error("failed to update node metrics", "id", nodeid, "error", err)
		return
	}
	slog.Debug("updated node metrics", "id", nodeid)
}

func MQUpdateMetrics(client mqtt.Client, msg mqtt.Message) {
	id, err := mq.GetID(msg.Topic())
	if err != nil {
		slog.Error("error getting ID sent on ", "topic", msg.Topic(), "error", err)
		return
	}
	currentNode, err := logic.GetNodeByID(id)
	if err != nil {
		slog.Error("error getting node", "id", id, "error", err)
		return
	}
	decrypted, decryptErr := mq.DecryptMsg(&currentNode, msg.Payload())
	if decryptErr != nil {
		slog.Error("failed to decrypt message for node", "id", id, "error", decryptErr)
		return
	}

	var newMetrics models.Metrics
	if err := json.Unmarshal(decrypted, &newMetrics); err != nil {
		slog.Error("error unmarshaling payload", "error", err)
		return
	}
	ctx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, currentNode.TenantID)
	updateNodeMetrics(ctx, &currentNode, &newMetrics)
	if err = logic.UpdateMetrics(ctx, id, &newMetrics); err != nil {
		slog.Error("failed to update node metrics", "id", id, "error", err)
		return
	}
	slog.Debug("updated node metrics", "id", id)
}

func updateNodeMetrics(ctx context.Context, currentNode *models.Node, newMetrics *models.Metrics) {
	oldMetrics, err := logic.GetMetrics(ctx, currentNode.ID.String())
	if err != nil {
		slog.Error("error finding old metrics for node", "id", currentNode.ID, "error", err)
		return
	}

	var attachedClients []models.ExtClient
	if currentNode.IsIngressGateway {
		clients, err := logic.GetGatewayExtClients(ctx, currentNode.ID.String())
		if err == nil {
			attachedClients = clients
		}
	}
	if newMetrics.Connectivity == nil {
		newMetrics.Connectivity = make(map[string]models.Metric)
	}
	for i := range attachedClients {
		slog.Debug("[metrics] processing attached client", "client", attachedClients[i].ClientID, "public key", attachedClients[i].PublicKey)
		clientMetric := newMetrics.Connectivity[attachedClients[i].PublicKey]
		clientMetric.NodeName = attachedClients[i].ClientID
		newMetrics.Connectivity[attachedClients[i].ClientID] = clientMetric
		delete(newMetrics.Connectivity, attachedClients[i].PublicKey)
		slog.Debug("[metrics] attached client metric", "metric", clientMetric)
	}

	// run through metrics for each peer
	for k := range newMetrics.Connectivity {
		currMetric := newMetrics.Connectivity[k]
		oldMetric := oldMetrics.Connectivity[k]
		currMetric.TotalTime += oldMetric.TotalTime
		currMetric.Uptime += oldMetric.Uptime // get the total uptime for this connection

		totalRecv := currMetric.TotalReceived
		totalSent := currMetric.TotalSent
		if currMetric.TotalReceived < oldMetric.TotalReceived && currMetric.TotalReceived < oldMetric.LastTotalReceived {
			currMetric.TotalReceived += oldMetric.TotalReceived
		} else {
			currMetric.TotalReceived = currMetric.TotalReceived - oldMetric.LastTotalReceived + oldMetric.TotalReceived
		}
		if currMetric.TotalSent < oldMetric.TotalSent && currMetric.TotalSent < oldMetric.LastTotalSent {
			currMetric.TotalSent += oldMetric.TotalSent
		} else {
			currMetric.TotalSent = currMetric.TotalSent - oldMetric.LastTotalSent + oldMetric.TotalSent
		}

		if currMetric.Uptime == 0 || currMetric.TotalTime == 0 {
			currMetric.PercentUp = 0
		} else {
			currMetric.PercentUp = 100.0 * (float64(currMetric.Uptime) / float64(currMetric.TotalTime))
		}
		totalUpMinutes := currMetric.Uptime * ncutils.CheckInInterval
		currMetric.ActualUptime = time.Duration(totalUpMinutes) * time.Minute
		delete(oldMetrics.Connectivity, k) // remove from old data
		currMetric.LastTotalReceived = totalRecv
		currMetric.LastTotalSent = totalSent
		newMetrics.Connectivity[k] = currMetric

	}

	slog.Debug("[metrics] node metrics data", "node ID", currentNode.ID, "metrics", newMetrics)
}

// PublishCollectMetrics asks the host (over MQTT) to collect and publish metrics now.
// Triggered on events like node join and reconnect. Best-effort; logs and returns on failure.
func PublishCollectMetrics(hostID, nodeID, reason string) {
	hostUUID, err := uuid.Parse(hostID)
	if err != nil {
		slog.Warn("collect_metrics: invalid host id", "hostid", hostID, "reason", reason, "err", err)
		return
	}
	host := &schema.Host{ID: hostUUID}
	if err := host.Get(db.WithContext(context.TODO())); err != nil {
		slog.Warn("collect_metrics: host not found", "hostid", hostID, "reason", reason, "err", err)
		return
	}
	if err := mq.HostUpdate(&models.HostUpdate{
		Action: models.CollectMetrics,
		Host:   *host,
	}); err != nil {
		slog.Warn("collect_metrics: failed to publish", "hostid", hostID, "nodeid", nodeID, "reason", reason, "err", err)
		return
	}
	slog.Debug("collect_metrics: requested", "hostid", hostID, "nodeid", nodeID, "reason", reason)
}
