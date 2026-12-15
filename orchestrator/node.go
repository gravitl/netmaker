package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/orchestrator/extensions"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type NodeOrchestrator struct {
	nodeExt extensions.NodeExtensions
}

func (n *NodeOrchestrator) CreateNode(ctx context.Context, host *schema.Host, network *schema.Network, options ...Option) (*schema.Node, error) {
	ops := applyOptions(options...)

	node := &schema.Node{
		ID:                 uuid.NewString(),
		TenantID:           scope.ID(ctx),
		HostID:             host.ID.String(),
		Host:               host,
		NetworkID:          network.ID,
		Network:            network,
		Connected:          true,
		Status:             schema.OnlineSt,
		IsAutoRelay:        "no",
		RelayedClients:     make(datatypes.JSONMap),
		RelayedIGWClients:  make(datatypes.JSONMap),
		AutoRelayedPeers:   datatypes.NewJSONType(make(map[string]string)),
		Tags:               make(datatypes.JSONMap), // dead write: not persisted, tags are in tag_members.
		LastCheckIn:        time.Now(),
		ExpirationDateTime: time.Now().AddDate(100, 1, 0),
	}

	if ops.useKey {
		n.nodeExt.ConfigureAutoAssignGateway(node, ops.key)
	}

	// TODO: allocate the addresses in the same transaction as the node, see
	// NetworkOrchestrator.
	networkOrch := GetRepository().NetworkOrchestrator()
	releaseAddresses := func() {
		for _, address := range []string{node.Address, node.Address6} {
			if address == "" {
				continue
			}
			if err := networkOrch.ReleaseIP(ctx, network, address, schema.IPOwnerNode, node.ID); err != nil {
				logger.Log(0, fmt.Sprintf("failed to release address %s on network %s: %v", address, network.Name, err))
			}
		}
	}

	if network.AddressRange != "" {
		ip, err := networkOrch.AllocateNodeIP(ctx, network, node.ID)
		if err != nil {
			return nil, err
		}
		_, cidr, err := net.ParseCIDR(network.AddressRange)
		if err != nil {
			node.Address = ip.String()
			releaseAddresses()
			return nil, err
		}
		cidr.IP = ip
		node.Address = cidr.String()
	}

	if network.AddressRange6 != "" {
		ip, err := networkOrch.AllocateNodeIPv6(ctx, network, node.ID)
		if err != nil {
			releaseAddresses()
			return nil, err
		}
		_, cidr, err := net.ParseCIDR(network.AddressRange6)
		if err != nil {
			node.Address6 = ip.String()
			releaseAddresses()
			return nil, err
		}
		cidr.IP = ip
		node.Address6 = cidr.String()
	}

	err := node.Create(ctx)
	if err != nil {
		releaseAddresses()
		return nil, err
	}

	if ops.useKey {
		for _, tag := range ops.key.Tags {
			n.nodeExt.ConfigureTag(ctx, node, models.TagID(tag))
		}
	}

	host.Nodes = append(host.Nodes, node.ID)
	err = host.Upsert(ctx)
	if err != nil {
		return nil, err
	}

	go logic.CheckZombies(ctx, node)

	go func(ctx context.Context) {
		err := logic.UpdateMetrics(ctx, node.ID, &models.Metrics{Connectivity: make(map[string]models.Metric)})
		if err != nil {
			logger.Log(1, fmt.Sprintf("failed to initialize metrics for node (%s): %v", node.ID, err))
		}
	}(ctx)

	if host.IsDefault {
		err = n.ValidateCreateGateway(ctx, node, SkipPublishPeerUpdate())
		if err != nil {
			return nil, err
		}

		err = n.CreateGateway(ctx, node)
		if err != nil {
			return nil, err
		}
	} else if ops.useKey && ops.key.GatewayID != nil {
		gateway := &schema.Node{
			ID: *ops.key.GatewayID,
		}
		err = gateway.Get(ctx)
		if err == nil {
			// TODO: merge operation
			relayID := *ops.key.GatewayID
			node.RelayedByNodeID = &relayID
			err = node.UpdateRelayingNode(ctx)
			if err != nil {
				return nil, err
			}

			gateway.RelayedClients[node.ID] = struct{}{}
			err = gateway.UpdateRelayedClients(ctx)
			if err != nil {
				return nil, err
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}

	go func(ctx context.Context) {
		modelsNode := logic.ConvertSchemaNodeToModelsNode(node)
		deviceInfo := logic.GetPostureCheckDeviceInfoByNode(ctx, modelsNode)
		oldViolations := modelsNode.PostureChecksViolations

		modelsNode.PostureChecksViolations, modelsNode.PostureCheckViolationSeverityLevel = logic.CheckPostureViolations(ctx, deviceInfo, schema.NetworkID(node.Network.Name))
		logic.EmitNewPostureViolationEvents(ctx, oldViolations, modelsNode.PostureChecksViolations, deviceInfo, schema.NetworkID(node.Network.Name))
		node.PostureCheckSeverity = modelsNode.PostureCheckViolationSeverityLevel
		node.PostureCheckLastEvaluationCycleID = uuid.NewString()
		node.PostureCheckLastEvaluatedAt = time.Now().UTC()

		_violations := make([]schema.PostureCheckViolation, 0, len(modelsNode.PostureChecksViolations))
		for _, violation := range modelsNode.PostureChecksViolations {
			_violations = append(_violations, schema.PostureCheckViolation{
				EvaluationCycleID: node.PostureCheckLastEvaluationCycleID,
				TenantID:          node.TenantID,
				CheckID:           violation.CheckID,
				SubjectID:         node.ID,
				SubjectType:       schema.PostureCheckSubjectTypeDevice,
				Name:              violation.Name,
				Attribute:         violation.Attribute,
				Message:           violation.Message,
				Severity:          violation.Severity,
				EvaluatedAt:       node.PostureCheckLastEvaluatedAt,
			})
		}
		err = node.UpsertViolations(ctx, _violations)
		if err != nil {
			logger.Log(1, fmt.Sprintf("failed to upsert node (%s) posture check violations: %v", modelsNode.ID, err))
		}

		if !ops.skipHostUpdate {
			action := models.JoinHostToNetwork
			if len(host.Nodes) == 1 {
				action = models.RequestPull
			}

			err := mq.HostUpdate(&models.HostUpdate{
				Action: action,
				Host:   *host,
				Node:   *modelsNode,
			})
			if err != nil {
				logger.Log(1, "failed to send host update for node", node.ID, err.Error())
			}
		}

		if !ops.skipPublishPeerUpdate {
			err := mq.PublishPeerUpdate(ctx, false)
			if err != nil {
				logger.Log(1, "failed to publish peer update for node", node.ID, err.Error())
			}
			time.Sleep(time.Second * 30)
			logic.TriggerCollectMetrics(host.ID.String(), node.ID, "join")
		}
	}(scope.WithContext(db.WithContext(context.Background()), scope.Level(ctx), scope.ID(ctx)))

	return node, nil
}

func (n *NodeOrchestrator) CreateGateway(ctx context.Context, node *schema.Node, options ...Option) error {
	ops := applyOptions(options...)

	if logic.IngressLimitExceeded(ctx) {
		return logic.ErrIngressLimitExceeded
	}

	node.IsGateway = true
	node.IsAutoRelay = "yes"

	if ops.setTcpProxy && ops.tcpProxyEnabled {
		listenPort := ops.tcpProxyListenPort
		if listenPort <= 0 {
			listenPort = schema.DefaultTcpProxyListenPort
		}
		tlsMode, err := schema.NormaliseTcpProxyTLSMode(ops.tcpProxyTLSMode)
		if err != nil {
			return err
		}
		publicHostname := ""
		if tlsMode == schema.TcpProxyTLSModeProxy {
			publicHostname, err = schema.NormaliseTcpProxyPublicHostname(ops.tcpProxyPublicHostname)
			if err != nil {
				return err
			}
		}
		// Listen is host-level only.
		if node.Host != nil {
			node.Host.TcpProxyEnabled = true
			node.Host.TcpProxyListenPort = listenPort
			node.Host.TcpProxyTLSMode = tlsMode
			node.Host.TcpProxyListenAddr = ops.tcpProxyListenAddr
			node.Host.TcpProxyPublicHostname = publicHostname
			if err := node.Host.SetTcpProxy(ctx); err != nil {
				return err
			}
		} else if node.HostID != "" {
			hostID, err := uuid.Parse(node.HostID)
			if err == nil {
				host := &schema.Host{ID: hostID}
				if err := host.Get(ctx); err == nil {
					host.TcpProxyEnabled = true
					host.TcpProxyListenPort = listenPort
					host.TcpProxyTLSMode = tlsMode
					host.TcpProxyListenAddr = ops.tcpProxyListenAddr
					host.TcpProxyPublicHostname = publicHostname
					_ = host.SetTcpProxy(ctx)
				}
			}
		}
	}

	node.Host.IsStaticPort = true
	node.Host.IsStatic = true
	if ops.isInternetGateway {
		node.Host.DNS = "yes"
		node.IsInternetGateway = true
	}
	err := node.Host.Upsert(ctx)
	if err != nil {
		return err
	}

	go func(host schema.Host) {
		if err := mq.HostUpdate(&models.HostUpdate{
			Action: models.UpdateHost,
			Host:   host,
		}); err != nil {
			logger.Log(1, "failed to send host update after gateway creation", host.ID.String(), err.Error())
		}
	}(*node.Host)

	err = node.Update(ctx)
	if err != nil {
		return err
	}

	// written on CE as well, so that membership is correct if the network still
	// has the gateways tag from a Pro install.
	gwTag := models.TagID(fmt.Sprintf("%s.%s", node.Network.Name, models.GwTagName))
	err = logic.AddTagMember(ctx, node.Network, gwTag, schema.TagMemberSubjectTypeNode, node.ID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	for _, relayedClientID := range ops.relayedClients {
		node.RelayedClients[relayedClientID] = struct{}{}
	}

	var internetEgress *schema.Egress
	if ops.isInternetGateway {
		modelsNode := logic.ConvertSchemaNodeToModelsNode(node)
		internetEgress, err = logic.CreateInternetEgressForNode(ctx, modelsNode, "", "orchestrator")
		if err != nil {
			return fmt.Errorf("failed to create internet egress: %w", err)
		}
		if internetEgress.TenantID == "" {
			internetEgress.TenantID = scope.ID(ctx)
			_ = internetEgress.Update(ctx)
		}

		nodeID := node.ID
		for _, igwClientID := range ops.igwClients {
			igwClient := &schema.Node{
				ID: igwClientID,
			}
			err = igwClient.Get(ctx)
			if err != nil {
				return err
			}

			node.RelayedClients[igwClientID] = struct{}{}
			node.RelayedIGWClients[igwClientID] = struct{}{}

			if igwClient.AutoAssignGateway {
				err = igwClient.ResetAutoAssignGateway(ctx)
				if err != nil {
					return err
				}
			}

			igwClient.IsIGWClient = true
			igwClient.RelayedByNodeID = &nodeID
			igwClient.SelectedInternetEgressID = internetEgress.ID

			err = igwClient.AssignGateway(ctx)
			if err != nil {
				return err
			}
			_ = db.FromContext(ctx).Model(&schema.Node{}).Where("id = ?", igwClientID).
				Update("selected_internet_egress_id", internetEgress.ID).Error
		}
	}

	err = node.SetRelayedClients(ctx)
	if err != nil {
		return err
	}

	err = node.ResetAutoRelayedPeers(ctx)
	if err != nil {
		return err
	}

	for relayedClientID := range node.RelayedClients {
		err = (&schema.Node{
			ID:        relayedClientID,
			NetworkID: node.NetworkID,
		}).ResetAutoRelayedPeers(ctx)
		if err != nil {
			return err
		}
	}

	node.Network.NodesUpdatedAt = time.Now()
	err = node.Network.UpdateNodesUpdatedAt(ctx)
	if err != nil {
		return err
	}

	if !ops.skipNodeUpdate {
		go func() {
			err := mq.NodeUpdate(logic.ConvertSchemaNodeToModelsNode(node))
			if err != nil {
				logger.Log(1, "failed to send node update for node", node.ID, err.Error())
			}
		}()
	}

	if !ops.skipPublishPeerUpdate {
		go func() {
			err := mq.PublishPeerUpdate(ctx, false)
			if err != nil {
				logger.Log(1, "failed to publish peer update for node", node.ID, err.Error())
			}
		}()
	}

	return nil
}

func (n *NodeOrchestrator) ValidateCreateGateway(ctx context.Context, node *schema.Node, options ...Option) error {
	ops := applyOptions(options...)

	if err := logic.ErrUserOwnedHostInfrastructureRole(node.Host); err != nil {
		return err
	}

	if node.Host.OS != models.OS_Types.Linux && node.Host.OS != models.OS_Types.Windows {
		return fmt.Errorf("gateway can only be created on linux or windows based node")
	}

	if node.AutoAssignGateway {
		return fmt.Errorf("cannot set node %s as gateway while AutoAssignGateway is enabled", node.Host.Name)
	}

	if node.IsGateway {
		return fmt.Errorf("node %s is already a gateway", node.Host.Name)
	}

	if node.RelayedByNodeID != nil {
		return fmt.Errorf("relayed node %s cannot be used as a gateway", node.Host.Name)
	}

	if node.SelectedInternetEgressID != "" {
		return fmt.Errorf("node %s is using an exit node egress and cannot be set as a gateway", node.Host.Name)
	}

	for _, relayedClientID := range ops.relayedClients {
		relayedClient := &schema.Node{
			ID: relayedClientID,
		}
		err := relayedClient.Get(ctx)
		if err != nil {
			return err
		}

		if relayedClient.NetworkID != node.NetworkID {
			return fmt.Errorf("relayed node %s does not belong to node %s's network %s", relayedClient.ID, node.ID, node.Network.Name)
		}
	}

	if ops.isInternetGateway {
		if !logic.IsSupportedEgressFirewall(node.Host.FirewallInUse, node.Host.OS) {
			if node.Host.OS == models.OS_Types.Windows {
				return fmt.Errorf("windows netclient must report NetNat firewall support (upgrade netclient)")
			}
			return fmt.Errorf("host must have iptables or nftables installed")
		}

		if node.IsIGWClient || node.SelectedInternetEgressID != "" {
			return fmt.Errorf("node %s is using a internet gateway already", node.Host.Name)
		}

		if node.RelayedByNodeID != nil {
			return fmt.Errorf("node %s is being relayed", node.Host.Name)
		}

		for _, igwClientID := range ops.igwClients {
			igwClient := &schema.Node{
				ID: igwClientID,
			}
			err := igwClient.Get(ctx, dbtypes.WithPreloads("Host"))
			if err != nil {
				return err
			}

			if igwClient.NetworkID != node.NetworkID {
				return fmt.Errorf("igw client node %s does not belong to node %s's network %s", igwClient.ID, node.ID, node.Network.Name)
			}

			if igwClient.Host.IsDefault {
				return fmt.Errorf("default host %s cannot be set to use internet gateway", igwClient.Host.Name)
			}

			if igwClient.IsAutoRelay == "yes" {
				return fmt.Errorf("node %s acting as auto relay cannot use internet gateway", igwClient.Host.Name)
			}

			if igwClient.IsGateway {
				return fmt.Errorf("node %s acting as gateway cannot use internet gateway", igwClient.Host.Name)
			}

			if igwClient.IsInternetGateway {
				return fmt.Errorf("node %s acting as internet gateway cannot use another internet gateway", igwClient.Host.Name)
			}

			if igwClient.IsIGWClient || igwClient.SelectedInternetEgressID != "" {
				return fmt.Errorf("node %s is already using a internet gateway", igwClient.Host.Name)
			}

			if igwClient.RelayedByNodeID != nil && *igwClient.RelayedByNodeID != node.ID {
				return fmt.Errorf("node %s is already being relayed", igwClient.Host.Name)
			}

			otherNodes, err := (&schema.Node{}).ListAll(
				ctx,
				dbtypes.WithFilter("host_id", igwClient.HostID),
				dbtypes.WithNotFilter("id", igwClient.ID),
			)
			if err != nil {
				return err
			}

			for _, otherNode := range otherNodes {
				if otherNode.IsIGWClient && otherNode.RelayedByNodeID != nil {
					otherNodeIGW := &schema.Node{
						ID: *otherNode.RelayedByNodeID,
					}
					err = otherNodeIGW.Get(ctx)
					if err != nil {
						return err
					}

					if otherNodeIGW.HostID != node.HostID {
						return errors.New("nodes on same host cannot use different internet gateway")
					}
				}
			}
		}
	}

	return nil
}
