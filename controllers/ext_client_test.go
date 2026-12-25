package controller

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type extClientTestEnv struct {
	ctx     context.Context
	network *schema.Network
	gateway *schema.Node
}

func setupExtClientTest(t *testing.T, networkName string) *extClientTestEnv {
	t.Helper()
	t.Setenv("MESSAGEQUEUE_BACKEND", "off")

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.TenantScope, defaultTenantID)

	network := &schema.Network{
		TenantID:     defaultTenantID,
		Name:         networkName,
		AddressRange: "10.20.0.0/24",
	}
	require.NoError(t, network.Create(ctx))

	host := &schema.Host{
		ID:       uuid.New(),
		TenantID: defaultTenantID,
		Name:     networkName + "-gw",
	}
	require.NoError(t, host.Create(ctx))

	gateway := &schema.Node{
		ID:        uuid.NewString(),
		TenantID:  defaultTenantID,
		HostID:    host.ID.String(),
		NetworkID: network.ID,
		Address:   "10.20.0.1/24",
		IsGateway: true,
	}
	require.NoError(t, gateway.Create(ctx))

	return &extClientTestEnv{ctx: ctx, network: network, gateway: gateway}
}

func (env *extClientTestEnv) createExtClient(t *testing.T, name string) models.ExtClient {
	t.Helper()

	key, err := wgtypes.GeneratePrivateKey()
	require.NoError(t, err)

	extclient := models.ExtClient{
		ClientID:         name,
		Network:          env.network.Name,
		Address:          "10.20.0.10",
		PublicKey:        key.PublicKey().String(),
		PrivateKey:       key.String(),
		IngressGatewayID: env.gateway.ID,
		Enabled:          true,
	}
	require.NoError(t, logic.SaveExtClient(env.ctx, &extclient))
	return extclient
}

func (env *extClientTestEnv) do(handler http.HandlerFunc, method string, vars map[string]string, body any) *httptest.ResponseRecorder {
	var reqBody bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&reqBody).Encode(body)
	}
	req := httptest.NewRequest(method, "/", &reqBody).WithContext(env.ctx)
	req.Header.Set("ismaster", "yes")
	req = mux.SetURLVars(req, vars)
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestGetExtClientByNameOrID(t *testing.T) {
	env := setupExtClientTest(t, "ec-get-net")
	extclient := env.createExtClient(t, "ec-get-client")

	for _, clientid := range []string{extclient.ClientID, extclient.ID} {
		rec := env.do(getExtClient, http.MethodGet, map[string]string{"network": env.network.Name, "clientid": clientid}, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var got models.ExtClient
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
		assert.Equal(t, extclient.ID, got.ID)
		assert.Equal(t, extclient.ClientID, got.ClientID)
	}

	t.Run("IDInAnotherNetwork", func(t *testing.T) {
		other := setupExtClientTest(t, "ec-get-net-2")
		rec := env.do(getExtClient, http.MethodGet, map[string]string{"network": other.network.Name, "clientid": extclient.ID}, nil)
		assert.NotEqual(t, http.StatusOK, rec.Code)
	})
}

func TestUpdateExtClient_Rename(t *testing.T) {
	env := setupExtClientTest(t, "ec-update-net")
	extclient := env.createExtClient(t, "ec-update-client")

	policy := models.Acl{
		ID:        uuid.NewString(),
		NetworkID: schema.NetworkID(env.network.Name),
		RuleType:  schema.DevicePolicy,
		Src:       []models.AclPolicyTag{{ID: schema.NodeID, Value: extclient.ClientID}},
		Dst:       []models.AclPolicyTag{{ID: schema.NodeID, Value: "ec-other-client"}},
	}
	require.NoError(t, logic.UpsertAcl(env.ctx, policy))

	update := models.CustomExtClient{
		ClientID:  "ec-renamed-client",
		PublicKey: extclient.PublicKey,
		Enabled:   true,
	}
	rec := env.do(updateExtClient, http.MethodPut, map[string]string{"network": env.network.Name, "clientid": extclient.ID}, update)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	renamed, err := logic.GetExtClient(env.ctx, "ec-renamed-client", env.network.Name)
	require.NoError(t, err)
	assert.Equal(t, extclient.ID, renamed.ID, "rename keeps the id")

	_, err = logic.GetExtClient(env.ctx, extclient.ClientID, env.network.Name)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	got, err := logic.GetAcl(env.ctx, policy.ID)
	require.NoError(t, err)
	assert.Equal(t, "ec-renamed-client", got.Src[0].Value, "policies follow the rename")
}

func TestDeleteExtClientByID(t *testing.T) {
	env := setupExtClientTest(t, "ec-delete-net")
	extclient := env.createExtClient(t, "ec-delete-client")

	rec := env.do(deleteExtClient, http.MethodDelete, map[string]string{"network": env.network.Name, "clientid": extclient.ID}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, err := logic.GetExtClient(env.ctx, extclient.ID, env.network.Name)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestGetNetworkExtClients_IncludesViolations(t *testing.T) {
	env := setupExtClientTest(t, "ec-list-net")
	withViolations := env.createExtClient(t, "ec-list-client-1")
	env.createExtClient(t, "ec-list-client-2")

	_extclient := &schema.Extclient{
		ID:                                withViolations.ID,
		TenantID:                          defaultTenantID,
		PostureCheckSeverity:              schema.SeverityHigh,
		PostureCheckLastEvaluationCycleID: uuid.NewString(),
	}
	require.NoError(t, _extclient.UpsertViolations(env.ctx, []schema.PostureCheckViolation{
		{CheckID: "check-1", Name: "os", Severity: schema.SeverityHigh},
	}))

	rec := env.do(getNetworkExtClients, http.MethodGet, map[string]string{"network": env.network.Name}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var got []models.ExtClient
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	require.Len(t, got, 2)
	for _, extclient := range got {
		assert.Empty(t, extclient.PrivateKey)
		if extclient.ID == withViolations.ID {
			require.Len(t, extclient.PostureChecksViolations, 1)
			assert.Equal(t, "check-1", extclient.PostureChecksViolations[0].CheckID)
		} else {
			assert.Empty(t, extclient.PostureChecksViolations)
		}
	}
}

func TestListNetworkExtClients(t *testing.T) {
	env := setupExtClientTest(t, "ec-page-net")
	for _, name := range []string{"ec-page-client-1", "ec-page-client-2", "ec-page-client-3"} {
		env.createExtClient(t, name)
	}
	disabled := env.createExtClient(t, "ec-page-disabled")
	disabled.Enabled = false
	require.NoError(t, logic.SaveExtClient(env.ctx, &disabled))

	_extclient := &schema.Extclient{
		ID:                                disabled.ID,
		TenantID:                          defaultTenantID,
		PostureCheckSeverity:              schema.SeverityHigh,
		PostureCheckLastEvaluationCycleID: uuid.NewString(),
	}
	require.NoError(t, _extclient.UpsertViolations(env.ctx, []schema.PostureCheckViolation{
		{CheckID: "check-1", Severity: schema.SeverityHigh},
	}))

	list := func(t *testing.T, query string) (models.PaginatedResponse, []models.ExtClient) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/?"+query, nil).WithContext(env.ctx)
		req.Header.Set("ismaster", "yes")
		req = mux.SetURLVars(req, map[string]string{"network": env.network.Name})
		rec := httptest.NewRecorder()
		listNetworkExtClients(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var body struct {
			Response struct {
				models.PaginatedResponse
				Data []models.ExtClient `json:"data"`
			} `json:"Response"`
		}
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&body))
		return body.Response.PaginatedResponse, body.Response.Data
	}

	page, extclients := list(t, "page=2&per_page=3")
	assert.Equal(t, 4, page.Total)
	assert.Equal(t, 2, page.TotalPages)
	require.Len(t, extclients, 1, "second page")
	assert.Equal(t, disabled.ID, extclients[0].ID, "ordered by creation")
	assert.Empty(t, extclients[0].PrivateKey)
	assert.Equal(t, env.network.Name, extclients[0].Network)
	require.Len(t, extclients[0].PostureChecksViolations, 1)

	page, extclients = list(t, "enabled=false")
	assert.Equal(t, 1, page.Total)
	require.Len(t, extclients, 1)
	assert.Equal(t, "ec-page-disabled", extclients[0].ClientID)

	page, extclients = list(t, "q=CLIENT-2")
	assert.Equal(t, 1, page.Total)
	require.Len(t, extclients, 1)
	assert.Equal(t, "ec-page-client-2", extclients[0].ClientID)
}

type peerRefresh struct {
	*extClientTestEnv
	*sql.DB
	host            *schema.Host
	queries, failAt int
}

func (p *peerRefresh) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, (&schema.Extclient{}).TableName()) && strings.Contains(query, " JOIN ") {
		p.queries++
		if p.failAt < 0 || p.queries == p.failAt {
			return nil, errors.New("external client list unavailable")
		}
	}
	return p.DB.QueryContext(ctx, query, args...)
}

func newPeerRefresh(t *testing.T, name string) *peerRefresh {
	env := setupExtClientTest(t, name)
	pool, err := db.FromContext(env.ctx).DB()
	require.NoError(t, err)
	isolated := db.FromContext(env.ctx).WithContext(env.ctx)
	p := &peerRefresh{extClientTestEnv: env, DB: pool, host: &schema.Host{ID: uuid.MustParse(env.gateway.HostID)}}
	isolated.Statement.ConnPool = p
	env.ctx = db.WithDB(env.ctx, isolated)
	t.Cleanup(func() {
		logic.InvalidateHostPeerCaches(p.ctx)
		logic.DeleteNetworkPolicies(p.ctx, schema.NetworkID(name))
		_ = p.gateway.Delete(p.ctx)
		_ = (&schema.Host{ID: uuid.MustParse(p.gateway.HostID)}).Delete(p.ctx)
		_ = p.network.Delete(p.ctx)
	})
	p.gateway.Connected = true
	require.NoError(t, p.gateway.Update(p.ctx))
	return p
}

func (p *peerRefresh) request(t *testing.T, query string, code int) models.HostPull {
	t.Helper()
	p.queries = 0
	r := httptest.NewRequest(http.MethodGet, "/api/v1/host"+query, nil).WithContext(p.ctx)
	r.Header.Set(hostIDHeader, p.host.ID.String())
	w := httptest.NewRecorder()
	pull(w, r)
	assert.Equal(t, code, w.Code)
	assert.NotContains(t, w.Body.String(), "external client list unavailable")
	var out models.HostPull
	if code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Equal(t, p.host.ID, out.Host.ID)
	}
	return out
}

func TestIngressPullQueryFailure(t *testing.T) {
	p := newPeerRefresh(t, "pull-gateway")
	logic.CreateDefaultAclNetworkPolicies(p.ctx, schema.NetworkID(p.network.Name))
	require.Empty(t, p.request(t, "?refresh=true", 200).Peers)
	client := p.createExtClient(t, "example-client")
	check := func(query string) {
		peers := p.request(t, query, 200).Peers
		require.Len(t, peers, 1)
		require.Equal(t, client.PublicKey, peers[0].PublicKey.String())
		require.False(t, peers[0].Remove)
	}
	check("?refresh=true")
	p.failAt = -1
	p.request(t, "?refresh=true", 500)
	cached, ok := logic.GetCachedHostPeerUpdate(p.ctx, p.gateway.HostID)
	require.True(t, ok)
	require.Len(t, cached.Peers, 1)
	require.Equal(t, client.PublicKey, cached.Peers[0].PublicKey.String())
	check("")
	require.NoError(t, p.host.Get(p.ctx))
	p.queries = 0
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(p.ctx)
	r.Header.Set(hostIDHeader, p.gateway.HostID)
	w := httptest.NewRecorder()
	getNode(w, mux.SetURLVars(r, map[string]string{"nodeid": p.gateway.ID, "network": p.network.Name}))
	assert.Equal(t, 200, w.Code)
	require.Positive(t, p.queries)
	graph, err := logic.LoadPeerGraph(p.ctx)
	require.NoError(t, err)
	err = mq.PublishSingleHostPeerUpdate(p.ctx, graph, p.host, nil, nil, nil, false, false, "", nil)
	assert.ErrorContains(t, err, "failed to parse semver")
	_, ok = logic.GetCachedHostPeerUpdate(p.ctx, p.gateway.HostID)
	require.False(t, ok)
	p.request(t, "", 500)
	p.failAt = 0
	check("")
	check("?refresh=true")
	require.NoError(t, logic.DeleteExtClient(p.ctx, client))
	graph, err = logic.LoadPeerGraph(p.ctx)
	require.NoError(t, err)
	p.failAt = -1
	deleted := []models.ExtClient{client}
	update, err := graph.PeerUpdateForHost(p.ctx, "", p.host, nil, nil, deleted)
	require.NoError(t, err)
	require.Len(t, update.Peers, 1)
	require.Equal(t, client.PublicKey, update.Peers[0].PublicKey.String())
	require.True(t, update.Peers[0].Remove)
	_ = mq.PublishSingleHostPeerUpdate(p.ctx, graph, p.host, nil, nil, deleted, false, false, "", nil)
	_, ok = logic.GetCachedHostPeerUpdate(p.ctx, p.gateway.HostID)
	require.False(t, ok)
	err = mq.PublishSingleHostPeerUpdate(p.ctx, graph, p.host, nil, nil, nil, false, false, "", nil)
	assert.ErrorContains(t, err, "failed to parse semver")
	_, ok = logic.GetCachedHostPeerUpdate(p.ctx, p.gateway.HostID)
	require.False(t, ok)
	p.request(t, "", 500)
	p.failAt = 0
	require.Empty(t, p.request(t, "", 200).Peers)
	require.Empty(t, p.request(t, "?refresh=true", 200).Peers)
}

func TestExitPullLastQuery(t *testing.T) {
	p := newPeerRefresh(t, "exit-refresh")
	p.gateway.IsInternetGateway = true
	require.NoError(t, p.gateway.Update(p.ctx))
	client := p.createExtClient(t, "example-client")
	id := p.gateway.ID
	exit := schema.Egress{ID: uuid.NewString(), TenantID: p.network.TenantID, Network: p.network.Name, Type: schema.EgressTypeInternet, Range: "*", Status: true, Nodes: datatypes.JSONMap{id: json.Number("1")}}
	for i, key := range []string{id + "-inet", exit.ID} {
		if key == exit.ID {
			require.NoError(t, exit.Create(p.ctx))
			defer exit.Delete(p.ctx)
		}
		p.failAt = 0
		out := p.request(t, "?refresh=true", 200)
		require.Contains(t, out.FwUpdate.EgressInfo[key].EgressFwRules[id+"-inet-gw-internal-rule"].IPList, client.AddressIPNet4())
		p.failAt = []int{6, 8}[i]
		assert.Equal(t, p.failAt, p.queries, "the exit ACL must use the last request-scoped lookup")
		p.request(t, "?refresh=true", 500)
	}
	require.NoError(t, logic.DeleteExtClient(p.ctx, client))
}

func TestMissingNetworkLookup(t *testing.T) {
	node := models.Node{CommonNode: models.CommonNode{ID: uuid.New(), Connected: true}}
	host := &schema.Host{ID: uuid.New(), Nodes: []string{node.ID.String()}}
	graph := logic.NewPeerGraph(nil, []models.Node{node})
	_, err := graph.PeerUpdateForHost(tenantCtx(), "", host, nil, nil, nil)
	require.NoError(t, err)
}
