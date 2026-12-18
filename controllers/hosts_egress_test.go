package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestShouldApplyEgressDomainAnsUpdate(t *testing.T) {
	tests := []struct {
		name     string
		egress   schema.Egress
		ranges   []string
		expected bool
	}{
		{
			name:     "applies when ranges exist",
			ranges:   []string{"10.0.0.0/24"},
			expected: true,
		},
		{
			name:     "skips when no ranges",
			ranges:   nil,
			expected: false,
		},
		{
			name: "skips aws preset with server-seeded domain answers",
			egress: schema.Egress{
				PresetID: "aws-s3-us-east-1",
				DomainAnsByDomain: datatypes.JSONMap{
					"s3.us-east-1.amazonaws.com": []interface{}{"52.216.0.0/15"},
				},
			},
			ranges:   []string{"10.0.0.0/24"},
			expected: false,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := shouldApplyEgressDomainAnsUpdate(tc.egress, tc.ranges)
			if got != tc.expected {
				t.Fatalf("expected %v, got %v", tc.expected, got)
			}
		})
	}
}

func TestShouldApplyEgressDomainAnsUpdate_AWSGuardUsesHasEgressDomainAns(t *testing.T) {
	e := schema.Egress{PresetID: "aws-ec2-us-west-2"}
	if !shouldApplyEgressDomainAnsUpdate(e, []string{"10.0.0.0/8"}) {
		t.Fatal("expected apply when aws preset has no domain answers yet")
	}
	logic.SetEgressDomainAnsForDomain(&e, "us-west-2.compute.amazonaws.com", []string{"10.0.0.0/8"})
	if shouldApplyEgressDomainAnsUpdate(e, []string{"192.168.0.0/24"}) {
		t.Fatal("expected skip when aws preset already has domain answers")
	}
}

func TestUpdateHostPreservesMetadata(t *testing.T) {
	t.Setenv("MESSAGEQUEUE_BACKEND", "off")
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.TenantScope, defaultTenantID)
	host := schema.Host{
		ID: uuid.New(), TenantID: defaultTenantID, Name: "original",
		OS: "linux", OSVersion: "12", CreatedAt: time.Unix(1700000000, 0).UTC(),
	}
	require.NoError(t, host.Create(ctx))
	t.Cleanup(func() { _ = host.Delete(ctx) })

	path := "/api/hosts/" + host.ID.String()
	vars := map[string]string{"hostid": host.ID.String()}
	get := httptest.NewRecorder()
	getHost(get, mux.SetURLVars(httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx), vars))
	require.Equal(t, http.StatusOK, get.Code)
	var result struct{ Response models.ApiHost }
	require.NoError(t, json.Unmarshal(get.Body.Bytes(), &result))
	assert.Equal(t, host.OSVersion, result.Response.OSVersion)

	result.Response.Name = "renamed"
	result.Response.OSVersion = "stale"
	body, err := json.Marshal(result.Response)
	require.NoError(t, err)
	put := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(body)).WithContext(ctx)
	updateHost(put, mux.SetURLVars(req, vars))
	require.Equal(t, http.StatusOK, put.Code)

	saved := schema.Host{ID: host.ID}
	require.NoError(t, saved.Get(ctx))
	assert.Equal(t, "renamed", saved.Name)
	assert.Equal(t, host.OSVersion, saved.OSVersion)
	assert.True(t, saved.CreatedAt.Equal(host.CreatedAt), "created_at changed from %v to %v", host.CreatedAt, saved.CreatedAt)
}
