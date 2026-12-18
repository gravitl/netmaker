package extensions

import (
	"context"
	"log/slog"

	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	proLogic "github.com/gravitl/netmaker/pro/logic"
	"github.com/gravitl/netmaker/schema"
)

type ProNodeExtensions struct{}

func (p *ProNodeExtensions) ConfigureAutoAssignGateway(node *schema.Node, key *schema.EnrollmentKey) {
	node.AutoAssignGateway = key.AutoAssignGateway
}

func (p *ProNodeExtensions) ConfigureTag(ctx context.Context, node *schema.Node, tagID models.TagID) {
	tag, err := proLogic.GetTag(ctx, tagID)
	if err != nil {
		slog.Error("failed to configure tag", "tag", tagID, "node", node.ID, "network", node.Network.Name, "error", err)
		return
	}

	if tag.Network.String() == node.Network.Name {
		err = logic.AddTagMember(ctx, node.Network, tagID, schema.TagMemberSubjectTypeNode, node.ID)
		if err != nil {
			slog.Error("failed to configure tag", "tag", tagID, "node", node.ID, "network", node.Network.Name, "error", err)
		}
	}
}
