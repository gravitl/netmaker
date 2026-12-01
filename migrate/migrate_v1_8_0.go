package migrate

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/migrate/types"
	"github.com/gravitl/netmaker/orchestrator"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func migrateV1_8_0(ctx context.Context) error {
	err := migrateExtClients(ctx)
	if err != nil {
		return err
	}

	err = migrateAcls(ctx)
	if err != nil {
		return err
	}

	err = migrateTags(ctx)
	if err != nil {
		return err
	}

	err = migrateDNSEntries(ctx)
	if err != nil {
		return err
	}

	err = migrateUserGroups(ctx)
	if err != nil {
		return err
	}

	err = migrateUserRoles(ctx)
	if err != nil {
		return err
	}

	err = migrateUserEmailUsernamesToLowercase(ctx)
	if err != nil {
		return err
	}

	err = resetHostOwnerUsernames(ctx)
	if err != nil {
		return err
	}

	err = migrateNameserverToAllowAllUsers(ctx)
	if err != nil {
		return err
	}

	// runs after the extclients are migrated, since the addresses of the
	// extclients are allocated to their ids.
	return migrateIPAllocations(ctx)
}

// networkIDs resolves network names to network ids within tenants, caching
// the results. An empty id is returned for networks that don't exist.
type networkIDs map[string]map[string]string

func (n networkIDs) get(ctx context.Context, tenantID, name string) (string, error) {
	if n[tenantID] == nil {
		n[tenantID] = make(map[string]string)
	}
	if id, ok := n[tenantID][name]; ok {
		return id, nil
	}

	var network schema.Network
	err := db.FromContext(ctx).Model(&schema.Network{}).
		Where("tenant_id = ? AND name = ?", tenantID, name).
		First(&network).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	n[tenantID][name] = network.ID
	return network.ID, nil
}

// unscopedKey returns the key without the tenant prefix it was stored with
// before v1.8.0.
func unscopedKey(tenantID, key string) string {
	return strings.TrimPrefix(key, tenantID+"::")
}

// idForSlug returns the slug as the id if it's a uuid, so that the ids of
// custom resources are kept, else a new uuid.
func idForSlug(slug string) string {
	if _, err := uuid.Parse(slug); err == nil && len(slug) == 36 {
		return slug
	}
	return uuid.NewString()
}

func migrateExtClients(ctx context.Context) error {
	if !db.FromContext(ctx).Migrator().HasTable(&types.ExtClientRecord{}) {
		return nil
	}

	var records []types.ExtClientRecord
	if err := db.FromContext(ctx).Find(&records).Error; err != nil {
		return err
	}

	networks := make(networkIDs)
	for _, record := range records {
		extclient := record.Value.Data()
		if extclient.ClientID == "" {
			logger.Log(0, fmt.Sprintf("skipping migration of extclient record %s: no client id", record.Key))
			continue
		}

		networkID, err := networks.get(ctx, record.TenantID, extclient.Network)
		if err != nil {
			return err
		}
		if networkID == "" {
			logger.Log(0, fmt.Sprintf(
				"skipping migration of extclient %s: network %s (tenant %s) not found",
				extclient.ClientID, extclient.Network, record.TenantID,
			))
			continue
		}

		_extclient := &schema.Extclient{
			ID:                          uuid.NewString(),
			TenantID:                    record.TenantID,
			NetworkID:                   networkID,
			Name:                        extclient.ClientID,
			PrivateKey:                  extclient.PrivateKey,
			PublicKey:                   extclient.PublicKey,
			DNS:                         extclient.DNS,
			Address:                     extclient.Address,
			Address6:                    extclient.Address6,
			IngressGatewayID:            extclient.IngressGatewayID,
			IngressGatewayEndpoint:      extclient.IngressGatewayEndpoint,
			AllowedIPs:                  extclient.AllowedIPs,
			ExtraAllowedIPs:             extclient.ExtraAllowedIPs,
			IncludeNetworkEgressRanges:  extclient.IncludeNetworkEgressRanges,
			PostUp:                      extclient.PostUp,
			PostDown:                    extclient.PostDown,
			SelectedInternetEgressID:    extclient.SelectedInternetEgressID,
			Enabled:                     extclient.Enabled,
			OwnerID:                     extclient.OwnerID,
			Status:                      extclient.Status,
			PostureCheckSeverity:        extclient.PostureCheckVolationSeverityLevel,
			PostureCheckLastEvaluatedAt: extclient.LastEvaluatedAt,
			RemoteAccessClientID:        extclient.RemoteAccessClientID,
			OS:                          extclient.OS,
			OSFamily:                    extclient.OSFamily,
			OSVersion:                   extclient.OSVersion,
			KernelVersion:               extclient.KernelVersion,
			ClientVersion:               extclient.ClientVersion,
			DeviceID:                    extclient.DeviceID,
			DeviceName:                  extclient.DeviceName,
			PublicEndpoint:              extclient.PublicEndpoint,
			Country:                     extclient.Country,
			Location:                    extclient.Location,
			JITExpiresAt:                extclient.JITExpiresAt,
			DeniedACLs:                  datatypes.NewJSONType(extclient.DeniedACLs),
			Tags:                        datatypes.NewJSONType(extclient.Tags),
		}

		if extclient.LastModified != 0 {
			lastModified := time.Unix(extclient.LastModified, 0).UTC()
			_extclient.CreatedAt = lastModified
			_extclient.UpdatedAt = lastModified
		}

		var violations []schema.PostureCheckViolation
		if len(extclient.PostureChecksViolations) > 0 {
			_extclient.PostureCheckLastEvaluationCycleID = uuid.NewString()
			for _, violation := range extclient.PostureChecksViolations {
				violations = append(violations, schema.PostureCheckViolation{
					EvaluationCycleID: _extclient.PostureCheckLastEvaluationCycleID,
					TenantID:          record.TenantID,
					CheckID:           violation.CheckID,
					SubjectID:         _extclient.ID,
					SubjectType:       schema.PostureCheckSubjectTypeExtclient,
					Name:              violation.Name,
					Attribute:         violation.Attribute,
					Message:           violation.Message,
					Severity:          violation.Severity,
					EvaluatedAt:       extclient.LastEvaluatedAt,
				})
			}
		}

		if err := _extclient.Create(ctx); err != nil {
			return fmt.Errorf("failed to migrate extclient %s of network %s (tenant %s): %w",
				extclient.ClientID, extclient.Network, record.TenantID, err)
		}
		if len(violations) > 0 {
			if err := db.FromContext(ctx).Create(&violations).Error; err != nil {
				return fmt.Errorf("failed to migrate posture check violations of extclient %s of network %s (tenant %s): %w",
					extclient.ClientID, extclient.Network, record.TenantID, err)
			}
		}
	}

	return nil
}

// migrateAcls copies the acls from the key-value acls table to acls_v1,
// identified by their slugs, setting network access on them since they were
// all saved before access types existed. The old table is left as is.
func migrateAcls(ctx context.Context) error {
	if !db.FromContext(ctx).Migrator().HasTable(&types.AclRecord{}) {
		return nil
	}

	var records []types.AclRecord
	if err := db.FromContext(ctx).Find(&records).Error; err != nil {
		return err
	}

	for _, record := range records {
		slug := unscopedKey(record.TenantID, record.Key)
		value := record.Value.Data()
		if value.AccessType == "" {
			value.AccessType = schema.NetworkAccess
		}
		networkID := record.NetworkID
		if networkID == "" {
			networkID = value.NetworkID.String()
		}
		acl := &schema.AclRecord{
			ID:        idForSlug(slug),
			TenantID:  record.TenantID,
			Slug:      slug,
			NetworkID: networkID,
			Value:     datatypes.NewJSONType(value),
		}
		if err := db.FromContext(ctx).Create(acl).Error; err != nil {
			return fmt.Errorf("failed to migrate acl %s (tenant %s): %w", slug, record.TenantID, err)
		}
	}

	return nil
}

// migrateTags copies the tags from the key-value tags table to tags_v1,
// resolving their networks by name within their tenants. Tags of networks
// that no longer exist are skipped. The old table is left as is.
func migrateTags(ctx context.Context) error {
	if !db.FromContext(ctx).Migrator().HasTable(&types.TagRecord{}) {
		return nil
	}

	var records []types.TagRecord
	if err := db.FromContext(ctx).Find(&records).Error; err != nil {
		return err
	}

	networks := make(networkIDs)
	for _, record := range records {
		tag := record.Value.Data()
		networkID, err := networks.get(ctx, record.TenantID, tag.Network.String())
		if err != nil {
			return err
		}
		if networkID == "" {
			logger.Log(0, fmt.Sprintf(
				"skipping migration of tag %s: network %s (tenant %s) not found",
				tag.ID, tag.Network, record.TenantID,
			))
			continue
		}

		// tags are referred to by <network>.<tag name>, which is how they're
		// looked up after the migration.
		if expected := schema.TagID(fmt.Sprintf("%s.%s", tag.Network, tag.TagName)); tag.ID != expected {
			logger.Log(0, fmt.Sprintf(
				"migrating tag %s (tenant %s) as %s, its references by id need to be updated",
				tag.ID, record.TenantID, expected,
			))
		}

		_tag := &schema.Tag{
			ID:        uuid.NewString(),
			TenantID:  record.TenantID,
			NetworkID: networkID,
			Name:      tag.TagName,
			ColorCode: tag.ColorCode,
			CreatedBy: tag.CreatedBy,
			CreatedAt: tag.CreatedAt,
		}
		if err := _tag.Create(ctx); err != nil {
			return fmt.Errorf("failed to migrate tag %s (tenant %s): %w", tag.ID, record.TenantID, err)
		}
	}

	return nil
}

// migrateDNSEntries copies the custom dns entries from the key-value dns
// table to dns_v1, resolving their networks by name within their tenants.
// Entries of networks that no longer exist are skipped. The old table is left
// as is.
func migrateDNSEntries(ctx context.Context) error {
	if !db.FromContext(ctx).Migrator().HasTable(&types.DNSRecord{}) {
		return nil
	}

	var records []types.DNSRecord
	if err := db.FromContext(ctx).Find(&records).Error; err != nil {
		return err
	}

	networks := make(networkIDs)
	for _, record := range records {
		entry := record.Value.Data()
		networkID, err := networks.get(ctx, record.TenantID, entry.Network)
		if err != nil {
			return err
		}
		if networkID == "" {
			logger.Log(0, fmt.Sprintf(
				"skipping migration of dns entry %s: network %s (tenant %s) not found",
				entry.Name, entry.Network, record.TenantID,
			))
			continue
		}

		_entry := &schema.DNSEntry{
			ID:        uuid.NewString(),
			TenantID:  record.TenantID,
			NetworkID: networkID,
			Name:      entry.Name,
			Address:   entry.Address,
			Address6:  entry.Address6,
		}
		if err := _entry.Create(ctx); err != nil {
			return fmt.Errorf("failed to migrate dns entry %s of network %s (tenant %s): %w",
				entry.Name, entry.Network, record.TenantID, err)
		}
	}

	return nil
}

// migrateUserGroups populates the slugs of the user groups from their tenant
// prefixed ids, and replaces the ids with uuids. The ids of custom groups are
// already uuids, and are kept.
func migrateUserGroups(ctx context.Context) error {
	var groups []struct {
		ID       string
		TenantID string
	}
	err := db.FromContext(ctx).Model(&schema.UserGroup{}).
		Where("slug IS NULL").
		Select("id", "tenant_id").
		Find(&groups).Error
	if err != nil {
		return err
	}

	for _, group := range groups {
		slug := unscopedKey(group.TenantID, group.ID)
		err := db.FromContext(ctx).Model(&schema.UserGroup{}).
			Where("id = ?", group.ID).
			Updates(map[string]any{"id": idForSlug(slug), "slug": slug}).Error
		if err != nil {
			return fmt.Errorf("failed to migrate user group %s: %w", group.ID, err)
		}
	}

	return nil
}

// migrateUserRoles populates the slugs and scopes of the user roles from
// their ids, and replaces the ids with uuids. Network roles were tenant
// prefixed and are scoped to their tenants, the other roles are global.
func migrateUserRoles(ctx context.Context) error {
	var roles []struct {
		ID        string
		NetworkID string
	}
	err := db.FromContext(ctx).Model(&schema.UserRole{}).
		Where("slug IS NULL").
		Select("id", "network_id").
		Find(&roles).Error
	if err != nil {
		return err
	}

	for _, role := range roles {
		slug, roleScope, scopeID := role.ID, scope.GlobalScope, ""
		if role.NetworkID != "" {
			roleScope = scope.TenantScope
			if tenantID, logicalID, ok := strings.Cut(role.ID, "::"); ok {
				scopeID, slug = tenantID, logicalID
			}
		}

		err := db.FromContext(ctx).Model(&schema.UserRole{}).
			Where("id = ?", role.ID).
			Updates(map[string]any{
				"id":       idForSlug(slug),
				"slug":     slug,
				"scope":    roleScope,
				"scope_id": scopeID,
			}).Error
		if err != nil {
			return fmt.Errorf("failed to migrate user role %s: %w", role.ID, err)
		}
	}

	return nil
}

func migrateUserEmailUsernamesToLowercase(ctx context.Context) error {
	var users []struct {
		ID       string
		Username string
	}
	err := db.FromContext(ctx).Model(&schema.User{}).
		Select("id", "username").
		Find(&users).Error
	if err != nil {
		return err
	}

	for _, user := range users {
		lower := strings.ToLower(user.Username)
		if lower == user.Username {
			continue
		}
		_, err = mail.ParseAddress(user.Username)
		if err != nil {
			continue
		}

		err = db.FromContext(ctx).Model(&schema.User{}).
			Where("id = ?", user.ID).
			Update("username", lower).Error
		if err != nil {
			return err
		}
	}

	return nil
}

// resetHostOwnerUsernames clears the owner_username on hosts.
func resetHostOwnerUsernames(ctx context.Context) error {
	return db.FromContext(ctx).Model(&schema.Host{}).
		Where("owner_username <> ''").
		Update("owner_username", "").Error
}

// migrateNameserverToAllowAllUsers adds "*" to the users of the existing
// nameservers, so that they apply to all users by default. Users already set
// on a nameserver are kept.
func migrateNameserverToAllowAllUsers(ctx context.Context) error {
	if !db.FromContext(ctx).Migrator().HasTable(&schema.Nameserver{}) {
		return nil
	}

	var nameservers []struct {
		ID    string
		Users datatypes.JSONMap
	}
	err := db.FromContext(ctx).Model(&schema.Nameserver{}).
		Select("id", "users").
		Find(&nameservers).Error
	if err != nil {
		return err
	}

	for _, ns := range nameservers {
		if _, ok := ns.Users["*"]; ok {
			continue
		}
		users := ns.Users
		if users == nil {
			users = make(datatypes.JSONMap)
		}
		users["*"] = struct{}{}

		err := db.FromContext(ctx).Model(&schema.Nameserver{}).
			Where("id = ?", ns.ID).
			Update("users", users).Error
		if err != nil {
			return fmt.Errorf("failed to migrate users of nameserver %s: %w", ns.ID, err)
		}
	}

	return nil
}

// migrateIPAllocations backfills the address pools and allocations of the
// existing networks from the addresses of their nodes and extclients.
//
// It fails if an address is used more than once in a network, which has to be
// resolved before upgrading.
func migrateIPAllocations(ctx context.Context) error {
	networks, err := (&schema.Network{}).ListAll(ctx)
	if err != nil {
		return err
	}

	networkOrch := orchestrator.GetRepository().NetworkOrchestrator()
	owners := make(map[string]map[netip.Addr]orchestrator.IPOwner, len(networks))
	var duplicates []string
	for i := range networks {
		network := &networks[i]
		networkOwners, networkDuplicates, err := networkOrch.ListIPOwners(ctx, network)
		if err != nil {
			return err
		}
		owners[network.ID] = networkOwners
		for _, duplicate := range networkDuplicates {
			duplicates = append(duplicates, fmt.Sprintf("network %s (tenant %s): %s", network.Name, network.TenantID, duplicate))
		}
	}
	if len(duplicates) > 0 {
		return fmt.Errorf(
			"found IP addresses used by more than one node or extclient, resolve them before upgrading:\n%s",
			strings.Join(duplicates, "\n"),
		)
	}

	for _, network := range networks {
		for _, family := range []schema.IPFamily{schema.IPv4, schema.IPv6} {
			if (family == schema.IPv4 && network.AddressRange == "") ||
				(family == schema.IPv6 && network.AddressRange6 == "") {
				continue
			}
			first, last, err := network.UsableIPRange(family)
			if err != nil {
				return err
			}

			allocated := make(map[netip.Addr]struct{})
			var allocations []schema.IPAllocation
			for addr, owner := range owners[network.ID] {
				if addr.Is4() != (family == schema.IPv4) {
					continue
				}
				if addr.Less(first) || last.Less(addr) {
					logger.Log(0, fmt.Sprintf("skipping IP allocation for %s of %s: out of the range of network %s", addr, owner, network.Name))
					continue
				}
				allocated[addr] = struct{}{}
				allocation := schema.IPAllocation{
					TenantID:  network.TenantID,
					NetworkID: network.ID,
					Family:    family,
					State:     schema.IPAttached,
					OwnerType: owner.Type,
					OwnerID:   owner.ID,
				}
				allocation.SetAddress(addr)
				allocations = append(allocations, allocation)
			}

			pool := &schema.IPPool{
				TenantID:  network.TenantID,
				NetworkID: network.ID,
				Family:    family,
			}
			pool.Cursor = initialIPPoolCursor(allocated, first, last)
			if err := pool.Upsert(ctx); err != nil {
				return err
			}
			if err := (&schema.IPAllocation{}).CreateAll(ctx, allocations); err != nil {
				return err
			}
		}
	}
	return nil
}

// initialIPPoolCursor places the cursor at the last address of the allocated
// block at the start of the range, since every address up to the cursor must
// have an allocation. The cursor skips allocated addresses beyond it anyway.
func initialIPPoolCursor(allocated map[netip.Addr]struct{}, first, last netip.Addr) (cursor string) {
	for addr := first; addr.IsValid() && !last.Less(addr); addr = addr.Next() {
		if _, ok := allocated[addr]; !ok {
			break
		}
		cursor = addr.String()
	}
	return cursor
}
