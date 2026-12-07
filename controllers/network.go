package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/orchestrator"
	"github.com/gravitl/netmaker/schema"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"

	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/scope"
)

func networkHandlers(r *mux.Router) {
	r.HandleFunc("/api/networks", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetworks)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/networks/stats", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetworksStats)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/networks/{network}/status", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetworkStatus)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/networks/{network}/topology", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetworkTopology)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/networks/{network}/nodes/{nodeid}/connections", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNodeConnections)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/networks", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(createNetwork)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/networks/{networkname}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetwork)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/networks/{networkname}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(deleteNetwork)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/networks/{networkname}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateNetwork)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/networks/{networkname}/egress_routes", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetworkEgressRoutes))))
}

// @Summary     Lists all networks
// @Router      /api/networks [get]
// @Tags        Networks
// @Security    oauth
// @Produce     json
// @Success     200 {array} schema.Network
// @Failure     500 {object} models.ErrorResponse
func getNetworks(w http.ResponseWriter, r *http.Request) {
	var err error

	allnetworks, err := (&schema.Network{}).ListAll(r.Context())
	if err != nil {
		slog.Error("failed to fetch networks", "error", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	if logic.IsAPIKeyAuth(r.Context()) {
		allnetworks = logic.FilterNetworksByAPIKey(r.Context(), allnetworks)
	} else if r.Header.Get("ismaster") != "yes" {
		username := r.Header.Get("user")
		user := &schema.User{Username: username}
		err = user.Get(r.Context())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		allnetworks = logic.FilterNetworksByRole(r.Context(), allnetworks, user)
	}

	logger.Log(2, r.Header.Get("user"), "fetched networks.")
	logic.SortNetworks(allnetworks[:])
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(allnetworks)
}

// @Summary     Lists all networks with stats
// @Router      /api/v1/networks/stats [get]
// @Tags        Networks
// @Security    oauth
// @Produce     json
// @Success     200 {array} schema.Network
// @Failure     500 {object} models.ErrorResponse
func getNetworksStats(w http.ResponseWriter, r *http.Request) {

	var err error
	allnetworks, err := (&schema.Network{}).ListAll(r.Context())
	if err != nil {
		slog.Error("failed to fetch networks", "error", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	if logic.IsAPIKeyAuth(r.Context()) {
		allnetworks = logic.FilterNetworksByAPIKey(r.Context(), allnetworks)
	} else if r.Header.Get("ismaster") != "yes" {
		username := r.Header.Get("user")
		user := &schema.User{Username: username}
		err = user.GetWithMembership(r.Context())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		allnetworks = logic.FilterNetworksByRole(r.Context(), allnetworks, user)
	}
	allNodes, err := logic.GetAllNodes(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	type networkStatResp struct {
		Network *schema.Network
		Hosts   int
	}

	var netstats []networkStatResp
	logic.SortNetworks(allnetworks[:])
	for _, network := range allnetworks {
		netstats = append(netstats, networkStatResp{
			Network: &network,
			Hosts:   len(logic.GetNetworkNodesMemory(allNodes, network.Name)),
		})
	}
	logger.Log(2, r.Header.Get("user"), "fetched networks.")
	logic.ReturnSuccessResponseWithJson(w, r, netstats, "fetched networks with stats")
}

// @Summary     Get the status of every node and extclient in a network
// @Router      /api/v1/networks/{network}/status [get]
// @Tags        Networks
// @Security    oauth
// @Param       network path string true "Network name"
// @Param       src_type query string false "Comma-separated kinds to include: node, user, extclient (default all)"
// @Param       dst_type query string false "Comma-separated details to include: peers, egress (default all)"
// @Produce     json
// @Success     200 {object} models.NetworkStatus
// @Failure     400 {object} models.ErrorResponse
// @Failure     404 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func getNetworkStatus(w http.ResponseWriter, r *http.Request) {
	netname := mux.Vars(r)["network"]
	if err := (&schema.Network{Name: netname}).Get(r.Context()); err != nil {
		errType := logic.Internal
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errType = logic.NotFound
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	opts, err := parseNetworkStatusOptions(r)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	status, err := logic.GetNetworkStatus(r.Context(), netname, opts)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, status, "fetched network status")
}

// @Summary     Get the topology of a network
// @Router      /api/v1/networks/{network}/topology [get]
// @Tags        Networks
// @Security    oauth
// @Param       network path string true "Network name"
// @Produce     json
// @Success     200 {object} models.NetworkTopology
// @Failure     404 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func getNetworkTopology(w http.ResponseWriter, r *http.Request) {
	netname := mux.Vars(r)["network"]
	if err := (&schema.Network{Name: netname}).Get(r.Context()); err != nil {
		errType := logic.Internal
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errType = logic.NotFound
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	topology, err := logic.GetNetworkTopology(r.Context(), netname)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, topology, "fetched network topology")
}

// @Summary     Get one node's ACL-allowed peer connections
// @Description Returns peer lines for a user device, server, or extclient. Called when the UI selects a vertex.
// @Router      /api/v1/networks/{network}/nodes/{nodeid}/connections [get]
// @Tags        Networks
// @Security    oauth
// @Param       network path string true "Network name"
// @Param       nodeid path string true "Node ID or extclient client ID"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page"
// @Param       status query []string false "Filter by peer node status" Enums(online, offline, warning, error, unknown, disconnected)
// @Param       connection_type query []string false "Filter by path type" Enums(p2p, relayed, exit)
// @Param       device_type query []string false "Filter by peer device type" Enums(gateway, egress, config_file, relayed_client)
// @Produce     json
// @Success     200 {object} models.PaginatedResponse{data=models.NodeConnections}
// @Failure     400 {object} models.ErrorResponse
// @Failure     404 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func getNodeConnections(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	netname := vars["network"]
	if err := (&schema.Network{Name: netname}).Get(r.Context()); err != nil {
		errType := logic.Internal
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errType = logic.NotFound
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	opts, err := parseNodeConnectionsOptions(r)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	conns, total, err := logic.GetNodeConnections(r.Context(), netname, vars["nodeid"], opts)
	if err != nil {
		errType := logic.Internal
		if errors.Is(err, logic.ErrTopologyNodeNotFound) {
			errType = logic.NotFound
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, models.PaginatedResponse{
		Data:       conns,
		Page:       opts.Page,
		PerPage:    opts.PerPage,
		Total:      total,
		TotalPages: logic.ConnectionsTotalPages(total, opts.PerPage),
	}, "fetched node connections")
}

// parseNodeConnectionsOptions reads pagination and filter query params.
// Repeated keys and comma-separated values are both accepted.
func parseNodeConnectionsOptions(r *http.Request) (logic.NodeConnectionsOptions, error) {
	opts := logic.NodeConnectionsOptions{}
	query := r.URL.Query()

	page, _ := strconv.Atoi(query.Get("page"))
	if page < 1 {
		page = 1
	}
	perPage, _ := strconv.Atoi(query.Get("per_page"))
	if perPage < 1 || perPage > 100 {
		perPage = 10
	}
	opts.Page = page
	opts.PerPage = perPage

	for _, raw := range queryValues(query, "status") {
		switch s := schema.NodeStatus(raw); s {
		case schema.OnlineSt, schema.OfflineSt, schema.WarningSt, schema.ErrorSt, schema.UnKnown, schema.Disconnected:
			opts.Status = append(opts.Status, s)
		default:
			return opts, fmt.Errorf("invalid status %q", raw)
		}
	}
	for _, raw := range queryValues(query, "connection_type") {
		switch t := models.NetworkConnectionType(raw); t {
		case models.NetworkConnectionP2P, models.NetworkConnectionRelayed, models.NetworkConnectionExit:
			opts.ConnectionType = append(opts.ConnectionType, t)
		default:
			return opts, fmt.Errorf("invalid connection_type %q", raw)
		}
	}
	for _, raw := range queryValues(query, "device_type") {
		switch raw {
		case models.ConnectionDeviceGateway, models.ConnectionDeviceEgress,
			models.ConnectionDeviceConfigFile, models.ConnectionDeviceRelayedClient:
			opts.DeviceType = append(opts.DeviceType, raw)
		default:
			return opts, fmt.Errorf("invalid device_type %q", raw)
		}
	}
	return opts, nil
}

// queryValues collects a query key from repeated params and comma-separated values.
func queryValues(query url.Values, key string) []string {
	var out []string
	for _, v := range query[key] {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// parseNetworkStatusOptions reads the comma-separated src_type and dst_type
// query params. A missing param includes everything.
func parseNetworkStatusOptions(r *http.Request) (logic.NetworkStatusOptions, error) {
	opts := logic.NetworkStatusOptions{IncludePeers: true, IncludeEgress: true}
	query := r.URL.Query()
	if v := query.Get("src_type"); v != "" {
		opts.Kinds = make(map[models.NetworkNodeKind]struct{})
		for _, kind := range strings.Split(v, ",") {
			switch k := models.NetworkNodeKind(strings.TrimSpace(kind)); k {
			case models.NetworkNodeKindNode, models.NetworkNodeKindUser, models.NetworkNodeKindExtClient:
				opts.Kinds[k] = struct{}{}
			default:
				return opts, fmt.Errorf("invalid src_type %q: must be node, user or extclient", kind)
			}
		}
	}
	if v := query.Get("dst_type"); v != "" {
		opts.IncludePeers, opts.IncludeEgress = false, false
		for _, dst := range strings.Split(v, ",") {
			switch models.NetworkStatusDstType(strings.TrimSpace(dst)) {
			case models.NetworkStatusDstPeers:
				opts.IncludePeers = true
			case models.NetworkStatusDstEgress:
				opts.IncludeEgress = true
			default:
				return opts, fmt.Errorf("invalid dst_type %q: must be peers or egress", dst)
			}
		}
	}
	return opts, nil
}

// @Summary     Get a network
// @Router      /api/networks/{networkname} [get]
// @Tags        Networks
// @Security    oauth
// @Param       networkname path string true "Network name"
// @Produce     json
// @Success     200 {object} schema.Network
// @Failure     404 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func getNetwork(w http.ResponseWriter, r *http.Request) {
	// set header.
	w.Header().Set("Content-Type", "application/json")
	var params = mux.Vars(r)
	netname := params["networkname"]
	network := &schema.Network{Name: netname}
	err := network.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), fmt.Sprintf("failed to fetch network [%s] info: %v",
			netname, err))

		errType := logic.Internal
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errType = logic.NotFound
		}

		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}

	logger.Log(2, r.Header.Get("user"), "fetched network", netname)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(network)
}

// @Summary     Get a network Egress routes
// @Router      /api/networks/{networkname}/egress_routes [get]
// @Tags        Networks
// @Security    oauth
// @Param       networkname path string true "Network name"
// @Produce     json
// @Success     200 {object} map[string][]string
// @Failure     500 {object} models.ErrorResponse
func getNetworkEgressRoutes(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	netname := params["networkname"]
	// check if network exists
	err := (&schema.Network{Name: netname}).Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to fetch ACLs for network [%s]: %v", netname, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	nodeEgressRoutes, _, err := logic.GetEgressRanges(r.Context(), schema.NetworkID(netname))
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, nodeEgressRoutes, "fetched network egress routes")
}

// @Summary     Delete a network
// @Router      /api/networks/{networkname} [delete]
// @Tags        Networks
// @Security    oauth
// @Param       networkname path string true "Network name"
// @Param       force query bool false "Force Delete"
// @Produce     json
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func deleteNetwork(w http.ResponseWriter, r *http.Request) {
	// Set header
	w.Header().Set("Content-Type", "application/json")

	// API keys are authorized in SecurityCheck (full_access + network scope).
	if !logic.IsAPIKeyAuth(r.Context()) {
		username := r.Header.Get("user")
		if username != logic.MasterUser {
			user := &schema.User{Username: username}
			if err := user.Get(r.Context()); err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("access denied"), logic.Forbidden))
				return
			}
			if user.PlatformRoleID != schema.SuperAdminRole && user.PlatformRoleID != schema.AdminRole {
				logic.ReturnErrorResponse(w, r, logic.FormatError(
					errors.New("only platform admins can delete networks"), logic.Forbidden))
				return
			}
		}
	}

	force := r.URL.Query().Get("force") == "true"
	var params = mux.Vars(r)
	network := params["networkname"]
	doneCh := make(chan struct{}, 1)
	networkNodes, err := logic.GetNetworkNodes(r.Context(), network)
	if err != nil {
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to get network nodes [%s]: %v", network, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	err = logic.DeleteNetwork(r.Context(), network, force, doneCh)
	if err != nil {
		errtype := logic.BadReq
		if strings.Contains(err.Error(), "Node check failed") {
			errtype = logic.Forbidden
		}
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to delete network [%s]: %v", network, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errtype))
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go logic.UnlinkNetworkAndTagsFromEnrollmentKeys(ctx, network, true)
	go logic.DeleteNetworkRoles(ctx, network)
	go logic.DeleteAllNetworkTags(ctx, schema.NetworkID(network))
	go logic.DeleteNetworkPolicies(ctx, schema.NetworkID(network))
	go func(ctx context.Context) {
		<-doneCh
		mq.PublishPeerUpdate(ctx, true)
		// send node update to clean up locally
		for _, node := range networkNodes {
			node := node
			node.PendingDelete = true
			node.Action = schema.NODE_DELETE
			if err := mq.NodeUpdate(&node); err != nil {
				slog.Error("error publishing node update to node", "node", node.ID, "error", err)
			}
		}

		err = (&schema.Nameserver{}).Delete(db.WithContext(context.TODO()), dbtypes.WithFilter("network_id", network))
		if err != nil {
			slog.Error("error deleting network nameservers", "network", network, "error", err)
		}

		err = (&schema.Egress{}).Delete(db.WithContext(context.TODO()), dbtypes.WithFilter("network", network))
		if err != nil {
			slog.Error("error deleting network egress rules", "network", network, "error", err)
		}

		err = (&schema.PostureCheck{}).Delete(db.WithContext(context.TODO()), dbtypes.WithFilter("network_id", network))
		if err != nil {
			slog.Error("error deleting network posture checks", "network", network, "error", err)
		}
	}(ctx)
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Delete,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   network,
			Name: network,
			Type: schema.NetworkSub,
		},
		Origin: schema.Dashboard,
		Diff: models.Diff{
			Old: network,
			New: nil,
		},
	})
	logger.Log(1, r.Header.Get("user"), "deleted network", network)
	w.WriteHeader(http.StatusOK)
	logic.ReturnSuccessResponse(w, r, "success")
}

// @Summary     Create a network
// @Router      /api/networks [post]
// @Tags        Networks
// @Security    oauth
// @Param       body body schema.Network true "Network details"
// @Produce     json
// @Success     200 {object} schema.Network
// @Failure     400 {object} models.ErrorResponse
func createNetwork(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Content-Type", "application/json")

	var network schema.Network

	// we decode our body request params
	err := json.NewDecoder(r.Body).Decode(&network)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	featureFlags := logic.GetFeatureFlags(r.Context())
	if !featureFlags.EnableDeviceApproval {
		network.AutoJoin = true
	}
	if len(network.Name) > 32 {
		err := errors.New("network name shouldn't exceed 32 characters")
		logger.Log(0, r.Header.Get("user"), "failed to create network: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	if network.AddressRange == "" && network.AddressRange6 == "" {
		err := errors.New("IPv4 or IPv6 CIDR required")
		logger.Log(0, r.Header.Get("user"), "failed to create network: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	// validate address ranges: must be private
	if network.AddressRange != "" {
		_, cidr, err := net.ParseCIDR(network.AddressRange)
		if err != nil {
			logger.Log(0, r.Header.Get("user"), "failed to create network: ",
				err.Error())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		} else {
			ones, bits := cidr.Mask.Size()
			if bits-ones <= 1 {
				err = fmt.Errorf("cannot create network with /31 or /32 cidr")
				logger.Log(0, r.Header.Get("user"), "failed to create network: ",
					err.Error())
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
				return
			}
		}
	}

	if network.AddressRange6 != "" {
		_, cidr, err := net.ParseCIDR(network.AddressRange6)
		if err != nil {
			logger.Log(0, r.Header.Get("user"), "failed to create network: ",
				err.Error())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		} else {
			ones, bits := cidr.Mask.Size()
			if bits-ones <= 1 {
				err = fmt.Errorf("cannot create network with /127 or /128 cidr")
				logger.Log(0, r.Header.Get("user"), "failed to create network: ",
					err.Error())
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
				return
			}
		}
	}
	if network.AutoRemove {
		if network.AutoRemoveThreshold == 0 {
			network.AutoRemoveThreshold = 60
		}
	}
	if network.AutoRemoveTags == nil {
		network.AutoRemoveTags = []string{}
	}
	network.TenantID = scope.ID(r.Context())
	err = logic.CreateNetwork(r.Context(), &network)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to create network: ",
			err.Error())
		errType := logic.BadReq
		if errors.Is(err, logic.ErrNetworkLimitExceeded) {
			errType = logic.Forbidden
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	logic.CreateDefaultNetworkEnrollmentKey(r.Context(), network.Name)
	logic.CreateDefaultNetworkRolesAndGroups(r.Context(), schema.NetworkID(network.Name), r.Header.Get("user"))
	logic.CreateDefaultAclNetworkPolicies(r.Context(), schema.NetworkID(network.Name))
	logic.CreateDefaultTags(r.Context(), schema.NetworkID(network.Name))
	logic.CreateFallbackNameserver(&network)
	if featureFlags.EnableOverlappingEgressRanges {
		if err := logic.AllocateUniqueVNATPool(r.Context(), &network); err != nil {
			logger.Log(0, r.Header.Get("user"), "failed to allocate unique virtual NAT pool:", err.Error())
		} else if err := network.Update(r.Context()); err != nil {
			logger.Log(0, r.Header.Get("user"), "failed to update network with virtual NAT settings:", err.Error())
		}
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		defaultHosts := logic.GetDefaultHosts(ctx)
		for i := range defaultHosts {
			host := &defaultHosts[i]
			if logic.IsUserOwnedHost(host) {
				continue
			}
			newNode, err := orchestrator.GetRepository().NodeOrchestrator().CreateNode(ctx, host, &network)
			if err != nil {
				logger.Log(
					0,
					r.Header.Get("user"),
					"failed to add host to network:",
					host.ID.String(),
					network.Name,
					err.Error(),
				)
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
				return
			}
			logger.Log(1, "added new node", newNode.ID, "to host", host.Name)
		}
	}(ctx)
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Create,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   network.Name,
			Name: network.Name,
			Type: schema.NetworkSub,
			Info: network,
		},
		Origin: schema.Dashboard,
	})
	logger.Log(1, r.Header.Get("user"), "created network", network.Name)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(network)
}

// @Summary     Update network settings
// @Router      /api/networks/{networkname} [put]
// @Tags        Networks
// @Security    oauth
// @Param       networkname path string true "Network name"
// @Param       body body schema.Network true "Network details"
// @Produce     json
// @Success     200 {object} schema.Network
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func updateNetwork(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Content-Type", "application/json")

	var payload schema.Network

	// we decode our body request params
	err := json.NewDecoder(r.Body).Decode(&payload)
	if err != nil {
		slog.Info("error decoding request body", "user", r.Header.Get("user"), "err", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	urlNetName := mux.Vars(r)["networkname"]
	if payload.Name != "" && payload.Name != urlNetName {
		logic.ReturnErrorResponse(w, r, logic.FormatError(
			errors.New("network name in request body does not match network name in url"),
			logic.BadReq,
		))
		return
	}
	payload.Name = urlNetName

	currNet := &schema.Network{Name: urlNetName}
	err = currNet.Get(r.Context())
	if err != nil {
		slog.Info("error fetching network", "user", r.Header.Get("user"), "err", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	if err := logic.EnforceAPIKeyNetworkIfPresent(r.Context(), currNet.Name, schema.APIKeyPermissionModify); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New(logic.Forbidden_Msg), logic.Forbidden))
		return
	}
	err = logic.UpdateNetwork(r.Context(), currNet, &payload)
	if err != nil {
		slog.Info("failed to update network", "user", r.Header.Get("user"), "err", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, false)
	slog.Info("updated network", "network", payload.Name, "user", r.Header.Get("user"))
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(currNet)
}
