package logic

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/gorm"

	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/servercfg"
)

var (
	jwtSecretKey   []byte
	jwtSecretKeyMu sync.RWMutex
)

var ErrJWTSecretNotSet = errors.New("jwt secret not initialized")

func getJWTSecretKey() []byte {
	jwtSecretKeyMu.RLock()
	defer jwtSecretKeyMu.RUnlock()
	return jwtSecretKey
}

func setJWTSecretKey(key []byte) {
	jwtSecretKeyMu.Lock()
	defer jwtSecretKeyMu.Unlock()
	jwtSecretKey = key
}

func jwtKeyFunc(_ *jwt.Token) (interface{}, error) {
	key := getJWTSecretKey()
	if len(key) == 0 {
		return nil, ErrJWTSecretNotSet
	}
	return key, nil
}

// SetJWTSecret - sets the jwt secret on server startup
func SetJWTSecret() {
	currentSecret, jwtErr := GetJwtSecretValue()
	if jwtErr != nil {
		newValue := RandomString(64)
		key := []byte(newValue) // 512 bit random password
		setJWTSecretKey(key)
		if err := StoreJWTSecret(string(key)); err != nil {
			logger.FatalLog("something went wrong when configuring JWT authentication")
		}
	} else {
		setJWTSecretKey([]byte(currentSecret))
	}
}

func LoadJWTSecret() error {
	currentSecret, err := GetJwtSecretValue()
	if err != nil {
		return err
	}
	if currentSecret == "" {
		return errors.New("jwt secret is empty")
	}
	setJWTSecretKey([]byte(currentSecret))
	return nil
}

// CreateJWT func will used to create the JWT while signing in and signing out
func CreateJWT(uuid string, macAddress string, network string) (response string, err error) {
	key := getJWTSecretKey()
	if len(key) == 0 {
		return "", ErrJWTSecretNotSet
	}
	expirationTime := time.Now().Add(15 * time.Minute)
	claims := &models.Claims{
		ID:         uuid,
		Network:    network,
		MacAddress: macAddress,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "Netmaker",
			Subject:   fmt.Sprintf("node|%s", uuid),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(expirationTime),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString(key)
	if err == nil {
		return tokenString, nil
	}
	return "", err
}

// CreateUserJWT - creates a user jwt token
func CreateUserAccessJwtToken(ctx context.Context, username string, d time.Time, tokenID string) (response string, err error) {
	key := getJWTSecretKey()
	if len(key) == 0 {
		return "", ErrJWTSecretNotSet
	}
	claims := &models.UserClaims{
		Scope:     scope.Level(ctx),
		ScopeID:   scope.ID(ctx),
		UserName:  username,
		TokenType: models.AccessTokenType,
		Api:       servercfg.GetAPIHost(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "Netmaker",
			Subject:   fmt.Sprintf("user|%s", username),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(d),
			ID:        tokenID,
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString(key)
	if err == nil {
		return tokenString, nil
	}
	return "", err
}

// CreateUserJWT - creates a user jwt token
func CreateUserJWT(ctx context.Context, username string, appName string) (response string, err error) {
	key := getJWTSecretKey()
	if len(key) == 0 {
		return "", ErrJWTSecretNotSet
	}
	duration := time.Duration(12) * time.Hour
	if scope.Level(ctx) == scope.TenantScope {
		duration = GetJwtValidityDuration(ctx)
		if appName == NetclientApp || appName == NetmakerDesktopApp {
			duration = GetJwtValidityDurationForClients(ctx)
		}
	}

	expirationTime := time.Now().Add(duration)
	claims := &models.UserClaims{
		Scope:     scope.Level(ctx),
		ScopeID:   scope.ID(ctx),
		UserName:  username,
		TokenType: models.UserIDTokenType,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "Netmaker",
			Subject:   fmt.Sprintf("user|%s", username),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(expirationTime),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString(key)
	if err == nil {
		return tokenString, nil
	}
	return "", err
}

// CreatePreAuthToken generate a jwt token to be used as intermediate
// token after primary-factor authentication but before secondary-factor
// authentication. It carries the same scope as the eventual auth token so
// that PreAuthCheck can confirm the token was issued for the scope it's
// being redeemed in.
func CreatePreAuthToken(ctx context.Context, username string) (string, error) {
	key := getJWTSecretKey()
	if len(key) == 0 {
		return "", ErrJWTSecretNotSet
	}
	claims := &models.UserClaims{
		Scope:     scope.Level(ctx),
		ScopeID:   scope.ID(ctx),
		UserName:  username,
		TokenType: models.PreAuthTokenType,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "Netmaker",
			Subject:   fmt.Sprintf("user|%s", username),
			Audience:  []string{"auth:mfa"},
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(5 * time.Minute)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(key)
}

func GenerateOTPAuthURLSignature(url string) string {
	key := getJWTSecretKey()
	if len(key) == 0 {
		logger.Log(0, "jwt secret not initialized, refusing to sign otp auth url")
		return ""
	}
	signer := hmac.New(sha256.New, key)
	signer.Write([]byte(url))
	return hex.EncodeToString(signer.Sum(nil))
}

func VerifyOTPAuthURL(url, signature string) bool {
	key := getJWTSecretKey()
	if len(key) == 0 {
		return false
	}
	signatureBytes, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}

	signer := hmac.New(sha256.New, key)
	signer.Write([]byte(url))
	return hmac.Equal(signatureBytes, signer.Sum(nil))
}

func GetUserNameFromToken(ctx context.Context, authtoken string) (username string, err error) {
	claims := &models.UserClaims{}
	var tokenSplit = strings.Split(authtoken, " ")
	var tokenString = ""

	if len(tokenSplit) < 2 {
		logger.Log(4, "unauthorized: malformed authorization header")
		return "", Unauthorized_Err
	} else {
		tokenString = tokenSplit[1]
	}
	if tokenString == servercfg.GetMasterKey() && servercfg.GetMasterKey() != "" {
		return MasterUser, nil
	}

	token, err := jwt.ParseWithClaims(tokenString, claims, jwtKeyFunc)
	if err != nil {
		logger.Log(4, "unauthorized: jwt parse/signature failed:", err.Error())
		return "", Unauthorized_Err
	}

	for _, aud := range claims.Audience {
		// token created for mfa cannot be used for
		// anything else.
		if aud == "auth:mfa" {
			logger.Log(4, "unauthorized: mfa-only token used outside mfa flow")
			return "", Unauthorized_Err
		}
	}

	if claims.TokenType == models.AccessTokenType {
		jti := claims.ID
		if jti != "" {
			a := schema.UserAccessToken{ID: jti}
			// check if access token is active
			err := a.Get(ctx)
			if err != nil {
				err = errors.New("token revoked")
				return "", err
			}
			a.LastUsed = time.Now().UTC()
			a.Update(ctx)
		}
	}

	if token != nil && token.Valid {
		// check that user exists
		user := &schema.User{Username: claims.UserName}
		if scope.Level(ctx) == scope.GlobalScope {
			err = user.Get(ctx)
		} else {
			err = user.GetWithMembership(ctx)
		}
		if err != nil {
			logger.Log(4, fmt.Sprintf("unauthorized: user lookup failed (scope=%d id=%s): %s", scope.Level(ctx), scope.ID(ctx), err.Error()))
			return "", Unauthorized_Err
		}

		err = checkUserAccess(ctx, user.ID, claims)
		if err != nil {
			return "", err
		}

		return user.Username, nil
	}

	logger.Log(4, "unauthorized: token not valid")
	return "", Unauthorized_Err
}

func VerifyUserToken(ctx context.Context, tokenString string, allowPreAuth bool) (username string, issuperadmin, isadmin bool, err error) {
	claims := &models.UserClaims{}

	if tokenString == servercfg.GetMasterKey() && servercfg.GetMasterKey() != "" {
		return MasterUser, true, true, nil
	}

	token, err := jwt.ParseWithClaims(tokenString, claims, jwtKeyFunc)
	if err != nil {
		return "", false, false, err
	}
	if !allowPreAuth && slices.Contains(claims.Audience, "auth:mfa") {
		return "", false, false, Unauthorized_Err
	}
	if claims.TokenType == models.AccessTokenType {
		jti := claims.ID
		if jti != "" {
			a := schema.UserAccessToken{ID: jti}
			// check if access token is active
			err := a.Get(ctx)
			if err != nil {
				err = errors.New("token revoked")
				return "", false, false, err
			}
			a.LastUsed = time.Now().UTC()
			a.Update(ctx)
		}
	}
	if token != nil && token.Valid {
		// check that user exists
		user := &schema.User{Username: claims.UserName}
		if scope.Level(ctx) == scope.GlobalScope {
			err = user.Get(ctx)
		} else {
			err = user.GetWithMembership(ctx)
		}
		if err != nil {
			return "", false, false, err
		}
		if user.AccountDisabled {
			return "", false, false, errors.New("user account disabled")
		}

		err = checkUserAccess(ctx, user.ID, claims)
		if err != nil {
			return "", false, false, err
		}

		return user.Username, user.PlatformRoleID == schema.SuperAdminRole,
			user.PlatformRoleID == schema.AdminRole, nil
	}
	return "", false, false, err
}

func checkUserAccess(ctx context.Context, userID string, claims *models.UserClaims) error {
	if scope.Level(ctx) == scope.GlobalScope {
		return nil
	} else if scope.Level(ctx) == scope.OrgScope {
		membership := &schema.OrgMembership{
			OrganizationID: scope.ID(ctx),
			UserID:         userID,
		}
		err := membership.Get(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				logger.Log(4, fmt.Sprintf("unauthorized: no org membership for org=%s user=%s", scope.ID(ctx), userID))
				return Unauthorized_Err
			}

			return err
		}

		if claims.Scope == scope.OrgScope && claims.ScopeID == scope.ID(ctx) {
			return nil
		}

		logger.Log(4, fmt.Sprintf("unauthorized: org claim mismatch claims.scope=%d claims.scopeid=%s ctx.orgid=%s", claims.Scope, claims.ScopeID, scope.ID(ctx)))
		return Unauthorized_Err
	} else if scope.Level(ctx) == scope.TenantScope {
		membership := &schema.TenantMembership{
			TenantID: scope.ID(ctx),
			UserID:   userID,
		}
		err := membership.Get(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				logger.Log(4, fmt.Sprintf("unauthorized: no tenant membership for tenant=%s user=%s", scope.ID(ctx), userID))
				return Unauthorized_Err
			}

			return err
		}

		if claims.Scope == scope.OrgScope {
			tenant := &schema.Tenant{
				ID: scope.ID(ctx),
			}
			err = tenant.Get(ctx)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					logger.Log(4, fmt.Sprintf("unauthorized: tenant not found for org-scoped claim, tenant=%s", scope.ID(ctx)))
					return Unauthorized_Err
				}

				return err
			}

			if claims.ScopeID == tenant.OrganizationID {
				return nil
			}

			logger.Log(4, fmt.Sprintf("unauthorized: org-scoped claim org id %s != tenant's org id %s", claims.ScopeID, tenant.OrganizationID))
			return Unauthorized_Err
		} else if claims.Scope == scope.TenantScope && claims.ScopeID == scope.ID(ctx) {
			return nil
		} else if claims.Scope == scope.GlobalScope && claims.ScopeID == "" {
			// token predates scope-aware claims; assume it was issued for
			// the sole tenant that existed before multi-tenancy.
			soleTenant, err := SoleTenant(ctx)
			if err != nil {
				logger.Log(4, "unauthorized: legacy token, SoleTenant lookup failed:", err.Error())
				return Unauthorized_Err
			}

			if soleTenant.ID == scope.ID(ctx) {
				return nil
			}
			logger.Log(4, fmt.Sprintf("unauthorized: legacy token, sole tenant %s != ctx tenant %s", soleTenant.ID, scope.ID(ctx)))
			return Unauthorized_Err
		}
		logger.Log(4, fmt.Sprintf("unauthorized: tenant-scope claim mismatch claims.scope=%d claims.scopeid=%s ctx.tenantid=%s", claims.Scope, claims.ScopeID, scope.ID(ctx)))
		return Unauthorized_Err
	}

	logger.Log(4, fmt.Sprintf("unauthorized: unhandled scope level %d", scope.Level(ctx)))
	return Unauthorized_Err
}

// VerifyHostToken - [hosts] Only
func VerifyHostToken(ctx context.Context, tokenString string) (hostID string, mac string, network string, err error) {
	claims := &models.Claims{}

	// this may be a stupid way of serving up a master key
	// TODO: look into a different method. Encryption?
	if tokenString == servercfg.GetMasterKey() && servercfg.GetMasterKey() != "" {
		return MasterUser, "", "", nil
	}

	token, err := jwt.ParseWithClaims(tokenString, claims, jwtKeyFunc)

	if token != nil && token.Valid {
		if !strings.HasPrefix(claims.Subject, "node|") {
			return "", "", "", errors.New("not a host token")
		}
		if claims.ID == "" {
			return "", "", "", errors.New("invalid host token: missing host ID")
		}

		hostID, err := uuid.Parse(claims.ID)
		if err != nil {
			return "", "", "", errors.New("invalid host token: invalid host ID")
		}

		host := &schema.Host{
			ID: hostID,
		}
		err = host.Get(ctx)
		if err != nil {
			return "", "", "", fmt.Errorf("error getting host %s: %w", claims.ID, err)
		}

		if scope.ID(ctx) != host.TenantID {
			return "", "", "", fmt.Errorf("host %s does not belong to tenant %s", claims.ID, host.TenantID)
		}
		return claims.ID, claims.MacAddress, claims.Network, nil
	}
	return "", "", "", err
}
