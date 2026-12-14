package logic

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
// keys. Keys that name no tag of the network are skipped.
func SetTagMembers(ctx context.Context, network *schema.Network, keys map[models.TagID]struct{}, subjectType schema.TagMemberSubjectType, subjectID string) error {
	err := (&schema.TagMember{
		SubjectType: subjectType,
		SubjectID:   subjectID,
		TenantID:    network.TenantID,
		NetworkID:   network.ID,
	}).DeleteBySubject(ctx)
	if err != nil {
		return err
	}
	for key := range keys {
		err := AddTagMember(ctx, network, key, subjectType, subjectID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	return nil
}
