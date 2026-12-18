package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"
)

// autoRelayHandlers - handlers for AutoRelay
func autoRelayHandlers(r *mux.Router) {
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relay", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(getAutoRelayGws)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relay", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(setAutoRelay)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relay", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(unsetAutoRelay)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/v1/node/{network}/auto_relay/reset", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(resetAutoRelayGw)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relay_me", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(autoRelayME)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relay_me", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(autoRelayMEUpdate)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relay_check", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(checkautoRelayCtx)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relayed_peers", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listAutoRelayedPeers)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relayed_peers/reset", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(resetNodeAutoRelayedPeers)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/v1/node/{nodeid}/auto_relayed_peers/{peerid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(clearNodeAutoRelayedPeer)))).
		Methods(http.MethodDelete)
}

// @Summary     Get auto relay nodes
// @Router      /api/v1/node/{nodeid}/auto_relay [get]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Success     200 {array} models.Node
// @Failure     400 {object} models.ErrorResponse
// @Failure     404 {object} models.ErrorResponse
func getAutoRelayGws(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	// confirm host exists
	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	autoRelayNodes := logic.DoesAutoRelayExist(r.Context(), node.Network)
	if len(autoRelayNodes) == 0 {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("autorelay node not found"), "notfound"),
		)
		return
	}
	defaultPolicy, err := logic.GetDefaultPolicy(r.Context(), schema.NetworkID(node.Network), schema.DevicePolicy)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	returnautoRelayNodes := []models.Node{}
	if !defaultPolicy.Enabled {
		for _, autoRelayNode := range autoRelayNodes {
			if logic.IsPeerAllowed(r.Context(), node, autoRelayNode, false) {
				returnautoRelayNodes = append(returnautoRelayNodes, autoRelayNode)
			}
		}
	} else {
		returnautoRelayNodes = autoRelayNodes
	}
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponseWithJson(w, r, returnautoRelayNodes, "get autorelay node successfully")
}

// @Summary     List a node's auto-relayed peers
// @Router      /api/v1/node/{nodeid}/auto_relayed_peers [get]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Param       q query string false "Search across fields"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page"
// @Success     200 {object} models.PaginatedResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func listAutoRelayedPeers(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	q := r.URL.Query().Get("q")

	var page, pageSize int
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if page == 0 {
		page = 1
	}
	pageSize, _ = strconv.Atoi(r.URL.Query().Get("per_page"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 10
	}

	peerIDs := make([]interface{}, 0, len(node.AutoRelayedPeers))
	for peerID := range node.AutoRelayedPeers {
		peerIDs = append(peerIDs, peerID)
	}

	response := models.PaginatedResponse{
		Data:       []models.NodeWithHost{},
		Page:       page,
		PerPage:    pageSize,
		Total:      0,
		TotalPages: 1,
	}
	if len(peerIDs) == 0 {
		w.Header().Set("Content-Type", "application/json")
		logic.ReturnSuccessResponseWithJson(w, r, response, "fetched auto relayed peers successfully")
		return
	}

	nodeTable := (&schema.Node{}).TableName()
	var filters, options []dbtypes.Option
	filters = append(filters, dbtypes.WithFilter(fmt.Sprintf("%s.id", nodeTable), peerIDs...))
	filters = append(filters, func(db *gorm.DB) *gorm.DB {
		return db.Joins("JOIN hosts_v1 ON hosts_v1.id = nodes_v1.host_id")
	})
	filters = append(filters, dbtypes.WithSearchQuery(
		q,
		fmt.Sprintf("%s.id", nodeTable),
		"hosts_v1.name",
		fmt.Sprintf("%s.address", nodeTable),
		fmt.Sprintf("%s.address6", nodeTable),
	))
	options = append(options, filters...)
	options = append(options, dbtypes.WithPreloads("Host"))
	options = append(options, dbtypes.InAscOrder(fmt.Sprintf("%s.created_at", nodeTable)))
	options = append(options, dbtypes.WithPagination(page, pageSize))

	_nodes, err := (&schema.Node{}).ListAll(r.Context(), options...)
	if err != nil {
		err = fmt.Errorf("failed to fetch auto relayed peers for node %s: %v", nodeid, err)
		logger.Log(0, r.Header.Get("user"), err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	var tagMembers map[string][]string
	var tagNames map[string]string
	if len(_nodes) > 0 {
		// auto relayed peers are in the network of the node.
		pageIDs := make([]string, 0, len(_nodes))
		for _, _node := range _nodes {
			pageIDs = append(pageIDs, _node.ID)
		}
		tagMembers, err = logic.ListTagMembers(r.Context(), schema.TagMemberSubjectTypeNode, _nodes[0].NetworkID, pageIDs...)
		if err == nil {
			tagNames, err = logic.ListTagNames(r.Context(), _nodes[0].NetworkID)
		}
		if err != nil {
			err = fmt.Errorf("failed to fetch tags of auto relayed peers for node %s: %v", nodeid, err)
			logger.Log(0, r.Header.Get("user"), err.Error())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
			return
		}
	}
	peers := make([]models.NodeWithHost, 0, len(_nodes))
	for _, _node := range _nodes {
		var peer models.NodeWithHost
		peer.Fill(&_node)
		peer.SetTags(logic.TagKeys(node.Network, tagMembers[_node.ID], tagNames))
		peers = append(peers, peer)
	}

	total, err := (&schema.Node{}).Count(r.Context(), filters...)
	if err != nil {
		err = fmt.Errorf("failed to count auto relayed peers for node %s: %v", nodeid, err)
		logger.Log(0, r.Header.Get("user"), err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	totalPages := (total + pageSize - 1) / pageSize
	if totalPages == 0 {
		totalPages = 1
	}

	response.Data = peers
	response.Total = total
	response.TotalPages = totalPages

	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponseWithJson(w, r, response, "fetched auto relayed peers successfully")
}

// @Summary     Reset all auto-relayed peer connections for a node
// @Router      /api/v1/node/{nodeid}/auto_relayed_peers/reset [post]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func resetNodeAutoRelayedPeers(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	peerIDs := make([]string, 0, len(node.AutoRelayedPeers))
	for peerID := range node.AutoRelayedPeers {
		peerIDs = append(peerIDs, peerID)
	}
	peerHostIDs := make([]uuid.UUID, 0, len(node.AutoRelayedPeers))
	seenPeerHosts := make(map[uuid.UUID]struct{}, len(node.AutoRelayedPeers))
	peersByID, peerErr := logic.GetNodesByIDs(r.Context(), peerIDs)
	if peerErr == nil {
		for _, peer := range peersByID {
			if peer.HostID == uuid.Nil || peer.HostID == node.HostID {
				continue
			}
			if _, ok := seenPeerHosts[peer.HostID]; ok {
				continue
			}
			seenPeerHosts[peer.HostID] = struct{}{}
			peerHostIDs = append(peerHostIDs, peer.HostID)
		}
	}
	affectedHostIDs, err := logic.ResetAutoRelayedPeer(r.Context(), &node)
	if err != nil {
		slog.Error("failed to reset auto relayed peers", "node", nodeid, "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	for _, hid := range affectedHostIDs {
		if hid == uuid.Nil || hid == node.HostID {
			continue
		}
		if _, ok := seenPeerHosts[hid]; ok {
			continue
		}
		seenPeerHosts[hid] = struct{}{}
		peerHostIDs = append(peerHostIDs, hid)
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func() {
		_ = mq.PublishPeerUpdateToHostForAutoRelay(ctx, true, node.HostID)
		if len(peerHostIDs) > 0 {
			_ = mq.PublishPeerUpdateToHostsForAutoRelay(ctx, node.HostID, peerHostIDs...)
		}
	}()
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponse(w, r, "auto relayed peers reset successfully")
}

// @Summary     Clear one auto-relayed peer connection for a node
// @Router      /api/v1/node/{nodeid}/auto_relayed_peers/{peerid} [delete]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Param       peerid path string true "Peer Node ID"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func clearNodeAutoRelayedPeer(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	peerid := params["peerid"]
	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	peerNode, err := logic.GetNodeByID(peerid)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("peer not found"), "badrequest"))
		return
	}
	clearResult, err := logic.ClearAutoRelayedPeerPair(&node, &peerNode)
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	// Issue throttle-clear peer updates for whichever side persisted, even on
	// partial failure, so hosts never keep stale state for a cleared pairing.
	if clearResult.NodeCleared {
		_ = mq.PublishPeerUpdateToHostsForAutoRelay(ctx, peerNode.HostID, node.HostID)
	}
	if clearResult.PeerCleared {
		_ = mq.PublishPeerUpdateToHostsForAutoRelay(ctx, node.HostID, peerNode.HostID)
	}
	if err != nil {
		slog.Error("failed to clear auto relayed peer pair", "node", nodeid, "peer", peerid, "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponse(w, r, "auto relayed peer cleared successfully")
}

// @Summary     Create AutoRelay node
// @Router      /api/v1/node/{nodeid}/auto_relay [post]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Success     200 {object} models.Node
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func setAutoRelay(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	// confirm host exists
	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		slog.Error("failed to get node:", "error", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err = logic.ErrExitClientBlocksAutoRelayRole(&node); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	err = logic.CreateAutoRelay(node)
	if err != nil {
		errType := logic.Internal
		switch err.Error() {
		case logic.ErrUserDeviceInfrastructureRole.Error(),
			"node is using an exit node; auto-relay is not allowed",
			"relayed node cannot be set as autoRelay",
			"only linux nodes are allowed to be set as autoRelay":
			errType = logic.BadReq
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, false)
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponseWithJson(w, r, node, "created autorelay successfully")
}

// @Summary     Reset AutoRelay for a network
// @Router      /api/v1/node/{network}/auto_relay/reset [post]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Success     200 {object} models.SuccessResponse
// @Failure     500 {object} models.ErrorResponse
func resetAutoRelayGw(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	net := params["network"]
	nodes, err := logic.GetNetworkNodes(r.Context(), net)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	for _, node := range nodes {
		if len(node.AutoRelayedPeers) > 0 {
			if node.Mutex != nil {
				node.Mutex.Lock()
			}
			node.AutoRelayedPeers = make(map[string]string)
			if node.Mutex != nil {
				node.Mutex.Unlock()
			}
			logic.UpsertNode(&node)
		}
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, false)
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponse(w, r, "autorelay has been reset successfully")
}

// @Summary     Delete autorelay node
// @Router      /api/v1/node/{nodeid}/auto_relay [delete]
// @Tags        Auto Relay
// @Security    oauth
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Success     200 {object} models.Node
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func unsetAutoRelay(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	// confirm host exists
	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		slog.Error("failed to get node:", "error", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	node.IsAutoRelay = false
	// Reset AutoRelayed Peers
	err = logic.UpsertNode(&node)
	if err != nil {
		slog.Error("failed to upsert node", "node", node.ID.String(), "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		logic.ResetAutoRelay(ctx, &node)
		mq.PublishPeerUpdate(ctx, false)
	}(ctx)
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponseWithJson(w, r, node, "deleted autorelay successfully")
}

// @Summary     AutoRelay me
// @Router      /api/v1/node/{nodeid}/auto_relay_me [post]
// @Tags        Auto Relay
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Param       body body models.AutoRelayMeReq true "AutoRelay request"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func autoRelayME(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	_node := &schema.Node{ID: nodeid}
	err := _node.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get node:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	node := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _node, logic.SkipViolations())
	var autoRelayReq models.AutoRelayMeReq
	err = json.NewDecoder(r.Body).Decode(&autoRelayReq)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	_autoRelayNode := &schema.Node{ID: autoRelayReq.AutoRelayGwID}
	err = _autoRelayNode.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				fmt.Errorf("req-from: %s, autorelay node doesn't exist in the network", _node.Host.Name),
				"badrequest",
			),
		)
		return
	}
	autoRelayNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _autoRelayNode, logic.SkipViolations())
	if !autoRelayNode.Connected {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				fmt.Errorf("req-from: %s, autorelay node is disconnected", _node.Host.Name),
				"badrequest",
			),
		)
		return
	}

	var sendPeerUpdate bool
	_peerNode := &schema.Node{ID: autoRelayReq.NodeID}
	err = _peerNode.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		slog.Error("peer not found: ", "nodeid", autoRelayReq.NodeID, "error", err)
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer not found"), "badrequest"),
		)
		return
	}
	peerNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _peerNode, logic.SkipViolations())
	eli, _ := (&schema.Egress{Network: node.Network}).ListByNetwork(r.Context())
	acls := logic.ListNetworkAccessAcls(r.Context(), schema.NetworkID(node.Network))
	logic.GetNodeEgressInfo(&node, eli, acls)
	logic.GetNodeEgressInfo(&peerNode, eli, acls)
	logic.GetNodeEgressInfo(&autoRelayNode, eli, acls)
	if err = logic.ErrExitNodeBlocksAutoRelay(&node); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err = logic.ErrExitNodeBlocksAutoRelay(&peerNode); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err = logic.ErrExitClientBlocksAutoRelayRole(&autoRelayNode); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if peerNode.IsAutoRelay {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer is acting as autorelay"), "badrequest"),
		)
		return
	}
	if node.IsAutoRelay {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("node is acting as autorelay"), "badrequest"),
		)
		return
	}
	if peerNode.IsAutoRelay {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer is acting as autorelay"), "badrequest"),
		)
		return
	}
	if node.IsRelayed && node.RelayedBy == peerNode.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("node is relayed by peer node"), "badrequest"),
		)
		return
	}
	if node.IsRelay && peerNode.RelayedBy == node.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("node acting as relay for the peer node"), "badrequest"),
		)
		return
	}
	if node.IsRelayed || peerNode.IsRelayed {
		err := fmt.Errorf("node or peer is already assigned a relay")
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	if logic.IsInternetGw(autoRelayNode) {
		if exitID := logic.InternetExitRoutingNodeID(&node); exitID != "" && exitID != autoRelayNode.ID.String() {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("node using a internet gw by the peer node"), "badrequest"))
			return
		}
		if exitID := logic.InternetExitRoutingNodeID(&peerNode); exitID != "" && exitID != autoRelayNode.ID.String() {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("node using a internet gw by the peer node"), "badrequest"))
			return
		}
	}
	if (logic.IsInternetGw(node) || logic.NodeIsInternetEgressRouter(r.Context(), node.ID.String(), node.Network)) &&
		logic.InternetExitRoutingNodeID(&peerNode) == node.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				errors.New("node acting as internet gw for the peer node"),
				"badrequest",
			),
		)
		return
	}
	if logic.InternetExitRoutingNodeID(&node) == peerNode.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				errors.New("node using a internet gw by the peer node"),
				"badrequest",
			),
		)
		return
	}
	err = logic.SetAutoRelayCtx(r.Context(), autoRelayNode, node, peerNode)
	if err != nil {
		slog.Debug("failed to create autorelay", "id", node.ID.String(),
			"network", node.Network, "error", err)
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(fmt.Errorf("failed to create autorelay: %v", err), "internal"),
		)
		return
	}
	slog.Info(
		"[auto-relay] created relay on node",
		"node",
		node.ID.String(),
		"network",
		node.Network,
	)
	sendPeerUpdate = true

	if sendPeerUpdate {
		// only the paired nodes' configs change; skip the full mesh recompute
		ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
		mq.PublishPeerUpdateToHosts(ctx, node.HostID, peerNode.HostID)
	}

	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponse(w, r, "relayed successfully")
}

// @Summary     Update AutoRelay me
// @Router      /api/v1/node/{nodeid}/auto_relay_me [put]
// @Tags        Auto Relay
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Param       body body models.AutoRelayMeReq true "AutoRelay request"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func autoRelayMEUpdate(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	_node := &schema.Node{ID: nodeid}
	err := _node.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get node:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	node := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _node, logic.SkipViolations())
	if err = logic.ErrExitNodeBlocksAutoRelay(&node); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err = logic.ErrExitNodeBlocksGatewayOps(&node); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	var autoRelayReq models.AutoRelayMeReq
	err = json.NewDecoder(r.Body).Decode(&autoRelayReq)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if autoRelayReq.AutoRelayGwID == "" {
		if node.AutoAssignGateway {
			// unset current gw
			if node.RelayedBy != "" {
				// unset relayed node from the curr relay
				_node := &schema.Node{
					ID: node.ID.String(),
				}
				err := _node.Get(r.Context())
				if err != nil {
					logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
					return
				}
				_node.RelayedByNodeID = nil
				_node.IsIGWClient = false
				err = _node.UnassignGateway(r.Context())
				if err != nil {
					logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("failed to unassign gw: %v", err), logic.Internal))
					return
				}
				node = *logic.ConvertSchemaNodeToModelsNode(_node)
			}
		} else {
			_peerNode := &schema.Node{ID: autoRelayReq.NodeID}
			err := _peerNode.Get(r.Context(), dbtypes.WithAllPreloads())
			if err != nil {
				slog.Error("peer not found: ", "nodeid", autoRelayReq.NodeID, "error", err)
				logic.ReturnErrorResponse(
					w,
					r,
					logic.FormatError(errors.New("peer not found"), "badrequest"),
				)
				return
			}
			peerNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _peerNode, logic.SkipViolations())
			clearResult, err := logic.ClearAutoRelayedPeerPair(&node, &peerNode)
			// only the unpaired nodes' configs change; skip the full mesh recompute.
			// Issue throttle-clear updates for whichever side persisted, even on
			// partial failure, so hosts never keep stale state for a cleared pairing.
			ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
			if clearResult.NodeCleared {
				_ = mq.PublishPeerUpdateToHostsForAutoRelay(ctx, peerNode.HostID, node.HostID)
			}
			if clearResult.PeerCleared {
				_ = mq.PublishPeerUpdateToHostsForAutoRelay(ctx, node.HostID, peerNode.HostID)
			}
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
				return
			}
			logic.ReturnSuccessResponse(w, r, "unrelayed successfully")
			return
		}
		host := _node.Host
		g, err := logic.LoadPeerGraph(r.Context())
		if err == nil {
			mq.PublishSingleHostPeerUpdate(r.Context(), g, host, nil, nil, nil, false, false, "", nil)
		}
		ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
		go mq.PublishPeerUpdate(ctx, false)
		mq.HostUpdate(&models.HostUpdate{Action: models.CheckAutoAssignGw, Host: *host, Node: node})
		logic.ReturnSuccessResponse(w, r, "unrelayed successfully")
		return
	}
	_autoRelayNode := &schema.Node{ID: autoRelayReq.AutoRelayGwID}
	err = _autoRelayNode.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				fmt.Errorf("req-from: %s, autorelay node doesn't exist in the network", _node.Host.Name),
				"badrequest",
			),
		)
		return
	}
	autoRelayNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _autoRelayNode, logic.SkipViolations())
	if !autoRelayNode.Connected {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				fmt.Errorf("req-from: %s, autorelay node is disconnected", _node.Host.Name),
				"badrequest",
			),
		)
		return
	}
	if !autoRelayNode.IsGw {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				fmt.Errorf(" autorelay node is not a gw"),
				"badrequest",
			),
		)
		return
	}
	// Exit-node gateways are valid auto-relay / auto-assign targets. Only exit
	// clients and exit routing nodes are blocked from being auto-relayed
	// (checked on node/peerNode above and in SetAutoRelayCtx).
	if node.AutoAssignGateway {
		if node.RelayedBy != autoRelayReq.AutoRelayGwID {
			_node := &schema.Node{
				ID: node.ID.String(),
			}
			err = _node.Get(r.Context())
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
				return
			}
			gwNodeID := autoRelayNode.ID.String()
			_node.RelayedByNodeID = &gwNodeID
			_node.IsIGWClient = false
			err = _node.AssignGateway(r.Context())
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("failed to assign gw: %v", err), logic.Internal))
				return
			}
			ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
			go mq.PublishPeerUpdate(ctx, false)
		}
		w.Header().Set("Content-Type", "application/json")
		logic.ReturnSuccessResponse(w, r, "relayed successfully")
		return
	}
	_peerNode := &schema.Node{ID: autoRelayReq.NodeID}
	err = _peerNode.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		slog.Error("peer not found: ", "nodeid", autoRelayReq.NodeID, "error", err)
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer not found"), "badrequest"),
		)
		return
	}
	peerNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _peerNode, logic.SkipViolations())
	if err = logic.ErrExitNodeBlocksAutoRelay(&peerNode); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if len(node.AutoRelayedPeers) == 0 {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("node is not auto relayed"), "badrequest"))
		return
	}

	if !autoRelayNode.IsAutoRelay {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("requested node is not a auto relay node"), "badrequest"))
		return
	}
	if peerNode.AutoRelayedPeers == nil {
		peerNode.AutoRelayedPeers = make(map[string]string)
	}
	if node.AutoRelayedPeers[peerNode.ID.String()] == autoRelayReq.AutoRelayGwID &&
		peerNode.AutoRelayedPeers[node.ID.String()] == autoRelayReq.AutoRelayGwID {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("already using requested relay node"), "badrequest"))
		return
	}
	node.AutoRelayedPeers[peerNode.ID.String()] = autoRelayReq.AutoRelayGwID
	peerNode.AutoRelayedPeers[node.ID.String()] = autoRelayReq.AutoRelayGwID
	logic.UpsertNode(&node)
	logic.UpsertNode(&peerNode)
	slog.Info(
		"[auto-relay] created relay on node",
		"node",
		node.ID.String(),
		"network",
		node.Network,
	)
	// only the paired nodes' configs change; skip the full mesh recompute
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	mq.PublishPeerUpdateToHosts(ctx, node.HostID, peerNode.HostID)
	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponse(w, r, "relayed successfully")
}

// @Summary     Check AutoRelay context
// @Router      /api/v1/node/{nodeid}/auto_relay_check [get]
// @Tags        Auto Relay
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       nodeid path string true "Node ID"
// @Param       body body models.AutoRelayMeReq true "autorelay request"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func checkautoRelayCtx(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	_node := &schema.Node{ID: nodeid}
	err := _node.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get node:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	node := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _node, logic.SkipViolations())
	var autoRelayReq models.AutoRelayMeReq
	err = json.NewDecoder(r.Body).Decode(&autoRelayReq)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	_autoRelayNode := &schema.Node{ID: autoRelayReq.AutoRelayGwID}
	err = _autoRelayNode.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				fmt.Errorf("req-from: %s, autorelay node doesn't exist in the network", _node.Host.Name),
				"badrequest",
			),
		)
		return
	}
	autoRelayNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _autoRelayNode, logic.SkipViolations())

	_peerNode := &schema.Node{ID: autoRelayReq.NodeID}
	err = _peerNode.Get(r.Context(), dbtypes.WithAllPreloads())
	if err != nil {
		slog.Error("peer not found: ", "nodeid", autoRelayReq.NodeID, "error", err)
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer not found"), "badrequest"),
		)
		return
	}
	peerNode := *logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), _peerNode, logic.SkipViolations())
	eli, _ := (&schema.Egress{Network: node.Network}).ListByNetwork(r.Context())
	acls := logic.ListNetworkAccessAcls(r.Context(), schema.NetworkID(node.Network))
	logic.GetNodeEgressInfo(&node, eli, acls)
	logic.GetNodeEgressInfo(&peerNode, eli, acls)
	logic.GetNodeEgressInfo(&autoRelayNode, eli, acls)
	if err = logic.ErrExitNodeBlocksAutoRelay(&node); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err = logic.ErrExitNodeBlocksAutoRelay(&peerNode); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err = logic.ErrExitClientBlocksAutoRelayRole(&autoRelayNode); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if peerNode.IsAutoRelay {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer is acting as autorelay"), "badrequest"),
		)
		return
	}
	if node.IsAutoRelay {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("node is acting as autorelay"), "badrequest"),
		)
		return
	}
	if peerNode.IsAutoRelay {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("peer is acting as autorelay"), "badrequest"),
		)
		return
	}
	if node.IsRelayed && node.RelayedBy == peerNode.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("node is relayed by peer node"), "badrequest"),
		)
		return
	}
	if node.IsRelay && peerNode.RelayedBy == node.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("node acting as relay for the peer node"), "badrequest"),
		)
		return
	}
	if logic.IsInternetGw(autoRelayNode) {
		if exitID := logic.InternetExitRoutingNodeID(&node); exitID != "" && exitID != autoRelayNode.ID.String() {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("node using a internet gw by the peer node"), "badrequest"))
			return
		}
		if exitID := logic.InternetExitRoutingNodeID(&peerNode); exitID != "" && exitID != autoRelayNode.ID.String() {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("node using a internet gw by the peer node"), "badrequest"))
			return
		}
	}
	if (logic.IsInternetGw(node) || logic.NodeIsInternetEgressRouter(r.Context(), node.ID.String(), node.Network)) &&
		logic.InternetExitRoutingNodeID(&peerNode) == node.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				errors.New("node acting as internet gw for the peer node"),
				"badrequest",
			),
		)
		return
	}
	if logic.InternetExitRoutingNodeID(&node) == peerNode.ID.String() {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				errors.New("node using a internet gw by the peer node"),
				"badrequest",
			),
		)
		return
	}
	if ok := logic.IsPeerAllowed(r.Context(), node, peerNode, true); !ok {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				errors.New("peers are not allowed to communicate"),
				"badrequest",
			),
		)
		return
	}

	err = logic.CheckAutoRelayCtx(autoRelayNode, node, peerNode)
	if err != nil {
		slog.Error("autorelay ctx cannot be set ", "error", err)
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(fmt.Errorf("autorelay ctx cannot be set: %v", err), "internal"),
		)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	logic.ReturnSuccessResponse(w, r, "autorelay can be set")
}
