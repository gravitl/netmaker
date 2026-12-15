package logic

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/stretchr/testify/assert"
)

func TestIsUserOwnedHost(t *testing.T) {
	assert.False(t, IsUserOwnedHost(nil))
	assert.False(t, IsUserOwnedHost(&schema.Host{Name: "server"}))
	assert.True(t, IsUserOwnedHost(&schema.Host{Name: "laptop", OwnerUsername: "alice"}))
}

func TestEnforceUserDeviceManageSSHOff(t *testing.T) {
	EnforceUserDeviceManageSSHOff(nil)

	server := &schema.Host{Name: "server", ManageSSH: true}
	EnforceUserDeviceManageSSHOff(server)
	assert.True(t, server.ManageSSH)

	device := &schema.Host{Name: "laptop", OwnerUsername: "alice", ManageSSH: true}
	EnforceUserDeviceManageSSHOff(device)
	assert.False(t, device.ManageSSH)
}

func TestUserDevicesAreNotPeers(t *testing.T) {
	alice := &schema.Host{ID: uuid.New(), OwnerUsername: "alice"}
	bob := &schema.Host{ID: uuid.New(), OwnerUsername: "bob"}
	gateway := &schema.Host{ID: uuid.New()}
	assert.True(t, UserDevicesAreNotPeers(alice, bob))
	assert.False(t, UserDevicesAreNotPeers(alice, gateway))
	assert.False(t, UserDevicesAreNotPeers(alice, alice))
	assert.False(t, UserDevicesAreNotPeers(gateway, nil))
}

func TestNodeOwnerUsername(t *testing.T) {
	assert.Equal(t, "", NodeOwnerUsername(nil))

	hostOwned := &models.Node{OwnerID: "alice"}
	assert.Equal(t, "alice", NodeOwnerUsername(hostOwned))
	assert.True(t, IsUserOwnedDevice(hostOwned))

	legacy := &models.Node{
		IsStatic:   true,
		IsUserNode: true,
		StaticNode: models.ExtClient{OwnerID: "bob", RemoteAccessClientID: "mac"},
	}
	assert.Equal(t, "bob", NodeOwnerUsername(legacy))
	assert.False(t, IsUserOwnedDevice(legacy))

	unowned := &models.Node{CommonNode: models.CommonNode{ID: uuid.New()}}
	assert.Equal(t, "", NodeOwnerUsername(unowned))
	assert.False(t, IsUserOwnedDevice(unowned))
}

func TestIsUserOwnedDevice_requiresHostBackedOwner(t *testing.T) {
	n := &models.Node{
		IsStatic: false,
		OwnerID:  "carol",
		StaticNode: models.ExtClient{
			OwnerID:    "carol",
			DeviceName: "carol-laptop",
		},
	}
	assert.True(t, IsUserOwnedDevice(n))

	// API-shaped ExtClient must not be treated as a host-backed device.
	n.IsUserNode = true
	n.IsStatic = true
	assert.False(t, IsUserOwnedDevice(n))
}

func TestNodeFlowIdentity(t *testing.T) {
	node := &models.Node{CommonNode: models.CommonNode{ID: uuid.New()}}

	server := &schema.Host{Name: "server"}
	assert.Equal(t, models.PeerIdentity{
		ID:   node.ID.String(),
		Type: models.PeerType_Node,
		Name: "server",
	}, nodeFlowIdentity(node, server))

	laptop := &schema.Host{Name: "laptop", OwnerUsername: "alice"}
	assert.Equal(t, models.PeerIdentity{
		ID:   "alice",
		Type: models.PeerType_User,
		Name: "alice",
	}, nodeFlowIdentity(node, laptop))
}

func TestSkipPeerUpdateAclCalc_userHost(t *testing.T) {
	assert.True(t, skipPeerUpdateAclCalc(&schema.Host{OwnerUsername: "alice"}))
	assert.False(t, skipPeerUpdateAclCalc(&schema.Host{Name: "server"}))
	assert.False(t, skipPeerUpdateAclCalc(nil))
	// PeerUpdateForHost uses this to leave FwUpdate empty (AllowAll=false, no
	// AclRules / ingress / egress FW calc). Desktop applies default-deny locally.
}

func TestPeerAllowedSkipsResourcePolicyForUserDevices(t *testing.T) {
	orig := IsUserAllowedToCommunicate
	t.Cleanup(func() { IsUserAllowedToCommunicate = orig })

	userDev := models.Node{OwnerID: "alice"}
	infra := models.Node{}

	IsUserAllowedToCommunicate = func(context.Context, string, models.Node) (bool, []models.Acl) {
		return false, nil
	}
	if PeerAllowed(context.Background(), userDev, infra, true) {
		t.Fatal("default resource policy must not permit a user device")
	}

	IsUserAllowedToCommunicate = func(_ context.Context, userName string, _ models.Node) (bool, []models.Acl) {
		return userName == "alice", nil
	}
	if !PeerAllowed(context.Background(), userDev, infra, true) {
		t.Fatal("user policy should allow the user device")
	}
	if !extClientEgressAllowed(context.Background(), userDev, infra) {
		t.Fatal("user policy should still publish extclient egress ranges")
	}
	if !PeerAllowed(context.Background(), infra, infra, true) {
		t.Fatal("resource default policy should still allow infrastructure peers")
	}
	IsUserAllowedToCommunicate = func(context.Context, string, models.Node) (bool, []models.Acl) {
		return false, nil
	}
	assert.False(t, PeerAllowed(context.Background(), userDev, infra, false),
		"user device must not fall through to device default when default is off")
}

func TestPeerAllowed_UserDeviceViaRelayOfAllowedPeer(t *testing.T) {
	origAllow := IsUserAllowedToCommunicate
	origGet := getNodeByID
	t.Cleanup(func() {
		IsUserAllowedToCommunicate = origAllow
		getNodeByID = origGet
	})

	relayedID := uuid.New()
	relayID := uuid.New()
	userDev := models.Node{OwnerID: "abhi"}
	relay := models.Node{
		CommonNode: models.CommonNode{ID: relayID, Network: "netmaker"},
	}
	relay.IsRelay = true
	relay.RelayedNodes = []string{relayedID.String()}

	getNodeByID = func(id string) (models.Node, error) {
		if id == relayedID.String() {
			return models.Node{CommonNode: models.CommonNode{ID: relayedID, Network: "netmaker"}}, nil
		}
		return models.Node{}, errors.New("not found")
	}
	IsUserAllowedToCommunicate = func(_ context.Context, userName string, peer models.Node) (bool, []models.Acl) {
		if userName != "abhi" {
			return false, nil
		}
		// Policy grants the relayed node only — not the relay itself.
		return peer.ID == relayedID, nil
	}

	if !PeerAllowed(context.Background(), userDev, relay, false) {
		t.Fatal("user device must peer with RelayedBy when a relayed destination is allowed")
	}
	if !userAllowedViaRelayPeer(context.Background(), "abhi", relay) {
		t.Fatal("expected relay bridge via RelayedNodes")
	}
}

func TestErrUserOwnedInfrastructureRole(t *testing.T) {
	assert.NoError(t, ErrUserOwnedNodeInfrastructureRole(nil))
	assert.NoError(t, ErrUserOwnedHostInfrastructureRole(nil))
	assert.NoError(t, ErrUserOwnedNodeInfrastructureRole(&models.Node{}))
	assert.NoError(t, ErrUserOwnedHostInfrastructureRole(&schema.Host{Name: "gw"}))

	err := ErrUserOwnedNodeInfrastructureRole(&models.Node{OwnerID: "alice"})
	assert.ErrorIs(t, err, ErrUserDeviceInfrastructureRole)
	err = ErrUserOwnedHostInfrastructureRole(&schema.Host{OwnerUsername: "alice"})
	assert.ErrorIs(t, err, ErrUserDeviceInfrastructureRole)

	legacy := &models.Node{IsStatic: true, IsUserNode: true, OwnerID: "bob"}
	assert.NoError(t, ErrUserOwnedNodeInfrastructureRole(legacy))
}

func TestErrUserDeviceGainingInfrastructureRole(t *testing.T) {
	ctx := context.Background()
	current := &models.Node{OwnerID: "alice"}

	cases := make([]*models.Node, 6)
	for i := range cases {
		cases[i] = &models.Node{OwnerID: "alice"}
	}
	cases[0].IsGw = true
	cases[1].IsIngressGateway = true
	cases[2].IsRelay = true
	cases[3].IsInternetGateway = true
	cases[4].IsAutoRelay = true
	cases[5].EgressDetails.IsEgressGateway = true
	for _, next := range cases {
		assert.ErrorIs(t, ErrUserDeviceGainingInfrastructureRole(ctx, current, next), ErrUserDeviceInfrastructureRole)
	}

	unchanged := &models.Node{OwnerID: "alice"}
	assert.NoError(t, ErrUserDeviceGainingInfrastructureRole(ctx, current, unchanged))

	alreadyGateway := &models.Node{OwnerID: "alice"}
	alreadyGateway.IsGw = true
	stillGateway := &models.Node{OwnerID: "alice"}
	stillGateway.IsGw = true
	assert.NoError(t, ErrUserDeviceGainingInfrastructureRole(ctx, alreadyGateway, stillGateway))

	infra := &models.Node{}
	gateway := &models.Node{}
	gateway.IsGw = true
	assert.NoError(t, ErrUserDeviceGainingInfrastructureRole(ctx, infra, gateway))
}
