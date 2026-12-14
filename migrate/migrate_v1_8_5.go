package migrate

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"gorm.io/datatypes"
)

func migrateV1_8_5(ctx context.Context) error {
	return backfillTagMembers(ctx)
}

func backfillTagMembers(ctx context.Context) error {
	if !db.FromContext(ctx).Migrator().HasColumn((&schema.Node{}).TableName(), "tags") {
		return nil
	}

	networks, err := (&schema.Network{}).ListAll(ctx)
	if err != nil {
		return err
	}
	networkNames := make(map[string]string, len(networks))
	for _, network := range networks {
		networkNames[network.ID] = network.Name
	}

	tags, err := (&schema.Tag{}).ListAll(ctx)
	if err != nil {
		return err
	}
	// <network id>.<tag name> -> tag id.
	tagIDs := make(map[string]string, len(tags))
	for _, tag := range tags {
		tagIDs[tag.NetworkID+"."+tag.Name] = tag.ID
	}

	var nodes []struct {
		ID        string
		TenantID  string
		NetworkID string
		Tags      datatypes.JSONMap
	}
	err = db.FromContext(ctx).
		Table((&schema.Node{}).TableName()).
		Select("id, tenant_id, network_id, tags").
		Find(&nodes).Error
	if err != nil {
		return fmt.Errorf("failed to list node tags: %w", err)
	}

	for _, node := range nodes {
		for key := range node.Tags {
			// keys are <network name>.<tag name>.
			name, ok := strings.CutPrefix(key, networkNames[node.NetworkID]+".")
			if !ok {
				continue
			}
			tagID, ok := tagIDs[node.NetworkID+"."+name]
			if !ok {
				// CE has no gateways tag.
				if name != models.GwTagName {
					slog.Warn("skipping tag that does not exist", "node", node.ID, "network", node.NetworkID, "tag", key)
				}
				continue
			}

			err = (&schema.TagMember{
				TagID:       tagID,
				SubjectType: schema.TagMemberSubjectTypeNode,
				SubjectID:   node.ID,
				TenantID:    node.TenantID,
				NetworkID:   node.NetworkID,
			}).Create(ctx)
			if err != nil {
				return fmt.Errorf("failed to add node %s to tag %s: %w", node.ID, key, err)
			}
		}
	}

	var extclients []struct {
		ID                   string
		TenantID             string
		NetworkID            string
		RemoteAccessClientID string
		Tags                 datatypes.JSONMap
	}
	err = db.FromContext(ctx).
		Table((&schema.Extclient{}).TableName()).
		Select("id, tenant_id, network_id, remote_access_client_id, tags").
		Find(&extclients).Error
	if err != nil {
		return fmt.Errorf("failed to list extclient tags: %w", err)
	}

	for _, extclient := range extclients {
		// remote access clients are not tagged.
		if extclient.RemoteAccessClientID != "" {
			continue
		}

		for key := range extclient.Tags {
			// keys are <network name>.<tag name>.
			name, ok := strings.CutPrefix(key, networkNames[extclient.NetworkID]+".")
			if !ok {
				continue
			}
			tagID, ok := tagIDs[extclient.NetworkID+"."+name]
			if !ok {
				// CE has no gateways tag.
				if name != models.GwTagName {
					slog.Warn("skipping tag that does not exist", "extclient", extclient.ID, "network", extclient.NetworkID, "tag", key)
				}
				continue
			}

			err := (&schema.TagMember{
				TagID:       tagID,
				SubjectType: schema.TagMemberSubjectTypeExtclient,
				SubjectID:   extclient.ID,
				TenantID:    extclient.TenantID,
				NetworkID:   extclient.NetworkID,
			}).Create(ctx)
			if err != nil {
				return fmt.Errorf("failed to add extclient %s to tag %s: %w", extclient.ID, key, err)
			}
		}
	}

	return nil
}
