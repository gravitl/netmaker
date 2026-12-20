package schema

import (
	"context"
	"fmt"
	"time"

	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/db/expr"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const nameserversTable = "nameservers"

type Nameserver struct {
	ID          string                                `gorm:"primaryKey" json:"id"`
	TenantID    string                                `gorm:"default:'';index" json:"tenant_id"`
	Name        string                                `gorm:"name" json:"name"`
	NetworkID   string                                `gorm:"network_id" json:"network_id"`
	Description string                                `gorm:"description" json:"description"`
	Default     bool                                  `gorm:"column:default" json:"default"`
	Fallback    bool                                  `gorm:"fallback" json:"fallback"`
	Servers     datatypes.JSONSlice[string]           `gorm:"servers" json:"servers"`
	MatchAll    bool                                  `gorm:"match_all" json:"match_all"`
	Domains     datatypes.JSONSlice[NameserverDomain] `gorm:"domains" json:"domains"`
	// TODO: deprecate
	MatchDomains datatypes.JSONSlice[string] `gorm:"match_domains" json:"match_domains"`
	Tags         datatypes.JSONMap           `gorm:"tags" json:"tags"`
	Nodes        datatypes.JSONMap           `gorm:"nodes" json:"nodes"`
	Users        datatypes.JSONMap           `gorm:"users" json:"users"`
	UserGroups   datatypes.JSONMap           `gorm:"user_groups" json:"user_groups"`
	Status       bool                        `gorm:"status" json:"status"`
	CreatedBy    string                      `gorm:"created_by" json:"created_by"`
	CreatedAt    time.Time                   `gorm:"created_at" json:"created_at"`
	UpdatedAt    time.Time                   `gorm:"updated_at" json:"updated_at"`
}

type NameserverDomain struct {
	Domain         string `json:"domain"`
	IsSearchDomain bool   `json:"is_search_domain"`
	IsADDomain     bool   `json:"is_ad_domain"`
}

func (ns *Nameserver) TableName() string {
	return nameserversTable
}

func (ns *Nameserver) Get(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Nameserver{}).Where("id = ?", ns.ID).First(&ns).Error
}

func (ns *Nameserver) Update(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Nameserver{}).Where("id = ?", ns.ID).Updates(&ns).Error
}

func (ns *Nameserver) Create(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Nameserver{}).Create(&ns).Error
}

func (ns *Nameserver) ListAll(ctx context.Context) (dnsli []Nameserver, err error) {
	query := db.FromContext(ctx).Model(&Nameserver{})
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", nameserversTable), tenantID)(query)
	}
	err = query.Find(&dnsli).Error
	return
}

func (ns *Nameserver) ListByNetwork(ctx context.Context, options ...dbtypes.Option) (dnsli []Nameserver, err error) {
	err = ns.networkQuery(ctx, options...).Find(&dnsli).Error
	return
}

func (ns *Nameserver) CountByNetwork(ctx context.Context, options ...dbtypes.Option) (int, error) {
	var count int64
	err := ns.networkQuery(ctx, options...).Count(&count).Error
	return int(count), err
}

func (ns *Nameserver) networkQuery(ctx context.Context, options ...dbtypes.Option) *gorm.DB {
	query := db.FromContext(ctx).Model(&Nameserver{}).Where("network_id = ?", ns.NetworkID)
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", nameserversTable), tenantID)(query)
	}
	for _, opt := range options {
		query = opt(query)
	}
	return query
}

func (ns *Nameserver) Delete(ctx context.Context, options ...dbtypes.Option) error {
	query := db.FromContext(ctx).Model(&Nameserver{})
	if tenantID := scope.ID(ctx); tenantID != "" {
		options = append(options, dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", nameserversTable), tenantID))
	}
	for _, opt := range options {
		query = opt(query)
	}
	if ns.ID != "" {
		query = query.Where("id = ?", ns.ID)
	}
	return query.Delete(&Nameserver{}).Error
}

// RemoveUser removes username from the users of every nameserver in the tenant.
func (ns *Nameserver) RemoveUser(ctx context.Context, username string) error {
	return ns.removeKey(ctx, "users", username)
}

// RemoveUserGroup removes groupID from the user groups of every nameserver in the tenant.
func (ns *Nameserver) RemoveUserGroup(ctx context.Context, groupID string) error {
	return ns.removeKey(ctx, "user_groups", groupID)
}

func (ns *Nameserver) removeKey(ctx context.Context, col, key string) error {
	query := db.FromContext(ctx).Model(&Nameserver{})
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", nameserversTable), tenantID)(query)
	}
	return query.
		Where(expr.WhereHasKey(col, key)).
		UpdateColumn(col, expr.Remove(col, key)).
		Error
}

func (ns *Nameserver) UpdateStatus(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Nameserver{}).Where("id = ?", ns.ID).Updates(map[string]any{
		"status": ns.Status,
	}).Error
}

func (ns *Nameserver) UpdateMatchAll(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Nameserver{}).Where("id = ?", ns.ID).Updates(map[string]any{
		"match_all": ns.MatchAll,
	}).Error
}

func (ns *Nameserver) UpdateFallback(ctx context.Context) error {
	return db.FromContext(ctx).Model(&Nameserver{}).Where("id = ?", ns.ID).Updates(map[string]any{
		"fallback": ns.Fallback,
	}).Error
}
