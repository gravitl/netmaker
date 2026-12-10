package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
)

func aclHandlers(r *mux.Router) {
	r.HandleFunc("/api/v1/acls", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getAcls)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v2/acls", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listAclsPaginated)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/v1/acls/egress", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getEgressAcls)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v1/acls/policy_types", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(aclPolicyTypes)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v1/acls", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(createAcl)))).
		Methods(http.MethodPost).Queries("network", "{network}")
	r.HandleFunc("/api/v1/acls", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateAcl)))).
		Methods(http.MethodPut).Queries("network", "{network}")
	r.HandleFunc("/api/v1/acls", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(deleteAcl)))).
		Methods(http.MethodDelete).Queries("network", "{network}")
	r.HandleFunc("/api/v1/acls/debug", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(aclDebug)))).
		Methods(http.MethodGet)
}

// @Summary     List Acl Policy types
// @Router      /api/v1/acls/policy_types [get]
// @Tags        ACL
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.AclPolicyTypes
// @Failure     500 {object} models.ErrorResponse
func aclPolicyTypes(w http.ResponseWriter, r *http.Request) {
	srcGroupTypes := []models.AclGroupType{
		models.UserAclID,
		models.NodeTagID,
		models.NodeID,
	}
	// User groups remain Pro-only.
	if servercfg.IsPro {
		srcGroupTypes = []models.AclGroupType{
			models.UserAclID,
			models.UserGroupAclID,
			models.NodeTagID,
			models.NodeID,
		}
	}
	resp := models.AclPolicyTypes{
		RuleTypes: []models.AclPolicyType{
			models.DevicePolicy,
			models.UserPolicy,
		},
		AccessTypes: []models.AclAccessType{
			models.NetworkAccess,
			models.ManagedAccess,
		},
		SrcGroupTypes: srcGroupTypes,
		DstGroupTypes: []models.AclGroupType{
			models.NodeTagID,
			models.NodeID,
			models.EgressID,
			models.NetmakerIPAclID,
			// models.NetmakerSubNetRangeAClID,
		},
		ProtocolTypes: ceOrProProtocolTypes(),
	}
	logic.ReturnSuccessResponseWithJson(w, r, resp, "fetched acls types")
}

// ceOrProProtocolTypes returns Any-only protocol types on CE. Custom
// protocol/port policies are Pro-only.
func ceOrProProtocolTypes() []models.ProtocolType {
	anyType := models.ProtocolType{
		Name:       models.Any,
		AccessType: models.NetworkAccess,
		AllowedProtocols: []models.Protocol{
			models.ALL,
		},
		PortRange:        "All ports",
		AllowPortSetting: false,
	}
	if !servercfg.IsPro {
		return []models.ProtocolType{anyType}
	}
	return []models.ProtocolType{
		anyType,
		{
			Name:       models.Http,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.TCP,
			},
			PortRange: "80",
		},
		{
			Name:       models.Https,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.TCP,
			},
			PortRange: "443",
		},
		{
			Name:       models.AllTCP,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.TCP,
			},
			PortRange: "All ports",
		},
		{
			Name:       models.AllUDP,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.UDP,
			},
			PortRange: "All ports",
		},
		{
			Name:       models.ICMPService,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.ICMP,
			},
			PortRange: "",
		},
		{
			Name:       models.SSH,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.TCP,
			},
			PortRange: "22",
		},
		{
			Name:       models.ManagedSSH,
			AccessType: models.ManagedAccess,
			AllowedProtocols: []models.Protocol{
				models.TCP,
			},
			AllowPortSetting: false,
		},
		{
			Name:       models.Custom,
			AccessType: models.NetworkAccess,
			AllowedProtocols: []models.Protocol{
				models.UDP,
				models.TCP,
			},
			PortRange:        "All ports",
			AllowPortSetting: true,
		},
	}
}

func aclDebug(w http.ResponseWriter, r *http.Request) {
	nodeID, _ := url.QueryUnescape(r.URL.Query().Get("node"))
	peerID, _ := url.QueryUnescape(r.URL.Query().Get("peer"))
	peerIsStatic, _ := url.QueryUnescape(r.URL.Query().Get("peer_is_static"))
	node, err := logic.GetNodeByID(nodeID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	var peer models.Node
	if peerIsStatic == "true" {
		extclient, err := logic.GetExtClient(r.Context(), peerID, node.Network)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
		peer = models.ConvertToStaticNode(extclient)

	} else {
		peer, err = logic.GetNodeByID(peerID)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}
	type resp struct {
		IsNodeAllowed bool
		IsPeerAllowed bool
		Policies      []models.Acl
		IngressRules  []models.FwRule
		NodeAllPolicy bool
		EgressNets    map[string]models.Node
	}

	allowed, ps := logic.IsNodeAllowedToCommunicate(r.Context(), node, peer, true)
	isallowed := logic.PeerAllowed(r.Context(), node, peer, true)
	if logic.IsUserOwnedDevice(&node) || logic.IsUserOwnedDevice(&peer) {
		allowed = isallowed
		if owner := logic.NodeOwnerUsername(&node); owner != "" {
			_, ps = logic.IsUserAllowedToCommunicate(r.Context(), owner, peer)
		} else if owner := logic.NodeOwnerUsername(&peer); owner != "" {
			_, ps = logic.IsUserAllowedToCommunicate(r.Context(), owner, node)
		}
	}
	re := resp{
		IsNodeAllowed: allowed,
		IsPeerAllowed: isallowed,
		Policies:      ps,
	}
	if peerIsStatic == "true" {
		ingress, err := logic.GetNodeByID(peer.StaticNode.IngressGatewayID)
		if err == nil {
			re.IngressRules = logic.GetFwRulesOnIngressGateway(r.Context(), ingress)
		}
	}
	logic.ReturnSuccessResponseWithJson(w, r, re, "fetched all acls in the network ")
}

// @Summary     List Acls in a network
// @Router      /api/v1/acls [get]
// @Tags        ACL
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network ID"
// @Success     200 {array} models.Acl
// @Failure     500 {object} models.ErrorResponse
func getAcls(w http.ResponseWriter, r *http.Request) {
	netID := r.URL.Query().Get("network")
	if netID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network id param is missing"), "badrequest"))
		return
	}
	// check if network exists
	err := (&schema.Network{Name: netID}).Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	acls, err := logic.ListAclsByNetwork(r.Context(), schema.NetworkID(netID))
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get all network acl entries: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	logic.SortAclEntrys(acls[:])
	logic.PopulateAclPolicyTagNames(r.Context(), acls)
	logic.ReturnSuccessResponseWithJson(w, r, acls, "fetched all acls in the network "+netID)
}

// @Summary     List Egress Acls
// @Router      /api/v1/acls/egress [get]
// @Tags        ACL
// @Security    oauth
// @Produce     json
// @Param       egress_id query string true "Egress ID"
// @Success     200 {array} models.Acl
// @Failure     500 {object} models.ErrorResponse
func getEgressAcls(w http.ResponseWriter, r *http.Request) {
	eID := r.URL.Query().Get("egress_id")
	if eID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("egress id param is missing"), "badrequest"))
		return
	}
	e := schema.Egress{ID: eID}
	// check if network exists
	err := e.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceAPIKeyNetworkIfPresent(r.Context(), e.Network, schema.APIKeyPermissionRead); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	acls, err := logic.ListEgressAcls(r.Context(), eID)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get all network acl entries: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	logic.SortAclEntrys(acls[:])
	logic.PopulateAclPolicyTagNames(r.Context(), acls)
	logic.ReturnSuccessResponseWithJson(w, r, acls, "fetched acls for egress"+e.Name)
}

// @Summary     Create Acl
// @Router      /api/v1/acls [post]
// @Tags        ACL
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.Acl true "ACL policy details"
// @Success     200 {object} models.Acl
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func createAcl(w http.ResponseWriter, r *http.Request) {
	var req models.Acl
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		logger.Log(0, "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceAPIKeyNetworkIfPresent(r.Context(), string(req.NetworkID), schema.APIKeyPermissionModify); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	createdBy := r.Header.Get("user")
	if !logic.IsAPIKeyAuth(r.Context()) {
		user := &schema.User{Username: createdBy}
		err = user.Get(r.Context())
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
		createdBy = user.Username
	}
	err = logic.ValidateCreateAclReq(r.Context(), req)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	acl := req
	if err := logic.NormalizeAndValidateAclEgressIPs(&acl); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	acl.ID = uuid.New().String()
	acl.CreatedBy = createdBy
	acl.CreatedAt = time.Now().UTC()
	acl.Default = false
	if acl.ServiceType == models.Any {
		acl.Port = []string{}
		acl.Proto = models.ALL
	}
	err = logic.NormalizeAndValidateAclAccessType(&acl)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	// validate create acl policy
	if err := logic.IsAclPolicyValid(r.Context(), acl); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	err = logic.InsertAcl(r.Context(), acl)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	acl, err = logic.GetAcl(r.Context(), acl.ID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	src := logic.EventSourceForRequest(r.Context(), r.Header.Get("user"))
	logic.LogEvent(r.Context(), &models.Event{
		Action:      schema.Create,
		Source:      src,
		TriggeredBy: src.Name,
		Target: models.Subject{
			ID:   acl.ID,
			Name: acl.Name,
			Type: schema.AclSub,
		},
		NetworkID: acl.NetworkID,
		Origin:    schema.Dashboard,
	})
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, true)
	acls := []models.Acl{acl}
	logic.PopulateAclPolicyTagNames(r.Context(), acls)
	logic.ReturnSuccessResponseWithJson(w, r, acls[0], "created acl successfully")
}

// @Summary     Update Acl
// @Router      /api/v1/acls [put]
// @Tags        ACL
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.UpdateAclRequest true "ACL update details"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func updateAcl(w http.ResponseWriter, r *http.Request) {
	var updateAcl models.UpdateAclRequest
	err := json.NewDecoder(r.Body).Decode(&updateAcl)
	if err != nil {
		logger.Log(0, "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	acl, err := logic.GetAcl(r.Context(), updateAcl.ID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceAPIKeyNetworkIfPresent(r.Context(), string(acl.NetworkID), schema.APIKeyPermissionModify); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}

	action := schema.Update
	if updateAcl.Enabled && !acl.Enabled {
		action = schema.EnableAclPolicy
	} else if !updateAcl.Enabled && acl.Enabled {
		action = schema.DisableAclPolicy
	}

	if acl.IsManagedAccess() {
		managed := acl
		if updateAcl.Name != "" {
			managed.Name = updateAcl.Name
		}
		managed.Src = updateAcl.Src
		managed.Dst = updateAcl.Dst
		managed.SSHUsers = updateAcl.SSHUsers
		managed.Enabled = updateAcl.Enabled
		// Keep the request's network id so the mismatch check below still applies.
		managed.NetworkID = updateAcl.NetworkID
		updateAcl.Acl = managed
	} else {
		// The access type of a policy cannot be changed, whatever the request carries.
		updateAcl.Acl.AccessType = acl.AccessType
	}
	if err := logic.NormalizeAndValidateAclEgressIPs(&updateAcl.Acl); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.IsAclPolicyValid(r.Context(), updateAcl.Acl); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if updateAcl.Acl.NetworkID != acl.NetworkID {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("invalid policy, network id mismatch"), "badrequest"))
		return
	}
	if !acl.Default && updateAcl.NewName != "" {
		//check if policy exists with same name
		updateAcl.Acl.Name = updateAcl.NewName
	}
	err = logic.UpdateAcl(r.Context(), updateAcl.Acl, acl)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	logic.LogEvent(r.Context(), &models.Event{
		Action: action,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   acl.ID,
			Name: acl.Name,
			Type: schema.AclSub,
		},
		Diff: models.Diff{
			Old: acl,
			New: updateAcl.Acl,
		},
		NetworkID: acl.NetworkID,
		Origin:    schema.Dashboard,
	})
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, true)
	updatedAcl, err := logic.GetAcl(r.Context(), acl.ID)
	if err != nil {
		logic.ReturnSuccessResponse(w, r, "updated acl "+acl.Name)
		return
	}
	acls := []models.Acl{updatedAcl}
	logic.PopulateAclPolicyTagNames(r.Context(), acls)
	logic.ReturnSuccessResponseWithJson(w, r, acls[0], "updated acl "+acl.Name)
}

// @Summary     Delete Acl
// @Router      /api/v1/acls [delete]
// @Tags        ACL
// @Security    oauth
// @Produce     json
// @Param       acl_id query string true "ACL ID"
// @Success     200 {object} models.SuccessResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func deleteAcl(w http.ResponseWriter, r *http.Request) {
	aclID, _ := url.QueryUnescape(r.URL.Query().Get("acl_id"))
	if aclID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("acl id is required"), "badrequest"))
		return
	}
	acl, err := logic.GetAcl(r.Context(), aclID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceAPIKeyNetworkIfPresent(r.Context(), string(acl.NetworkID), schema.APIKeyPermissionModify); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	if acl.Default {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("cannot delete default policy"), "badrequest"))
		return
	}
	err = logic.DeleteAcl(r.Context(), acl)
	if err != nil {
		err = fmt.Errorf("failed to delete policy: %w", err)
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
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
			ID:   acl.ID,
			Name: acl.Name,
			Type: schema.AclSub,
		},
		NetworkID: acl.NetworkID,
		Origin:    schema.Dashboard,
		Diff: models.Diff{
			Old: acl,
			New: nil,
		},
	})
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go mq.PublishPeerUpdate(ctx, true)
	logic.ReturnSuccessResponse(w, r, "deleted acl "+acl.Name)
}
