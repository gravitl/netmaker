package schema

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const tagMembersTable = "tag_members"

var ErrTagMemberIdentifiersNotProvided = errors.New("tag member identifiers not provided")

type TagMemberSubjectType string

const (
	TagMemberSubjectTypeNode      TagMemberSubjectType = "node"
	TagMemberSubjectTypeExtclient TagMemberSubjectType = "extclient"
)

type TagMember struct {
	TagID       string               `gorm:"primaryKey;column:tag_id"`
	SubjectType TagMemberSubjectType `gorm:"primaryKey;column:subject_type;index:idx_tag_members_subject,priority:3"`
	SubjectID   string               `gorm:"primaryKey;column:subject_id;index:idx_tag_members_subject,priority:4"`
	TenantID    string               `gorm:"not null;default:'';index:idx_tag_members_subject,priority:1"`
	NetworkID   string               `gorm:"not null;index:idx_tag_members_subject,priority:2"`
	CreatedAt   time.Time
}

func (m *TagMember) TableName() string {
	return tagMembersTable
}

func (m *TagMember) Create(ctx context.Context) error {
	if m.TagID == "" || m.SubjectType == "" || m.SubjectID == "" {
		return ErrTagMemberIdentifiersNotProvided
	}
	return db.FromContext(ctx).Model(&TagMember{}).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(m).Error
}

func (m *TagMember) Get(ctx context.Context) error {
	if m.TagID == "" || m.SubjectType == "" || m.SubjectID == "" {
		return ErrTagMemberIdentifiersNotProvided
	}
	return m.tenantQuery(ctx).
		Where("tag_id = ? AND subject_type = ? AND subject_id = ?", m.TagID, m.SubjectType, m.SubjectID).
		First(m).Error
}

func (m *TagMember) ListByTag(ctx context.Context, options ...dbtypes.Option) ([]TagMember, error) {
	if m.TagID == "" {
		return nil, ErrTagMemberIdentifiersNotProvided
	}
	query := m.tenantQuery(ctx).Where(fmt.Sprintf("%s.tag_id = ?", tagMembersTable), m.TagID)
	for _, opt := range options {
		query = opt(query)
	}
	var members []TagMember
	err := query.Find(&members).Error
	return members, err
}

func (m *TagMember) ListBySubject(ctx context.Context, options ...dbtypes.Option) ([]TagMember, error) {
	query, err := m.subjectQuery(ctx)
	if err != nil {
		return nil, err
	}
	for _, opt := range options {
		query = opt(query)
	}
	var members []TagMember
	err = query.Find(&members).Error
	return members, err
}

func (m *TagMember) ListAll(ctx context.Context, options ...dbtypes.Option) ([]TagMember, error) {
	query := m.tenantQuery(ctx)
	for _, opt := range options {
		query = opt(query)
	}
	var members []TagMember
	err := query.Find(&members).Error
	return members, err
}

func (m *TagMember) Delete(ctx context.Context) error {
	if m.TagID == "" || m.SubjectType == "" || m.SubjectID == "" {
		return ErrTagMemberIdentifiersNotProvided
	}
	return db.FromContext(ctx).
		Where("tag_id = ? AND subject_type = ? AND subject_id = ?", m.TagID, m.SubjectType, m.SubjectID).
		Delete(&TagMember{}).Error
}

func (m *TagMember) DeleteByTag(ctx context.Context) error {
	if m.TagID == "" {
		return ErrTagMemberIdentifiersNotProvided
	}
	return m.tenantQuery(ctx).
		Where(fmt.Sprintf("%s.tag_id = ?", tagMembersTable), m.TagID).
		Delete(&TagMember{}).Error
}

// DeleteByNetwork deletes the memberships of the subjects of the network.
func (m *TagMember) DeleteByNetwork(ctx context.Context) error {
	if m.NetworkID == "" {
		return ErrTagMemberIdentifiersNotProvided
	}
	return m.tenantQuery(ctx).Where(fmt.Sprintf("%s.network_id = ?", tagMembersTable), m.NetworkID).Delete(&TagMember{}).Error
}

func (m *TagMember) DeleteBySubject(ctx context.Context) error {
	query, err := m.subjectQuery(ctx)
	if err != nil {
		return err
	}
	return query.Delete(&TagMember{}).Error
}

func (m *TagMember) DeleteAll(ctx context.Context) error {
	if tenantID := scope.ID(ctx); tenantID != "" {
		return db.FromContext(ctx).Exec(fmt.Sprintf("DELETE FROM %s WHERE tenant_id = ?", tagMembersTable), tenantID).Error
	}
	return db.FromContext(ctx).Exec(fmt.Sprintf("DELETE FROM %s", tagMembersTable)).Error
}

func (m *TagMember) tenantQuery(ctx context.Context) *gorm.DB {
	query := db.FromContext(ctx).Model(&TagMember{})
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = query.Where(fmt.Sprintf("%s.tenant_id = ?", tagMembersTable), tenantID)
	}
	return query
}

func (m *TagMember) subjectQuery(ctx context.Context) (*gorm.DB, error) {
	if m.SubjectType == "" || m.SubjectID == "" || m.NetworkID == "" {
		return nil, ErrTagMemberIdentifiersNotProvided
	}
	return m.tenantQuery(ctx).
		Where(
			fmt.Sprintf("%[1]s.tenant_id = ? AND %[1]s.network_id = ? AND %[1]s.subject_type = ? AND %[1]s.subject_id = ?", tagMembersTable),
			m.TenantID, m.NetworkID, m.SubjectType, m.SubjectID,
		), nil
}
