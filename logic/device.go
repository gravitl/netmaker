package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/exp/slog"
	"gorm.io/gorm"
)

const DeviceHostIDHeader = "X-Host-ID"

var (
	// EnrichDeviceNetworksWithJIT adds JIT fields to device network responses (Pro).
	EnrichDeviceNetworksWithJIT = func(ctx context.Context, _ *schema.User, _ []schema.Network, networks []models.DeviceNetwork) []models.DeviceNetwork {
		return networks
	}
	// PublishHostRegistrationUpdates notifies peers after host network join (wired from mq).
	PublishHostRegistrationUpdates = func(ctx context.Context, _ *schema.Host) error { return nil }
	// RequestHostPullUpdate asks a host to pull config (wired from mq).
	RequestHostPullUpdate = func(_ *schema.Host) error { return nil }
	// JoinHostToNetworks adds a host to networks (wired from auth).
	JoinHostToNetworks = func(ctx context.Context, _ models.EnrollmentKey, _ *schema.Host, _ string) {}
	// ProvisionDeviceHostMessaging creates broker credentials for a new device host (wired from mq).
	ProvisionDeviceHostMessaging = func(_ *schema.Host) error { return nil }
	// CleanupDeviceHostForOwnershipTransfer removes prior user network state before host re-bind (wired from mq).
	CleanupDeviceHostForOwnershipTransfer = DefaultCleanupDeviceHostForOwnershipTransfer
)

var (
	ErrHostVerificationFailed = errors.New("error verifying host's identity")
)

// DefaultCleanupDeviceHostForOwnershipTransfer removes pending joins and network nodes from a host.
func DefaultCleanupDeviceHostForOwnershipTransfer(ctx context.Context, host *schema.Host) error {
	if host == nil {
		return errors.New("host is required")
	}
	pending := &schema.PendingHost{HostID: host.ID.String()}
	if err := pending.DeleteAllPendingHosts(ctx); err != nil {
		return err
	}
	return DisassociateAllNodesFromHost(ctx, host.ID.String())
}

// RebindDeviceHostToTenant moves a Desktop host UUID onto a new MSP tenant and
// owner. Used when RegisterDevice finds the machine still enrolled under a
// previous tenant that the new user cannot leave themselves.
func RebindDeviceHostToTenant(ctx context.Context, host *schema.Host, newOwner, newTenantID string) error {
	if host == nil || newOwner == "" || newTenantID == "" {
		return errors.New("host, new owner, and tenant are required")
	}
	prevTenant := host.TenantID
	prevOwner := host.OwnerUsername
	if err := CleanupDeviceHostForOwnershipTransfer(ctx, host); err != nil {
		return fmt.Errorf("failed to cleanup host for tenant rebind: %w", err)
	}
	host.TenantID = newTenantID
	host.OwnerUsername = newOwner
	if err := host.Upsert(ctx); err != nil {
		return err
	}
	if prevOwner != "" && prevOwner != newOwner {
		logDeviceOwnershipTransfer(ctx, newOwner, host, prevOwner)
	}
	slog.Info("rebound device host to tenant",
		"host", host.ID.String(),
		"from_tenant", prevTenant,
		"to_tenant", newTenantID,
		"from_owner", prevOwner,
		"to_owner", newOwner,
	)
	return nil
}

// TransferDeviceHostOwnership re-binds a shared desktop host to a new user, cleaning up the prior owner's network state.
// RegisterDevice calls this when a different user logs in on the same machine.
func TransferDeviceHostOwnership(ctx context.Context, host *schema.Host, newOwner string) error {
	if host == nil || newOwner == "" {
		return errors.New("host and new owner are required")
	}
	if host.OwnerUsername == newOwner {
		return nil
	}
	previousOwner := host.OwnerUsername
	if err := CleanupDeviceHostForOwnershipTransfer(ctx, host); err != nil {
		return fmt.Errorf("failed to cleanup host for ownership transfer: %w", err)
	}
	host.OwnerUsername = newOwner
	if err := host.Upsert(ctx); err != nil {
		return err
	}
	logDeviceOwnershipTransfer(ctx, newOwner, host, previousOwner)
	slog.Info("transferred device host ownership",
		"host", host.ID.String(),
		"from", previousOwner,
		"to", newOwner,
	)
	return nil
}

func logDeviceOwnershipTransfer(ctx context.Context, newOwner string, host *schema.Host, previousOwner string) {
	if host == nil || newOwner == "" || previousOwner == "" || previousOwner == newOwner {
		return
	}
	LogEvent(ctx, &models.Event{
		Action: schema.TransferDeviceOwnership,
		Source: models.Subject{
			ID:   newOwner,
			Name: newOwner,
			Type: schema.UserSub,
		},
		TriggeredBy: newOwner,
		Target: models.Subject{
			ID:   host.ID.String(),
			Name: host.Name,
			Type: schema.DeviceSub,
		},
		Diff: models.Diff{
			Old: map[string]string{"owner_username": previousOwner},
			New: map[string]string{"owner_username": newOwner},
		},
		Origin: schema.ClientApp,
	})
}

// EnsureHostOwner sets OwnerUsername on the host when it is currently empty in the database.
// Uses a conditional update so concurrent callers cannot overwrite an existing owner.
func EnsureHostOwner(host *schema.Host, username string) {
	if host == nil || username == "" || host.ID == uuid.Nil {
		return
	}
	if host.OwnerUsername != "" {
		return
	}
	ctx := db.WithContext(context.TODO())
	res := db.FromContext(ctx).Model(&schema.Host{}).
		Where("id = ? AND (owner_username = '' OR owner_username IS NULL)", host.ID).
		Update("owner_username", username)
	if res.Error != nil {
		slog.Warn("failed to ensure host owner", "host", host.ID.String(), "error", res.Error)
		return
	}
	if res.RowsAffected > 0 {
		host.OwnerUsername = username
		return
	}
	// Ownership was already claimed (or host missing); refresh in-memory state.
	_ = host.Get(ctx)
}

// ResolveUserOwnedHostForAPI ensures username owns an already user-bound host.
// Unlike VerifyDeviceHostAccess, it never claims an unowned (headless) host.
func ResolveUserOwnedHostForAPI(ctx context.Context, username, hostIDStr string) (*schema.Host, error) {
	if username == "" || hostIDStr == "" {
		return nil, errors.New("user and host id are required")
	}
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		return nil, fmt.Errorf("invalid host id: %w", err)
	}
	host := &schema.Host{ID: hostID}
	if err := host.Get(db.WithContext(ctx)); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("host not found")
		}
		return nil, err
	}
	if !IsUserOwnedHost(host) {
		return nil, errors.New("host is not a user-owned device")
	}
	if host.OwnerUsername != username {
		return nil, errors.New("host does not belong to user")
	}
	return host, nil
}

// VerifyDeviceHostAccess ensures the user may operate on the given host ID.
func VerifyDeviceHostAccess(ctx context.Context, username, hostIDStr string) (*schema.Host, error) {
	if username == "" || hostIDStr == "" {
		return nil, errors.New("user and host id are required")
	}
	hostID, err := uuid.Parse(hostIDStr)
	if err != nil {
		return nil, fmt.Errorf("invalid host id: %w", err)
	}
	host := &schema.Host{ID: hostID}
	if err := host.Get(db.WithContext(ctx)); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("host not found")
		}
		return nil, err
	}
	if host.OwnerUsername != username {
		return nil, errors.New("host does not belong to user")
	}
	return host, nil
}

// GetDeviceNetworks returns networks accessible to the user with join/connection state for the host.
func GetDeviceNetworks(ctx context.Context, user *schema.User, host *schema.Host) ([]models.DeviceNetwork, error) {
	allNetworks, err := (&schema.Network{}).ListAll(ctx)
	if err != nil {
		return nil, err
	}
	accessible := FilterNetworksByRole(ctx, allNetworks, user)
	if len(accessible) == 0 && user != nil && len(user.UserGroups.Data()) > 0 {
		slog.Warn("device networks empty for user with groups",
			"username", user.Username,
			"role", user.PlatformRoleID,
			"groups", len(user.UserGroups.Data()),
			"total_networks", len(allNetworks),
		)
	}
	featureFlags := GetFeatureFlags(ctx)
	result := make([]models.DeviceNetwork, 0, len(accessible))
	for _, network := range accessible {
		dn := models.DeviceNetwork{
			NetworkID:          network.Name,
			DisplayName:        network.Name,
			Status:             models.DeviceNetworkStatusAvailable,
			HasJITAccess:       true,
			AutoSelectExitNode: network.AutoSelectExitNode,
		}
		applyDeviceNetworkApprovalPolicy(ctx, network, user, featureFlags, &dn)
		if host != nil {
			applyDeviceNetworkHostState(ctx, host, network, user, featureFlags, &dn)
		}
		result = append(result, dn)
	}
	return EnrichDeviceNetworksWithJIT(ctx, user, accessible, result), nil
}

// deviceJoinRequiresApproval reports whether a user-owned device join should enter
// pending-host approval instead of joining immediately.
// Users subject to JIT are gated by temporary grants instead of pending-host enrollment.
func deviceJoinRequiresApproval(ctx context.Context, network schema.Network, user *schema.User) bool {
	featureFlags := GetFeatureFlags(ctx)
	if !featureFlags.EnableDeviceApproval || network.AutoJoin {
		return false
	}
	if UserSubjectToNetworkJIT(ctx, network.Name, user) {
		return false
	}
	return true
}

func applyDeviceNetworkApprovalPolicy(ctx context.Context, network schema.Network, user *schema.User, featureFlags models.FeatureFlags, dn *models.DeviceNetwork) {
	if !deviceJoinRequiresApproval(ctx, network, user) {
		return
	}
	dn.ApprovalRequired = true
	if dn.Status == models.DeviceNetworkStatusAvailable {
		dn.Status = models.DeviceNetworkStatusApprovalRequired
	}
}

func applyDeviceNetworkHostState(ctx context.Context, host *schema.Host, network schema.Network, user *schema.User, featureFlags models.FeatureFlags, dn *models.DeviceNetwork) {
	if pending, _ := getPendingHostOnNetwork(ctx, host.ID.String(), network.Name); pending != nil {
		// Stale pending from before JIT/admin skip should not block the client UI.
		if !deviceJoinRequiresApproval(ctx, network, user) {
			_ = pending.Delete(ctx)
		} else {
			dn.Pending = true
			dn.Status = models.DeviceNetworkStatusPending
			ts := pending.RequestedAt.Unix()
			dn.ApprovalRequestedAt = &ts
			return
		}
	}

	if node, err := getHostNodeOnNetwork(ctx, host, network.Name); err == nil {
		dn.Joined = true
		dn.Connected = node.Connected
		violations, _ := CheckPostureViolationsForHost(ctx, host, nil, schema.NetworkID(network.Name), true)
		if len(violations) > 0 {
			dn.Status = models.DeviceNetworkStatusBlocked
			return
		}
		if node.Connected {
			dn.Status = models.DeviceNetworkStatusJoined
		} else {
			dn.Status = models.DeviceNetworkStatusAvailable
		}
		return
	}

	violations, _ := CheckPostureViolationsForHost(ctx, host, nil, schema.NetworkID(network.Name), true)
	if len(violations) > 0 {
		dn.Status = models.DeviceNetworkStatusBlocked
		return
	}

	applyDeviceNetworkApprovalPolicy(ctx, network, user, featureFlags, dn)
}

func getPendingHostOnNetwork(ctx context.Context, hostID, network string) (*schema.PendingHost, error) {
	p := &schema.PendingHost{HostID: hostID, Network: network}
	if err := p.CheckIfPendingHostExists(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

func getHostNodeOnNetwork(ctx context.Context, host *schema.Host, network string) (*schema.Node, error) {
	net := &schema.Network{Name: network}
	if err := net.Get(ctx); err != nil {
		return nil, err
	}
	node := &schema.Node{
		HostID:    host.ID.String(),
		NetworkID: net.ID,
	}
	if err := node.GetByHostAndNetwork(ctx); err != nil {
		return nil, err
	}
	return node, nil
}

// JoinDeviceNetwork adds the host to a network on behalf of the user.
func JoinDeviceNetwork(ctx context.Context, user *schema.User, host *schema.Host, networkID string) (models.DeviceJoinResult, error) {
	var empty models.DeviceJoinResult
	if !UserHasAccessToNetwork(ctx, user, networkID) {
		return empty, errors.New("user does not have access to network")
	}
	if !UserHasDeviceNetworkWriteAccess(ctx, user, networkID) {
		return empty, errors.New("operation not permitted")
	}
	hasAccess, _, err := CheckJITAccess(ctx, networkID, user.Username)
	if err != nil {
		return empty, err
	}
	if !hasAccess {
		return empty, errors.New("JIT access required: please request access from network admin")
	}

	network := &schema.Network{Name: networkID}
	if err := network.Get(ctx); err != nil {
		return empty, fmt.Errorf("network not found: %w", err)
	}

	violations, _ := CheckPostureViolationsForHost(ctx, host, nil, schema.NetworkID(networkID), true)
	if len(violations) > 0 {
		return empty, errors.New("access blocked: this device doesn't meet security requirements")
	}

	if DoesHostExistInTheNetworkAlready(host, network) {
		// Node may already exist but be disconnected after JIT expiry — reconnect.
		if err := reconnectUserDeviceNode(ctx, host, networkID); err != nil {
			return empty, err
		}
		// Orphan nodes (row exists, ID missing from host.Nodes) must be linked
		// or the next host pull will omit the network.
		if err := ensureDeviceNodeLinkedToHost(ctx, host, networkID); err != nil {
			return empty, err
		}
		return models.DeviceJoinResult{Status: models.DeviceJoinStatusJoined}, nil
	}

	if deviceJoinRequiresApproval(ctx, *network, user) {
		p := &schema.PendingHost{HostID: host.ID.String(), Network: networkID}
		if err := p.CheckIfPendingHostExists(ctx); err == nil {
			return models.DeviceJoinResult{Status: models.DeviceJoinStatusPending}, nil
		}
		keyB, _ := json.Marshal(models.EnrollmentKey{Networks: []string{networkID}})
		pending := schema.PendingHost{
			ID:            uuid.NewString(),
			TenantID:      scope.ID(ctx),
			HostID:        host.ID.String(),
			Hostname:      host.Name,
			Network:       networkID,
			PublicKey:     host.PublicKey.String(),
			OS:            host.OS,
			Location:      host.Location,
			Version:       host.Version,
			EnrollmentKey: keyB,
			RequestedAt:   time.Now().UTC(),
		}
		if err := pending.Create(ctx); err != nil {
			return empty, err
		}
		return models.DeviceJoinResult{Status: models.DeviceJoinStatusPending}, nil
	}

	if pending, err := getPendingHostOnNetwork(ctx, host.ID.String(), networkID); err == nil && pending != nil {
		_ = pending.Delete(ctx)
	}

	JoinHostToNetworks(ctx, models.EnrollmentKey{
		Networks:           []string{networkID},
		SkipDeviceApproval: true,
	}, host, user.Username)
	// JoinHostToNetworks swallows CreateNode errors; only return joined when the
	// host actually has a node on this network (and it is listed on host.Nodes).
	if err := ensureDeviceNodeLinkedToHost(ctx, host, networkID); err != nil {
		return empty, fmt.Errorf("failed to join network %s: %w", networkID, err)
	}
	return models.DeviceJoinResult{Status: models.DeviceJoinStatusJoined}, nil
}

// ensureDeviceNodeLinkedToHost verifies a node exists for host+network and that
// its ID is on host.Nodes (required for GET /api/v1/host Nodes / peer updates).
func ensureDeviceNodeLinkedToHost(ctx context.Context, host *schema.Host, networkID string) error {
	nodeSchema, err := getHostNodeOnNetwork(ctx, host, networkID)
	if err != nil {
		return fmt.Errorf("host node missing on network: %w", err)
	}
	fresh := &schema.Host{ID: host.ID}
	if err := fresh.Get(ctx); err != nil {
		return err
	}
	if StringSliceContains(fresh.Nodes, nodeSchema.ID) {
		host.Nodes = fresh.Nodes
		return nil
	}
	modelsNode, err := GetNodeByID(nodeSchema.ID)
	if err != nil {
		return err
	}
	if err := AssociateNodeToHost(&modelsNode, fresh); err != nil {
		return err
	}
	host.Nodes = fresh.Nodes
	return nil
}

// reconnectUserDeviceNode sets Connected=true on an existing host node after a
// new JIT grant (node was left enrolled but disconnected when the prior grant ended).
func reconnectUserDeviceNode(ctx context.Context, host *schema.Host, networkID string) error {
	nodeSchema, err := getHostNodeOnNetwork(ctx, host, networkID)
	if err != nil {
		return nil
	}
	node, err := GetNodeByID(nodeSchema.ID)
	if err != nil {
		return err
	}
	if node.Connected {
		return nil
	}
	node.Connected = true
	node.Status = schema.OnlineSt
	node.SetLastCheckIn()
	if err := UpsertNode(&node); err != nil {
		return err
	}
	if err := EnsureAutoExitNode(ctx, host, &node); err != nil {
		slog.Warn("auto exit node assignment failed on JIT reconnect",
			"node", node.ID.String(), "network", networkID, "error", err)
	}
	return nil
}

// LeaveDeviceNetwork removes the host from a network or cancels a pending approval request.
func LeaveDeviceNetwork(ctx context.Context, user *schema.User, host *schema.Host, networkID string) (*models.Node, error) {
	if !UserHasAccessToNetwork(ctx, user, networkID) {
		return nil, errors.New("user does not have access to network")
	}
	if !UserHasDeviceNetworkWriteAccess(ctx, user, networkID) {
		return nil, errors.New("operation not permitted")
	}
	if pending, err := getPendingHostOnNetwork(ctx, host.ID.String(), networkID); err == nil && pending != nil {
		return nil, pending.Delete(ctx)
	}
	nodeSchema, err := getHostNodeOnNetwork(ctx, host, networkID)
	if err != nil {
		return nil, err
	}
	node, err := GetNodeByID(nodeSchema.ID)
	if err != nil {
		return nil, err
	}
	err = DeleteNode(ctx, &node, true)
	if err != nil {
		return nil, err
	}
	return &node, nil
}

// CancelDeviceNetworkJoin removes a pending join approval request without leaving a joined network.
func CancelDeviceNetworkJoin(ctx context.Context, user *schema.User, host *schema.Host, networkID string) error {
	if !UserHasAccessToNetwork(ctx, user, networkID) {
		return errors.New("user does not have access to network")
	}
	if !UserHasDeviceNetworkWriteAccess(ctx, user, networkID) {
		return errors.New("operation not permitted")
	}
	pending, err := getPendingHostOnNetwork(ctx, host.ID.String(), networkID)
	if err != nil {
		return errors.New("no pending join request for network")
	}
	return pending.Delete(ctx)
}

// SyncDevice requests the host to pull latest config via MQ.
func SyncDevice(host *schema.Host) error {
	if host == nil {
		return errors.New("host is required")
	}
	return RequestHostPullUpdate(host)
}

// RegisterDevice registers or updates a host on behalf of an authenticated user (Desktop/netclient JWT flow).
// ctx must carry tenant scope (middleware.Scope TenantScope) so the host is bound to X-Tenant-ID.
func RegisterDevice(ctx context.Context, user *schema.User, newHost *schema.Host) (models.RegisterResponse, error) {
	var empty models.RegisterResponse
	if user == nil || user.Username == "" {
		return empty, errors.New("user is required")
	}
	if newHost == nil || newHost.ID == uuid.Nil {
		return empty, errors.New("invalid host id")
	}
	if !IsVersionCompatible(newHost.Version) {
		return empty, fmt.Errorf("bad client version on register: %s", newHost.Version)
	}
	if newHost.TrafficKeyPublic == nil && newHost.OS != models.OS_Types.IoT {
		return empty, errors.New("missing traffic key")
	}

	tenantID := scope.ID(ctx)
	if tenantID == "" {
		return empty, errors.New("tenant id is required")
	}
	// Prefer request-scoped tenant over any client-supplied value.
	newHost.TenantID = tenantID

	trafficKey, err := RetrievePublicTrafficKey()
	if err != nil {
		return empty, err
	}

	if newHost.HostPass == "" {
		return empty, errors.New("host pass is required")
	}

	var host *schema.Host
	if !HostExists(newHost) {
		newHost.PersistentKeepalive = models.DefaultPersistentKeepAlive
		newHost.OwnerUsername = user.Username
		_ = CheckHostPorts(ctx, newHost)
		if err := ProvisionDeviceHostMessaging(newHost); err != nil {
			return empty, err
		}
		if err := CreateHost(ctx, newHost); err != nil {
			return empty, err
		}
		host = newHost
	} else {
		existing := &schema.Host{ID: newHost.ID}
		if err := existing.Get(ctx); err != nil {
			return empty, err
		}

		err = bcrypt.CompareHashAndPassword([]byte(existing.HostPass), []byte(newHost.HostPass))
		if err != nil {
			return empty, ErrHostVerificationFailed
		}

		if existing.TenantID != "" && existing.TenantID != tenantID {
			// Same Desktop machine moving to another MSP tenant (and often another
			// user). Previous leave may have failed (new user cannot DELETE the
			// old owner's host). Rebind instead of hard-failing register.
			if err := RebindDeviceHostToTenant(ctx, existing, user.Username, tenantID); err != nil {
				return empty, err
			}
		} else {
			if existing.OwnerUsername == "" {
				EnsureHostOwner(existing, user.Username)
			}
			if existing.OwnerUsername != "" && existing.OwnerUsername != user.Username {
				// Same machine, next person at the keyboard. Re-bind the host
				// instead of leaving it owned by whoever logged in first.
				if err := TransferDeviceHostOwnership(ctx, existing, user.Username); err != nil {
					return empty, err
				}
			}
			if existing.TenantID == "" {
				existing.TenantID = tenantID
			}
		}
		endpointChanged, _ := UpdateHostFromClient(ctx, newHost, existing)
		if endpointChanged {
			CheckHostPorts(ctx, existing)
		}
		if err := existing.Upsert(ctx); err != nil {
			return empty, err
		}
		host = existing
	}

	server := GetServerInfo(ctx)
	server.TrafficKey = trafficKey
	responseHost := *host
	responseHost.HostPass = ""
	return models.RegisterResponse{
		ServerConf:    server,
		RequestedHost: responseHost,
	}, nil
}
