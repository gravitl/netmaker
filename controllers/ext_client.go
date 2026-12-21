package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/orchestrator"
	"github.com/gravitl/netmaker/schema"

	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/scope"
	"github.com/skip2/go-qrcode"
	"golang.org/x/exp/slices"
	"golang.org/x/exp/slog"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"gorm.io/gorm"
)

var extUpdateMutex = &sync.Mutex{}

func extClientHandlers(r *mux.Router) {

	r.HandleFunc("/api/extclients", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getAllExtClients)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/extclients/{network}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getNetworkExtClients)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/extclients/{network}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listNetworkExtClients)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/extclients/{network}/{clientid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(getExtClient)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/extclients/{network}/{clientid}/{type}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(getExtClientConf)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/extclients/{network}/{clientid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(updateExtClient)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/extclients/{network}/{clientid}/static_psk/regenerate", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(regenerateExtClientStaticPSK)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/extclients/{network}/{clientid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(deleteExtClient)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/v1/extclients/{network}/bulk", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(bulkDeleteExtClients)))).
		Methods(http.MethodDelete)
	r.HandleFunc("/api/v1/extclients/{network}/bulk", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(bulkCreateExtClients)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/v1/extclients/{network}/bulk/status", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(bulkUpdateExtClientStatus)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/extclients/{network}/{nodeid}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(createExtClient)))).
		Methods(http.MethodPost)
	// unused API
	//r.HandleFunc("/api/v1/client_conf/{network}", logic.SecurityCheck(false, http.HandlerFunc(getExtClientHAConf))).Methods(http.MethodGet)
}

func checkIngressExists(nodeID string) bool {
	node, err := logic.GetNodeByID(nodeID)
	if err != nil {
		return false
	}
	return node.IsIngressGateway
}

// @Summary     Get all config files associated with network
// @Router      /api/extclients/{network} [get]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Success     200 {array} models.ExtClient
// @Failure     500 {object} models.ErrorResponse
func getNetworkExtClients(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Content-Type", "application/json")

	var extclients []models.ExtClient
	var params = mux.Vars(r)
	network := params["network"]
	extclients, err := logic.GetNetworkExtClients(r.Context(), network)
	if err != nil {
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to get ext clients for network [%s]: %v", network, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	username := r.Header.Get("user")
	if onlyOwnExtClients(r, network) {
		var filtered []models.ExtClient
		for _, ec := range extclients {
			if logic.IsUserAllowedAccessToExtClient(username, ec) {
				filtered = append(filtered, ec)
			}
		}
		extclients = filtered
	}
	logic.AttachExtClientViolations(r.Context(), extclients)
	for i := range extclients {
		logic.RedactExtClientSecrets(&extclients[i])
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(extclients)
}

// onlyOwnExtClients reports whether the requesting user can only see the ext
// clients they own in the network.
func onlyOwnExtClients(r *http.Request, network string) bool {
	if r.Header.Get("ismaster") == "yes" {
		return false
	}
	user := &schema.User{
		Username: r.Header.Get("user"),
	}
	if err := user.GetWithMembership(r.Context()); err != nil {
		return false
	}
	if user.PlatformRoleID == schema.Auditor {
		return false
	}
	userRole := &schema.UserRole{
		Slug: user.PlatformRoleID,
	}
	if err := userRole.GetPlatformRole(r.Context()); err == nil && userRole.TenantGlobalAccess {
		return false
	}
	return user.PlatformRoleID != schema.PlatformUser || !logic.IsNetworkAdmin(r.Context(), user, network)
}

var errBulkExtClientAccessDenied = errors.New("access denied")

func checkBulkExtClientOwnership(r *http.Request, network string, clientIDs []string) ([]models.ExtClient, error) {
	extclients, err := logic.GetNetworkExtClientsByIDs(r.Context(), network, clientIDs)
	if err != nil {
		return nil, err
	}
	if len(extclients) < len(clientIDs) {
		slog.Warn("bulk extclient: some clients not found", "network", network, "requested", len(clientIDs), "found", len(extclients))
	}

	if onlyOwnExtClients(r, network) {
		username := r.Header.Get("user")
		for _, extclient := range extclients {
			if !logic.IsUserAllowedAccessToExtClient(username, extclient) {
				return nil, errBulkExtClientAccessDenied
			}
		}
	}
	return extclients, nil
}

// @Summary     Get a paginated list of config files associated with network
// @Router      /api/v1/extclients/{network} [get]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Page size"
// @Param       enabled query bool false "Filter by enabled state"
// @Param       q query string false "Free text search"
// @Success     200 {object} models.PaginatedResponse{data=[]models.ExtClient}
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func listNetworkExtClients(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	networkName := mux.Vars(r)["network"]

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

	network := &schema.Network{Name: networkName}
	if err := network.Get(r.Context()); err != nil {
		errType := logic.Internal
		if errors.Is(err, gorm.ErrRecordNotFound) {
			errType = logic.BadReq
		}

		err = fmt.Errorf("failed to fetch extclients in network %s: error fetching network: %v", networkName, err)
		logger.Log(0, r.Header.Get("user"), err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}

	table := (&schema.Extclient{}).TableName()

	var filters, options []dbtypes.Option
	filters = append(filters, dbtypes.WithFilter(fmt.Sprintf("%s.network_id", table), network.ID))
	if onlyOwnExtClients(r, networkName) {
		filters = append(filters, dbtypes.WithFilter(fmt.Sprintf("%s.owner_id", table), r.Header.Get("user")))
	}
	if enabledStr := r.URL.Query().Get("enabled"); enabledStr != "" {
		if enabled, err := strconv.ParseBool(enabledStr); err == nil {
			filters = append(filters, dbtypes.WithFilter(fmt.Sprintf("%s.enabled", table), enabled))
		}
	}
	filters = append(filters, dbtypes.WithSearchQuery(
		q,
		fmt.Sprintf("%s.id", table),
		fmt.Sprintf("%s.name", table),
		fmt.Sprintf("%s.address", table),
		fmt.Sprintf("%s.address6", table),
		fmt.Sprintf("%s.device_name", table),
		fmt.Sprintf("%s.owner_id", table),
	))

	options = append(options, filters...)
	options = append(options, dbtypes.InAscOrder(fmt.Sprintf("%s.created_at", table)))
	options = append(options, dbtypes.WithPagination(page, pageSize))

	_extclients, err := (&schema.Extclient{}).ListAll(r.Context(), options...)
	if err != nil {
		err = fmt.Errorf("failed to fetch extclients in network %s: error fetching extclients: %v", networkName, err)
		logger.Log(0, r.Header.Get("user"), err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	extclients := make([]models.ExtClient, 0, len(_extclients))
	withTags := logic.WithTagMembers(r.Context(), schema.TagMemberSubjectTypeExtclient, network.ID)
	for i := range _extclients {
		_extclients[i].Network = network
		extclients = append(extclients, *logic.ConvertSchemaExtclientToModelsExtClientWithContext(r.Context(), &_extclients[i], logic.SkipViolations(), withTags))
	}
	logic.AttachExtClientViolations(r.Context(), extclients)

	for i := range extclients {
		staticNode := logic.AddStatusToNodes(r.Context(), []models.Node{models.ConvertToStaticNode(extclients[i])}, true)[0]
		extclients[i].Status = staticNode.StaticNode.Status
		if err := logic.SaveExtClient(r.Context(), &extclients[i]); err != nil {
			slog.Error("failed to persist extclient status", "id", extclients[i].ClientID, "error", err)
		}
		logic.RedactExtClientSecrets(&extclients[i])
	}

	logger.Log(2, r.Header.Get("user"), "fetched extclients in network", networkName)

	total, err := (&schema.Extclient{}).Count(r.Context(), filters...)
	if err != nil {
		err = fmt.Errorf("failed to fetch extclients in network %s: error constructing page: %v", networkName, err)
		logger.Log(0, r.Header.Get("user"), err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	totalPages := (total + pageSize - 1) / pageSize
	if totalPages == 0 {
		totalPages = 1
	}

	response := models.PaginatedResponse{
		Data:       extclients,
		Page:       page,
		PerPage:    pageSize,
		Total:      total,
		TotalPages: totalPages,
	}

	logic.ReturnSuccessResponseWithJson(w, r, response, "fetched network extclients")
}

// @Summary     Fetch all config files across all networks
// @Router      /api/extclients [get]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Success     200 {array} models.ExtClient
// @Failure     500 {object} models.ErrorResponse
func getAllExtClients(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Content-Type", "application/json")

	clients, err := logic.GetAllExtClients(r.Context())
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		logger.Log(0, "failed to get all extclients: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	if logic.IsAPIKeyAuth(r.Context()) {
		filtered := clients[:0]
		for _, client := range clients {
			if logic.APIKeyHasNetworkAccess(r.Context(), client.Network, schema.APIKeyPermissionRead) {
				filtered = append(filtered, client)
			}
		}
		clients = filtered
	}
	logic.AttachExtClientViolations(r.Context(), clients)
	for i := range clients {
		logic.RedactExtClientSecrets(&clients[i])
	}
	logic.SortExtClient(clients[:])
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(clients)
}

// @Summary     Get an individual config file
// @Router      /api/extclients/{network}/{clientid} [get]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       clientid path string true "Client ID (uuid) or name"
// @Success     200 {object} models.ExtClient
// @Failure     500 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func getExtClient(w http.ResponseWriter, r *http.Request) {
	// set header.
	w.Header().Set("Content-Type", "application/json")

	var params = mux.Vars(r)

	clientid := params["clientid"]
	network := params["network"]
	client, err := logic.GetExtClient(r.Context(), clientid, network)
	if err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			fmt.Sprintf("failed to get extclient for [%s] on network [%s]: %v",
				clientid, network, err),
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	gwNode, err := logic.GetNodeByID(client.IngressGatewayID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	logic.SetDNSOnWgConfig(&gwNode, &client)
	client.AllowedIPs = logic.GetExtclientAllowedIPs(r.Context(), client)
	logic.RedactExtClientSecrets(&client)

	caller := r.Header.Get("user")
	if r.Header.Get("ismaster") != "yes" && client.OwnerID != caller {
		callerUser := &schema.User{Username: caller}
		err = callerUser.GetWithMembership(r.Context())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}

		if !logic.IsNetworkAdmin(r.Context(), callerUser, network) {
			client.PrivateKey = ""
		}
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(client)
}

// @Summary     Get config file configuration
// @Router      /api/extclients/{network}/{clientid}/{type} [get]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       clientid path string true "Client ID (uuid) or name"
// @Param       type path string true "Config type (qr or file)"
// @Param       preferredip query string false "Preferred endpoint IP"
// @Success     200 {object} models.ExtClient
// @Failure     500 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func getExtClientConf(w http.ResponseWriter, r *http.Request) {
	// set header.
	w.Header().Set("Content-Type", "application/json")

	var params = mux.Vars(r)
	clientid := params["clientid"]
	networkid := params["network"]
	client, err := logic.GetExtClient(r.Context(), clientid, networkid)
	if err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			fmt.Sprintf("failed to get extclient for [%s] on network [%s]: %v",
				clientid, networkid, err),
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	username := r.Header.Get("user")
	if r.Header.Get("ismaster") != "yes" {
		user := &schema.User{
			Username: username,
		}
		err := user.GetWithMembership(r.Context())
		if err == nil {
			if user.PlatformRoleID != schema.SuperAdminRole &&
				user.PlatformRoleID != schema.AdminRole &&
				!(user.PlatformRoleID == schema.PlatformUser && logic.IsNetworkAdmin(r.Context(), user, networkid)) &&
				user.Username != client.OwnerID {
				err = fmt.Errorf("access denied")
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
				return
			}
		}
	}

	gwnode, err := logic.GetNodeByID(client.IngressGatewayID)
	if err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			fmt.Sprintf(
				"failed to get ingress gateway node [%s] info: %v",
				client.IngressGatewayID,
				err,
			),
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	eli, _ := (&schema.Egress{Network: gwnode.Network}).ListByNetwork(r.Context())
	acls := logic.ListNetworkAccessAcls(r.Context(), schema.NetworkID(client.Network))
	logic.GetNodeEgressInfo(&gwnode, eli, acls)
	host := &schema.Host{
		ID: gwnode.HostID,
	}
	err = host.Get(r.Context())
	if err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			fmt.Sprintf(
				"failed to get host for ingress gateway node [%s] info: %v",
				client.IngressGatewayID,
				err,
			),
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	network := &schema.Network{Name: client.Network}
	err = network.Get(r.Context())
	if err != nil {
		logger.Log(
			1,
			r.Header.Get("user"),
			"Could not retrieve Ingress Gateway Network",
			client.Network,
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	preferredIp := strings.TrimSpace(r.URL.Query().Get("preferredip"))
	if preferredIp != "" {
		allowedPreferredIps := []string{}
		for i := range gwnode.AdditionalRagIps {
			allowedPreferredIps = append(allowedPreferredIps, gwnode.AdditionalRagIps[i].String())
		}
		allowedPreferredIps = append(allowedPreferredIps, host.EndpointIP.String())
		allowedPreferredIps = append(allowedPreferredIps, host.EndpointIPv6.String())
		if !slices.Contains(allowedPreferredIps, preferredIp) {
			slog.Warn(
				"preferred endpoint ip is not associated with the RAG. proceeding with preferred ip",
				"preferred ip",
				preferredIp,
			)
			logic.ReturnErrorResponse(
				w,
				r,
				logic.FormatError(
					errors.New("preferred endpoint ip is not associated with the RAG"),
					"badrequest",
				),
			)
			return
		}
		if net.ParseIP(preferredIp).To4() == nil {
			preferredIp = fmt.Sprintf("[%s]", preferredIp)
		}
	}

	addrString := client.Address
	if addrString != "" {
		addrString += "/32"
	}
	if client.Address6 != "" {
		if addrString != "" {
			addrString += ","
		}
		addrString += client.Address6 + "/128"
	}

	keepalive := ""
	if host.PersistentKeepalive != 0 {
		keepalive = fmt.Sprintf("PersistentKeepalive = %d", int(host.PersistentKeepalive.Seconds()))
	}

	gwendpoint := ""
	if preferredIp == "" {
		if host.EndpointIP.To4() == nil {
			gwendpoint = fmt.Sprintf("[%s]:%d", host.EndpointIPv6.String(), host.ListenPort)
		} else {
			gwendpoint = fmt.Sprintf("%s:%d", host.EndpointIP.String(), host.ListenPort)
		}
	} else {
		gwendpoint = fmt.Sprintf("%s:%d", preferredIp, host.ListenPort)
	}

	var newAllowedIPs string
	if logic.ExtClientUsesInternetEgress(client, gwnode) {
		egressrange := "0.0.0.0/0"
		if gwnode.Address6.IP != nil && client.Address6 != "" {
			egressrange += "," + "::/0"
		}
		newAllowedIPs = egressrange
	} else {
		newAllowedIPs = network.AddressRange
		if newAllowedIPs != "" && network.AddressRange6 != "" {
			newAllowedIPs += ","
		}
		if network.AddressRange6 != "" {
			newAllowedIPs += network.AddressRange6
		}
		if client.IncludesNetworkEgressRanges() {
			if egressGatewayRanges, err := logic.GetEgressRangesOnNetwork(r.Context(), &client); err == nil {
				for _, egressGatewayRange := range egressGatewayRanges {
					newAllowedIPs += "," + egressGatewayRange
				}
			}
		}
	}
	logic.SetDNSOnWgConfig(&gwnode, &client)
	defaultDNS := ""
	if client.DNS != "" {
		defaultDNS = "DNS = " + client.DNS
	}

	defaultMTU := 1420
	if host.MTU != 0 {
		defaultMTU = host.MTU
	}

	postUp := strings.Builder{}
	if client.PostUp != "" && params["type"] != "qr" {
		for _, loc := range strings.Split(client.PostUp, "\n") {
			postUp.WriteString(fmt.Sprintf("PostUp = %s\n", loc))
		}
	}

	postDown := strings.Builder{}
	if client.PostDown != "" && params["type"] != "qr" {
		for _, loc := range strings.Split(client.PostDown, "\n") {
			postDown.WriteString(fmt.Sprintf("PostDown = %s\n", loc))
		}
	}

	pskLine := ""
	if pskB64, err := logic.ExtClientStaticPSKBase64(r.Context(), &client); err != nil {
		slog.Error("failed to open static PSK for extclient conf", "client", client.ClientID, "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	} else if pskB64 != "" {
		pskLine = fmt.Sprintf("PresharedKey = %s\n", pskB64)
	}

	config := fmt.Sprintf(`[Interface]
Address = %s
PrivateKey = %s
MTU = %d
%s
%s
%s

[Peer]
PublicKey = %s
%sAllowedIPs = %s
Endpoint = %s
%s

`, addrString,
		client.PrivateKey,
		defaultMTU,
		defaultDNS,
		postUp.String(),
		postDown.String(),
		host.PublicKey,
		pskLine,
		newAllowedIPs,
		gwendpoint,
		keepalive,
	)

	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Sync,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   client.ID,
			Name: client.ClientID,
			Type: schema.DeviceSub,
			Info: map[string]any{
				"action":             "extclient_config_download",
				"config_type":        params["type"],
				"enable_static_pqc":  client.EnableStaticPQC,
				"static_psk_version": client.StaticPSKVersion,
			},
		},
		NetworkID: schema.NetworkID(client.Network),
		Origin:    schema.Dashboard,
	})

	if params["type"] == "qr" {
		bytes, err := qrcode.Encode(config, qrcode.Low, -5)
		if err != nil {
			logger.Log(1, r.Header.Get("user"), "failed to encode qr code: ", err.Error())
			if strings.Contains(err.Error(), "content too long to encode") {
				logic.ReturnErrorResponse(w, r, logic.FormatError(
					fmt.Errorf("config is too large to encode as a QR code; please use the file download instead"),
					"badrequest",
				))
			} else {
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			}
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, err = w.Write(bytes)
		if err != nil {
			logger.Log(1, r.Header.Get("user"), "response writer error (qr) ", err.Error())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		return
	}

	if params["type"] == "file" {
		name := client.ClientID + ".conf"
		w.Header().Set("Content-Type", "application/config")
		w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
		w.WriteHeader(http.StatusOK)
		_, err := fmt.Fprint(w, config)
		if err != nil {
			logger.Log(1, r.Header.Get("user"), "response writer error (file) ", err.Error())
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		}
		return
	}
	logger.Log(2, r.Header.Get("user"), "retrieved ext client config")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(client)
}

var errPostureCheckViolations = errors.New("posture check violations")
var errExtClientTag = errors.New("tag does not exist on this network")

const maxBulkExtClientCreate = 500

// persistNewExtClient builds and saves a new extclient for an ingress gateway.
// Caller handles auth, duplicate DeviceID/RAC checks, and peer publishing.
func persistNewExtClient(ctx context.Context, node models.Node, host *schema.Host, userName string, custom models.CustomExtClient, jitExpiresAt *time.Time, preassignedIPv4, preassignedIPv6 string) (models.ExtClient, error) {
	extclient := logic.UpdateExtClient(&models.ExtClient{}, &custom)
	if preassignedIPv4 != "" {
		extclient.Address = preassignedIPv4
	}
	if preassignedIPv6 != "" {
		extclient.Address6 = preassignedIPv6
	}
	extclient.OwnerID = userName
	extclient.RemoteAccessClientID = custom.RemoteAccessClientID
	extclient.IngressGatewayID = node.ID.String()
	extclient.Network = node.Network
	// tags are written to tag_members once the extclient is created.
	var tags map[models.TagID]struct{}
	if len(custom.Tags) > 0 {
		resolved, err := resolveExtClientTags(ctx, node.Network, custom.Tags.Map())
		if err != nil {
			return extclient, err
		}
		tags = resolved
	}
	if extclient.Tags == nil {
		extclient.Tags = make(map[models.TagID]struct{})
	}

	gwDNS := logic.GetGwDNS(&node)
	if extclient.DNS == "" && gwDNS != "" {
		extclient.DNS = gwDNS
	}

	listenPort := logic.GetPeerListenPort(host)
	extclient.IngressGatewayEndpoint = fmt.Sprintf("%s:%d", host.EndpointIP.String(), listenPort)
	extclient.Enabled = true
	extclient.DeviceID = custom.DeviceID
	extclient.DeviceName = custom.DeviceName
	if custom.IsAlreadyConnectedToInetGw {
		slog.Warn("RAC/Client is already connected to internet gateway. this may mask their real IP address", "client IP", custom.PublicEndpoint)
	}
	extclient.PublicEndpoint = custom.PublicEndpoint
	extclient.Country = custom.Country
	extclient.Location = custom.Location
	if jitExpiresAt != nil {
		extclient.JITExpiresAt = jitExpiresAt
	}

	if extclient.DeviceID != "" {
		staticNode := models.ConvertToStaticNode(extclient)
		deviceInfo := logic.GetPostureCheckDeviceInfoByNode(ctx, &staticNode)
		violations, _ := logic.CheckPostureViolations(ctx, deviceInfo, schema.NetworkID(extclient.Network))
		if len(violations) > 0 {
			logic.EmitNewPostureViolationEvents(ctx, nil, violations, deviceInfo, schema.NetworkID(extclient.Network))
			return extclient, errPostureCheckViolations
		}
	}

	if len(extclient.PublicKey) == 0 {
		privateKey, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			return extclient, err
		}
		extclient.PrivateKey = privateKey.String()
		extclient.PublicKey = privateKey.PublicKey().String()
	} else if len(extclient.PrivateKey) == 0 && len(extclient.PublicKey) > 0 {
		extclient.PrivateKey = "[ENTER PRIVATE KEY]"
	}
	if extclient.ExtraAllowedIPs == nil {
		extclient.ExtraAllowedIPs = []string{}
	}

	parentNetwork := &schema.Network{Name: extclient.Network}
	if err := parentNetwork.Get(ctx); err != nil {
		return extclient, err
	}

	var err error
	if extclient.ClientID == "" {
		extclient.ClientID, err = logic.GenerateNodeName(ctx, extclient.Network)
		if err != nil {
			return extclient, err
		}
	}

	// Addresses are allocated to the extclient id, so it is set before create.
	// TODO: allocate in the same transaction as the extclient.
	if extclient.ID == "" {
		extclient.ID = uuid.NewString()
	}
	networkOrch := orchestrator.GetRepository().NetworkOrchestrator()
	var reservedIPv4, reservedIPv6 string
	releaseAddresses := func() {
		for _, address := range []string{reservedIPv4, reservedIPv6} {
			if address == "" {
				continue
			}
			if releaseErr := networkOrch.ReleaseIP(ctx, parentNetwork, address, schema.IPOwnerExtClient, extclient.ID); releaseErr != nil {
				slog.Error("failed to release extclient address", "network", parentNetwork.Name, "address", address, "error", releaseErr)
			}
		}
	}

	if extclient.Address == "" && parentNetwork.AddressRange != "" {
		newAddress, err := networkOrch.AllocateExtclientIP(ctx, parentNetwork, extclient.ID)
		if err != nil {
			return extclient, err
		}
		reservedIPv4 = newAddress.String()
		extclient.Address = reservedIPv4
	}

	if extclient.Address6 == "" && parentNetwork.AddressRange6 != "" {
		addr6, err := networkOrch.AllocateExtclientIPv6(ctx, parentNetwork, extclient.ID)
		if err != nil {
			releaseAddresses()
			return extclient, err
		}
		reservedIPv6 = addr6.String()
		extclient.Address6 = reservedIPv6
	}

	extclient.LastModified = time.Now().Unix()
	if err := logic.ApplyExtClientInternetEgressSelection(ctx, &extclient, node.ID.String(), &custom); err != nil {
		releaseAddresses()
		return extclient, err
	}

	if err := logic.ApplyStaticPSKLifecycle(ctx, nil, &extclient, custom.EnableStaticPQC); err != nil {
		releaseAddresses()
		return extclient, err
	}

	if err := logic.CreateExtClient(ctx, &extclient); err != nil {
		releaseAddresses()
		return extclient, err
	}
	if len(tags) > 0 {
		if err := logic.SetTagMembers(ctx, parentNetwork, tags, schema.TagMemberSubjectTypeExtclient, extclient.ID); err != nil {
			return extclient, err
		}
		extclient.Tags = tags
	}
	return extclient, nil
}

// publishExtClientCreatePeerUpdate signals the debounced peer-update worker.
// The worker coalesces rapid creates into one broadcast. Computing a peer
// update inline here stacks one full recompute per client; with hundreds of
// nodes that exhausts the server and the next create never returns.
func publishExtClientCreatePeerUpdate(ctx context.Context) {
	extUpdateMutex.Lock()
	mq.PublishPeerUpdate(ctx, false)
	extUpdateMutex.Unlock()
}

// @Summary     Create a config file
// @Router      /api/extclients/{network}/{nodeid} [post]
// @Tags        Config Files
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       nodeid path string true "Node ID (Ingress Gateway)"
// @Param       body body models.CustomExtClient true "Custom ext client parameters"
// @Success     200 {object} models.ExtClient
// @Failure     500 {object} models.ErrorResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func createExtClient(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var params = mux.Vars(r)
	nodeid := params["nodeid"]
	ingressExists := checkIngressExists(nodeid)
	if !ingressExists {
		err := errors.New("ingress does not exist")
		slog.Error("failed to create extclient", "user", r.Header.Get("user"), "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	var customExtClient models.CustomExtClient
	if err := json.NewDecoder(r.Body).Decode(&customExtClient); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := validateCustomExtClient(r.Context(), &customExtClient, true); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	if logic.ClientLimitExceeded(r.Context()) {
		logic.ReturnErrorResponse(w, r, logic.FormatError(logic.ErrClientLimitExceeded, logic.Forbidden))
		return
	}

	var gateway models.EgressGatewayRequest
	gateway.NetID = params["network"]
	gateway.Ranges = customExtClient.ExtraAllowedIPs
	err := logic.ValidateEgressRange(r.Context(), gateway.NetID, gateway.Ranges)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error validating egress range: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	node, err := logic.GetNodeByID(nodeid)
	if err != nil {
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to get ingress gateway node [%s] info: %v", nodeid, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	var userName string
	var caller *schema.User
	var jitExpiresAt *time.Time
	isMaster := r.Header.Get("ismaster") == "yes"
	if isMaster {
		userName = logic.MasterUser
	} else {
		caller = &schema.User{Username: r.Header.Get("user")}
		err = caller.Get(r.Context())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		userName = caller.Username
		// check if user has a config already for remote access client
		extclients, err := logic.GetNetworkExtClients(r.Context(), node.Network)
		if err != nil {
			slog.Error("failed to get extclients", "error", err)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		var jitGrant *schema.JITGrant
		if extClientCreateRequiresJIT(r.Context(), isMaster, caller, gateway.NetID, customExtClient) {
			hasAccess, grant, err := logic.CheckJITAccess(r.Context(), gateway.NetID, userName)
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
				return
			}
			if !hasAccess {
				logic.ReturnErrorResponse(w, r, logic.FormatError(
					errors.New("JIT access required: please request access from network admin"),
					"forbidden"))
				return
			}
			jitGrant = grant
			if grant != nil {
				jitExpiresAt = &grant.ExpiresAt
			}
		}
		// if device id is sent, we don't want to create another extclient for the same user
		// and gw, with the same device id.
		if customExtClient.DeviceID != "" {
			// let's first confirm that none of the user's extclients for this gw have device id.
			for _, extclient := range extclients {
				if extclient.DeviceID == customExtClient.DeviceID &&
					extclient.OwnerID == caller.Username && nodeid == extclient.IngressGatewayID {
					if jitGrant != nil {
						extclient.JITExpiresAt = &jitGrant.ExpiresAt
						_ = logic.SaveExtClient(r.Context(), &extclient)
					}
					err = errors.New("remote client config already exists on the gateway")
					slog.Error("failed to create extclient", "user", userName, "error", err)
					logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
					return
				}
			}
		}

		for _, extclient := range extclients {
			if extclient.RemoteAccessClientID != "" &&
				extclient.RemoteAccessClientID == customExtClient.RemoteAccessClientID &&
				extclient.OwnerID == caller.Username && nodeid == extclient.IngressGatewayID {
				if customExtClient.DeviceID != "" && extclient.DeviceID == "" {
					// This extclient doesn’t include a device ID (and neither do the others).
					// We patch it by assigning the device ID from the incoming request.
					// When clients see that the config already exists, they will fetch
					// the one with their device ID. And we will return this one.
					if jitGrant != nil {
						extclient.JITExpiresAt = &jitGrant.ExpiresAt
					}
					extclient.DeviceID = customExtClient.DeviceID
					_ = logic.SaveExtClient(r.Context(), &extclient)
				}
				err = errors.New("remote client config already exists on the gateway")
				slog.Error("failed to create extclient", "user", userName, "error", err)
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
				return
			}
		}
	}

	host := &schema.Host{ID: node.HostID}
	err = host.Get(r.Context())
	if err != nil {
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to get ingress gateway host for node [%s] info: %v", nodeid, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	extclient, err := persistNewExtClient(r.Context(), node, host, userName, customExtClient, jitExpiresAt, "", "")
	if err != nil {
		errType := logic.Internal
		if errors.Is(err, errPostureCheckViolations) {
			errType = logic.Forbidden
		} else if errors.Is(err, errExtClientTag) || strings.Contains(err.Error(), "egress") || strings.Contains(err.Error(), "internet") {
			errType = logic.BadReq
		}
		slog.Error("failed to create extclient", "user", r.Header.Get("user"), "network", node.Network, "error", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}

	slog.Info(
		"created extclient",
		"user",
		r.Header.Get("user"),
		"network",
		node.Network,
		"clientid",
		extclient.ClientID,
	)

	if extclient.DeviceID != "" {
		err = logic.CleanupOtherExtclients(r.Context(), &extclient)
		if err != nil {
			slog.Error(
				"failed to clean up older extclients",
				"user",
				r.Header.Get("user"),
				"network",
				extclient.Network,
				"error",
				err,
			)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
	}

	if extclient.RemoteAccessClientID != "" {
		// if created by user from client app, log event
		logic.LogEvent(r.Context(), &models.Event{
			Action: schema.Connect,
			Source: models.Subject{
				ID:   userName,
				Name: userName,
				Type: schema.UserSub,
			},
			TriggeredBy: userName,
			Target: models.Subject{
				ID:   extclient.Network,
				Name: extclient.Network,
				Type: schema.NetworkSub,
				Info: extclient,
			},
			NetworkID: schema.NetworkID(extclient.Network),
			Origin:    schema.ClientApp,
		})
	}

	// AllowedIPs are filled by the read APIs, as in the bulk create path. Computing
	// them here scans every client on the network, which is a needless cost per
	// create once a network holds thousands of them.
	extclient.StaticPSKEnc = ""
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(extclient)

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go publishExtClientCreatePeerUpdate(ctx)
}

// @Summary     Regenerate static WireGuard PSK for an ExtClient
// @Router      /api/extclients/{network}/{clientid}/static_psk/regenerate [post]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       clientid path string true "Client ID (uuid) or name"
// @Success     200 {object} models.ExtClient
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func regenerateExtClientStaticPSK(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	params := mux.Vars(r)
	clientid := params["clientid"]
	network := params["network"]
	client, err := logic.GetExtClient(r.Context(), clientid, network)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	username := r.Header.Get("user")
	if r.Header.Get("ismaster") != "yes" {
		user := &schema.User{
			Username: username,
		}
		err := user.GetWithMembership(r.Context())
		if err == nil {
			if user.PlatformRoleID != schema.SuperAdminRole &&
				user.PlatformRoleID != schema.AdminRole &&
				!(user.PlatformRoleID == schema.PlatformUser && logic.IsNetworkAdmin(r.Context(), user, network)) &&
				user.Username != client.OwnerID {
				err = fmt.Errorf("access denied")
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
				return
			}
		}
	}

	if err := logic.RegenerateStaticPSK(r.Context(), &client); err != nil {
		errType := logic.BadReq
		if errors.Is(err, logic.ErrIngressHostPQCDisabled) {
			errType = logic.Forbidden
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	if err := logic.SaveExtClient(r.Context(), &client); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	logic.InvalidateHostPeerCaches(r.Context())
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.RefreshKey,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   client.ID,
			Name: client.ClientID,
			Type: schema.DeviceSub,
			Info: map[string]any{
				"action":             "extclient_static_psk_regenerate",
				"static_psk_version": client.StaticPSKVersion,
			},
		},
		NetworkID: schema.NetworkID(client.Network),
		Origin:    schema.Dashboard,
	})
	logic.RedactExtClientSecrets(&client)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(client)

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	// wg set with a new PSK leaves the live session in place until rekey.
	// Remove the ingress peer first, then add it back with the new PSK.
	deleted := client
	go func(ctx context.Context, del models.ExtClient) {
		if err := mq.PublishDeletedClientPeerUpdate(ctx, &del); err != nil {
			slog.Error("error deleting extclient peer after static psk regenerate", "client_id", del.ClientID, "error", err.Error())
		}
		publishExtClientCreatePeerUpdate(ctx)
	}(ctx, deleted)
}

// createExtClientsInBulk saves each client. Failures are recorded and skipped.
// AllowedIPs are filled by the read APIs; this path does not recompute them.
// Empty client IDs are minted locally. Each client allocates its own addresses
// and releases them if that create fails.
func createExtClientsInBulk(ctx context.Context, networkName string, node models.Node, host *schema.Host, userName string, clients []models.CustomExtClient) models.BulkCreateExtClientResponse {
	resp := models.BulkCreateExtClientResponse{
		Created: make([]models.ExtClient, 0, len(clients)),
	}
	if len(clients) == 0 {
		return resp
	}

	parentNetwork := &schema.Network{Name: networkName}
	if err := parentNetwork.Get(ctx); err != nil {
		for i := range clients {
			resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
				Index: i, Client: clients[i].ClientID, Error: err.Error(),
			})
		}
		return resp
	}

	usedIDs := map[string]struct{}{}
	var existingClients []models.ExtClient
	if existing, err := logic.GetNetworkExtClients(ctx, networkName); err == nil {
		existingClients = existing
		for _, ec := range existing {
			if ec.ClientID != "" {
				usedIDs[ec.ClientID] = struct{}{}
			}
		}
	}
	for _, custom := range clients {
		if custom.ClientID != "" {
			usedIDs[custom.ClientID] = struct{}{}
		}
	}

	for i, custom := range clients {
		if logic.ClientLimitExceeded(ctx) {
			resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
				Index: i, Client: custom.ClientID, Error: logic.ErrClientLimitExceeded.Error(),
			})
			continue
		}
		if custom.ClientID == "" {
			id, err := mintBulkExtClientID(usedIDs)
			if err != nil {
				resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
					Index: i, Error: err.Error(),
				})
				continue
			}
			custom.ClientID = id
		}
		if err := validateCustomExtClient(ctx, &custom, true); err != nil {
			resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
				Index: i, Client: custom.ClientID, Error: err.Error(),
			})
			continue
		}
		if extClientAlreadyOnGateway(existingClients, custom, userName, node.ID.String()) {
			resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
				Index: i, Client: custom.ClientID, Error: "remote client config already exists on the gateway",
			})
			continue
		}
		if err := logic.ValidateEgressRange(ctx, networkName, custom.ExtraAllowedIPs); err != nil {
			resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
				Index: i, Client: custom.ClientID, Error: err.Error(),
			})
			continue
		}

		extclient, err := persistNewExtClient(ctx, node, host, userName, custom, nil, "", "")
		if err != nil {
			slog.Error("bulk extclient create failed", "index", i, "client", custom.ClientID, "network", networkName, "error", err)
			resp.Failed = append(resp.Failed, models.BulkCreateExtClientError{
				Index: i, Client: custom.ClientID, Error: err.Error(),
			})
			continue
		}
		resp.Created = append(resp.Created, extclient)
		existingClients = append(existingClients, extclient)
		if extclient.DeviceID != "" {
			if err := logic.CleanupOtherExtclients(ctx, &extclient); err != nil {
				slog.Error(
					"failed to clean up older extclients",
					"user", userName,
					"network", extclient.Network,
					"error", err,
				)
			}
		}
	}
	return resp
}

// extClientAlreadyOnGateway reports whether this owner already has a config on
// the ingress gateway for the same device or remote access client.
func extClientAlreadyOnGateway(existing []models.ExtClient, custom models.CustomExtClient, ownerID, gatewayID string) bool {
	if custom.DeviceID != "" {
		for _, extclient := range existing {
			if extclient.DeviceID == custom.DeviceID &&
				extclient.OwnerID == ownerID && gatewayID == extclient.IngressGatewayID {
				return true
			}
		}
	}
	for _, extclient := range existing {
		if extclient.RemoteAccessClientID != "" &&
			extclient.RemoteAccessClientID == custom.RemoteAccessClientID &&
			extclient.OwnerID == ownerID && gatewayID == extclient.IngressGatewayID {
			return true
		}
	}
	return false
}

func applyBulkCreateTags(clients []models.CustomExtClient, tags []string) {
	if len(tags) == 0 {
		return
	}
	for i := range clients {
		if clients[i].Tags == nil {
			clients[i].Tags = make(models.ExtClientTags, len(tags))
		}
		for _, id := range tags {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			clients[i].Tags[models.TagID(id)] = struct{}{}
		}
	}
}

// resolveExtClientTags maps tag names (or full network.tag IDs) to the tag IDs stored on the network.
func resolveExtClientTags(ctx context.Context, network string, tags map[models.TagID]struct{}) (map[models.TagID]struct{}, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	resolved := make(map[models.TagID]struct{}, len(tags))
	for id := range tags {
		name := strings.TrimSpace(id.String())
		if name == "" {
			continue
		}
		canonical, err := resolveExtClientTag(ctx, network, name)
		if err != nil {
			return nil, err
		}
		resolved[canonical] = struct{}{}
	}
	return resolved, nil
}

func resolveExtClientTag(ctx context.Context, network, name string) (models.TagID, error) {
	name = strings.TrimSpace(name)
	prefix := network + "."
	name = strings.TrimPrefix(name, prefix)
	if name == "" {
		return "", fmt.Errorf("%w: %s", errExtClientTag, name)
	}
	tag := &schema.Tag{
		Name:    name,
		Network: &schema.Network{Name: network},
	}
	if err := tag.Get(ctx); err != nil {
		return "", fmt.Errorf("%w: %s", errExtClientTag, name)
	}
	return models.TagID(prefix + tag.Name), nil
}

func mintBulkExtClientID(used map[string]struct{}) (string, error) {
	buf := make([]byte, 4)
	for attempt := 0; attempt < 20; attempt++ {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		id := "ec-" + hex.EncodeToString(buf)
		if _, taken := used[id]; taken {
			continue
		}
		used[id] = struct{}{}
		return id, nil
	}
	return "", errors.New("couldn't allocate a client id")
}

// @Summary     Bulk create config files on an ingress gateway
// @Router      /api/v1/extclients/{network}/bulk [post]
// @Tags        Config Files
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       body body models.BulkCreateExtClientRequest true "Ingress gateway and clients to create"
// @Success     202 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func bulkCreateExtClients(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	networkName := mux.Vars(r)["network"]
	var req models.BulkCreateExtClientRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid request body: %w", err), logic.BadReq))
		return
	}
	if req.IngressGatewayID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("gateway_id is required"), logic.BadReq))
		return
	}

	clients := req.Clients
	switch {
	case req.Count > 0 && len(req.Clients) > 0:
		logic.ReturnErrorResponse(w, r, logic.FormatError(
			errors.New("specify either count or clients, not both"), logic.BadReq))
		return
	case req.Count > 0:
		if req.Count > maxBulkExtClientCreate {
			logic.ReturnErrorResponse(w, r, logic.FormatError(
				fmt.Errorf("bulk create limited to %d clients per request", maxBulkExtClientCreate), logic.BadReq))
			return
		}
		clients = make([]models.CustomExtClient, req.Count)
	case len(req.Clients) == 0:
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("count or clients is required"), logic.BadReq))
		return
	case len(req.Clients) > maxBulkExtClientCreate:
		logic.ReturnErrorResponse(w, r, logic.FormatError(
			fmt.Errorf("bulk create limited to %d clients per request", maxBulkExtClientCreate), logic.BadReq))
		return
	}
	applyBulkCreateTags(clients, req.Tags)
	for i := range clients {
		resolved, err := resolveExtClientTags(r.Context(), networkName, clients[i].Tags.Map())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
			return
		}
		clients[i].Tags = models.ExtClientTags(resolved)
	}
	if err := (&schema.Network{Name: networkName}).Get(r.Context()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("network %s not found", networkName), logic.BadReq))
		return
	}
	if !checkIngressExists(req.IngressGatewayID) {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("ingress does not exist"), logic.BadReq))
		return
	}

	node, err := logic.GetNodeByID(req.IngressGatewayID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}
	if node.Network != networkName {
		logic.ReturnErrorResponse(w, r, logic.FormatError(
			errors.New("ingress gateway is not on the specified network"), logic.BadReq))
		return
	}

	host := &schema.Host{ID: node.HostID}
	if err := host.Get(r.Context()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}

	userName := r.Header.Get("user")
	if r.Header.Get("ismaster") == "yes" {
		userName = logic.MasterUser
	}

	gwHost := *host
	bgCtx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context, clients []models.CustomExtClient, node models.Node, gwHost schema.Host) {
		resp := createExtClientsInBulk(ctx, networkName, node, &gwHost, userName, clients)
		if len(resp.Created) > 0 {
			publishExtClientCreatePeerUpdate(ctx)
		}
		slog.Info("bulk extclient create completed",
			"created", len(resp.Created), "failed", len(resp.Failed), "total", len(clients))
	}(bgCtx, clients, node, gwHost)

	logic.ReturnAcceptedResponse(w, r, fmt.Sprintf("bulk create of %d ext client(s) accepted", len(clients)))
}

// @Summary     Update a config file
// @Router      /api/extclients/{network}/{clientid} [put]
// @Tags        Config Files
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       clientid path string true "Client ID (uuid) or name"
// @Param       body body models.CustomExtClient true "Custom ext client update"
// @Success     200 {object} models.ExtClient
// @Failure     500 {object} models.ErrorResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func updateExtClient(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var params = mux.Vars(r)

	var update models.CustomExtClient
	//var oldExtClient models.ExtClient
	var replacePeers bool
	err := json.NewDecoder(r.Body).Decode(&update)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	clientid := params["clientid"]
	network := params["network"]
	oldExtClient, err := logic.GetExtClient(r.Context(), clientid, network)
	if err != nil {
		slog.Error(
			"failed to retrieve extclient",
			"user",
			r.Header.Get("user"),
			"id",
			clientid,
			"error",
			err,
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	if update.ClientID == "" {
		update.ClientID = oldExtClient.ClientID
	}
	if oldExtClient.ClientID == update.ClientID {
		if err := validateCustomExtClient(r.Context(), &update, false); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	} else {
		if err := validateCustomExtClient(r.Context(), &update, true); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}

	var gateway models.EgressGatewayRequest
	gateway.NetID = params["network"]
	gateway.Ranges = update.ExtraAllowedIPs
	err = logic.ValidateEgressRange(r.Context(), gateway.NetID, gateway.Ranges)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "error validating egress range: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	// same as create: tag names become <network>.<tag name>.
	var tags map[models.TagID]struct{}
	if update.Tags != nil {
		tags, err = resolveExtClientTags(r.Context(), network, update.Tags.Map())
		if err != nil {
			errType := logic.Internal
			if errors.Is(err, errExtClientTag) {
				errType = logic.BadReq
			}
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
			return
		}
		if tags == nil {
			tags = make(map[models.TagID]struct{})
		}
	}

	if update.PublicKey != oldExtClient.PublicKey {
		//remove old peer entry
		replacePeers = true
	}
	newclient := logic.UpdateExtClient(&oldExtClient, &update)
	newclient.StaticPSKEnc = oldExtClient.StaticPSKEnc
	newclient.StaticPSKVersion = oldExtClient.StaticPSKVersion
	newclient.StaticPSKUpdatedAt = oldExtClient.StaticPSKUpdatedAt
	if err := logic.ApplyStaticPSKLifecycle(r.Context(), &oldExtClient, &newclient, update.EnableStaticPQC); err != nil {
		errType := logic.BadReq
		if errors.Is(err, logic.ErrIngressHostPQCDisabled) {
			errType = logic.Forbidden
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	if err := logic.ApplyExtClientInternetEgressSelection(r.Context(), &newclient, newclient.IngressGatewayID, &update); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	if newclient.DeviceID != "" && newclient.Enabled {
		// check for violations connecting from desktop app
		staticNode := models.ConvertToStaticNode(newclient)
		deviceInfo := logic.GetPostureCheckDeviceInfoByNode(r.Context(), &staticNode)
		violations, _ := logic.CheckPostureViolations(r.Context(), deviceInfo, schema.NetworkID(newclient.Network))
		if len(violations) > 0 {
			logic.EmitNewPostureViolationEvents(r.Context(), nil, violations, deviceInfo, schema.NetworkID(newclient.Network))
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("posture check violations"), logic.Forbidden))
			return
		}
		// JIT enforcement: Check if user has access (only for desktop app users)
		hasAccess, jitGrant, err := logic.CheckJITAccess(r.Context(), newclient.Network, newclient.OwnerID)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
			return
		}
		if !hasAccess {
			logic.ReturnErrorResponse(w, r, logic.FormatError(
				errors.New("JIT access required: please request access from network admin"),
				"forbidden"))
			return
		}
		if jitGrant != nil {
			newclient.JITExpiresAt = &jitGrant.ExpiresAt
		}

	}
	// Save updates the same row, keyed by ID. A ClientID change is a name
	// change; ACL policies that still refer to the old name are rewritten below.
	if err := logic.SaveExtClient(r.Context(), &newclient); err != nil {
		slog.Error(
			"failed to save ext client",
			"user",
			r.Header.Get("user"),
			"id",
			newclient.ClientID,
			"network",
			newclient.Network,
			"error",
			err,
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	if update.Tags != nil {
		parentNetwork := &schema.Network{Name: newclient.Network}
		err := parentNetwork.Get(r.Context())
		if err == nil {
			err = logic.SetTagMembers(r.Context(), parentNetwork, tags, schema.TagMemberSubjectTypeExtclient, newclient.ID)
		}
		if err != nil {
			slog.Error("failed to update ext client tags", "user", r.Header.Get("user"), "id", newclient.ClientID, "network", newclient.Network, "error", err)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
		// so the response has the new tags.
		newclient.Tags = tags
	}
	logger.Log(0, r.Header.Get("user"), "updated ext client", update.ClientID)

	if oldExtClient.ClientID != newclient.ClientID {
		// acl policies refer to ext clients by name.
		if err := logic.RenameExtClientInAclPolicies(r.Context(), newclient.Network, oldExtClient.ClientID, newclient.ClientID); err != nil {
			slog.Error(
				"failed to rename ext client in acl policies",
				"user", r.Header.Get("user"),
				"network", newclient.Network,
				"old_name", oldExtClient.ClientID,
				"new_name", newclient.ClientID,
				"error", err,
			)
		}
	}

	if newclient.DeviceID != "" && update.Enabled {
		// user wants to enable this extclient, so delete all the other extclients.
		err = logic.CleanupOtherExtclients(r.Context(), &newclient)
		if err != nil {
			slog.Error(
				"failed to clean up older extclients",
				"user",
				r.Header.Get("user"),
				"network",
				oldExtClient.Network,
				"error",
				err,
			)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}
	}

	newclient.AllowedIPs = logic.GetExtclientAllowedIPs(r.Context(), newclient)
	logic.RedactExtClientSecrets(&newclient)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(newclient)

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		if replacePeers || !update.Enabled {
			if err := mq.PublishDeletedClientPeerUpdate(ctx, &oldExtClient); err != nil {
				slog.Error("error deleting old ext peers", "error", err.Error())
			}
		}
		extUpdateMutex.Lock()
		mq.PublishPeerUpdate(ctx, false)
		extUpdateMutex.Unlock()
	}(ctx)

}

// @Summary     Delete a config file
// @Router      /api/extclients/{network}/{clientid} [delete]
// @Tags        Config Files
// @Security    oauth
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       clientid path string true "Client ID (uuid) or name"
// @Success     200 {object} models.SuccessResponse
// @Failure     500 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
func deleteExtClient(w http.ResponseWriter, r *http.Request) {
	// Set header
	w.Header().Set("Content-Type", "application/json")

	// get params
	var params = mux.Vars(r)
	clientid := params["clientid"]
	network := params["network"]
	extclient, err := logic.GetExtClient(r.Context(), clientid, network)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Log(0, r.Header.Get("user"),
				"Deleted extclient client", params["clientid"], "from network", params["network"])
			logic.ReturnSuccessResponse(w, r, params["clientid"]+" deleted.")
			return
		}

		err = errors.New("Could not delete extclient " + params["clientid"])
		logger.Log(0, r.Header.Get("user"),
			fmt.Sprintf("failed to get extclient [%s],network [%s]: %v", clientid, network, err))
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	ingressnode, err := logic.GetNodeByID(extclient.IngressGatewayID)
	if err != nil {
		logger.Log(
			0,
			r.Header.Get("user"),
			fmt.Sprintf(
				"failed to get ingress gateway node [%s] info: %v",
				extclient.IngressGatewayID,
				err,
			),
		)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	err = logic.DeleteExtClient(r.Context(), extclient)
	if err != nil {
		slog.Error("deleteExtClient: ", "Error", err.Error())
		err = errors.New("Could not delete extclient " + params["clientid"])
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		if err := mq.PublishDeletedClientPeerUpdate(ctx, &extclient); err != nil {
			slog.Error("error setting ext peers on " + ingressnode.ID.String() + ": " + err.Error())
		}
	}(ctx)

	logger.Log(0, r.Header.Get("user"),
		"Deleted extclient client", params["clientid"], "from network", params["network"])
	logic.ReturnSuccessResponse(w, r, params["clientid"]+" deleted.")
}

// @Summary     Bulk delete ext clients
// @Router      /api/v1/extclients/{network}/bulk [delete]
// @Tags        Config Files
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       body body models.BulkDeleteRequest true "List of ext client IDs (uuids) or names to delete"
// @Success     202 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
func bulkDeleteExtClients(w http.ResponseWriter, r *http.Request) {
	network := mux.Vars(r)["network"]
	var req models.BulkDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid request body: %w", err), logic.BadReq))
		return
	}
	if len(req.IDs) == 0 {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("no ext client IDs provided"), logic.BadReq))
		return
	}
	if err := (&schema.Network{Name: network}).Get(r.Context()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("network %s not found", network), logic.BadReq))
		return
	}
	extclients, err := checkBulkExtClientOwnership(r, network, req.IDs)
	if err != nil {
		errType := logic.Internal
		if errors.Is(err, errBulkExtClientAccessDenied) {
			errType = logic.Forbidden
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}
	user := r.Header.Get("user")
	logic.ReturnAcceptedResponse(w, r, fmt.Sprintf("bulk delete of %d ext client(s) accepted", len(req.IDs)))

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		deleted := 0
		gwDeletedClients := make(map[string][]models.ExtClient)
		for _, extclient := range extclients {
			clientID := extclient.ClientID
			if err := logic.DeleteExtClient(ctx, extclient); err != nil {
				slog.Error("bulk extclient delete: failed to delete", "client_id", clientID, "error", err)
				continue
			}
			gwDeletedClients[extclient.IngressGatewayID] = append(gwDeletedClients[extclient.IngressGatewayID], extclient)
			logic.LogEvent(ctx, &models.Event{
				Action: schema.Delete,
				Source: models.Subject{
					ID:   user,
					Name: user,
					Type: schema.UserSub,
				},
				TriggeredBy: user,
				Target: models.Subject{
					ID:   extclient.ClientID,
					Name: extclient.ClientID,
					Type: schema.NetworkSub,
				},
				NetworkID: schema.NetworkID(network),
				Origin:    schema.Dashboard,
				Diff:      models.Diff{Old: extclient, New: nil},
			})
			logger.Log(0, user, "Deleted extclient", clientID, "from network", network)
			deleted++
		}
		if deleted > 0 {
			g, err := logic.LoadPeerGraph(ctx)
			if err != nil {
				slog.Error("bulk extclient delete: failed to load peer graph", "error", err)
				gwDeletedClients = nil
			}
			for gwNodeID, clients := range gwDeletedClients {
				gwNode, err := logic.GetNodeByID(gwNodeID)
				if err != nil {
					slog.Error("bulk extclient delete: gw node not found", "node_id", gwNodeID, "error", err)
					continue
				}
				gwHost := &schema.Host{ID: gwNode.HostID}
				if err := gwHost.Get(ctx); err != nil {
					slog.Error("bulk extclient delete: gw host not found", "host_id", gwNode.HostID, "error", err)
					continue
				}
				go mq.PublishSingleHostPeerUpdate(ctx, g, gwHost, nil, nil, clients, false, false, "", nil)

			}
			go mq.PublishPeerUpdate(ctx, false)
		}
		slog.Info("bulk extclient delete completed", "deleted", deleted, "total", len(req.IDs))
	}(ctx)
}

// validateCustomExtClient	Validates the extclient object
func validateCustomExtClient(ctx context.Context, customExtClient *models.CustomExtClient, checkID bool) error {
	v := validator.New()
	err := v.Struct(customExtClient)
	if err != nil {
		return err
	}
	//validate clientid
	if customExtClient.ClientID != "" {
		if err := isValid(ctx, customExtClient.ClientID, checkID); err != nil {
			return fmt.Errorf("client validation: %v", err)
		}
	}
	//extclient.ClientID = customExtClient.ClientID
	if len(customExtClient.PublicKey) > 0 {
		if _, err := wgtypes.ParseKey(customExtClient.PublicKey); err != nil {
			return errInvalidExtClientPubKey
		}
		//extclient.PublicKey = customExtClient.PublicKey
	}
	//validate extra ips
	if len(customExtClient.ExtraAllowedIPs) > 0 {
		for _, ip := range customExtClient.ExtraAllowedIPs {
			if _, _, err := net.ParseCIDR(ip); err != nil {
				return errInvalidExtClientExtraIP
			}
		}
		//extclient.ExtraAllowedIPs = customExtClient.ExtraAllowedIPs
	}
	//validate DNS
	if customExtClient.DNS != "" {
		ips := strings.Split(customExtClient.DNS, ",")
		for _, ip := range ips {
			trimmedIp := strings.TrimSpace(ip)
			if ip := net.ParseIP(trimmedIp); ip == nil {
				return errInvalidExtClientDNS
			}
		}
	}
	// PostUp/PostDown: nil = omit/leave unchanged on update; non-nil applies
	// (including "" to clear). Enforce max length when the field is present.
	if customExtClient.PostUp != nil && len(*customExtClient.PostUp) > 1024 {
		return errors.New("postup exceeds max length of 1024")
	}
	if customExtClient.PostDown != nil && len(*customExtClient.PostDown) > 1024 {
		return errors.New("postdown exceeds max length of 1024")
	}
	return nil
}

// isValid	Checks if the clientid is valid
func isValid(ctx context.Context, clientid string, checkID bool) error {
	if !validName(clientid) {
		return errInvalidExtClientID
	}
	if checkID {
		extclients, err := logic.GetAllExtClients(ctx)
		if err != nil {
			return fmt.Errorf("extclients isValid: %v", err)
		}
		for _, extclient := range extclients {
			if clientid == extclient.ClientID {
				return errDuplicateExtClientName
			}
		}
	}
	return nil
}

// @Summary     Bulk update ext client enabled status
// @Router      /api/v1/extclients/{network}/bulk/status [put]
// @Tags        Config Files
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       network path string true "Network ID"
// @Param       body body models.BulkExtClientStatusUpdate true "Client IDs and desired enabled state"
// @Success     202 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
func bulkUpdateExtClientStatus(w http.ResponseWriter, r *http.Request) {
	network := mux.Vars(r)["network"]
	if err := (&schema.Network{Name: network}).Get(r.Context()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("network %s not found", network), logic.BadReq))
		return
	}
	var req models.BulkExtClientStatusUpdate
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid request body: %w", err), logic.BadReq))
		return
	}
	if len(req.IDs) == 0 {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("no ext client IDs provided"), logic.BadReq))
		return
	}

	extclients, err := checkBulkExtClientOwnership(r, network, req.IDs)
	if err != nil {
		errType := logic.Internal
		if errors.Is(err, errBulkExtClientAccessDenied) {
			errType = logic.Forbidden
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, errType))
		return
	}

	eventAction := schema.Connect
	if !req.Enabled {
		eventAction = schema.Disconnect
	}
	user := r.Header.Get("user")
	logic.ReturnAcceptedResponse(w, r, fmt.Sprintf("bulk %s of %d ext client(s) accepted", eventAction, len(req.IDs)))

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		updated := 0
		for _, client := range extclients {
			clientID := client.ClientID
			if client.Enabled == req.Enabled {
				continue
			}
			oldClient := client
			if _, err := logic.ToggleExtClientConnectivity(ctx, &client, req.Enabled); err != nil {
				slog.Error("bulk extclient status: failed to toggle", "client_id", clientID, "error", err)
				continue
			}
			if !req.Enabled {
				if err := mq.PublishDeletedClientPeerUpdate(ctx, &client); err != nil {
					slog.Error("bulk extclient status: error publishing peer update", "client_id", clientID, "error", err)
				}
			}
			logic.LogEvent(ctx, &models.Event{
				Action: eventAction,
				Source: models.Subject{
					ID:   user,
					Name: user,
					Type: schema.UserSub,
				},
				TriggeredBy: user,
				Target: models.Subject{
					ID:   client.ClientID,
					Name: client.ClientID,
					Type: schema.NetworkSub,
					Info: client,
				},
				NetworkID: schema.NetworkID(network),
				Origin:    schema.Dashboard,
				Diff:      models.Diff{Old: oldClient, New: client},
			})
			updated++
		}
		if updated > 0 {
			mq.PublishPeerUpdate(ctx, false)
		}
		slog.Info("bulk extclient status completed", "action", eventAction, "updated", updated, "total", len(req.IDs))
	}(ctx)
}

// extClientCreateRequiresJIT reports whether create must verify JIT access.
// Only client-app requests (device_id / remote_access_client_id) are enforced.
// Dashboard config-file creates skip JIT. Master key skips. When JIT groups are set,
// users outside that allowlist are not subject.
func extClientCreateRequiresJIT(ctx context.Context, isMaster bool, caller *schema.User, networkID string, custom models.CustomExtClient) bool {
	if custom.DeviceID == "" && custom.RemoteAccessClientID == "" {
		return false
	}
	if isMaster {
		return false
	}
	return logic.UserSubjectToNetworkJIT(ctx, networkID, caller)
}
