package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/db/expr"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/orchestrator"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"
)

const (
	pqcSignalRateLimitMax = 60
	pqcSignalRateMapMax   = 4096
	pqcSignalPayloadMax   = 16 << 10
)

var (
	pqcSignalRateMu sync.Mutex
	pqcSignalRates  = map[string][]time.Time{}
)

// allowPQCSignal enforces a simple in-memory per from→to host rate limit
// for PQC signals (max 60 per minute).
func allowPQCSignal(fromHostID, toHostID string) bool {
	key := fromHostID + "->" + toHostID
	now := time.Now()
	windowStart := now.Add(-time.Minute)

	pqcSignalRateMu.Lock()
	defer pqcSignalRateMu.Unlock()

	evictExpiredPQCSignalRatesLocked(windowStart)

	times := pqcSignalRates[key]
	filtered := make([]time.Time, 0, len(times))
	for _, t := range times {
		if t.After(windowStart) {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		delete(pqcSignalRates, key)
	} else {
		pqcSignalRates[key] = filtered
	}
	if len(filtered) >= pqcSignalRateLimitMax {
		return false
	}
	pqcSignalRates[key] = append(filtered, now)
	if len(pqcSignalRates) > pqcSignalRateMapMax {
		evictExpiredPQCSignalRatesLocked(windowStart)
	}
	return true
}

// evictExpiredPQCSignalRatesLocked drops keys whose newest timestamp is outside
// the one-minute window. Caller must hold pqcSignalRateMu.
func evictExpiredPQCSignalRatesLocked(windowStart time.Time) {
	for k, times := range pqcSignalRates {
		if len(times) == 0 || !times[len(times)-1].After(windowStart) {
			delete(pqcSignalRates, k)
		}
	}
}

func isPQCSignalAction(action models.SignalAction) bool {
	switch action {
	case models.PQCInvalidate, models.PQCExchange:
		return true
	default:
		return false
	}
}

func hostHandlers(r *mux.Router) {
	r.HandleFunc("/api/hosts", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getHosts)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/hosts", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listHosts)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/hosts/keys", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateAllKeys)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/hosts/sync", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(syncHosts)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/hosts/upgrade", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(upgradeHosts)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/hosts/{hostid}/keys", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateKeys)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/hosts/{hostid}/sync", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(syncHost)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/hosts/{hostid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateHost)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/hosts/{hostid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getHost)))).
		Methods(http.MethodGet)
	// used by netclient
	r.HandleFunc("/api/hosts/{hostid}", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(deleteHost)))).
		Methods(http.MethodDelete)
	// used by UI
	r.HandleFunc("/api/v1/ui/hosts/{hostid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(deleteHost)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/v1/hosts/bulk", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(bulkDeleteHosts)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/hosts/{hostid}/upgrade", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(upgradeHost)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/hosts/{hostid}/networks/{network}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(addHostToNetwork)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/hosts/{hostid}/networks/{network}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(deleteHostFromNetwork)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/hosts/adm/authenticate", middleware.Scope(scope.TenantScope, http.HandlerFunc(authenticateHost))).Methods(http.MethodPost)
	r.HandleFunc("/api/v1/host", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(pull)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/host/{hostid}/signalpeer", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(signalPeer)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/v1/fallback/host/{hostid}", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(hostUpdateFallback)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/v1/host/{hostid}/peer_info", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(getHostPeerInfo)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/host/{hostid}/posture_status", middleware.Scope(scope.TenantScope, AuthorizeHost(http.HandlerFunc(getHostPostureStatus)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/host/{hostid}/posture_status/ui", middleware.Scope(scope.TenantScope, middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getHostPostureStatus))))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/pending_hosts", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getPendingHosts)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v2/pending_hosts", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listPendingHostsPaginated)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v1/pending_hosts/approve/{id}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(approvePendingHost)))).
		Methods(http.MethodPost).Queries("network", "{network}")
	r.HandleFunc("/api/v1/pending_hosts/reject/{id}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(rejectPendingHost)))).
		Methods(http.MethodPost).Queries("network", "{network}")
	r.HandleFunc("/api/emqx/hosts", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(delEmqxHosts)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/v1/auth-register/host", middleware.Scope(scope.TenantScope, http.HandlerFunc(socketHandler)))
}

// @Summary     Requests all the hosts to upgrade their version
// @Router      /api/hosts/upgrade [post]
// @Tags        Hosts
// @Security    oauth
// @Param       force query bool false "Force upgrade"
// @Success     200 {string} string "upgrade all hosts request received"
func upgradeHosts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	action := models.Upgrade

	if r.URL.Query().Get("force") == "true" {
		action = models.ForceUpgrade
	}

	user := r.Header.Get("user")

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		slog.Info("requesting all hosts to upgrade", "user", user)

		hosts, err := (&schema.Host{}).ListAll(ctx)
		if err != nil {
			slog.Error("failed to retrieve all hosts", "user", user, "error", err)
			return
		}

		for _, host := range hosts {
			go func(host schema.Host) {
				hostUpdate := models.HostUpdate{
					Action: action,
					Host:   host,
				}
				if err = mq.HostUpdate(&hostUpdate); err != nil {
					slog.Error("failed to request host to upgrade", "user", user, "host", host.ID.String(), "error", err)
				} else {
					slog.Info("host upgrade requested", "user", user, "host", host.ID.String())
				}
			}(host)
		}
	}(ctx)
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.UpgradeAll,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   "All Hosts",
			Name: "All Hosts",
			Type: schema.DeviceSub,
		},
		Origin: schema.Dashboard,
	})
	slog.Info("upgrade all hosts request received", "user", user)
	logic.ReturnSuccessResponse(w, r, "upgrade all hosts request received")
}

// @Summary     Upgrade a host
// @Router      /api/hosts/{hostid}/upgrade [put]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Param       force query bool false "Force upgrade"
// @Success     200 {string} string "passed message to upgrade host"
// @Failure     500 {object} models.ErrorResponse
// upgrade host is a handler to send upgrade message to a host
func upgradeHost(w http.ResponseWriter, r *http.Request) {
	hostIDStr := mux.Vars(r)["hostid"]
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}

	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		slog.Error("failed to find host", "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "notfound"))
		return
	}

	action := models.Upgrade

	if r.URL.Query().Get("force") == "true" {
		action = models.ForceUpgrade
	}

	if err := mq.HostUpdate(&models.HostUpdate{Action: action, Host: *host}); err != nil {
		slog.Error("failed to upgrade host", "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	logic.ReturnSuccessResponse(w, r, "passed message to upgrade host")
}

// @Summary     List all hosts
// @Router      /api/hosts [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Success     200 {array} models.ApiHost
// @Failure     500 {object} models.ErrorResponse
func getHosts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	currentHosts, err := (&schema.Host{}).ListAll(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to fetch hosts: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	apiHosts := logic.GetAllHostsAPI(currentHosts[:])
	if logic.IsAPIKeyAuth(r.Context()) {
		apiHosts = filterAPIHostsByAPIKey(r.Context(), apiHosts)
	}
	logger.Log(2, r.Header.Get("user"), "fetched all hosts")
	logic.SortApiHosts(apiHosts[:])
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(apiHosts)
}

// @Summary     List all hosts
// @Router      /api/v1/hosts [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       os query []string false "Filter by OS" Enums(windows, linux, darwin)
// @Param       version query []string false "Filter by device (netclient) version (repeatable)" collectionFormat(multi)
// @Param       q query string false "Search across fields"
// @Param       not_in_network query []string false "Exclude hosts that have a node in this network (repeatable)"
// @Param       exclude_owned query bool false "Exclude user-owned devices (hosts registered via the desktop/device flow)"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page"
// @Success     200 {array} models.ApiHost
// @Failure     500 {object} models.ErrorResponse
func listHosts(w http.ResponseWriter, r *http.Request) {
	var osFilters []interface{}
	for _, filter := range r.URL.Query()["os"] {
		osFilters = append(osFilters, filter)
	}

	var versionFilters []interface{}
	for _, filter := range r.URL.Query()["version"] {
		versionFilters = append(versionFilters, filter)
	}

	q := r.URL.Query().Get("q")
	var notInNetworkIDs []string
	for _, name := range r.URL.Query()["not_in_network"] {
		network := &schema.Network{Name: name}
		err := network.Get(r.Context())
		if err != nil {
			continue
		}
		notInNetworkIDs = append(notInNetworkIDs, network.ID)
	}

	var ownerFilters []interface{}
	if r.URL.Query().Get("exclude_owned") == "true" {
		ownerFilters = append(ownerFilters, "")
	}

	var page, pageSize int
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if page == 0 {
		page = 1
	}

	pageSize, _ = strconv.Atoi(r.URL.Query().Get("per_page"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 10
	}

	currentHosts, err := (&schema.Host{}).ListAll(
		r.Context(),
		dbtypes.WithFilter("os", osFilters...),
		dbtypes.WithFilter("version", versionFilters...),
		dbtypes.WithSearchQuery(q, "id", "name", "public_key", "version", expr.ByteaField("endpoint_ip"), expr.ByteaField("endpoint_ipv6")),
		schema.ExcludeHostsInNetworks(r.Context(), notInNetworkIDs...),
		dbtypes.WithFilter("owner_username", ownerFilters...),
		dbtypes.InAscOrder("name"),
		dbtypes.WithPagination(page, pageSize),
	)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to fetch hosts: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	apiHosts := logic.GetAllHostsAPI(currentHosts[:])
	if logic.IsAPIKeyAuth(r.Context()) {
		apiHosts = filterAPIHostsByAPIKey(r.Context(), apiHosts)
	}
	logger.Log(2, r.Header.Get("user"), "fetched all hosts")

	total, err := (&schema.Host{}).Count(
		r.Context(),
		dbtypes.WithFilter("os", osFilters...),
		dbtypes.WithFilter("version", versionFilters...),
		dbtypes.WithSearchQuery(q, "id", "name", "public_key", "version", expr.ByteaField("endpoint_ip"), expr.ByteaField("endpoint_ipv6")),
		schema.ExcludeHostsInNetworks(r.Context(), notInNetworkIDs...),
		dbtypes.WithFilter("owner_username", ownerFilters...),
	)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	totalPages := (total + pageSize - 1) / pageSize
	if totalPages == 0 {
		totalPages = 1
	}

	filters := make(map[string][]string)
	for _, field := range []string{"os", "version"} {
		filters[field], err = (&schema.Host{}).ListDistinct(r.Context(), field)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
			return
		}
	}

	response := models.PaginatedResponse{
		Data:       apiHosts,
		Page:       page,
		PerPage:    pageSize,
		Total:      total,
		TotalPages: totalPages,
		Metadata:   &models.Metadata{Filters: filters},
	}

	logic.ReturnSuccessResponseWithJson(w, r, response, "fetched hosts")
}

// @Summary     Used by clients for "pull" command
// @Router      /api/v1/host [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       refresh query bool false "Bypass peer-update cache and recompute"
// @Param       reset_failovered query bool false "Reset auto-relay failover peers and refresh peer update"
// @Success     200 {object} models.HostPull
// @Failure     500 {object} models.ErrorResponse
func pull(w http.ResponseWriter, r *http.Request) {
	hostIDStr := r.Header.Get(hostIDHeader) // return JSON/API formatted keys
	if len(hostIDStr) == 0 {
		logger.Log(0, "no host authorized to pull")
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(fmt.Errorf("no host authorized to pull"), "internal"),
		)
		return
	}

	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}

	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		logger.Log(0, "no host found during pull", hostIDStr)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	// Sync before peer calc (PeerUpdateForHost walks host.Nodes) and reuse the
	// returned list for HostPull.Nodes — one host_id query, no second GetHostNodes.
	hostNodes, syncErr := logic.SyncHostNodesFromDB(r.Context(), host)
	if syncErr != nil {
		logger.Log(0, "pull: host.Nodes reconcile failed", hostIDStr, syncErr.Error())
		if hostNodes == nil {
			hostNodes = logic.GetHostNodes(host)
		}
	}

	resetFailovered := r.URL.Query().Get("reset_failovered") == "true"
	refresh := r.URL.Query().Get("refresh") == "true"
	if resetFailovered {
		peerHostIDs := make([]uuid.UUID, 0)
		seenPeerHosts := map[uuid.UUID]struct{}{}
		peerIDs := make([]string, 0)
		for _, nodeID := range host.Nodes {
			node, err := logic.GetNodeByID(nodeID)
			if err != nil {
				continue
			}
			for peerID := range node.AutoRelayedPeers {
				peerIDs = append(peerIDs, peerID)
			}
			affectedHostIDs, _ := logic.ResetAutoRelayedPeer(r.Context(), &node)
			for _, hid := range affectedHostIDs {
				if hid == uuid.Nil || hid == host.ID {
					continue
				}
				if _, ok := seenPeerHosts[hid]; ok {
					continue
				}
				seenPeerHosts[hid] = struct{}{}
				peerHostIDs = append(peerHostIDs, hid)
			}
		}
		peersByID, err := logic.GetNodesByIDs(r.Context(), peerIDs)
		if err == nil {
			for _, peer := range peersByID {
				if peer.HostID == uuid.Nil || peer.HostID == host.ID {
					continue
				}
				if _, ok := seenPeerHosts[peer.HostID]; ok {
					continue
				}
				seenPeerHosts[peer.HostID] = struct{}{}
				peerHostIDs = append(peerHostIDs, peer.HostID)
			}
		}
		ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
		go func() {
			_ = mq.PublishPeerUpdateToHostForAutoRelay(ctx, true, host.ID)
			if len(peerHostIDs) > 0 {
				_ = mq.PublishPeerUpdateToHostsForAutoRelay(ctx, host.ID, peerHostIDs...)
			}
		}()
	}

	hPU, ok := logic.GetCachedHostPeerUpdate(r.Context(), hostID.String())
	if !ok || resetFailovered || refresh {
		g, err := logic.LoadPeerGraph(r.Context())
		if err != nil {
			logger.Log(0, "failed to get nodes: ", hostID.String())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		hPU, err = g.PeerUpdateForHost(r.Context(), "", host, nil, nil, nil)
		if err != nil {
			logger.Log(0, "could not pull peers for host", hostID.String(), err.Error())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		logic.StoreHostPeerUpdate(r.Context(), hostID.String(), hPU)
	}

	response := models.HostPull{
		Host:                    *host,
		Nodes:                   hostNodes,
		ServerConfig:            hPU.ServerConfig,
		Peers:                   hPU.Peers,
		PeerIDs:                 hPU.PeerIDs,
		HostNetworkInfo:         hPU.HostNetworkInfo,
		EgressRoutes:            hPU.EgressRoutes,
		FwUpdate:                hPU.FwUpdate,
		ChangeDefaultGw:         hPU.ChangeDefaultGw,
		DefaultGwIp:             hPU.DefaultGwIp,
		DefaultGwIp6:            hPU.DefaultGwIp6,
		IsInternetGw:            hPU.IsInternetGw,
		NameServers:             hPU.NameServers,
		EgressWithDomains:       hPU.EgressWithDomains,
		EndpointDetection:       logic.IsEndpointDetectionEnabled(r.Context()),
		DnsNameservers:          hPU.DnsNameservers,
		ReplacePeers:            hPU.ReplacePeers,
		AutoRelayNodes:          hPU.AutoRelayNodes,
		GwNodes:                 hPU.GwNodes,
		AddressIdentityMap:      hPU.AddressIdentityMap,
		SshAuthorizedIdentities: hPU.SshAuthorizedIdentities,
		ClearAutoRelayThrottle:  resetFailovered,
	}
	response.ServerConfig.MLKEMKey = logic.RetrieveMLKEMPublicKey()

	logger.Log(1, hostIDStr, host.Name, "completed a pull")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(&response)
}

// @Summary     Updates a Netclient host on Netmaker server
// @Router      /api/hosts/{hostid} [put]
// @Tags        Hosts
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       hostid path string true "Host ID"
// @Param       body body models.ApiHost true "New host data"
// @Success     200 {object} models.ApiHost
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func updateHost(w http.ResponseWriter, r *http.Request) {
	var newHostData models.ApiHost
	err := json.NewDecoder(r.Body).Decode(&newHostData)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to update a host:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	urlHostID := mux.Vars(r)["hostid"]
	if newHostData.ID != "" && newHostData.ID != urlHostID {
		logic.ReturnErrorResponse(w, r, logic.FormatError(
			errors.New("host id in request body does not match host id in url"),
			logic.BadReq,
		))
		return
	}

	hostID, err := uuid.Parse(urlHostID)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	newHostData.ID = hostID.String()

	// authorize before looking the host up, so out-of-scope callers
	// cannot probe which host ids exist.
	if !logic.HostInAPIKeyScope(r.Context(), hostID.String(), schema.APIKeyPermissionModify) {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New(logic.Forbidden_Msg), logic.Forbidden))
		return
	}

	// confirm host exists
	currHost := &schema.Host{
		ID: hostID,
	}
	err = currHost.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to update a host:", err.Error())
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("host not found"), logic.BadReq))
		} else {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("failed to fetch host"), logic.Internal))
		}
		return
	}

	newHost := newHostData.ConvertAPIHostToNMHost(currHost)

	if newHost.EnablePQC && !logic.HostSupportsPQC(currHost.Version) {
		if !currHost.EnablePQC {
			logic.ReturnErrorResponse(w, r, logic.FormatError(
				fmt.Errorf("Post-Quantum Protection requires netclient %s or later", logic.MinPQCVersion),
				logic.BadReq,
			))
			return
		}
		newHost.EnablePQC = false
	}

	if logic.IsUserOwnedHost(currHost) && newHost.IsDefault && !currHost.IsDefault {
		logic.ReturnErrorResponse(w, r, logic.FormatError(
			errors.New("user-registered devices cannot be marked as default hosts"),
			logic.Forbidden,
		))
		return
	}

	logic.UpdateHost(r.Context(), newHost, currHost) // update the in memory struct values
	if newHost.DNS != "yes" {
		// check if any node is internet gw
		for _, nodeID := range newHost.Nodes {
			node, err := logic.GetNodeByID(nodeID)
			if err != nil {
				continue
			}
			if node.IsInternetGateway {
				newHost.DNS = "yes"
				break
			}
		}
	}
	if err = newHost.Upsert(r.Context()); err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to update a host:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	// Host is source of truth for TCP proxy; clear use_tcp_uplink on relayed
	// clients when TCP is disabled on the host.
	if err := clearUseTcpUplinkWhenHostTcpDisabled(r.Context(), newHost, currHost); err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to clear use_tcp_uplink after host tcp disable:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	// publish host update through MQ
	if err := mq.HostUpdate(&models.HostUpdate{
		Action: models.UpdateHost,
		Host:   *newHost,
	}); err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			"failed to send host update: ",
			currHost.ID.String(),
			err.Error(),
		)
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		if newHost.IsDefault && !currHost.IsDefault {
			addDefaultHostToNetworks(ctx, newHost)
		}
		if err := mq.PublishPeerUpdate(ctx, false); err != nil {
			logger.Log(0, "fail to publish peer update: ", err.Error())
		}
	}(ctx)

	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Update,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   currHost.ID.String(),
			Name: newHost.Name,
			Type: schema.DeviceSub,
		},
		Diff: models.Diff{
			Old: currHost,
			New: newHost,
		},
		Origin: schema.Dashboard,
	})
	apiHostData := models.NewApiHostFromSchemaHost(newHost, true)
	logger.Log(2, r.Header.Get("user"), "updated host", newHost.ID.String())
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(apiHostData)
}

// clearUseTcpUplinkWhenHostTcpDisabled clears use_tcp_uplink on clients relayed
// by this host's gateways when TCP proxy is turned off on the host.
func clearUseTcpUplinkWhenHostTcpDisabled(ctx context.Context, newHost, currHost *schema.Host) error {
	if newHost == nil || currHost == nil {
		return nil
	}
	if newHost.TcpProxyEnabled || !currHost.TcpProxyEnabled {
		return nil
	}
	for _, nodeID := range newHost.Nodes {
		node := &schema.Node{ID: nodeID}
		if err := node.Get(ctx); err != nil || !node.IsGateway {
			continue
		}
		if err := db.FromContext(ctx).Model(&schema.Node{}).
			Where("relayed_by_node_id = ? AND use_tcp_uplink = ?", node.ID, true).
			Update("use_tcp_uplink", false).Error; err != nil {
			return fmt.Errorf("clear use_tcp_uplink for gateway %s: %w", node.ID, err)
		}
	}
	return nil
}

// @Summary     Updates a Netclient host on Netmaker server
// @Router      /api/v1/fallback/host/{hostid} [put]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Param       body body models.HostUpdate true "Host update data"
// @Success     200 {string} string "updated host data"
// @Failure     500 {object} models.ErrorResponse
func hostUpdateFallback(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	hostIDStr := params["hostid"]
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	currentHost := &schema.Host{
		ID: hostID,
	}
	err = currentHost.Get(r.Context())
	if err != nil {
		slog.Error("error getting host", "id", hostIDStr, "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	var sendPeerUpdate, sendDeletedNodeUpdate, replacePeers, runPostureChecks, reassignGwClients bool
	var hostUpdate models.HostUpdate
	err = json.NewDecoder(r.Body).Decode(&hostUpdate)
	if err != nil {
		slog.Error("failed to update a host:", "user", r.Header.Get("user"), "error", err.Error(), "host", currentHost.Name)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	slog.Info("recieved host update", "name", hostUpdate.Host.Name, "id", hostUpdate.Host.ID, "action", hostUpdate.Action)
	if err := logic.SaveMLKEMCiphertext(r.Context(), currentHost, hostUpdate.MLKEMCiphertext); err != nil {
		slog.Error("failed to save ML-KEM ciphertext", "host", currentHost.Name, "error", err)
		errType := logic.Internal
		if errors.Is(err, logic.ErrInvalidMLKEMCiphertext) {
			errType = logic.BadReq
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	// node, egress and signal identifiers come from the request body, so they
	// must be bound to the authenticated host before acting on them.
	switch hostUpdate.Action {
	case models.UpdateNode, models.UpdateMetrics:
		if _, errResp := ensureHostOwnsNode(r, currentHost, hostUpdate.Node.ID.String()); errResp != nil {
			logic.ReturnErrorResponse(w, r, *errResp)
			return
		}
	case models.EgressUpdate:
		if _, errResp := ensureHostOwnsNode(r, currentHost, hostUpdate.Node.ID.String()); errResp != nil {
			logic.ReturnErrorResponse(w, r, *errResp)
			return
		}
		e := schema.Egress{ID: hostUpdate.EgressDomain.ID}
		if err := e.Get(r.Context()); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
			return
		}
		if r.Header.Get(hostIDHeader) != logic.MasterUser {
			if _, ok := e.Nodes[hostUpdate.Node.ID.String()]; !ok {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("node is not a routing node of the egress"), logic.Forbidden))
				return
			}
		}
	case models.SignalHost:
		if _, errResp := bindSignalToHost(r, currentHost, &hostUpdate.Signal); errResp != nil {
			logic.ReturnErrorResponse(w, r, *errResp)
			return
		}
		if isPQCSignalAction(hostUpdate.Signal.Action) {
			if hostUpdate.Signal.Payload == "" {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("pqc signal payload is required"), logic.BadReq))
				return
			}
			if len(hostUpdate.Signal.Payload) > pqcSignalPayloadMax {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("pqc signal payload is too large"), logic.BadReq))
				return
			}
			if !allowPQCSignal(currentHost.ID.String(), hostUpdate.Signal.ToHostID) {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("pqc signal rate limit exceeded"), logic.BadReq))
				return
			}
		}
	}
	switch hostUpdate.Action {
	case models.CheckIn:
		var endpointChanged, versionChanged bool
		if !currentHost.EndpointIP.Equal(hostUpdate.Host.EndpointIP) {
			endpointChanged = true
		}
		if !currentHost.EndpointIPv6.Equal(hostUpdate.Host.EndpointIPv6) {
			endpointChanged = true
		}
		if currentHost.Version != hostUpdate.Host.Version {
			versionChanged = true
		}
		if endpointChanged || versionChanged {
			runPostureChecks = true
		}
		sendPeerUpdate = mq.HandleHostCheckin(&hostUpdate.Host, currentHost)
	case models.UpdateHost:
		if hostUpdate.Host.PublicKey != currentHost.PublicKey {
			//remove old peer entry
			replacePeers = true
		}
		var endpointChanged, versionChanged bool
		if hostUpdate.Host.Version != currentHost.Version {
			versionChanged = true
		}
		endpointChanged, sendPeerUpdate = logic.UpdateHostFromClient(r.Context(), &hostUpdate.Host, currentHost)
		if endpointChanged {
			logic.CheckHostPorts(r.Context(), currentHost)
		}
		if endpointChanged || versionChanged {
			runPostureChecks = true
		}
		err := currentHost.Upsert(r.Context())
		if err != nil {
			slog.Error("failed to update host", "id", currentHost.ID, "error", err)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
			return
		}
	case models.UpdateNode:
		sendDeletedNodeUpdate, sendPeerUpdate = logic.UpdateHostNode(r.Context(), currentHost, &hostUpdate.Node)
		reassignGwClients = !hostUpdate.Node.Connected
	case models.UpdateMetrics:
		nodeID := hostUpdate.Node.ID.String()
		mq.UpdateMetricsFallBack(r.Context(), nodeID, hostUpdate.NewMetrics)

		ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
		go func(ctx context.Context, nodeID string) {
			node, err := logic.GetNodeByID(nodeID)
			if err != nil {
				slog.Error("failed to recalculate status on update metrics: error fetching node by id", "id", nodeID, "error", err)
				return
			}

			nodeWithStatus := logic.AddStatusToNodes(ctx, []models.Node{node}, true)[0]
			if nodeWithStatus.Status != node.Status {
				_node := &schema.Node{ID: nodeID, Status: nodeWithStatus.Status}
				if err := _node.UpdateStatus(ctx); err != nil {
					slog.Error("failed to update node status on update metrics: error upserting node", "id", nodeID, "error", err)
				}
			}

			extclients, err := logic.GetGatewayExtClients(ctx, nodeID)
			if err != nil {
				slog.Error("failed to recalculate status on update metrics: error fetching extclients for node", "id", nodeID, "error", err)
				return
			}
			extNodes := make([]models.Node, 0, len(extclients))
			for _, extclient := range extclients {
				extNodes = append(extNodes, models.ConvertToStaticNode(extclient))
			}
			extNodesWithStatus := logic.AddStatusToNodes(ctx, extNodes, true)
			for i, extNode := range extNodesWithStatus {
				// most reports don't change the status; skip the write then
				if extNode.StaticNode.Status == extNodes[i].StaticNode.Status {
					continue
				}
				if err := logic.SaveExtClient(ctx, &extNode.StaticNode); err != nil {
					slog.Error("failed to update extclient status on update metrics: error saving extclient", "id", extNode.StaticNode.ClientID, "error", err)
				}
			}
		}(ctx, nodeID)
	case models.EgressUpdate:
		e := schema.Egress{ID: hostUpdate.EgressDomain.ID}
		err = e.Get(r.Context())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
			return
		}
		if shouldApplyEgressDomainAnsUpdate(e, hostUpdate.Node.EgressGatewayRanges) {
			domain := strings.TrimSpace(hostUpdate.EgressDomain.Domain)
			if domain != "" {
				logic.SetEgressDomainAnsForDomain(&e, domain, hostUpdate.Node.EgressGatewayRanges)
			} else {
				logic.SetEgressDomainAnsForDomains(&e, logic.ConfiguredDomainsForEgress(e), hostUpdate.Node.EgressGatewayRanges)
			}
			e.Update(r.Context())
		}
		sendPeerUpdate = true
	case models.SignalHost:
		mq.SignalPeer(hostUpdate.Signal)
	case models.DeleteHost:
		go mq.DeleteAndCleanupHost(currentHost)
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		if runPostureChecks {
			_nodes, _ := (&schema.Node{}).ListAll(
				ctx,
				dbtypes.WithFilter("host_id", currentHost.ID.String()),
			)
			for _, _node := range _nodes {
				node := logic.ConvertSchemaNodeToModelsNode(&_node)
				deviceInfo := logic.GetPostureCheckDeviceInfoByNode(ctx, node)
				oldViolations := node.PostureChecksViolations
				node.PostureChecksViolations, node.PostureCheckViolationSeverityLevel = logic.CheckPostureViolations(ctx, deviceInfo, schema.NetworkID(node.Network))
				logic.EmitNewPostureViolationEvents(ctx, oldViolations, node.PostureChecksViolations, deviceInfo, schema.NetworkID(node.Network))
				_node.PostureCheckSeverity = node.PostureCheckViolationSeverityLevel
				_node.PostureCheckLastEvaluationCycleID = uuid.NewString()
				_node.PostureCheckLastEvaluatedAt = time.Now().UTC()

				_violations := make([]schema.PostureCheckViolation, 0, len(node.PostureChecksViolations))
				for _, violation := range node.PostureChecksViolations {
					_violations = append(_violations, schema.PostureCheckViolation{
						EvaluationCycleID: _node.PostureCheckLastEvaluationCycleID,
						TenantID:          _node.TenantID,
						CheckID:           violation.CheckID,
						SubjectID:         _node.ID,
						SubjectType:       schema.PostureCheckSubjectTypeDevice,
						Name:              violation.Name,
						Attribute:         violation.Attribute,
						Message:           violation.Message,
						Severity:          violation.Severity,
						EvaluatedAt:       _node.PostureCheckLastEvaluatedAt,
					})
				}
				_ = _node.UpsertViolations(ctx, _violations)
			}

		}
		if reassignGwClients {
			mq.ReassignAutoAssignedClients(ctx, hostUpdate.Node.ID.String())
		}
		if sendDeletedNodeUpdate {
			_ = mq.PublishDeletedNodePeerUpdate(ctx, nil, &hostUpdate.Node)
		}
		if sendPeerUpdate {
			slog.Debug("host update fallback", "action", hostUpdate.Action, "replacePeers", replacePeers)
			err := mq.PublishPeerUpdate(ctx, replacePeers)
			if err != nil {
				slog.Error("failed to publish peer update", "error", err)
			}
		}
	}(ctx)

	response := models.HostUpdateResponse{Host: *currentHost}
	response.Host.HostPass = "" // do not return stored bcrypt hash to the client
	if len(currentHost.MLKEMCiphertext) > 0 {
		sum := sha256.Sum256(currentHost.MLKEMCiphertext)
		response.MLKEMCiphertextSHA256 = sum[:]
	}
	logic.ReturnSuccessResponseWithJson(w, r, response, "updated host data")
}

func ensureHostOwnsNode(r *http.Request, host *schema.Host, nodeID string) (models.Node, *models.ErrorResponse) {
	node, err := logic.GetNodeByID(nodeID)
	if err != nil {
		errResp := logic.FormatError(fmt.Errorf("failed to get node: %w", err), logic.BadReq)
		return models.Node{}, &errResp
	}
	if r.Header.Get(hostIDHeader) != logic.MasterUser && node.HostID != host.ID {
		errResp := logic.FormatError(errors.New(logic.Forbidden_Msg), logic.Forbidden)
		return models.Node{}, &errResp
	}
	return node, nil
}

func bindSignalToHost(r *http.Request, host *schema.Host, signal *models.Signal) (models.Node, *models.ErrorResponse) {
	fromNode, errResp := ensureHostOwnsNode(r, host, signal.FromNodeID)
	if errResp != nil {
		return models.Node{}, errResp
	}
	signal.FromHostID = host.ID.String()
	signal.FromHostPubKey = host.PublicKey.String()
	return fromNode, nil
}

func shouldApplyEgressDomainAnsUpdate(e schema.Egress, reportedRanges []string) bool {
	if len(reportedRanges) == 0 {
		return false
	}
	if logic.IsAWSEgressPreset(e.PresetID) && logic.HasEgressDomainAns(e) {
		return false
	}
	return true
}

// @Summary     Deletes a Netclient host from Netmaker server
// @Router      /api/hosts/{hostid} [delete]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       hostid path string true "Host ID"
// @Param       force query bool false "Force delete"
// @Success     200 {object} models.ApiHost
// @Failure     500 {object} models.ErrorResponse
func deleteHost(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	hostIDStr := params["hostid"]
	forceDelete := r.URL.Query().Get("force") == "true"
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	// confirm host exists
	currHost := &schema.Host{
		ID: hostID,
	}
	err = currHost.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to delete a host:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	var hostNodes []models.Node
	for _, nodeID := range currHost.Nodes {
		node, err := logic.GetNodeByID(nodeID)
		if err != nil {
			slog.Error("failed to get node", "nodeid", nodeID, "error", err)
			continue
		}
		hostNodes = append(hostNodes, node)
	}
	if err = logic.RemoveHost(r.Context(), currHost, forceDelete); err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to delete a host:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	for _, node := range hostNodes {
		go mq.PublishMqUpdatesForDeletedNode(ctx, currHost, node, false)
	}
	if servercfg.GetBrokerType() == servercfg.EmqxBrokerType {
		if err := mq.GetEmqxHandler().DeleteEmqxUser(currHost.ID.String()); err != nil {
			slog.Error(
				"failed to remove host credentials from EMQX",
				"id",
				currHost.ID,
				"error",
				err,
			)
		}
	}
	if err = mq.HostUpdate(&models.HostUpdate{
		Action: models.DeleteHost,
		Host:   *currHost,
	}); err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			"failed to send delete host update: ",
			currHost.ID.String(),
			err.Error(),
		)
	}
	// delete if any pending reqs
	(&schema.PendingHost{
		HostID: currHost.ID.String(),
	}).DeleteAllPendingHosts(r.Context())
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Delete,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   currHost.ID.String(),
			Name: currHost.Name,
			Type: schema.DeviceSub,
		},
		Origin: schema.Dashboard,
		Diff: models.Diff{
			Old: currHost,
			New: nil,
		},
	})
	apiHostData := models.NewApiHostFromSchemaHost(currHost, true)
	logger.Log(2, r.Header.Get("user"), "removed host", currHost.Name)
	logic.ReturnSuccessResponseWithJson(w, r, apiHostData, "deleted host "+currHost.Name)
}

// @Summary     Fetches a Netclient host from Netmaker server
// @Router      /api/hosts/{hostid} [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       hostid path string true "Host ID"
// @Success     200 {object} models.ApiHost
// @Failure     500 {object} models.ErrorResponse
func getHost(w http.ResponseWriter, r *http.Request) {
	hostIDStr := mux.Vars(r)["hostid"]
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to fetch a host:", err.Error())

		apiErr := logic.Internal
		if errors.Is(err, gorm.ErrRecordNotFound) {
			apiErr = logic.NotFound
		}

		logic.ReturnErrorResponse(w, r, logic.FormatError(err, apiErr))
		return
	}
	apiHostData := models.NewApiHostFromSchemaHost(host, true)
	logic.ReturnSuccessResponseWithJson(w, r, apiHostData, "fetched host "+host.Name)
}

// @Summary     Bulk delete hosts
// @Router      /api/v1/hosts/bulk [delete]
// @Tags        Hosts
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.BulkDeleteRequest true "List of host IDs to delete"
// @Success     202 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
func bulkDeleteHosts(w http.ResponseWriter, r *http.Request) {
	var req models.BulkDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid request body: %w", err), logic.BadReq))
		return
	}
	if len(req.IDs) == 0 {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("no host IDs provided"), logic.BadReq))
		return
	}
	if logic.IsAPIKeyAuth(r.Context()) {
		for _, idStr := range req.IDs {
			if !logic.HostInAPIKeyScope(r.Context(), idStr, schema.APIKeyPermissionModify) {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New(logic.Forbidden_Msg), logic.Forbidden))
				return
			}
		}
	}
	user := r.Header.Get("user")
	logic.ReturnAcceptedResponse(w, r, fmt.Sprintf("bulk delete of %d host(s) accepted", len(req.IDs)))

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		deleted := 0
		for _, idStr := range req.IDs {
			hostID, err := uuid.Parse(idStr)
			if err != nil {
				slog.Debug("bulk host delete: invalid host id", "id", idStr)
				continue
			}
			currHost := &schema.Host{ID: hostID}
			if err = currHost.Get(ctx); err != nil {
				slog.Debug("bulk host delete: host not found", "id", idStr, "error", err)
				continue
			}
			var hostNodes []models.Node
			for _, nodeID := range currHost.Nodes {
				node, err := logic.GetNodeByID(nodeID)
				if err != nil {
					slog.Debug("bulk host delete: failed to get node", "nodeid", nodeID, "error", err)
					continue
				}
				hostNodes = append(hostNodes, node)
			}
			if err = logic.RemoveHost(ctx, currHost, true); err != nil {
				slog.Debug("bulk host delete: failed to remove host", "id", idStr, "error", err)
				continue
			}
			for _, node := range hostNodes {
				go mq.PublishMqUpdatesForDeletedNode(ctx, currHost, node, false)
			}
			if servercfg.GetBrokerType() == servercfg.EmqxBrokerType {
				if err := mq.GetEmqxHandler().DeleteEmqxUser(currHost.ID.String()); err != nil {
					slog.Debug("bulk host delete: failed to remove EMQX credentials", "id", currHost.ID, "error", err)
				}
			}
			if err = mq.HostUpdate(&models.HostUpdate{
				Action: models.DeleteHost,
				Host:   *currHost,
			}); err != nil {
				slog.Debug("bulk host delete: failed to send host update", "id", currHost.ID, "error", err)
			}
			(&schema.PendingHost{HostID: currHost.ID.String()}).DeleteAllPendingHosts(ctx)
			logic.LogEvent(ctx, &models.Event{
				Action: schema.Delete,
				Source: models.Subject{
					ID:   user,
					Name: user,
					Type: schema.UserSub,
				},
				TriggeredBy: user,
				Target: models.Subject{
					ID:   currHost.ID.String(),
					Name: currHost.Name,
					Type: schema.DeviceSub,
				},
				Origin: schema.Dashboard,
				Diff:   models.Diff{Old: currHost, New: nil},
			})
			logger.Log(2, user, "removed host", currHost.Name)
			deleted++
		}
		if deleted > 0 {
			if err := mq.PublishPeerUpdate(ctx, false); err != nil {
				slog.Error("bulk host delete: failed to publish peer update", "error", err)
			}
		}
		slog.Info("bulk host delete completed", "deleted", deleted, "total", len(req.IDs))
	}(ctx)
}

// @Summary     To Add Host To Network
// @Router      /api/hosts/{hostid}/networks/{network} [post]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Param       network path string true "Network name"
// @Success     200 {string} string "OK"
// @Failure     500 {object} models.ErrorResponse
func addHostToNetwork(w http.ResponseWriter, r *http.Request) {
	// api keys cannot add hosts to networks.
	if logic.IsAPIKeyAuth(r.Context()) {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New(logic.Forbidden_Msg), logic.Forbidden))
		return
	}

	var params = mux.Vars(r)
	hostIDStr := params["hostid"]
	networkID := params["network"]
	if hostIDStr == "" || networkID == "" {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("hostid or network cannot be empty"), logic.BadReq),
		)
		return
	}
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}

	// confirm host exists
	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to find host:", hostIDStr, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	network := &schema.Network{
		Name: networkID,
	}
	err = network.Get(r.Context())
	if err != nil {
		err = fmt.Errorf("failed to add host (%s) to network (%s): error getting network: %v", hostID, networkID, err)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	if logic.DoesHostExistInTheNetworkAlready(host, network) {
		err = fmt.Errorf("failed to add host (%s) to network (%s): host already in network", hostID, networkID)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	if logic.IsUserOwnedHost(host) {
		err = errors.New("user-registered devices can only join networks from the user device dashboard")
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}

	violations, _ := logic.CheckPostureViolationsForHost(r.Context(), host, nil, schema.NetworkID(networkID), true)
	if len(violations) > 0 {
		logic.EmitNewPostureViolationEvents(r.Context(), nil, violations, models.PostureCheckDeviceInfo{HostID: host.ID.String()}, schema.NetworkID(networkID))
		logic.ReturnErrorResponseWithJson(w, r, violations, logic.FormatError(errors.New("posture check violations"), logic.BadReq))
		return
	}

	_, err = orchestrator.GetRepository().NodeOrchestrator().CreateNode(r.Context(), host, network)
	if err != nil {
		err = fmt.Errorf("failed to add host (%s) to network (%s): error creating node: %v", hostID, networkID, err)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	logger.Log(
		2,
		r.Header.Get("user"),
		fmt.Sprintf("added host %s to network %s", host.Name, networkID),
	)
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.JoinHostToNet,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   host.ID.String(),
			Name: host.Name,
			Type: schema.DeviceSub,
		},
		NetworkID: schema.NetworkID(networkID),
		Origin:    schema.Dashboard,
	})
	w.WriteHeader(http.StatusOK)
}

// @Summary     To Remove Host from Network
// @Router      /api/hosts/{hostid}/networks/{network} [delete]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Param       network path string true "Network name"
// @Param       force query bool false "Force delete"
// @Success     200 {string} string "OK"
// @Failure     500 {object} models.ErrorResponse
func deleteHostFromNetwork(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	hostIDStr := params["hostid"]
	network := params["network"]
	forceDelete := r.URL.Query().Get("force") == "true"
	if hostIDStr == "" || network == "" {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("hostid or network cannot be empty"), "badrequest"),
		)
		return
	}
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	// confirm host exists
	currHost := &schema.Host{
		ID: hostID,
	}
	err = currHost.Get(r.Context())
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// check if there is any daemon nodes that needs to be deleted
			node, err := logic.GetNodeByHostRef(r.Context(), hostIDStr, network)
			if err != nil {
				slog.Error(
					"couldn't get node for host",
					"hostid",
					hostIDStr,
					"network",
					network,
					"error",
					err,
				)
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
				return
			}
			if err = logic.DeleteNodeByID(r.Context(), &node); err != nil {
				slog.Error("failed to force delete daemon node",
					"nodeid", node.ID.String(), "hostid", hostIDStr, "network", network, "error", err)
				logic.ReturnErrorResponse(
					w,
					r,
					logic.FormatError(
						fmt.Errorf("failed to force delete daemon node: %s", err.Error()),
						"internal",
					),
				)
				return
			}
			logic.ReturnSuccessResponse(w, r, "force deleted daemon node successfully")
			return
		}

		logger.Log(0, r.Header.Get("user"), "failed to find host:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	node, err := logic.UpdateHostNetwork(currHost, network, false)
	if err != nil {
		if node == nil && forceDelete {
			// force cleanup the node
			node, err := logic.GetNodeByHostRef(r.Context(), hostIDStr, network)
			if err != nil {
				slog.Error(
					"couldn't get node for host",
					"hostid",
					hostIDStr,
					"network",
					network,
					"error",
					err,
				)
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
				return
			}
			if err = logic.DeleteNodeByID(r.Context(), &node); err != nil {
				slog.Error("failed to force delete daemon node",
					"nodeid", node.ID.String(), "hostid", hostIDStr, "network", network, "error", err)
				logic.ReturnErrorResponse(
					w,
					r,
					logic.FormatError(
						fmt.Errorf("failed to force delete daemon node: %s", err.Error()),
						"internal",
					),
				)
				return
			}
			logic.ReturnSuccessResponse(w, r, "force deleted daemon node successfully")
			return
		}
		logger.Log(
			0,
			r.Header.Get("user"),
			"failed to remove host from network:",
			hostIDStr,
			network,
			err.Error(),
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	logger.Log(1, "deleting node", node.ID.String(), "from host", currHost.Name)
	if err := logic.DeleteNode(r.Context(), node, forceDelete); err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(fmt.Errorf("failed to delete node"), "internal"),
		)
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		mq.PublishMqUpdatesForDeletedNode(ctx, nil, *node, true)
	}(ctx)
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.RemoveHostFromNet,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   currHost.ID.String(),
			Name: currHost.Name,
			Type: schema.DeviceSub,
		},
		NetworkID: schema.NetworkID(network),
		Origin:    schema.Dashboard,
	})
	logger.Log(
		2,
		r.Header.Get("user"),
		fmt.Sprintf("removed host %s from network %s", currHost.Name, network),
	)
	w.WriteHeader(http.StatusOK)
}

// @Summary     To Fetch Auth Token for a Host
// @Router      /api/hosts/adm/authenticate [post]
// @Tags        Auth
// @Accept      json
// @Produce     json
// @Param       body body models.AuthParams true "Authentication parameters"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     401 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func authenticateHost(response http.ResponseWriter, request *http.Request) {
	var authRequest models.AuthParams
	var errorResponse = models.ErrorResponse{
		Code: http.StatusInternalServerError, Message: "W1R3: It's not you it's me.",
	}

	decoder := json.NewDecoder(request.Body)
	decoderErr := decoder.Decode(&authRequest)
	defer request.Body.Close()

	if decoderErr != nil {
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = decoderErr.Error()
		logger.Log(0, request.Header.Get("user"), "error decoding request body: ",
			decoderErr.Error())
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}
	errorResponse.Code = http.StatusBadRequest
	if authRequest.ID == "" {
		errorResponse.Message = "W1R3: ID can't be empty"
		logger.Log(0, request.Header.Get("user"), errorResponse.Message)
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	} else if authRequest.Password == "" {
		errorResponse.Message = "W1R3: Password can't be empty"
		logger.Log(0, request.Header.Get("user"), errorResponse.Message)
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}
	hostID, err := uuid.Parse(authRequest.ID)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(response, request, logic.FormatError(err, logic.BadReq))
		return
	}

	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(request.Context())
	if err != nil {
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			errorResponse.Code = http.StatusInternalServerError
			errorResponse.Message = "failed to retrieve host"
		}
		logger.Log(0, request.Header.Get("user"),
			"error retrieving host: ", authRequest.ID, err.Error())
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}
	if logic.IsUserOwnedHost(host) {
		errorResponse.Code = http.StatusUnauthorized
		errorResponse.Message = "user session required"
		logger.Log(0, request.Header.Get("user"),
			"rejecting host-password auth for user-owned device:", authRequest.ID)
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}
	err = bcrypt.CompareHashAndPassword([]byte(host.HostPass), []byte(authRequest.Password))
	if err != nil {
		errorResponse.Code = http.StatusUnauthorized
		errorResponse.Message = "unauthorized"
		logger.Log(0, request.Header.Get("user"),
			"error validating user password: ", err.Error())
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}

	tokenString, err := logic.CreateJWT(authRequest.ID, authRequest.MacAddress, "")
	if tokenString == "" {
		errorResponse.Code = http.StatusInternalServerError
		errorResponse.Message = "failed to create token"
		logger.Log(0, request.Header.Get("user"),
			fmt.Sprintf("%s: %v", errorResponse.Message, err))
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}

	var successResponse = models.SuccessResponse{
		Code:    http.StatusOK,
		Message: "W1R3: Host " + authRequest.ID + " Authorized",
		Response: models.SuccessfulLoginResponse{
			AuthToken: tokenString,
			ID:        authRequest.ID,
		},
	}
	successJSONResponse, jsonError := json.Marshal(successResponse)

	if jsonError != nil {
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		logger.Log(0, request.Header.Get("user"),
			"error marshalling resp: ", err.Error())
		logic.ReturnErrorResponse(response, request, errorResponse)
		return
	}
	go func() {
		// Create EMQX creds
		if servercfg.GetBrokerType() == servercfg.EmqxBrokerType {
			if err := mq.GetEmqxHandler().CreateEmqxUser(host.ID.String(), authRequest.Password); err != nil {
				slog.Error("failed to create host credentials for EMQX: ", err.Error())
			}
		}
	}()

	response.WriteHeader(http.StatusOK)
	response.Header().Set("Content-Type", "application/json")
	response.Write(successJSONResponse)
}

// @Summary     Send signal to peer
// @Router      /api/v1/host/{hostid}/signalpeer [post]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Param       body body models.Signal true "Signal data"
// @Success     200 {object} models.Signal
// @Failure     400 {object} models.ErrorResponse
func signalPeer(w http.ResponseWriter, r *http.Request) {
	var params = mux.Vars(r)
	hostIDStr := params["hostid"]
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	// confirm host exists
	currentHost := &schema.Host{
		ID: hostID,
	}
	err = currentHost.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get host:", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	var signal models.Signal
	w.Header().Set("Content-Type", "application/json")
	err = json.NewDecoder(r.Body).Decode(&signal)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if signal.ToHostPubKey == "" {
		msg := "insufficient data to signal peer"
		logger.Log(0, r.Header.Get("user"), msg)
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New(msg), "badrequest"))
		return
	}
	fromNode, errResp := bindSignalToHost(r, currentHost, &signal)
	if errResp != nil {
		logic.ReturnErrorResponse(w, r, *errResp)
		return
	}
	if isPQCSignalAction(signal.Action) {
		if signal.Payload == "" {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("pqc signal payload is required"), logic.BadReq))
			return
		}
		if len(signal.Payload) > pqcSignalPayloadMax {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("pqc signal payload is too large"), logic.BadReq))
			return
		}
	}
	toNode, err := logic.GetNodeByID(signal.ToNodeID)
	if err != nil || toNode.Network != fromNode.Network || toNode.HostID.String() != signal.ToHostID {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("peer node is not reachable from the signalling node"), logic.Forbidden))
		return
	}
	signal.IsPro = servercfg.IsPro
	// bind the sender identity to the authenticated host rather than trusting the request body
	signal.FromHostID = currentHost.ID.String()
	signal.FromHostPubKey = currentHost.PublicKey.String()

	toHostID, err := uuid.Parse(signal.ToHostID)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	peerHost := &schema.Host{
		ID: toHostID,
	}
	err = peerHost.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("failed to signal, peer not found"), "badrequest"),
		)
		return
	}
	// the target host must share a network with the authenticated sender
	if !logic.HostsShareNetwork(r.Context(), currentHost.ID.String(), peerHost.ID.String()) {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("failed to signal, peer not found"), "badrequest"),
		)
		return
	}
	if isPQCSignalAction(signal.Action) {
		if !allowPQCSignal(currentHost.ID.String(), peerHost.ID.String()) {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("pqc signal rate limit exceeded"), logic.BadReq))
			return
		}
	}
	err = mq.HostUpdate(&models.HostUpdate{
		Action: models.SignalHost,
		Host:   *peerHost,
		Signal: signal,
	})
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(
				errors.New("failed to publish signal to peer: "+err.Error()),
				"badrequest",
			),
		)
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(signal)
}

// @Summary     Update keys for all hosts
// @Router      /api/hosts/keys [put]
// @Tags        Hosts
// @Security    oauth
// @Success     200 {string} string "OK"
// @Failure     400 {object} models.ErrorResponse
func updateAllKeys(w http.ResponseWriter, r *http.Request) {
	var errorResponse = models.ErrorResponse{}
	w.Header().Set("Content-Type", "application/json")
	hosts, err := (&schema.Host{}).ListAll(r.Context())
	if err != nil {
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		logger.Log(0, r.Header.Get("user"),
			"error retrieving hosts ", err.Error())
		logic.ReturnErrorResponse(w, r, errorResponse)
		return
	}
	if logic.IsAPIKeyAuth(r.Context()) {
		filtered := hosts[:0]
		for _, host := range hosts {
			if logic.HostInAPIKeyScope(r.Context(), host.ID.String(), schema.APIKeyPermissionModify) {
				filtered = append(filtered, host)
			}
		}
		hosts = filtered
	}
	go func() {
		hostUpdate := models.HostUpdate{}
		hostUpdate.Action = models.UpdateKeys
		for _, host := range hosts {
			hostUpdate.Host = host
			logger.Log(2, "updating host", host.ID.String(), " for a key update")
			if err = mq.HostUpdate(&hostUpdate); err != nil {
				logger.Log(
					0,
					"failed to send update to node during a network wide key update",
					host.ID.String(),
					err.Error(),
				)
			}
		}
	}()
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.RefreshAllKeys,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   "All Devices",
			Name: "All Devices",
			Type: schema.DeviceSub,
		},
		Origin: schema.Dashboard,
	})
	logger.Log(2, r.Header.Get("user"), "updated keys for all hosts")
	w.WriteHeader(http.StatusOK)
}

// @Summary     Update keys for a host
// @Router      /api/hosts/{hostid}/keys [put]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Success     200 {string} string "OK"
// @Failure     400 {object} models.ErrorResponse
func updateKeys(w http.ResponseWriter, r *http.Request) {
	var errorResponse = models.ErrorResponse{}
	w.Header().Set("Content-Type", "application/json")
	var params = mux.Vars(r)
	hostIDStr := params["hostid"]
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		logger.Log(0, "failed to retrieve host", hostIDStr, err.Error())
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		logger.Log(0, r.Header.Get("user"),
			"error retrieving hosts ", err.Error())
		logic.ReturnErrorResponse(w, r, errorResponse)
		return
	}
	go func() {
		hostUpdate := models.HostUpdate{
			Action: models.UpdateKeys,
			Host:   *host,
		}
		if err = mq.HostUpdate(&hostUpdate); err != nil {
			logger.Log(0, "failed to send host key update", host.ID.String(), err.Error())
		}
	}()
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.RefreshKey,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   host.ID.String(),
			Name: host.Name,
			Type: schema.DeviceSub,
		},
		Origin: schema.Dashboard,
	})
	logger.Log(2, r.Header.Get("user"), "updated key on host", host.Name)
	w.WriteHeader(http.StatusOK)
}

// @Summary     Requests all the hosts to pull
// @Router      /api/hosts/sync [post]
// @Tags        Hosts
// @Security    oauth
// @Success     200 {string} string "sync all hosts request received"
func syncHosts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	user := r.Header.Get("user")

	err := mq.PublishPeerUpdate(r.Context(), true)
	if err != nil {
		slog.Error("failed to request hosts to sync", "user", user, "error", err)
	}

	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.SyncAll,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   "All Devices",
			Name: "All Devices",
			Type: schema.DeviceSub,
		},
		Origin: schema.Dashboard,
	})
	slog.Info("sync all hosts request received", "user", user)
	logic.ReturnSuccessResponse(w, r, "sync all hosts request received")
}

// @Summary     Requests a host to pull
// @Router      /api/hosts/{hostid}/sync [post]
// @Tags        Hosts
// @Security    oauth
// @Param       hostid path string true "Host ID"
// @Success     200 {string} string "OK"
// @Failure     400 {object} models.ErrorResponse
func syncHost(w http.ResponseWriter, r *http.Request) {
	hostIDStr := mux.Vars(r)["hostid"]

	var errorResponse = models.ErrorResponse{}
	w.Header().Set("Content-Type", "application/json")
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		slog.Error("failed to retrieve host", "user", r.Header.Get("user"), "error", err)
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		logic.ReturnErrorResponse(w, r, errorResponse)
		return
	}

	go func() {
		hostUpdate := models.HostUpdate{
			Action: models.RequestPull,
			Host:   *host,
		}
		if err = mq.HostUpdate(&hostUpdate); err != nil {
			slog.Error("failed to send host pull request", "host", host.ID.String(), "error", err)
		}
	}()
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Sync,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   host.ID.String(),
			Name: host.Name,
			Type: schema.DeviceSub,
		},
		Origin: schema.Dashboard,
	})
	slog.Info("requested host pull", "user", r.Header.Get("user"), "host", host.ID.String())
	w.WriteHeader(http.StatusOK)
}

func delEmqxHosts(w http.ResponseWriter, r *http.Request) {
	currentHosts, err := (&schema.Host{}).ListAll(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to fetch hosts: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	for _, host := range currentHosts {
		// delete EMQX credentials for host
		if err := mq.GetEmqxHandler().DeleteEmqxUser(host.ID.String()); err != nil {
			slog.Error("failed to remove host credentials from EMQX", "id", host.ID, "error", err)
		}
	}
	err = mq.GetEmqxHandler().DeleteEmqxUser(servercfg.GetMqUserName())
	if err != nil {
		slog.Error(
			"failed to remove server credentials from EMQX",
			"user",
			servercfg.GetMqUserName(),
			"error",
			err,
		)
	}
	logic.ReturnSuccessResponse(w, r, "deleted hosts data on emqx")
}

// @Summary     Fetches host peerinfo
// @Router      /api/v1/host/{hostid}/peer_info [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       hostid path string true "Host ID"
// @Success     200 {object} models.HostPeerInfo
// @Failure     500 {object} models.ErrorResponse
func getHostPeerInfo(w http.ResponseWriter, r *http.Request) {
	hostIDStr := mux.Vars(r)["hostid"]
	var errorResponse = models.ErrorResponse{}
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		slog.Error("failed to retrieve host", "error", err)
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		logic.ReturnErrorResponse(w, r, errorResponse)
		return
	}
	peerInfo, err := logic.GetHostPeerInfo(r.Context(), host)
	if err != nil {
		slog.Error("failed to retrieve host peerinfo", "error", err)
		errorResponse.Code = http.StatusBadRequest
		errorResponse.Message = err.Error()
		logic.ReturnErrorResponse(w, r, errorResponse)
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, peerInfo, "fetched host peer info")
}

// @Summary     Get the host's last-evaluated posture status
// @Router      /api/v1/host/{hostid}/posture_status [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       hostid path string true "Host ID"
// @Success     200 {object} models.HostPostureStatus
// @Failure     400 {object} models.ErrorResponse
func getHostPostureStatus(w http.ResponseWriter, r *http.Request) {
	hostIDStr := mux.Vars(r)["hostid"]
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("failed to parse host id: %w", err), logic.BadReq))
		return
	}

	host := &schema.Host{ID: hostID}
	if err := host.Get(r.Context()); err != nil {
		logic.ReturnErrorResponse(w, r, models.ErrorResponse{Code: http.StatusBadRequest, Message: err.Error()})
		return
	}

	if strings.Contains(r.URL.Path, "/posture_status/ui") {
		if err := logic.CheckUIHostReadAccess(r, host); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
			return
		}
	}

	resp := models.HostPostureStatus{
		HostID:   hostIDStr,
		Networks: []models.NetworkPostureStatus{},
	}

	// MDM block - best-effort: only populated if an integration is configured and
	// a sync row exists for the host.
	mdmIntg := &schema.Integration{Type: "mdm"}
	if mdmIntegrations, err := mdmIntg.ListByType(r.Context()); err == nil && len(mdmIntegrations) > 0 {
		state := &schema.DeviceMDMState{HostID: hostIDStr, Provider: mdmIntegrations[0].Provider}
		if err := state.Get(r.Context()); err == nil {
			resp.MDM = &models.HostMDMStatus{
				Provider:     state.Provider,
				MatchedBy:    state.MatchedBy,
				Enrolled:     state.Enrolled,
				Compliant:    state.Compliant,
				LastSyncedAt: state.LastSyncedAt,
			}
		} else if errors.Is(err, gorm.ErrRecordNotFound) {
			_ = logic.SyncHostMDMState(r.Context(), hostIDStr)
			err = state.Get(r.Context())
			if err == nil {
				resp.MDM = &models.HostMDMStatus{
					Provider:     state.Provider,
					MatchedBy:    state.MatchedBy,
					Enrolled:     state.Enrolled,
					Compliant:    state.Compliant,
					LastSyncedAt: state.LastSyncedAt,
				}
			}
		}
	}

	edrIntg := &schema.Integration{Type: "edr"}
	if edrIntegrations, err := edrIntg.ListByType(r.Context()); err == nil && len(edrIntegrations) > 0 {
		state := &schema.DeviceEDRState{HostID: hostIDStr, Provider: edrIntegrations[0].Provider}
		err = state.Get(r.Context())
		if errors.Is(err, gorm.ErrRecordNotFound) {
			_ = logic.SyncHostEDRState(r.Context(), hostIDStr)
			err = state.Get(r.Context())
		}
		if err == nil {
			resp.EDR = &models.HostEDRStatus{
				Provider:       state.Provider,
				MatchedBy:      state.MatchedBy,
				AgentInstalled: state.AgentInstalled,
				AgentHealthy:   state.AgentHealthy,
				RiskLevel:      state.RiskLevel,
				LastSyncedAt:   state.LastSyncedAt,
				LastSeenAt:     state.LastSeenAt,
				LastError:      state.LastError,
			}
		} else {
			slog.Warn("failed to retrieve host edr state", "host_id", hostIDStr, "error", err)
		}
	}

	// Per-network status - copy from already-evaluated nodes belonging to the
	// host. No new posture computation happens on this read path (v1).
	// GetHostNodes loads only this host's nodes and includes violation details
	// (unlike GetAllNodes, which skips them for list performance).
	var latest time.Time
	for _, n := range logic.GetHostNodes(host) {
		if n.IsStatic {
			continue
		}
		entry := models.NetworkPostureStatus{
			NetworkID:  n.Network,
			NodeID:     n.ID.String(),
			Severity:   n.PostureCheckViolationSeverityLevel,
			Violations: append([]models.Violation{}, n.PostureChecksViolations...),
		}
		switch {
		case len(entry.Violations) == 0:
			entry.Status = models.PostureStatusPass
		case entry.Severity >= schema.SeverityHigh:
			entry.Status = models.PostureStatusFail
		default:
			entry.Status = models.PostureStatusWarn
		}
		if n.LastEvaluatedAt.After(latest) {
			latest = n.LastEvaluatedAt
		}
		resp.Networks = append(resp.Networks, entry)
	}
	resp.EvaluatedAt = latest

	logic.ReturnSuccessResponseWithJson(w, r, resp, "fetched posture status")
}

// @Summary     List pending hosts in a network
// @Router      /api/v1/pending_hosts [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network ID"
// @Success     200 {array} schema.PendingHost
// @Failure     500 {object} models.ErrorResponse
func getPendingHosts(w http.ResponseWriter, r *http.Request) {
	netID := r.URL.Query().Get("network")
	if netID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network id param is missing"), "badrequest"))
		return
	}
	pendingHosts, err := (&schema.PendingHost{
		Network: netID,
	}).List(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, models.ErrorResponse{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
		return
	}
	tenantID := scope.ID(r.Context())
	visible := make([]schema.PendingHost, 0, len(pendingHosts))
	for i := range pendingHosts {
		hostID, parseErr := uuid.Parse(pendingHosts[i].HostID)
		if parseErr != nil {
			visible = append(visible, pendingHosts[i])
			continue
		}
		host := &schema.Host{ID: hostID}
		if err := host.Get(r.Context()); err == nil {
			if pendingHosts[i].TenantID == "" && host.TenantID != "" && tenantID != "" && host.TenantID != tenantID {
				continue
			}
			pendingHosts[i].OwnerUsername = host.OwnerUsername
		}
		visible = append(visible, pendingHosts[i])
	}
	logger.Log(2, r.Header.Get("user"), "fetched all hosts")
	logic.ReturnSuccessResponseWithJson(w, r, visible, "returned pending hosts in "+netID)
}

// @Summary     List pending hosts in a network (paginated)
// @Router      /api/v2/pending_hosts [get]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network ID"
// @Param       q query string false "Search across host name and owner"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page"
// @Success     200 {object} models.PaginatedResponse
// @Failure     400 {object} models.ErrorResponse
func listPendingHostsPaginated(w http.ResponseWriter, r *http.Request) {
	netID := r.URL.Query().Get("network")
	if netID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network id param is missing"), logic.BadReq))
		return
	}

	err := (&schema.Network{Name: netID}).Get(r.Context())
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network not found"), logic.BadReq))
			return
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if perPage < 1 || perPage > 100 {
		perPage = 10
	}

	search := dbtypes.WithSearchQuery(r.URL.Query().Get("q"), "pending_hosts.hostname", "h.name", "h.owner_username")

	pendingHosts, err := (&schema.PendingHost{Network: netID}).ListByNetwork(
		r.Context(),
		search,
		dbtypes.InDescOrder("pending_hosts.requested_at"),
		dbtypes.WithPagination(page, perPage),
	)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	total, err := (&schema.PendingHost{Network: netID}).CountByNetwork(r.Context(), search)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	resp := models.PaginatedResponse{
		Data:       pendingHosts,
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: max(1, (total+perPage-1)/perPage),
	}

	logic.ReturnSuccessResponseWithJson(w, r, resp, "returned pending hosts in "+netID)
}

// @Summary     Approve pending host in a network
// @Router      /api/v1/pending_hosts/approve/{id} [post]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       id path string true "Pending Host ID"
// @Success     200 {object} models.ApiNode
// @Failure     500 {object} models.ErrorResponse
func approvePendingHost(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	p := &schema.PendingHost{ID: id}
	err := p.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, models.ErrorResponse{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
		return
	}
	netID := r.URL.Query().Get("network")
	if netID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network id param is missing"), logic.BadReq))
		return
	}
	if p.Network != netID {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network mismatch"), logic.BadReq))
		return
	}
	hostID, err := uuid.Parse(p.HostID)
	if err != nil {
		err = fmt.Errorf("failed to parse host id: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	host := &schema.Host{
		ID: hostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, models.ErrorResponse{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
		return
	}

	modelsKey := models.EnrollmentKey{}
	err = json.Unmarshal(p.EnrollmentKey, &modelsKey)
	if err != nil {
		err = fmt.Errorf("failed to unmarshal enrollment key: %v", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	key := logic.SchemaEnrollmentKeyFromModels(modelsKey)

	network := &schema.Network{
		Name: p.Network,
	}
	err = network.Get(r.Context())
	if err != nil {
		err = fmt.Errorf("failed to approve pending host (%s): error getting network (%s): %w", id, p.Network, err)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	if logic.DoesHostExistInTheNetworkAlready(host, network) {
		err = fmt.Errorf("failed to approve pending host (%s): host already in network", hostID)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	keyTags := make(map[models.TagID]struct{})
	for _, tagI := range key.Tags {
		keyTags[models.TagID(tagI)] = struct{}{}
	}

	violations, _ := logic.CheckPostureViolationsForHost(r.Context(), host, keyTags, schema.NetworkID(network.Name), true)
	if len(violations) > 0 {
		logic.EmitNewPostureViolationEvents(r.Context(), nil, violations, models.PostureCheckDeviceInfo{HostID: host.ID.String()}, schema.NetworkID(network.Name))
		err = fmt.Errorf("failed to approve pending host (%s): posture check violations", id)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}

	newNode, err := orchestrator.GetRepository().NodeOrchestrator().CreateNode(r.Context(), host, network, orchestrator.UseKey(key))
	if err != nil {
		err = fmt.Errorf("failed to approve pending host (%s): error creating node: %w", id, err)
		logger.Log(0, err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	p.Delete(r.Context())
	logic.ReturnSuccessResponseWithJson(w, r, logic.ConvertSchemaNodeToApiNode(newNode), "added pending host to "+p.Network)
}

// @Summary     Reject pending host in a network
// @Router      /api/v1/pending_hosts/reject/{id} [post]
// @Tags        Hosts
// @Security    oauth
// @Produce     json
// @Param       id path string true "Pending Host ID"
// @Success     200 {object} schema.PendingHost
// @Failure     500 {object} models.ErrorResponse
func rejectPendingHost(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	p := &schema.PendingHost{ID: id}
	err := p.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, models.ErrorResponse{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
		return
	}
	netID := r.URL.Query().Get("network")
	if netID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network id param is missing"), logic.BadReq))
		return
	}
	if p.Network != netID {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network mismatch"), logic.BadReq))
		return
	}
	err = p.Delete(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, models.ErrorResponse{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		})
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, p, "deleted pending host from "+p.Network)
}

// addDefaultHostToNetworks enrolls a newly-made-default host into every
// existing network it is not already part of, applying the standard default
// host operations for each network.
func addDefaultHostToNetworks(ctx context.Context, host *schema.Host) {
	if logic.IsUserOwnedHost(host) {
		return
	}
	networks, err := (&schema.Network{}).ListAll(ctx)
	if err != nil {
		logger.Log(0, "failed to get networks for default host ops:", err.Error())
		return
	}
	for _, network := range networks {
		if !network.AutoJoin {
			continue
		}

		if logic.DoesHostExistInTheNetworkAlready(host, &network) {
			continue
		}

		violations, _ := logic.CheckPostureViolationsForHost(ctx, host, make(map[models.TagID]struct{}), schema.NetworkID(network.Name), true)
		if len(violations) > 0 {
			logic.EmitNewPostureViolationEvents(ctx, nil, violations, models.PostureCheckDeviceInfo{HostID: host.ID.String()}, schema.NetworkID(network.Name))
			logger.Log(2, "skipping network", network.Name, "for default host", host.Name, ": posture check violations")
			continue
		}

		_, err := orchestrator.GetRepository().NodeOrchestrator().CreateNode(ctx, host, &network, orchestrator.SkipPublishPeerUpdate())
		if err != nil {
			logger.Log(2, "skipping network", network.Name, "for default host", host.Name, ":", err.Error())
			continue
		}
	}
}

// filterAPIHostsByAPIKey keeps hosts whose networks are entirely within the API key scope.
func filterAPIHostsByAPIKey(ctx context.Context, hosts []models.ApiHost) []models.ApiHost {
	filtered := make([]models.ApiHost, 0, len(hosts))
	for _, host := range hosts {
		if logic.HostInAPIKeyScope(ctx, host.ID, schema.APIKeyPermissionRead) {
			filtered = append(filtered, host)
		}
	}
	return filtered
}
