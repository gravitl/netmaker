package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthenticateHostDatabaseError(t *testing.T) {
	router := mux.NewRouter()
	router.Use(middleware.DB)
	hostHandlers(router)
	for _, table := range []string{(&schema.Host{}).TableName(), (&schema.Tenant{}).TableName()} {
		t.Run(table, func(t *testing.T) {
			migrator := db.FromContext(db.WithContext(t.Context())).Migrator()
			require.NoError(t, migrator.RenameTable(table, table+"_away"))
			defer func() { require.NoError(t, migrator.RenameTable(table+"_away", table)) }()
			body := strings.NewReader(`{"id":"` + uuid.NewString() + `","password":"secret"}`)
			req := httptest.NewRequest(http.MethodPost, "/api/hosts/adm/authenticate", body)
			req.Header.Set(scope.HeaderTenantID, defaultTenantID)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusInternalServerError, rr.Code)
			assert.NotContains(t, rr.Body.String(), "no such table")
		})
	}
}
