package logic

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"
)

// GetTag - fetches tag info
func GetTag(ctx context.Context, tagID models.TagID) (models.Tag, error) {
	network, name, ok := strings.Cut(tagID.String(), ".")
	if !ok {
		return models.Tag{}, gorm.ErrRecordNotFound
	}
	_tag := &schema.Tag{
		Name:    name,
		Network: &schema.Network{Name: network},
	}
	if err := _tag.Get(ctx); err != nil {
		return models.Tag{}, err
	}
	return ConvertSchemaTagToModelsTag(_tag), nil
}

// UpsertTag - updates the tag, creating it if it does not exist
func UpsertTag(ctx context.Context, tag models.Tag) error {
	_tag, err := ConvertModelsTagToSchemaTag(ctx, tag)
	if err != nil {
		return err
	}
	return _tag.Upsert(ctx)
}

// InsertTag - creates new tag
func InsertTag(ctx context.Context, tag models.Tag) error {
	if _, err := GetTag(ctx, tag.ID); err == nil {
		return fmt.Errorf("tag `%s` exists already", tag.ID)
	}
	_tag, err := ConvertModelsTagToSchemaTag(ctx, tag)
	if err != nil {
		return err
	}
	return _tag.Create(ctx)
}

// ConvertSchemaTagToModelsTag - converts the tag, its Network must be set
func ConvertSchemaTagToModelsTag(_tag *schema.Tag) models.Tag {
	var network string
	if _tag.Network != nil {
		network = _tag.Network.Name
	}
	return models.Tag{
		ID:        models.TagID(fmt.Sprintf("%s.%s", network, _tag.Name)),
		TagName:   _tag.Name,
		Network:   schema.NetworkID(network),
		ColorCode: _tag.ColorCode,
		CreatedBy: _tag.CreatedBy,
		CreatedAt: _tag.CreatedAt,
	}
}

// ConvertModelsTagToSchemaTag - converts the tag, resolving its network by
// name within the tenant in the context
func ConvertModelsTagToSchemaTag(ctx context.Context, tag models.Tag) (*schema.Tag, error) {
	network := &schema.Network{Name: tag.Network.String()}
	if err := network.Get(ctx); err != nil {
		return nil, err
	}
	return &schema.Tag{
		TenantID:  scope.ID(ctx),
		NetworkID: network.ID,
		Network:   network,
		Name:      tag.TagName,
		ColorCode: tag.ColorCode,
		CreatedBy: tag.CreatedBy,
		CreatedAt: tag.CreatedAt,
	}, nil
}

// DeleteTag - delete tag, will also untag hosts
func DeleteTag(ctx context.Context, tagID models.TagID, removeFromPolicy bool) error {
	networkName, tagName, ok := strings.Cut(tagID.String(), ".")
	if !ok {
		return gorm.ErrRecordNotFound
	}

	_tag := &schema.Tag{
		Name:    tagName,
		Network: &schema.Network{Name: networkName},
	}
	err := _tag.Get(ctx)
	if err != nil {
		return err
	}

	err = (&schema.TagMember{TagID: _tag.ID}).DeleteByTag(ctx)
	if err != nil {
		return err
	}

	if removeFromPolicy {
		// remove tag used on acl policy
		go RemoveDeviceTagFromAclPolicies(ctx, tagID, schema.NetworkID(networkName))
	}
	go RemoveTagFromEgress(schema.NetworkID(networkName), tagID)

	return _tag.Delete(ctx)
}

// ListTagsWithHosts - lists all tags with tagged hosts
func ListTagsWithNodes(ctx context.Context, netID schema.NetworkID) ([]models.TagListResp, error) {
	tags, err := ListNetworkTags(ctx, netID)
	if err != nil {
		return []models.TagListResp{}, err
	}
	tagsNodeMap := GetTagMapWithNodesByNetwork(ctx, netID, true)
	resp := []models.TagListResp{}
	for _, tagI := range tags {
		tagRespI := models.TagListResp{
			Tag:         tagI,
			UsedByCnt:   len(tagsNodeMap[tagI.ID]),
			TaggedNodes: logic.GetAllNodesAPI(tagsNodeMap[tagI.ID]),
		}
		resp = append(resp, tagRespI)
	}
	return resp, nil
}
func DeleteAllNetworkTags(ctx context.Context, networkID schema.NetworkID) {
	tags, _ := ListNetworkTags(ctx, networkID)
	for _, tagI := range tags {
		DeleteTag(ctx, tagI.ID, false)
	}
}

// ListNetworkTags - lists all tags in network
func ListNetworkTags(ctx context.Context, netID schema.NetworkID) ([]models.Tag, error) {
	_tags, err := (&schema.Tag{Network: &schema.Network{Name: netID.String()}}).ListByNetwork(ctx)
	if err != nil {
		return []models.Tag{}, err
	}
	tags := make([]models.Tag, 0, len(_tags))
	for i := range _tags {
		tags = append(tags, ConvertSchemaTagToModelsTag(&_tags[i]))
	}
	return tags, nil
}

// UpsertTaggedMembers - syncs the tag's members with taggedNodes. Only the members
// that were added or removed are written. Returns whether anything changed.
func UpsertTaggedMembers(ctx context.Context, tagID models.TagID, taggedNodes []models.ApiNode) (bool, error) {
	networkName, tagName, ok := strings.Cut(tagID.String(), ".")
	if !ok {
		return false, gorm.ErrRecordNotFound
	}
	_tag := &schema.Tag{
		Name:    tagName,
		Network: &schema.Network{Name: networkName},
	}
	err := _tag.Get(ctx)
	if err != nil {
		return false, err
	}

	// extclient name -> id, for the extclients of the network that can be
	// tagged (RAC/user extclients can't).
	extclients, err := (&schema.Extclient{NetworkID: _tag.NetworkID}).ListByNetwork(ctx)
	if err != nil {
		return false, err
	}
	extclientIDs := make(map[string]string, len(extclients))
	for _, extclient := range extclients {
		if extclient.RemoteAccessClientID != "" {
			continue
		}
		extclientIDs[extclient.Name] = extclient.ID
	}

	nodes, err := (&schema.Node{}).ListAll(ctx, dbtypes.WithFilter("network_id", _tag.NetworkID))
	if err != nil {
		return false, err
	}
	nodeIDs := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		nodeIDs[node.ID] = struct{}{}
	}

	type subject struct {
		subjectType schema.TagMemberSubjectType
		id          string
	}

	want := make(map[subject]struct{}, len(taggedNodes))
	for _, node := range taggedNodes {
		if node.IsStatic {
			extclientID, ok := extclientIDs[node.StaticNode.ClientID]
			if !ok {
				continue
			}
			want[subject{schema.TagMemberSubjectTypeExtclient, extclientID}] = struct{}{}
		} else {
			if _, ok := nodeIDs[node.ID]; !ok {
				continue
			}
			want[subject{schema.TagMemberSubjectTypeNode, node.ID}] = struct{}{}
		}
	}

	current, err := (&schema.TagMember{TagID: _tag.ID}).ListByTag(ctx)
	if err != nil {
		return false, err
	}

	var changed bool
	for _, member := range current {
		key := subject{member.SubjectType, member.SubjectID}
		if _, ok := want[key]; ok {
			// already a member.
			delete(want, key)
			continue
		}
		if err := member.Delete(ctx); err != nil {
			return changed, err
		}
		changed = true
	}

	for key := range want {
		err := (&schema.TagMember{
			TagID:       _tag.ID,
			SubjectType: key.subjectType,
			SubjectID:   key.id,
			TenantID:    _tag.TenantID,
			NetworkID:   _tag.NetworkID,
		}).Create(ctx)
		if err != nil {
			return changed, err
		}
		changed = true
	}

	return changed, nil
}

// SortTagEntrys - Sorts slice of Tag entries by their id
func SortTagEntrys(tags []models.TagListResp) {
	sort.Slice(tags, func(i, j int) bool {
		return tags[i].ID < tags[j].ID
	})
}

func CheckIDSyntax(id string) error {
	if id == "" {
		return errors.New("name is required")
	}
	if len(id) < 3 {
		return errors.New("name should have min 3 characters")
	}
	reg, err := regexp.Compile("^[a-zA-Z0-9- ]+$")
	if err != nil {
		return err
	}
	if !reg.MatchString(id) {
		return errors.New("invalid name. allowed characters are [a-zA-Z-]")
	}
	return nil
}

func CreateDefaultTags(ctx context.Context, netID schema.NetworkID) {
	// create tag for gws in the network
	tag := models.Tag{
		ID:        models.TagID(fmt.Sprintf("%s.%s", netID.String(), models.GwTagName)),
		TagName:   models.GwTagName,
		Network:   netID,
		CreatedBy: "auto",
		CreatedAt: time.Now().UTC(),
	}
	_, err := GetTag(ctx, tag.ID)
	if err == nil {
		return
	}
	err = InsertTag(ctx, tag)
	if err != nil {
		slog.Error("failed to create gw tag", "error", err.Error())
		return
	}
}
