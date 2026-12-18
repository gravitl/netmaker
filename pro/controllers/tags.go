package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	proLogic "github.com/gravitl/netmaker/pro/logic"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"
)

func TagHandlers(r *mux.Router) {
	r.HandleFunc("/api/v1/tags", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getTags)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v2/tags", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(listTagsPaginated)))).
		Methods(http.MethodGet).Queries("network", "{network}")
	r.HandleFunc("/api/v1/tags", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(createTag)))).
		Methods(http.MethodPost).Queries("network", "{network}")
	r.HandleFunc("/api/v1/tags", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateTag)))).
		Methods(http.MethodPut).Queries("network", "{network}")
	r.HandleFunc("/api/v1/tags", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(deleteTag)))).
		Methods(http.MethodDelete).Queries("network", "{network}")

}

// @Summary     List Tags in a network
// @Router      /api/v1/tags [get]
// @Tags        TAG
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network ID"
// @Success     200 {array} models.TagListRespNodes
// @Failure     500 {object} models.ErrorResponse
func getTags(w http.ResponseWriter, r *http.Request) {
	netID, _ := url.QueryUnescape(r.URL.Query().Get("network"))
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
	tags, err := proLogic.ListTagsWithNodes(r.Context(), schema.NetworkID(netID))
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to get all network tag entries: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}
	proLogic.SortTagEntrys(tags[:])
	logic.ReturnSuccessResponseWithJson(w, r, tags, "fetched all tags in the network "+netID)
}

// @Summary     List Tags in a network (paginated)
// @Router      /api/v2/tags [get]
// @Tags        TAG
// @Security    oauth
// @Produce     json
// @Param       network query string true "Network ID"
// @Param       q query string false "Search by tag name"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page"
// @Success     200 {object} models.PaginatedResponse
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func listTagsPaginated(w http.ResponseWriter, r *http.Request) {
	netID := r.URL.Query().Get("network")
	if netID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("network id param is missing"), logic.BadReq))
		return
	}
	network := &schema.Network{Name: netID}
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
	search := dbtypes.WithSearchQuery(r.URL.Query().Get("q"), "name")
	_tags, err := (&schema.Tag{NetworkID: network.ID}).ListByNetwork(
		r.Context(),
		search,
		dbtypes.InAscOrder("name"),
		dbtypes.WithPagination(page, perPage),
	)
	if err != nil {
		logger.Log(0, r.Header.Get("user"), "failed to list network tags: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}
	total, err := (&schema.Tag{}).Count(r.Context(), dbtypes.WithFilter("network_id", network.ID), search)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
		return
	}
	// Load only the nodes and ext clients that are members of this page's tags.
	tagsNodeMap := make(map[string][]models.Node, len(_tags))
	if len(_tags) > 0 {
		tagIDs := make([]interface{}, 0, len(_tags))
		for _, t := range _tags {
			tagIDs = append(tagIDs, t.ID)
		}
		members, err := (&schema.TagMember{}).ListAll(r.Context(),
			dbtypes.WithFilter("network_id", network.ID),
			dbtypes.WithFilter("tag_id", tagIDs...),
		)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
			return
		}
		var nodeIDs, extclientIDs []string
		for _, member := range members {
			switch member.SubjectType {
			case schema.TagMemberSubjectTypeNode:
				nodeIDs = append(nodeIDs, member.SubjectID)
			case schema.TagMemberSubjectTypeExtclient:
				extclientIDs = append(extclientIDs, member.SubjectID)
			}
		}
		nodes := make(map[string]models.Node, len(nodeIDs))
		if len(nodeIDs) > 0 {
			ids := make([]interface{}, 0, len(nodeIDs))
			for _, id := range nodeIDs {
				ids = append(ids, id)
			}
			_nodes, err := (&schema.Node{}).ListAll(r.Context(),
				dbtypes.WithPreloads("Host"),
				dbtypes.WithFilter("network_id", network.ID),
				dbtypes.WithFilter("nodes_v1.id", ids...),
			)
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
				return
			}
			withTags := logic.WithTagMembers(r.Context(), schema.TagMemberSubjectTypeNode, network.ID, nodeIDs...)
			for i := range _nodes {
				_nodes[i].Network = network
				node := logic.ConvertSchemaNodeToModelsNodeWithContext(r.Context(), &_nodes[i], logic.SkipViolations(), withTags)
				if node == nil {
					continue
				}
				nodes[_nodes[i].ID] = *node
			}
		}
		extclients := make(map[string]models.Node, len(extclientIDs))
		if len(extclientIDs) > 0 {
			ids := make([]interface{}, 0, len(extclientIDs))
			for _, id := range extclientIDs {
				ids = append(ids, id)
			}
			_extclients, err := (&schema.Extclient{NetworkID: network.ID}).ListByNetwork(r.Context(),
				dbtypes.WithFilter("extclients_v1.remote_access_client_id", ""),
				dbtypes.WithFilter("extclients_v1.id", ids...),
			)
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
				return
			}
			withTags := logic.WithTagMembers(r.Context(), schema.TagMemberSubjectTypeExtclient, network.ID, extclientIDs...)
			for i := range _extclients {
				extclient := logic.ConvertSchemaExtclientToModelsExtClientWithContext(r.Context(), &_extclients[i], logic.SkipViolations(), withTags)
				extclients[_extclients[i].ID] = models.ConvertToStaticNode(*extclient)
			}
		}
		for _, member := range members {
			var node models.Node
			var ok bool
			switch member.SubjectType {
			case schema.TagMemberSubjectTypeNode:
				node, ok = nodes[member.SubjectID]
			case schema.TagMemberSubjectTypeExtclient:
				node, ok = extclients[member.SubjectID]
			}
			if ok {
				tagsNodeMap[member.TagID] = append(tagsNodeMap[member.TagID], node)
			}
		}
	}
	tags := make([]models.TagListResp, 0, len(_tags))
	for i := range _tags {
		_tags[i].Network = network
		tag := proLogic.ConvertSchemaTagToModelsTag(&_tags[i])
		tags = append(tags, models.TagListResp{Tag: tag, UsedByCnt: len(tagsNodeMap[_tags[i].ID]), TaggedNodes: logic.GetAllNodesAPI(tagsNodeMap[_tags[i].ID])})
	}
	logic.ReturnSuccessResponseWithJson(w, r, models.PaginatedResponse{Data: tags, Page: page, PerPage: perPage, Total: total, TotalPages: max(1, (total+perPage-1)/perPage)}, "fetched tags in the network "+netID)
}

// @Summary     Create Tag
// @Router      /api/v1/tags [post]
// @Tags        TAG
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.CreateTagReq true "Tag creation request"
// @Success     200 {object} models.TagListRespNodes
// @Failure     500 {object} models.ErrorResponse
func createTag(w http.ResponseWriter, r *http.Request) {
	var req models.CreateTagReq
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		logger.Log(0, "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceRequestNetwork(r, req.Network.String()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	user := &schema.User{Username: r.Header.Get("user")}
	err = user.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	// check if tag network exists
	network := &schema.Network{
		Name: req.Network.String(),
	}
	err = network.Get(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("failed to get network details for "+req.Network.String()), "badrequest"))
		return
	}
	// check if tag exists
	tag := models.Tag{
		ID:        models.TagID(fmt.Sprintf("%s.%s", req.Network, req.TagName)),
		TagName:   req.TagName,
		Network:   req.Network,
		CreatedBy: user.Username,
		ColorCode: req.ColorCode,
		CreatedAt: time.Now().UTC(),
	}
	_, err = proLogic.GetTag(r.Context(), tag.ID)
	if err == nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("tag with id %s exists already", tag.TagName), "badrequest"))
		return
	}
	// validate name
	err = proLogic.CheckIDSyntax(tag.TagName)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	err = proLogic.InsertTag(r.Context(), tag)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		_, err := proLogic.UpsertTaggedMembers(ctx, tag.ID, req.TaggedNodes)
		if err != nil {
			logger.Log(0, fmt.Sprintf("failed to assign tag %s: %v", tag.TagName, err.Error()))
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
			ID:   tag.ID.String(),
			Name: tag.TagName,
			Type: schema.TagSub,
		},
		NetworkID: tag.Network,
		Origin:    schema.Dashboard,
	})
	go mq.PublishPeerUpdate(ctx, false)

	var res models.TagListRespNodes = models.TagListRespNodes{
		Tag:         tag,
		UsedByCnt:   len(req.TaggedNodes),
		TaggedNodes: req.TaggedNodes,
	}

	logic.ReturnSuccessResponseWithJson(w, r, res, "created tag successfully")
}

// @Summary     Update Tag
// @Router      /api/v1/tags [put]
// @Tags        TAG
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.UpdateTagReq true "Tag update request"
// @Success     200 {object} models.TagListRespNodes
// @Failure     500 {object} models.ErrorResponse
func updateTag(w http.ResponseWriter, r *http.Request) {
	var updateTag models.UpdateTagReq
	err := json.NewDecoder(r.Body).Decode(&updateTag)
	if err != nil {
		logger.Log(0, "error decoding request body: ",
			err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}

	tag, err := proLogic.GetTag(r.Context(), updateTag.ID)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceRequestNetwork(r, tag.Network.String()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	updateTag.Network = tag.Network
	if err := logic.ErrTaggingUserDevicesAsEgressRouters(r.Context(), updateTag.ID, string(tag.Network), updateTag.TaggedNodes); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	e := &models.Event{
		Action: schema.Update,
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   tag.ID.String(),
			Name: tag.TagName,
			Type: schema.TagSub,
		},
		Diff: models.Diff{
			Old: tag,
		},
		NetworkID: tag.Network,
		Origin:    schema.Dashboard,
	}
	updateTag.NewName = strings.TrimSpace(updateTag.NewName)
	if updateTag.NewName == tag.TagName {
		updateTag.NewName = ""
	}
	var newID models.TagID
	if updateTag.NewName != "" {
		// validate name
		err = proLogic.CheckIDSyntax(updateTag.NewName)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
		newID = models.TagID(fmt.Sprintf("%s.%s", tag.Network, updateTag.NewName))
		_, err = proLogic.GetTag(r.Context(), newID)
		if err == nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("tag `%s` exists already", newID), "badrequest"))
			return
		}
	}
	colorChanged := updateTag.ColorCode != "" && updateTag.ColorCode != tag.ColorCode
	if updateTag.NewName != "" || colorChanged {
		_tag := &schema.Tag{
			Name:    tag.TagName,
			Network: &schema.Network{Name: tag.Network.String()},
		}
		err = _tag.Get(r.Context())
		if err == nil {
			if updateTag.NewName != "" {
				_tag.Name = updateTag.NewName
			}
			if colorChanged {
				_tag.ColorCode = updateTag.ColorCode
			}
			err = _tag.Update(r.Context())
		}
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
		if updateTag.NewName != "" {
			tag.ID = newID
			tag.TagName = updateTag.NewName
		}
		if colorChanged {
			tag.ColorCode = updateTag.ColorCode
		}
	}
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		changed, err := proLogic.UpsertTaggedMembers(ctx, tag.ID, updateTag.TaggedNodes)
		if err != nil {
			slog.Error("failed to update tag members", "tag", tag.ID, "error", err)
		}
		if updateTag.NewName != "" {
			proLogic.UpdateDeviceTag(ctx, updateTag.ID, newID, tag.Network)
			changed = true
		}
		if changed {
			mq.PublishPeerUpdate(ctx, false)
		}
	}(ctx)
	e.Diff.New = updateTag
	logic.LogEvent(r.Context(), e)
	var res = models.TagListRespNodes{
		Tag:         tag,
		UsedByCnt:   len(updateTag.TaggedNodes),
		TaggedNodes: updateTag.TaggedNodes,
	}
	go proLogic.RunPostureChecksForTenant(ctx)
	logic.ReturnSuccessResponseWithJson(w, r, res, "updated tags")
}

// @Summary     Delete Tag
// @Router      /api/v1/tags [delete]
// @Tags        TAG
// @Security    oauth
// @Produce     json
// @Param       tag_id query string true "Tag ID to delete"
// @Success     200 {object} models.SuccessResponse
// @Failure     500 {object} models.ErrorResponse
func deleteTag(w http.ResponseWriter, r *http.Request) {
	tagID, _ := url.QueryUnescape(r.URL.Query().Get("tag_id"))
	if tagID == "" {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("role is required"), "badrequest"))
		return
	}
	tag, err := proLogic.GetTag(r.Context(), models.TagID(tagID))
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.EnforceRequestNetwork(r, tag.Network.String()); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Forbidden))
		return
	}
	// check if active policy is using the tag
	if proLogic.CheckIfTagAsActivePolicy(r.Context(), tag.ID, tag.Network) {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("tag is currently in use by an active policy"), "badrequest"))
		return
	}
	err = proLogic.DeleteTag(r.Context(), models.TagID(tagID), true)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go func(ctx context.Context) {
		proLogic.RemoveTagFromNetwork(ctx, tag.ID, tag.Network)
		proLogic.RemoveDeviceTagFromAclPolicies(ctx, tag.ID, tag.Network)
		proLogic.RemoveTagFromPostureChecks(tag.ID, tag.Network)
		proLogic.RemoveTagFromNameservers(tag.ID, tag.Network)
		logic.RemoveTagFromEnrollmentKeys(tag.ID)
		mq.PublishPeerUpdate(ctx, false)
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
			ID:   tag.ID.String(),
			Name: tag.TagName,
			Type: schema.TagSub,
		},
		NetworkID: tag.Network,
		Origin:    schema.Dashboard,
		Diff: models.Diff{
			Old: tag,
			New: nil,
		},
	})
	logic.ReturnSuccessResponse(w, r, "deleted tag "+tagID)
}
