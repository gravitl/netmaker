package logic

import (
	"context"
	"errors"
	"fmt"
	"strings"

	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"gorm.io/gorm"
)

// tagOfKey resolves the tag key (<network name>.<tag name>) to the tag of
// the network.
func tagOfKey(ctx context.Context, network *schema.Network, key models.TagID) (*schema.Tag, error) {
	name, ok := strings.CutPrefix(key.String(), network.Name+".")
	if !ok || name == "" {
		return nil, fmt.Errorf("tag %s is not a tag of network %s: %w", key, network.Name, gorm.ErrRecordNotFound)
	}
	tag := &schema.Tag{NetworkID: network.ID, Name: name}
	if err := tag.Get(ctx); err != nil {
		return nil, err
	}
	return tag, nil
}

// AddTagMember adds the subject to the tag identified by key. It returns
// gorm.ErrRecordNotFound if the network has no such tag.
func AddTagMember(ctx context.Context, network *schema.Network, key models.TagID, subjectType schema.TagMemberSubjectType, subjectID string) error {
	tag, err := tagOfKey(ctx, network, key)
	if err != nil {
		return err
	}
	return (&schema.TagMember{
		TagID:       tag.ID,
		SubjectType: subjectType,
		SubjectID:   subjectID,
		TenantID:    network.TenantID,
		NetworkID:   network.ID,
	}).Create(ctx)
}

// RemoveTagMember removes the subject from the tag identified by key. It
// returns gorm.ErrRecordNotFound if the network has no such tag.
func RemoveTagMember(ctx context.Context, network *schema.Network, key models.TagID, subjectType schema.TagMemberSubjectType, subjectID string) error {
	tag, err := tagOfKey(ctx, network, key)
	if err != nil {
		return err
	}
	return (&schema.TagMember{
		TagID:       tag.ID,
		SubjectType: subjectType,
		SubjectID:   subjectID,
	}).Delete(ctx)
}

// SetTagMembers replaces the tags of the subject with the tags identified by
// keys. Keys that name no tag of the network are skipped. Only the tags that
// changed are added or removed.
func SetTagMembers(ctx context.Context, network *schema.Network, keys map[models.TagID]struct{}, subjectType schema.TagMemberSubjectType, subjectID string) error {
	// tag id -> wanted.
	want := make(map[string]struct{}, len(keys))
	for key := range keys {
		tag, err := tagOfKey(ctx, network, key)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return err
		}
		want[tag.ID] = struct{}{}
	}

	current, err := (&schema.TagMember{
		SubjectType: subjectType,
		SubjectID:   subjectID,
		TenantID:    network.TenantID,
		NetworkID:   network.ID,
	}).ListBySubject(ctx)
	if err != nil {
		return err
	}

	for _, member := range current {
		if _, ok := want[member.TagID]; ok {
			// already a member.
			delete(want, member.TagID)
			continue
		}
		err = member.Delete(ctx)
		if err != nil {
			return err
		}
	}

	for tagID := range want {
		err = (&schema.TagMember{
			TagID:       tagID,
			SubjectType: subjectType,
			SubjectID:   subjectID,
			TenantID:    network.TenantID,
			NetworkID:   network.ID,
		}).Create(ctx)
		if err != nil {
			return err
		}
	}

	return nil
}

// ListTagMembers lists the tags, by id, of the subjects of the type in the
// network, or in the tenant if networkID is empty, by subject. If subjectIDs
// are given, only those subjects are listed.
func ListTagMembers(ctx context.Context, subjectType schema.TagMemberSubjectType, networkID string, subjectIDs ...string) (map[string][]string, error) {
	options := []dbtypes.Option{dbtypes.WithFilter("subject_type", subjectType)}
	if networkID != "" {
		options = append(options, dbtypes.WithFilter("network_id", networkID))
	}
	if len(subjectIDs) > 0 {
		ids := make([]interface{}, 0, len(subjectIDs))
		for _, id := range subjectIDs {
			ids = append(ids, id)
		}
		options = append(options, dbtypes.WithFilter("subject_id", ids...))
	}
	members, err := (&schema.TagMember{}).ListAll(ctx, options...)
	if err != nil {
		return nil, err
	}
	tagMembers := make(map[string][]string)
	for _, member := range members {
		tagMembers[member.SubjectID] = append(tagMembers[member.SubjectID], member.TagID)
	}
	return tagMembers, nil
}

// ListTagNames lists the names, by id, of the tags of the network, or of the
// tenant if networkID is empty.
//
// TODO: remove once tags are referred to by id instead of by
// <network name>.<tag name>.
func ListTagNames(ctx context.Context, networkID string) (map[string]string, error) {
	var options []dbtypes.Option
	if networkID != "" {
		options = append(options, dbtypes.WithFilter("network_id", networkID))
	}
	tags, err := (&schema.Tag{}).ListAll(ctx, options...)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(tags))
	for _, tag := range tags {
		names[tag.ID] = tag.Name
	}
	return names, nil
}

// TagKeys returns the tags as <network name>.<tag name>.
//
// TODO: remove once tags are referred to by id.
func TagKeys(networkName string, tagIDs []string, names map[string]string) map[models.TagID]struct{} {
	tags := make(map[models.TagID]struct{}, len(tagIDs))
	for _, tagID := range tagIDs {
		if name, ok := names[tagID]; ok {
			tags[models.TagID(networkName+"."+name)] = struct{}{}
		}
	}
	return tags
}
