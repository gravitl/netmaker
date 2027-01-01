package middleware

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/gorm"
)

var (
	errMissingTenantID = errors.New("X-Tenant-ID header is required")
	errTenantNotFound  = errors.New("tenant not found")
	errTenantLookup    = errors.New("failed to look up tenant")
	errMissingOrgID    = errors.New("X-Organization-ID header is required")
	errOrgNotFound     = errors.New("organization not found")
)

var defaultTenantID atomic.Value

func ResetDefaultTenantID(oldID, newID string) {
	defaultTenantID.CompareAndSwap(oldID, newID)
}

// requestUsesAPIKey reports whether Authorization is a Netmaker API key secret.
// On MSP (multi-tenant) installs these requests may omit X-Tenant-ID; SecurityCheck
// rebinds tenant scope from the authenticated key.
func requestUsesAPIKey(r *http.Request) bool {
	parts := strings.Split(r.Header.Get("Authorization"), " ")
	if len(parts) < 2 {
		return false
	}
	return logic.IsAPIKeySecret(parts[1])
}

// resolveTenantID looks up a tenant by id or slug and returns the canonical ID.
func resolveTenantID(r *http.Request, idOrSlug string) (string, error) {
	t := &schema.Tenant{ID: idOrSlug, Slug: idOrSlug}
	if err := t.Get(db.WithContext(r.Context())); err != nil {
		return "", err
	}
	return t.ID, nil
}

// Scope reads the scope header for the given level, validates the tenant/org,
// and stores the level and id in the request context.
func Scope(level scope.Scope, next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var id string

		switch level {
		case scope.TenantScope:
			id = r.Header.Get(scope.HeaderTenantID)
			if id == "" {
				id = r.URL.Query().Get(scope.QueryTenantID)
			}

			if id == "" {
				if requestUsesAPIKey(r) {
					// Defer tenant binding to SecurityCheck / AuthenticateAPIKey.
					next.ServeHTTP(w, r)
					return
				}
				if defaultTenantID.Load() == nil {
					t, err := logic.SoleTenant(r.Context())
					if err != nil {
						logic.ReturnErrorResponse(w, r, logic.FormatError(errMissingTenantID, logic.Internal))
						return
					}
					defaultTenantID.Store(t.ID)
				}

				id = defaultTenantID.Load().(string)
			} else {
				canonicalID, err := resolveTenantID(r, id)
				if err != nil {
					if !errors.Is(err, gorm.ErrRecordNotFound) {
						logger.Log(0, "failed to look up tenant:", err.Error())
						logic.ReturnErrorResponse(w, r, logic.FormatError(errTenantLookup, logic.Internal))
						return
					}
					logic.ReturnErrorResponse(w, r, logic.FormatError(errTenantNotFound, logic.BadReq))
					return
				}
				id = canonicalID
			}

		case scope.OrgScope:
			id = r.Header.Get(scope.HeaderOrgID)
			if id == "" {
				id = r.URL.Query().Get(scope.QueryOrgID)
			}

			if id == "" {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errMissingOrgID, logic.BadReq))
				return
			}

			o := &schema.Organization{ID: id}
			if err := o.Get(db.WithContext(r.Context())); err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errOrgNotFound, logic.BadReq))
				return
			}

		case scope.GlobalScope:
			// no header required
		}

		next.ServeHTTP(w, r.WithContext(scope.WithContext(r.Context(), level, id)))
	}
}

// InferScope determines whether the request is tenant- or org-scoped based on
// which header is present, and scopes the request accordingly. It is intended for
// endpoints that support both tenant and org scope.
func InferScope(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID := r.Header.Get(scope.HeaderOrgID)
		if orgID == "" {
			orgID = r.URL.Query().Get(scope.QueryOrgID)
		}

		tenantID := r.Header.Get(scope.HeaderTenantID)
		if tenantID == "" {
			tenantID = r.URL.Query().Get(scope.QueryTenantID)
		}

		if orgID != "" {
			o := &schema.Organization{ID: orgID}
			if err := o.Get(db.WithContext(r.Context())); err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errOrgNotFound, logic.BadReq))
				return
			}
			next.ServeHTTP(w, r.WithContext(scope.WithContext(r.Context(), scope.OrgScope, orgID)))
			return
		} else if tenantID != "" {
			canonicalID, err := resolveTenantID(r, tenantID)
			if err != nil {
				logic.ReturnErrorResponse(w, r, logic.FormatError(errTenantNotFound, logic.BadReq))
				return
			}
			tenantID = canonicalID
		} else {
			if requestUsesAPIKey(r) {
				// Defer tenant binding to SecurityCheck / AuthenticateAPIKey.
				next.ServeHTTP(w, r)
				return
			}
			if defaultTenantID.Load() == nil {
				t, err := logic.SoleTenant(r.Context())
				if err != nil {
					logic.ReturnErrorResponse(w, r, logic.FormatError(errMissingTenantID, logic.Internal))
					return
				}
				defaultTenantID.Store(t.ID)
			}
			tenantID = defaultTenantID.Load().(string)
		}

		next.ServeHTTP(w, r.WithContext(scope.WithContext(r.Context(), scope.TenantScope, tenantID)))
	}
}
