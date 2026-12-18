package logic

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scopedTestContext returns a context scoped to the default tenant created in TestMain.
func scopedTestContext(t *testing.T) context.Context {
	ctx := db.WithContext(context.TODO())
	defaultTenant := schema.Tenant{}
	require.NoError(t, defaultTenant.GetDefault(ctx))
	return scope.WithContext(ctx, scope.TenantScope, defaultTenant.ID)
}

func TestGetDeviceNetworksIncludesAutoSelectExitNode(t *testing.T) {
	ctx := scopedTestContext(t)
	username := "auto-exit-user-" + uuid.NewString()[:8]
	user := &schema.User{Username: username, PlatformRoleID: schema.PlatformUser}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	origFilter := FilterNetworksByRole
	t.Cleanup(func() { FilterNetworksByRole = origFilter })
	FilterNetworksByRole = func(context.Context, []schema.Network, *schema.User) []schema.Network {
		return []schema.Network{
			{Name: "enforced", AutoSelectExitNode: true},
			{Name: "optional"},
		}
	}
	origJIT := CheckJITAccess
	t.Cleanup(func() { CheckJITAccess = origJIT })
	CheckJITAccess = func(context.Context, string, string) (bool, *schema.JITGrant, error) {
		return true, nil, nil
	}

	networks, err := GetDeviceNetworks(ctx, user, nil)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, n := range networks {
		got[n.NetworkID] = n.AutoSelectExitNode
	}
	assert.True(t, got["enforced"])
	assert.False(t, got["optional"])
}

func TestEnsureHostOwner(t *testing.T) {
	ctx := scopedTestContext(t)
	host := &schema.Host{ID: uuid.New(), Name: "ensure-owner-host", OwnerUsername: ""}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	EnsureHostOwner(host, "alice")
	assert.Equal(t, "alice", host.OwnerUsername)

	reloaded := &schema.Host{ID: host.ID}
	require.NoError(t, reloaded.Get(ctx))
	assert.Equal(t, "alice", reloaded.OwnerUsername)

	// Stale in-memory view must not overwrite an owner already set in DB.
	stale := &schema.Host{ID: host.ID, OwnerUsername: ""}
	EnsureHostOwner(stale, "carol")
	assert.Equal(t, "alice", stale.OwnerUsername)

	host.OwnerUsername = "bob"
	EnsureHostOwner(host, "alice")
	assert.Equal(t, "bob", host.OwnerUsername)

	EnsureHostOwner(nil, "alice")
	EnsureHostOwner(host, "")
}

func TestVerifyDeviceHostAccess(t *testing.T) {
	ctx := scopedTestContext(t)
	owner := "device-user-" + uuid.NewString()[:8]
	other := "other-user-" + uuid.NewString()[:8]

	host := &schema.Host{
		ID:            uuid.New(),
		Name:          "test-host",
		OwnerUsername: owner,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	t.Run("owner allowed", func(t *testing.T) {
		got, err := VerifyDeviceHostAccess(ctx, owner, host.ID.String())
		require.NoError(t, err)
		assert.Equal(t, host.ID, got.ID)
	})

	t.Run("other user denied", func(t *testing.T) {
		_, err := VerifyDeviceHostAccess(ctx, other, host.ID.String())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not belong")
	})

	t.Run("unowned host denied", func(t *testing.T) {
		unowned := &schema.Host{ID: uuid.New(), Name: "unowned-host"}
		require.NoError(t, unowned.Create(ctx))
		t.Cleanup(func() { _ = unowned.Delete(ctx) })

		_, err := VerifyDeviceHostAccess(ctx, owner, unowned.ID.String())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not belong")

		reloaded := &schema.Host{ID: unowned.ID}
		require.NoError(t, reloaded.Get(ctx))
		assert.Empty(t, reloaded.OwnerUsername)
	})

	t.Run("invalid host id", func(t *testing.T) {
		_, err := VerifyDeviceHostAccess(ctx, owner, "not-a-uuid")
		require.Error(t, err)
	})
}

func TestResolveUserOwnedHostForAPI(t *testing.T) {
	ctx := scopedTestContext(t)
	owner := "api-owner-" + uuid.NewString()[:8]
	other := "api-other-" + uuid.NewString()[:8]

	owned := &schema.Host{ID: uuid.New(), Name: "owned-api-host", OwnerUsername: owner}
	require.NoError(t, owned.Create(ctx))
	t.Cleanup(func() { _ = owned.Delete(ctx) })

	got, err := ResolveUserOwnedHostForAPI(ctx, owner, owned.ID.String())
	require.NoError(t, err)
	assert.Equal(t, owned.ID, got.ID)

	_, err = ResolveUserOwnedHostForAPI(ctx, other, owned.ID.String())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong")

	unowned := &schema.Host{ID: uuid.New(), Name: "unowned-api-host"}
	require.NoError(t, unowned.Create(ctx))
	t.Cleanup(func() { _ = unowned.Delete(ctx) })
	_, err = ResolveUserOwnedHostForAPI(ctx, owner, unowned.ID.String())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a user-owned")
}

func TestRegisterDevice(t *testing.T) {
	ctx := scopedTestContext(t)
	owner := "reg-user-" + uuid.NewString()[:8]
	other := "other-reg-" + uuid.NewString()[:8]

	user := &schema.User{
		Username:       owner,
		PlatformRoleID: schema.AdminRole,
	}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "device-reg-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-host-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
	}
	resp, err := RegisterDevice(ctx, user, host)
	require.NoError(t, err)
	assert.Equal(t, hostID, resp.RequestedHost.ID)
	assert.Equal(t, owner, resp.RequestedHost.OwnerUsername)
	assert.Equal(t, scope.ID(ctx), resp.RequestedHost.TenantID)
	assert.Equal(t, scope.ID(ctx), resp.ServerConf.TenantID)

	otherUser := &schema.User{Username: other, PlatformRoleID: schema.AdminRole}
	require.NoError(t, otherUser.Create(ctx))
	t.Cleanup(func() { _ = otherUser.Delete(ctx) })

	wrongPass := &schema.Host{ID: hostID, Name: "device-reg-host", OS: "linux", Version: "dev", HostPass: "wrong-pass", TrafficKeyPublic: []byte{1, 2, 3}}
	_, err = RegisterDevice(ctx, otherUser, wrongPass)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error verifying host's identity")
	got, err := VerifyDeviceHostAccess(ctx, owner, hostID.String())
	require.NoError(t, err)
	assert.Equal(t, owner, got.OwnerUsername)

	dup := &schema.Host{ID: hostID, Name: "device-reg-host", OS: "linux", Version: "dev", HostPass: "test-host-pass", TrafficKeyPublic: []byte{1, 2, 3}}
	resp, err = RegisterDevice(ctx, otherUser, dup)
	require.NoError(t, err)
	assert.Equal(t, other, resp.RequestedHost.OwnerUsername)

	got, err = VerifyDeviceHostAccess(ctx, other, hostID.String())
	require.NoError(t, err)
	assert.Equal(t, other, got.OwnerUsername)

	_, err = VerifyDeviceHostAccess(ctx, owner, hostID.String())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not belong")
	t.Cleanup(func() { _ = (&schema.Host{ID: hostID}).Delete(ctx) })
}

func TestTransferDeviceHostOwnership_logsAuditEvent(t *testing.T) {
	ctx := scopedTestContext(t)
	prevOwner := "audit-prev-" + uuid.NewString()[:8]
	newOwner := "audit-new-" + uuid.NewString()[:8]

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "audit-handoff-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    prevOwner,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = (&schema.Host{ID: hostID}).Delete(ctx) })

	var logged models.Event
	origLogEvent := LogEvent
	LogEvent = func(ctx context.Context, e *models.Event) {
		logged = *e
	}
	t.Cleanup(func() { LogEvent = origLogEvent })

	require.NoError(t, TransferDeviceHostOwnership(ctx, host, newOwner))
	assert.Equal(t, schema.TransferDeviceOwnership, logged.Action)
	assert.Equal(t, newOwner, logged.TriggeredBy)
	assert.Equal(t, hostID.String(), logged.Target.ID)
	assert.Equal(t, schema.DeviceSub, logged.Target.Type)
	assert.Equal(t, schema.ClientApp, logged.Origin)
	oldDiff, ok := logged.Diff.Old.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, prevOwner, oldDiff["owner_username"])
	newDiff, ok := logged.Diff.New.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, newOwner, newDiff["owner_username"])
}

func TestTransferDeviceHostOwnershipCleansPending(t *testing.T) {
	ctx := scopedTestContext(t)
	prevOwner := "handoff-prev-" + uuid.NewString()[:8]
	newOwner := "handoff-new-" + uuid.NewString()[:8]

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "handoff-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    prevOwner,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = (&schema.Host{ID: hostID}).Delete(ctx) })

	netName := "handoff-net-" + uuid.NewString()[:8]
	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.98.0.0/24",
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	pending := schema.PendingHost{
		ID:       uuid.NewString(),
		TenantID: scope.ID(ctx),
		HostID:   hostID.String(),
		Network:  netName,
	}
	require.NoError(t, pending.Create(ctx))

	require.NoError(t, TransferDeviceHostOwnership(ctx, host, newOwner))
	assert.Equal(t, newOwner, host.OwnerUsername)

	check := &schema.PendingHost{HostID: hostID.String(), Network: netName}
	require.Error(t, check.CheckIfPendingHostExists(ctx))
}

func TestIsUserAllowedToJoinNetworkUsesRoleFilter(t *testing.T) {
	ctx := scopedTestContext(t)
	username := "join-test-" + uuid.NewString()[:8]
	user := &schema.User{
		Username:       username,
		PlatformRoleID: schema.AdminRole,
	}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })
	require.NoError(t, user.UpsertMembership(ctx))

	origFilter := FilterNetworksByRole
	t.Cleanup(func() { FilterNetworksByRole = origFilter })

	FilterNetworksByRole = func(ctx context.Context, _ []schema.Network, _ *schema.User) []schema.Network {
		return []schema.Network{{Name: "allowed-net"}}
	}

	assert.True(t, IsUserAllowedToJoinNetwork(ctx, username, "allowed-net"))
	assert.False(t, IsUserAllowedToJoinNetwork(ctx, username, "denied-net"))
	assert.False(t, IsUserAllowedToJoinNetwork(ctx, "", "allowed-net"))
}

func TestDeviceJoinRequiresApprovalWhenJITDisabled(t *testing.T) {
	ctx := scopedTestContext(t)
	netName := "approval-net-" + uuid.NewString()[:8]
	username := "approval-user-" + uuid.NewString()[:8]

	origFlags := GetFeatureFlags
	t.Cleanup(func() { GetFeatureFlags = origFlags })
	GetFeatureFlags = func(ctx context.Context) models.FeatureFlags {
		flags := origFlags(ctx)
		flags.EnableDeviceApproval = true
		return flags
	}

	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.99.0.0/24",
		AutoJoin:     false,
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	user := &schema.User{Username: username, PlatformRoleID: schema.PlatformUser}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "approval-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    username,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	origFilter := FilterNetworksByRole
	t.Cleanup(func() { FilterNetworksByRole = origFilter })
	FilterNetworksByRole = func(ctx context.Context, _ []schema.Network, _ *schema.User) []schema.Network {
		return []schema.Network{{Name: netName}}
	}

	origJITAccess := CheckJITAccess
	t.Cleanup(func() { CheckJITAccess = origJITAccess })
	CheckJITAccess = func(context.Context, string, string) (bool, *schema.JITGrant, error) {
		return true, nil, nil
	}

	networks, err := GetDeviceNetworks(ctx, user, host)
	require.NoError(t, err)
	var found models.DeviceNetwork
	for _, n := range networks {
		if n.NetworkID == netName {
			found = n
			break
		}
	}
	require.Equal(t, netName, found.NetworkID)
	assert.True(t, found.ApprovalRequired)
	assert.Equal(t, models.DeviceNetworkStatusApprovalRequired, found.Status)

	result, err := JoinDeviceNetwork(ctx, user, host, netName)
	require.NoError(t, err)
	assert.Equal(t, models.DeviceJoinStatusPending, result.Status)

	check := &schema.PendingHost{HostID: hostID.String(), Network: netName}
	require.NoError(t, check.CheckIfPendingHostExists(ctx))
}

func TestDeviceJoinSkipsApprovalWhenJITAppliesToUser(t *testing.T) {
	ctx := scopedTestContext(t)
	netName := "jit-skip-approval-" + uuid.NewString()[:8]
	username := "jit-skip-user-" + uuid.NewString()[:8]

	origFlags := GetFeatureFlags
	t.Cleanup(func() { GetFeatureFlags = origFlags })
	GetFeatureFlags = func(ctx context.Context) models.FeatureFlags {
		flags := origFlags(ctx)
		flags.EnableDeviceApproval = true
		return flags
	}

	origJITSubject := UserSubjectToNetworkJIT
	t.Cleanup(func() { UserSubjectToNetworkJIT = origJITSubject })
	UserSubjectToNetworkJIT = func(ctx context.Context, networkID string, _ *schema.User) bool {
		return networkID == netName
	}

	origJITAccess := CheckJITAccess
	t.Cleanup(func() { CheckJITAccess = origJITAccess })
	CheckJITAccess = func(context.Context, string, string) (bool, *schema.JITGrant, error) {
		return true, nil, nil
	}

	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.98.0.0/24",
		AutoJoin:     false,
		JITEnabled:   true,
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	user := &schema.User{Username: username, PlatformRoleID: schema.PlatformUser}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "jit-skip-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    username,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	origFilter := FilterNetworksByRole
	t.Cleanup(func() { FilterNetworksByRole = origFilter })
	FilterNetworksByRole = func(_ context.Context, _ []schema.Network, _ *schema.User) []schema.Network {
		return []schema.Network{{Name: netName, JITEnabled: true, AutoJoin: false}}
	}

	joined := false
	origJoin := JoinHostToNetworks
	t.Cleanup(func() { JoinHostToNetworks = origJoin })
	JoinHostToNetworks = func(ctx context.Context, key models.EnrollmentKey, h *schema.Host, _ string) {
		joined = true
		// Mimic CreateNode: ensure post-join verify finds a host node.
		net := &schema.Network{Name: key.Networks[0]}
		require.NoError(t, net.Get(ctx))
		n := &schema.Node{
			ID:        uuid.NewString(),
			TenantID:  scope.ID(ctx),
			HostID:    h.ID.String(),
			NetworkID: net.ID,
			Address:   "10.98.0.50",
			Connected: true,
			Status:    schema.OnlineSt,
		}
		require.NoError(t, n.Create(ctx))
		h.Nodes = append(h.Nodes, n.ID)
		require.NoError(t, h.Upsert(ctx))
	}

	networks, err := GetDeviceNetworks(ctx, user, host)
	require.NoError(t, err)
	var found models.DeviceNetwork
	for _, n := range networks {
		if n.NetworkID == netName {
			found = n
			break
		}
	}
	require.Equal(t, netName, found.NetworkID)
	assert.False(t, found.ApprovalRequired, "JIT-scoped users skip pending-host approval")
	assert.NotEqual(t, models.DeviceNetworkStatusApprovalRequired, found.Status)

	result, err := JoinDeviceNetwork(ctx, user, host, netName)
	require.NoError(t, err)
	assert.Equal(t, models.DeviceJoinStatusJoined, result.Status)
	assert.True(t, joined, "expected immediate join when JIT applies")

	check := &schema.PendingHost{HostID: hostID.String(), Network: netName}
	assert.Error(t, check.CheckIfPendingHostExists(ctx), "must not create pending host for JIT users")
}

func TestDeviceJoinRequiresApprovalForNetworkAdmin(t *testing.T) {
	ctx := scopedTestContext(t)
	netName := "admin-approval-" + uuid.NewString()[:8]
	username := "admin-approval-user-" + uuid.NewString()[:8]

	origFlags := GetFeatureFlags
	t.Cleanup(func() { GetFeatureFlags = origFlags })
	GetFeatureFlags = func(ctx context.Context) models.FeatureFlags {
		flags := origFlags(ctx)
		flags.EnableDeviceApproval = true
		return flags
	}

	origIsAdmin := IsNetworkAdmin
	t.Cleanup(func() { IsNetworkAdmin = origIsAdmin })
	IsNetworkAdmin = func(_ context.Context, _ *schema.User, networkID string) bool {
		return networkID == netName
	}

	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.97.0.0/24",
		AutoJoin:     false,
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	user := &schema.User{Username: username, PlatformRoleID: schema.AdminRole}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "admin-approval-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    username,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	origFilter := FilterNetworksByRole
	t.Cleanup(func() { FilterNetworksByRole = origFilter })
	FilterNetworksByRole = func(_ context.Context, _ []schema.Network, _ *schema.User) []schema.Network {
		return []schema.Network{{Name: netName}}
	}

	origJITAccess := CheckJITAccess
	t.Cleanup(func() { CheckJITAccess = origJITAccess })
	CheckJITAccess = func(context.Context, string, string) (bool, *schema.JITGrant, error) {
		return true, nil, nil
	}

	result, err := JoinDeviceNetwork(ctx, user, host, netName)
	require.NoError(t, err)
	assert.Equal(t, models.DeviceJoinStatusPending, result.Status)

	check := &schema.PendingHost{HostID: hostID.String(), Network: netName}
	require.NoError(t, check.CheckIfPendingHostExists(ctx))
}

func TestCancelDeviceNetworkJoinClearsStalePending(t *testing.T) {
	ctx := scopedTestContext(t)
	netName := "cancel-pending-" + uuid.NewString()[:8]
	username := "cancel-pending-user-" + uuid.NewString()[:8]

	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.95.0.0/24",
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	user := &schema.User{Username: username, PlatformRoleID: schema.AdminRole}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "cancel-pending-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    username,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	pending := schema.PendingHost{
		ID:          uuid.NewString(),
		TenantID:    scope.ID(ctx),
		HostID:      hostID.String(),
		Network:     netName,
		RequestedAt: time.Now().UTC(),
	}
	require.NoError(t, pending.Create(ctx))

	require.NoError(t, CancelDeviceNetworkJoin(ctx, user, host, netName))

	check := &schema.PendingHost{HostID: hostID.String(), Network: netName}
	require.Error(t, check.CheckIfPendingHostExists(ctx))

	err := CancelDeviceNetworkJoin(ctx, user, host, netName)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no pending join request")
}

func TestJoinDeviceNetworkRequiresWriteAccess(t *testing.T) {
	ctx := scopedTestContext(t)
	netName := "write-denied-" + uuid.NewString()[:8]
	username := "write-denied-user-" + uuid.NewString()[:8]

	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.94.0.0/24",
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	user := &schema.User{Username: username, PlatformRoleID: schema.PlatformUser}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "write-denied-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    username,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = (&schema.Host{ID: hostID}).Delete(ctx) })

	origFilter := FilterNetworksByRole
	origWrite := UserHasDeviceNetworkWriteAccess
	t.Cleanup(func() {
		FilterNetworksByRole = origFilter
		UserHasDeviceNetworkWriteAccess = origWrite
	})
	FilterNetworksByRole = func(_ context.Context, _ []schema.Network, _ *schema.User) []schema.Network {
		return []schema.Network{{Name: netName}}
	}
	UserHasDeviceNetworkWriteAccess = func(_ context.Context, _ *schema.User, _ string) bool { return false }

	_, err := JoinDeviceNetwork(ctx, user, host, netName)
	require.Error(t, err)
	assert.Equal(t, "operation not permitted", err.Error())
}

func TestRegisterDevice_requiresTenantScope(t *testing.T) {
	user := &schema.User{Username: "reg-user-" + uuid.NewString()[:8]}
	host := &schema.Host{
		ID:               uuid.New(),
		Name:             "reg-host",
		Version:          "dev",
		OS:               "linux",
		TrafficKeyPublic: []byte{1, 2, 3},
		HostPass:         "pass",
	}
	_, err := RegisterDevice(context.TODO(), user, host)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tenant id is required")
}

func TestRegisterDevice_rebindsCrossTenantHost(t *testing.T) {
	ctx := scopedTestContext(t)
	tenantID := scope.ID(ctx)
	require.NotEmpty(t, tenantID)

	owner := "reg-xt-" + uuid.NewString()[:8]
	user := &schema.User{Username: owner, PlatformRoleID: schema.AdminRole}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "cross-tenant-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-host-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		TenantID:         "should-be-overwritten",
	}
	resp, err := RegisterDevice(ctx, user, host)
	require.NoError(t, err)
	assert.Equal(t, tenantID, resp.RequestedHost.TenantID)
	t.Cleanup(func() { _ = (&schema.Host{ID: hostID}).Delete(ctx) })

	otherTenant := "other-tenant-" + uuid.NewString()
	otherCtx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, otherTenant)
	otherOwner := "reg-xt2-" + uuid.NewString()[:8]
	otherUser := &schema.User{Username: otherOwner, PlatformRoleID: schema.AdminRole}
	require.NoError(t, otherUser.Create(otherCtx))
	t.Cleanup(func() { _ = otherUser.Delete(otherCtx) })

	dup := &schema.Host{
		ID:               hostID,
		Name:             "cross-tenant-host",
		OS:               "linux",
		Version:          "dev",
		TrafficKeyPublic: []byte{1, 2, 3},
		HostPass:         "test-host-pass",
	}
	resp2, err := RegisterDevice(otherCtx, otherUser, dup)
	require.NoError(t, err)
	assert.Equal(t, otherTenant, resp2.RequestedHost.TenantID)
	assert.Equal(t, otherOwner, resp2.RequestedHost.OwnerUsername)

	reloaded := &schema.Host{ID: hostID}
	require.NoError(t, reloaded.Get(otherCtx))
	assert.Equal(t, otherTenant, reloaded.TenantID)
	assert.Equal(t, otherOwner, reloaded.OwnerUsername)
}

func TestJoinDeviceNetworkBlocksReconnectOnPostureViolation(t *testing.T) {
	ctx := scopedTestContext(t)
	netName := "posture-reconnect-" + uuid.NewString()[:8]
	username := "posture-reconnect-user-" + uuid.NewString()[:8]

	require.NoError(t, CreateNetwork(ctx, &schema.Network{
		TenantID:     scope.ID(ctx),
		Name:         netName,
		AddressRange: "10.91.0.0/24",
		AutoJoin:     true,
	}))
	t.Cleanup(func() { _ = (&schema.Network{Name: netName}).Delete(ctx) })

	net := &schema.Network{Name: netName}
	require.NoError(t, net.Get(ctx))

	user := &schema.User{Username: username, PlatformRoleID: schema.PlatformUser}
	require.NoError(t, user.Create(ctx))
	t.Cleanup(func() { _ = user.Delete(ctx) })

	hostID := uuid.New()
	host := &schema.Host{
		ID:               hostID,
		Name:             "posture-reconnect-host",
		OS:               "linux",
		Version:          "dev",
		HostPass:         "test-pass",
		TrafficKeyPublic: []byte{1, 2, 3},
		OwnerUsername:    username,
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	nodeID := uuid.NewString()
	node := &schema.Node{
		ID:        nodeID,
		TenantID:  scope.ID(ctx),
		HostID:    hostID.String(),
		NetworkID: net.ID,
		Address:   "10.91.0.10",
		Connected: false,
		Status:    schema.Disconnected,
	}
	require.NoError(t, node.Create(ctx))
	t.Cleanup(func() { _ = node.Delete(ctx) })

	origJITAccess := CheckJITAccess
	t.Cleanup(func() { CheckJITAccess = origJITAccess })
	CheckJITAccess = func(context.Context, string, string) (bool, *schema.JITGrant, error) {
		return true, nil, nil
	}

	origPosture := CheckPostureViolationsForHost
	t.Cleanup(func() { CheckPostureViolationsForHost = origPosture })
	CheckPostureViolationsForHost = func(context.Context, *schema.Host, map[models.TagID]struct{}, schema.NetworkID, bool) ([]models.Violation, schema.Severity) {
		return []models.Violation{{CheckID: "os"}}, schema.SeverityHigh
	}

	joined := false
	origJoin := JoinHostToNetworks
	t.Cleanup(func() { JoinHostToNetworks = origJoin })
	JoinHostToNetworks = func(context.Context, models.EnrollmentKey, *schema.Host, string) {
		joined = true
	}

	_, err := JoinDeviceNetwork(ctx, user, host, netName)
	require.Error(t, err)
	assert.Equal(t, "access blocked: this device doesn't meet security requirements", err.Error())
	assert.False(t, joined, "must not create a new join when posture fails on reconnect")

	// Existing node must stay disconnected.
	check := &schema.Node{ID: nodeID}
	require.NoError(t, check.Get(ctx))
	assert.False(t, check.Connected)
}
