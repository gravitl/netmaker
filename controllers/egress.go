package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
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
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func egressHandlers(r *mux.Router) {
	r.HandleFunc("/api/v1/egress/presets", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getEgressPresets)))).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/egress", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(createEgress)))).Methods(http.MethodPost).Queries("network", "{network}")
	r.HandleFunc("/api/v1/egress", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listEgress)))).Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v2/egress", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listEgressPaginated)))).Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v1/egress", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateEgress)))).Methods(http.MethodPut).Queries("network", "{network}")
	r.HandleFunc("/api/v1/egress", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(deleteEgress)))).Methods(http.MethodDelete).Queries("network", "{network}")
}

// @Summary     List egress domain presets
// @Router      /api/v1/egress/presets [get]
// @Tags        Egress
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.SuccessResponse
// @Failure     401 {object} models.ErrorResponse
func getEgressPresets(w http.ResponseWriter, r *http.Request) {
	presets := []models.EgressPresetApp{}
	if servercfg.IsPro {
		presets = logic.ListEgressPresets()
	}
	logic.ReturnSuccessResponseWithJson(w, r, map[string]any{
		"presetApps": presets,
	}, "fetched egress preset catalog")
}

// @Summary     Create Egress Resource
// @Router      /api/v1/egress [post]
// @Tags        Egress
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.EgressReq true "Egress request data"
// @Success     200 {object} schema.Egress
// @Failure     400 {object} models.ErrorResponse
// @Failure     401 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func createEgress(w http.ResponseWriter, r *http.Request) {

	var req models.EgressReq
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		logger.Log(0, "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.ValidateEgressReqProLimits(&req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if req.PresetID != "" {
		if err := logic.ApplyEgressPresetToEgressReq(&req); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}
	normDomains, err := logic.NormalizeEgressReqDomains(req.Domains)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	inetGw := logic.IsEgressReqInternetGateway(&req)
	if inetGw {
		normDomains = nil
	}
	req.Domains = normDomains
	var resolvedCIDRs []string
	if req.PresetID != "" {
		if p, ok := logic.GetEgressPresetByID(req.PresetID); ok && logic.PresetYieldsAWSIPRanges(p) {
			if c, err := logic.ResolveAWSEgressPresetCIDRs(http.DefaultClient, p); err == nil && len(c) > 0 {
				resolvedCIDRs = c
			} else if err != nil {
				logger.Log(0, "aws preset ip fetch failed:", req.PresetID, err.Error())
			}
		}
	}
	var egressRange string
	egressType := logic.InferEgressType(&req)
	if inetGw {
		egressType = schema.EgressTypeInternet
		egressRange = "*"
		req.Domains = nil
		req.PresetID = ""
	} else if len(normDomains) > 0 {
		egressRange = ""
		if egressType == "" || egressType == schema.EgressTypeCIDR {
			if req.PresetID != "" {
				egressType = schema.EgressTypeApp
			} else {
				egressType = schema.EgressTypeDomain
			}
		}
	} else if req.Range != "" {
		egressRange, err = logic.NormalizeCIDR(req.Range)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}
	network := &schema.Network{Name: req.Network}
	err = network.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceRequestNetwork(r, req.Network); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	e := schema.Egress{
		ID:                 uuid.New().String(),
		TenantID:           scope.ID(r.Context()),
		Name:               req.Name,
		Network:            req.Network,
		Description:        req.Description,
		Type:               egressType,
		Range:              egressRange,
		Nat:                req.Nat,
		Mode:               req.Mode,
		RoutingMode:        logic.NormalizeEgressRoutingMode(req.RoutingMode),
		BypassEgressRoutes: logic.ResolveBypassEgressRoutesForCreate(&req, inetGw),
		Nodes:              make(datatypes.JSONMap),
		Tags:               make(datatypes.JSONMap),
		PresetID:           req.PresetID,
		Status:             true,
		CreatedBy:          r.Header.Get("user"),
		CreatedAt:          time.Now().UTC(),
	}
	logic.ApplyConfiguredDomainsToEgress(&e, normDomains)
	if len(resolvedCIDRs) > 0 {
		logic.SetEgressDomainAnsForDomains(&e, normDomains, resolvedCIDRs)
	}
	if len(req.Tags) > 0 {
		for tagID, metric := range req.Tags {
			e.Tags[tagID] = metric
		}
		e.Nodes = make(datatypes.JSONMap)
	} else {
		for nodeID, metric := range req.Nodes {
			e.Nodes[nodeID] = metric
		}
	}
	if logic.EgressLimitExceeded(r.Context()) {
		logic.ReturnErrorResponse(w, r, logic.FormatError(logic.ErrEgressLimitExceeded, logic.Forbidden))
		return
	}
	if err := logic.ValidateEgressReq(r.Context(), &e); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.AssignVirtualRangeToEgress(network, &e); err != nil {
		logger.Log(0, "error assigning virtual range to egress: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	logger.Log(1, fmt.Sprintf("createEgress: after AssignVirtualRangeToEgress, e.VirtualRange = '%s', e.Mode = '%s', e.Nat = %v", e.VirtualRange, e.Mode, e.Nat))
	err = e.Create(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("error creating egress resource"+err.Error()), "internal"),
		)
		return
	}
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Create,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   e.ID,
			Name: e.Name,
			Type: schema.EgressSub,
		},
		NetworkID: schema.NetworkID(e.Network),
		Origin:    schema.Dashboard,
	})
	// for nodeID := range e.Nodes {
	// 	node, err := logic.GetNodeByID(nodeID)
	// 	if err != nil {
	// 		logic.AddEgressInfoToNode(&node, e)
	// 		logic.UpsertNode(&node)
	// 	}

	// }
	if len(normDomains) > 0 && !logic.HasEgressDomainAns(e) && !logic.IsAppProxyEgress(e) {
		if req.Nodes != nil {
			for nodeID := range req.Nodes {
				node, err := logic.GetNodeByID(nodeID)
				if err != nil {
					continue
				}
				host := &schema.Host{
					ID: node.HostID,
				}
				err = host.Get(r.Context())
				if err != nil {
					continue
				}
				for _, dom := range normDomains {
					mq.HostUpdate(&models.HostUpdate{
						Action: models.EgressUpdate,
						Host:   *host,
						EgressDomain: models.EgressDomain{
							ID:     e.ID,
							Host:   *host,
							Node:   node,
							Domain: dom,
						},
						Node: node,
					})
				}
			}
		}
	} else {
		ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
		go mq.PublishPeerUpdate(ctx, false)
	}

	logic.ReturnSuccessResponseWithJson(w, r, e, "created egress resource")
}

// @Summary     List Egress Resources
// @Router      /api/v1/egress [get]
// @Tags        Egress
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network identifier"
// @Success     200 {array} schema.Egress
// @Failure     400 {object} models.ErrorResponse
// @Failure     401 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func listEgress(w http.ResponseWriter, r *http.Request) {

	network := r.URL.Query().Get("network")
	if network == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network is required"), "badrequest"))
		return
	}
	e := schema.Egress{Network: network}
	list, err := e.ListByNetwork(db.WithContext(r.Context()))
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("error listing egress resource"+err.Error()), "internal"),
		)
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, list, "fetched egress resource list")
}

// @Summary     List egress resources (paginated)
// @Router      /api/v2/egress [get]
// @Tags        Egress
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network ID"
// @Param       status query []string false "Filter by status" Enums(active, inactive)
// @Param       nat query []string false "Filter by NAT mode" Enums(disabled, direct, virtual)
// @Param       route_type query []string false "Filter by route type" Enums(site, apps, internet)
// @Param       q query string false "Search across name, description, range, virtual range, domains, peer names and tag names"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page"
// @Success     200 {object} models.PaginatedResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func listEgressPaginated(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	network := &schema.Network{Name: query.Get("network")}
	if network.Name == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network is required"), logic.BadReq))
		return
	}
	err := network.Get(r.Context())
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

	var statusFilter, typeFilter []interface{}
	for _, status := range query["status"] {
		switch status {
		case "active":
			statusFilter = append(statusFilter, true)
		case "inactive":
			statusFilter = append(statusFilter, false)
		}
	}
	for _, routeType := range query["route_type"] {
		switch routeType {
		case "site":
			typeFilter = append(typeFilter, schema.EgressTypeCIDR)
		case "apps":
			typeFilter = append(typeFilter, schema.EgressTypeApp, schema.EgressTypeDomain)
		case "internet":
			typeFilter = append(typeFilter, schema.EgressTypeInternet)
		}
	}
	filters := []dbtypes.Option{
		dbtypes.WithFilter("status", statusFilter...),
		dbtypes.WithFilter("egress_type", typeFilter...),
		egressNATFilter(query["nat"]),
		egressSearchFilter(query.Get("q"), network),
	}

	e := schema.Egress{Network: network.Name}
	list, err := e.ListByNetwork(r.Context(), append(filters, dbtypes.InDescOrder("created_at"), dbtypes.WithPagination(page, perPage))...)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error listing egress resources: %w", err), logic.Internal))
		return
	}
	total, err := e.CountByNetwork(r.Context(), filters...)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error counting egress resources: %w", err), logic.Internal))
		return
	}
	logic.ReturnSuccessResponseWithJson(w, r, models.PaginatedResponse{Data: list, Page: page, PerPage: perPage, Total: total, TotalPages: max(1, (total+perPage-1)/perPage)}, "fetched egress resource list")
}

// egressSearchFilter matches q against the egress itself, the host names of its peers and the names of its tags.
func egressSearchFilter(q string, network *schema.Network) dbtypes.Option {
	return func(tx *gorm.DB) *gorm.DB {
		if q == "" {
			return tx
		}
		fresh := tx.Session(&gorm.Session{NewDB: true})
		// egress.nodes is keyed by node id, egress.tags by "<network>.<tag name>".
		peers := dbtypes.WithSearchQuery(q, "h.name")(fresh.Table("nodes_v1 n").Select("n.id").
			Joins("JOIN hosts_v1 h ON CAST(h.id AS TEXT) = n.host_id").
			Where("n.network_id = ?", network.ID))
		tags := dbtypes.WithSearchQuery(q, "name")(fresh.Table("tags_v1").Select("CAST(? AS TEXT) || name", network.Name+".").
			Where("network_id = ?", network.ID))
		return tx.Where(
			dbtypes.WithSearchQuery(q, "name", "description", "range", "virtual_range", "domains")(fresh).
				Or(expr.WhereHasKeyIn("egresses.nodes", peers)).
				Or(expr.WhereHasKeyIn("egresses.tags", tags)),
		)
	}
}

// egressNATFilter matches any of the given NAT modes: disabled, direct or virtual.
func egressNATFilter(modes []string) dbtypes.Option {
	return func(tx *gorm.DB) *gorm.DB {
		var conds []string
		var args []interface{}
		for _, mode := range modes {
			switch mode {
			case "disabled":
				conds = append(conds, "nat = ?")
				args = append(args, false)
			case "direct":
				conds = append(conds, "(nat = ? AND mode <> ?)")
				args = append(args, true, schema.VirtualNAT)
			case "virtual":
				conds = append(conds, "(nat = ? AND mode = ?)")
				args = append(args, true, schema.VirtualNAT)
			}
		}
		if len(conds) == 0 {
			return tx
		}
		return tx.Where("("+strings.Join(conds, " OR ")+")", args...)
	}
}

// @Summary     Update Egress Resource
// @Router      /api/v1/egress [put]
// @Tags        Egress
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.EgressReq true "Egress request data"
// @Success     200 {object} schema.Egress
// @Failure     400 {object} models.ErrorResponse
// @Failure     401 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func updateEgress(w http.ResponseWriter, r *http.Request) {

	var req models.EgressReq
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		logger.Log(0, "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.ValidateEgressReqProLimits(&req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if req.PresetID != "" {
		if err := logic.ApplyEgressPresetToEgressReq(&req); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}
	normDomains, err := logic.NormalizeEgressReqDomains(req.Domains)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	inetGw := logic.IsEgressReqInternetGateway(&req)
	if inetGw {
		normDomains = nil
	}
	req.Domains = normDomains
	network := &schema.Network{Name: req.Network}
	err = network.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	var egressRange string
	egressType := logic.InferEgressType(&req)
	if inetGw {
		egressType = schema.EgressTypeInternet
		egressRange = "*"
		req.Domains = nil
		req.PresetID = ""
	} else if len(normDomains) > 0 {
		egressRange = ""
		if egressType == "" || egressType == schema.EgressTypeCIDR {
			if req.PresetID != "" {
				egressType = schema.EgressTypeApp
			} else {
				egressType = schema.EgressTypeDomain
			}
		}
	} else if req.Range != "" {
		egressRange, err = logic.NormalizeCIDR(req.Range)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}

	e := schema.Egress{ID: req.ID}
	err = e.Get(db.WithContext(r.Context()))
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if req.Network != e.Network {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network mismatch"), "badrequest"))
		return
	}
	if err := logic.EnforceRequestNetworkInTenant(r, e.TenantID, e.Network); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	oldConfigured := logic.ConfiguredDomainsForEgress(e)
	oldPresetID := e.PresetID
	oldMode := e.Mode
	oldStatus := e.Status
	oldBypassEgressRoutes := e.BypassEgressRoutes
	oldRoutingNodes := make(map[string]struct{}, len(e.Nodes))
	for nodeID := range e.Nodes {
		oldRoutingNodes[nodeID] = struct{}{}
	}

	e.Range = egressRange
	e.Type = egressType
	e.BypassEgressRoutes = logic.ResolveBypassEgressRoutesForUpdate(&req, inetGw, oldBypassEgressRoutes)
	event := &models.Event{
		Action: schema.Update,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   e.ID,
			Name: e.Name,
			Type: schema.EgressSub,
		},
		Diff: models.Diff{
			Old: e,
		},
		NetworkID: schema.NetworkID(e.Network),
		Origin:    schema.Dashboard,
	}
	e.Nodes = make(datatypes.JSONMap)
	e.Tags = make(datatypes.JSONMap)
	if len(req.Tags) > 0 {
		for tagID, metric := range req.Tags {
			e.Tags[tagID] = metric
		}
		e.Nodes = make(datatypes.JSONMap)
	} else {
		for nodeID, metric := range req.Nodes {
			e.Nodes[nodeID] = metric
		}
	}
	if !logic.EgressDomainsEqual(oldConfigured, normDomains) {
		logic.ClearEgressDomainAns(&e)
	}
	e.Description = req.Description
	e.Name = req.Name
	logic.ApplyConfiguredDomainsToEgress(&e, normDomains)
	e.RoutingMode = logic.NormalizeEgressRoutingMode(req.RoutingMode)
	if e.RoutingMode == schema.IPRouting {
		e.RoutingMode = ""
	}
	e.Status = req.Status
	if req.PresetID != "" {
		e.PresetID = req.PresetID
	}
	if !req.Nat {
		e.Nat = false
		e.Mode = schema.DisabledNAT
		e.VirtualRange = ""
	} else if req.Mode == schema.VirtualNAT {
		e.Nat = true
		e.Mode = schema.VirtualNAT
	} else {
		e.Nat = true
		e.Mode = schema.DirectNAT
		e.VirtualRange = ""
	}
	presetChanged := req.PresetID != "" && req.PresetID != oldPresetID
	domainsChanged := !logic.EgressDomainsEqual(oldConfigured, normDomains)
	if req.PresetID != "" && (presetChanged || domainsChanged) {
		if p, ok := logic.GetEgressPresetByID(req.PresetID); ok && logic.PresetYieldsAWSIPRanges(p) {
			if c, err := logic.ResolveAWSEgressPresetCIDRs(http.DefaultClient, p); err == nil && len(c) > 0 {
				logic.SetEgressDomainAnsForDomains(&e, normDomains, c)
			} else if err != nil {
				logger.Log(0, "aws preset ip fetch failed:", req.PresetID, err.Error())
			}
		}
	}
	e.UpdatedAt = time.Now().UTC()
	if err := logic.ValidateEgressReq(r.Context(), &e); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if e.Nat && e.Mode == schema.VirtualNAT {
		if (oldMode != schema.VirtualNAT) || (e.VirtualRange == "") {
			if err := logic.AssignVirtualRangeToEgress(network, &e); err != nil {
				logger.Log(0, "error assigning virtual range to egress: ", err.Error())
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
				return
			}
		}
	}

	// Build update map with all fields including zero values
	// GORM's Updates(&e) doesn't update zero values, so we use a map explicitly
	updateMap := map[string]any{
		"name":                 e.Name,
		"description":          e.Description,
		"egress_type":          e.Type,
		"range":                e.Range,
		"domains":              e.Domains,
		"nat":                  e.Nat,
		"mode":                 e.Mode,
		"bypass_egress_routes": e.BypassEgressRoutes,
		"status":               e.Status,
		"nodes":                e.Nodes,
		"tags":                 e.Tags,
		"domain_ans_by_domain": e.DomainAnsByDomain,
		"virtual_range":        e.VirtualRange,
		"preset_id":            e.PresetID,
		"routing_mode":         e.RoutingMode,
		"updated_at":           e.UpdatedAt,
	}

	// Perform single update with all fields including zero values
	err = db.FromContext(r.Context()).Table(e.Table()).Where("id = ?", e.ID).Updates(updateMap).Error
	if err != nil {
		logic.ReturnErrorResponse(
			w,
			r,
			logic.FormatError(errors.New("error updating egress resource: "+err.Error()), "internal"),
		)
		return
	}
	event.Diff.New = e
	logic.LogEvent(r.Context(), event)

	internetRoutingChanged := false
	if logic.IsEgressInternetGateway(e) {
		newRoutingNodes := make(map[string]struct{}, len(e.Nodes))
		for nodeID := range e.Nodes {
			newRoutingNodes[nodeID] = struct{}{}
		}
		internetRoutingChanged = len(oldRoutingNodes) != len(newRoutingNodes)
		if !internetRoutingChanged {
			for id := range oldRoutingNodes {
				if _, ok := newRoutingNodes[id]; !ok {
					internetRoutingChanged = true
					break
				}
			}
		}
		if internetRoutingChanged {
			go func(eg schema.Egress) {
				logic.RebindInternetEgressClients(r.Context(), eg)
				ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
				_ = mq.PublishPeerUpdate(ctx, false)
			}(e)
		}
	}
	if len(normDomains) > 0 && !logic.HasEgressDomainAns(e) && !logic.IsAppProxyEgress(e) {
		if req.Nodes != nil {
			for nodeID := range req.Nodes {
				node, err := logic.GetNodeByID(nodeID)
				if err != nil {
					continue
				}
				host := &schema.Host{
					ID: node.HostID,
				}
				err = host.Get(r.Context())
				if err != nil {
					continue
				}
				for _, dom := range normDomains {
					mq.HostUpdate(&models.HostUpdate{
						Action: models.EgressUpdate,
						Host:   *host,
						EgressDomain: models.EgressDomain{
							ID:     e.ID,
							Host:   *host,
							Node:   node,
							Domain: dom,
						},
						Node: node,
					})
				}
			}
		}
	}
	// Internet egress disabled: detach clients from the exit relay, keep sticky
	// selection, then push peer updates so the mesh is not wiped (Remove-all).
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	if oldStatus && !e.Status && logic.IsEgressInternetGateway(e) {
		clients := logic.ListNodesBySelectedInternetEgress(r.Context(), e.Network, e.ID)
		go func(clients []models.Node) {
			clients = logic.FailOpenExitClientsKeepSelection(ctx, clients)
			_ = mq.PublishPeerUpdatesForExitClientsFirst(ctx, clients)
		}(clients)
	} else if !internetRoutingChanged {
		go mq.PublishPeerUpdate(ctx, false)
	}
	logic.ReturnSuccessResponseWithJson(w, r, e, "updated egress resource")
}

// @Summary     Delete Egress Resource
// @Router      /api/v1/egress [delete]
// @Tags        Egress
// @Security    oauth
// @Produce     json
// @Param       id query string true "Egress resource ID"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     401 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func deleteEgress(w http.ResponseWriter, r *http.Request) {

	id := r.URL.Query().Get("id")
	if id == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("id is required"), "badrequest"))
		return
	}
	e := schema.Egress{ID: id}
	err := e.Get(db.WithContext(r.Context()))
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.BadReq))
		return
	}
	if err := logic.EnforceRequestNetworkInTenant(r, e.TenantID, e.Network); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	err = e.Delete(db.WithContext(r.Context()))
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}
	if logic.IsEgressInternetGateway(e) {
		logic.ClearNodesSelectedInternetEgress(r.Context(), e.ID, e.Network)
	}
	logic.LogEvent(r.Context(), &models.Event{
		Action: schema.Delete,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   e.ID,
			Name: e.Name,
			Type: schema.EgressSub,
		},
		NetworkID: schema.NetworkID(e.Network),
		Origin:    schema.Dashboard,
		Diff: models.Diff{
			Old: e,
			New: nil,
		},
	})
	// delete related acl policies
	acls := logic.ListAcls(r.Context())
	for _, acl := range acls {

		for i := len(acl.Dst) - 1; i >= 0; i-- {
			if acl.Dst[i].ID == schema.EgressID && acl.Dst[i].Value == id {
				acl.Dst = append(acl.Dst[:i], acl.Dst[i+1:]...)
			}
		}
		if len(acl.Dst) == 0 {
			logic.DeleteAcl(r.Context(), acl)
		} else {
			logic.UpsertAcl(r.Context(), acl)
		}
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, false)
	logic.ReturnSuccessResponseWithJson(w, r, nil, "deleted egress resource")
}
