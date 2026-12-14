package schema

import (
	"context"
	"fmt"
	"time"

	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const pendingHostsTable = "pending_hosts"

type PendingHost struct {
	ID            string         `gorm:"id" json:"id"`
	TenantID      string         `gorm:"default:'';index" json:"tenant_id"`
	HostID        string         `gorm:"host_id" json:"host_id"`
	Hostname      string         `gorm:"host_name" json:"host_name"`
	Network       string         `gorm:"network" json:"network"`
	PublicKey     string         `gorm:"public_key" json:"public_key"`
	EnrollmentKey datatypes.JSON `gorm:"enrollment_key_id" json:"enrollment_key_id"`
	OS            string         `gorm:"os" json:"os"`
	Version       string         `gorm:"version" json:"version"`
	Location      string         `gorm:"location" json:"location"` // Format: "lat,lon"
	RequestedAt   time.Time      `gorm:"requested_at" json:"requested_at"`
	// OwnerUsername is the user who registered the host, when this is a user device.
	OwnerUsername string `gorm:"-" json:"owner_username,omitempty"`
}

func (p *PendingHost) TableName() string {
	return pendingHostsTable
}

func (p *PendingHost) Get(ctx context.Context) error {
	return db.FromContext(ctx).Model(&PendingHost{}).Where("id = ?", p.ID).First(&p).Error
}

func (p *PendingHost) Create(ctx context.Context) error {
	return db.FromContext(ctx).Model(&PendingHost{}).Create(&p).Error
}

func (p *PendingHost) List(ctx context.Context) (pendingHosts []PendingHost, err error) {
	query := db.FromContext(ctx).Model(&PendingHost{})
	if p.Network != "" {
		query = query.Where(fmt.Sprintf("%s.network = ?", pendingHostsTable), p.Network)
	}
	if tenantID := scope.ID(ctx); tenantID != "" {
		// Include rows saved before user-device joins set tenant_id.
		query = query.Where(
			fmt.Sprintf("(%s.tenant_id = ? OR %s.tenant_id = '' OR %s.tenant_id IS NULL)", pendingHostsTable, pendingHostsTable, pendingHostsTable),
			tenantID,
		)
	}
	err = query.Find(&pendingHosts).Error
	return
}

func (p *PendingHost) Delete(ctx context.Context) error {
	return db.FromContext(ctx).Model(&PendingHost{}).Where("id = ?", p.ID).Delete(&p).Error
}
func (p *PendingHost) CheckIfPendingHostExists(ctx context.Context) error {
	return db.FromContext(ctx).Model(&PendingHost{}).Where("host_id = ? AND network = ?", p.HostID, p.Network).First(&p).Error
}

func (p *PendingHost) DeleteAllPendingHosts(ctx context.Context) error {
	query := db.FromContext(ctx).Model(&PendingHost{}).Where("host_id = ?", p.HostID)
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", pendingHostsTable), tenantID)(query)
	}
	return query.Delete(&p).Error
}

func (p *PendingHost) DeleteAll(ctx context.Context) error {
	if tenantID := scope.ID(ctx); tenantID != "" {
		return db.FromContext(ctx).Where(fmt.Sprintf("%s.tenant_id = ?", pendingHostsTable), tenantID).Delete(&PendingHost{}).Error
	}
	return db.FromContext(ctx).Exec(fmt.Sprintf("DELETE FROM %s", pendingHostsTable)).Error
}

func (p *PendingHost) ListByNetwork(ctx context.Context, options ...dbtypes.Option) ([]PendingHost, error) {
	var rows []struct {
		PendingHost `gorm:"embedded"`
		Owner       string
	}
	err := p.networkQuery(ctx, options...).Select(fmt.Sprintf("%s.*, COALESCE(h.owner_username, '') AS owner", pendingHostsTable)).Scan(&rows).Error
	pendingHosts := make([]PendingHost, 0, len(rows))
	for _, row := range rows {
		row.PendingHost.OwnerUsername = row.Owner
		pendingHosts = append(pendingHosts, row.PendingHost)
	}
	return pendingHosts, err
}

func (p *PendingHost) CountByNetwork(ctx context.Context, options ...dbtypes.Option) (int, error) {
	var count int64
	err := p.networkQuery(ctx, options...).Count(&count).Error
	return int(count), err
}

func (p *PendingHost) networkQuery(ctx context.Context, options ...dbtypes.Option) *gorm.DB {
	query := db.FromContext(ctx).Model(&PendingHost{}).
		Joins(fmt.Sprintf("LEFT JOIN %s h ON CAST(h.id AS TEXT) = %s.host_id AND h.tenant_id = %s.tenant_id", hostsTable, pendingHostsTable, pendingHostsTable)).
		Where(fmt.Sprintf("%s.network = ?", pendingHostsTable), p.Network)
	if tenantID := scope.ID(ctx); tenantID != "" {
		query = dbtypes.WithFilter(fmt.Sprintf("%s.tenant_id", pendingHostsTable), tenantID)(query)
	}
	for _, opt := range options {
		query = opt(query)
	}
	return query
}
