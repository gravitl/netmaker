package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/gorilla/mux"
	ch "github.com/gravitl/netmaker/clickhouse"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/schema"
	"golang.org/x/exp/slog"

	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
)

var cpuProfileLog *os.File

func serverHandlers(r *mux.Router) {
	// r.HandleFunc("/api/server/addnetwork/{network}", middleware.Scope(scope.TenantScope, securityCheckServer(true, http.HandlerFunc(addNetwork)))).Methods(http.MethodPost)
	r.HandleFunc("/api/server/health", health).Methods(http.MethodGet)
	r.HandleFunc("/api/server/getconfig", middleware.Scope(scope.TenantScope, allowUsers(http.HandlerFunc(getConfig)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/server/settings", middleware.Scope(scope.TenantScope, allowUsers(http.HandlerFunc(getSettings)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/server/settings", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(updateSettings)))).
		Methods(http.MethodPut)
	r.HandleFunc("/api/server/getserverinfo", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getServerInfo)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/server/status", getStatus).Methods(http.MethodGet)
	r.HandleFunc("/api/server/usage", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(getUsage)))).
		Methods(http.MethodGet)
	r.HandleFunc("/api/server/cpu_profile", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(cpuProfile)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/server/mem_profile", middleware.Scope(scope.TenantScope, logic.SecurityCheck(false, http.HandlerFunc(memProfile)))).
		Methods(http.MethodPost)
	r.HandleFunc("/api/server/feature_flags", middleware.Scope(scope.TenantScope, http.HandlerFunc(getFeatureFlags))).Methods(http.MethodGet)
	r.HandleFunc("/api/server/onboarding", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(getOnboarding)))).Methods(http.MethodGet)
}

func cpuProfile(w http.ResponseWriter, r *http.Request) {
	start := r.URL.Query().Get("action") == "start"
	if start {
		os.Remove("/root/data/cpu.prof")
		cpuProfileLog = logic.StartCPUProfiling()
	} else {
		if cpuProfileLog != nil {
			logic.StopCPUProfiling(cpuProfileLog)
			cpuProfileLog = nil
		}
	}
}

// @Summary     Write a memory profile snapshot
// @Router      /api/server/mem_profile [post]
// @Tags        Server
// @Security    oauth
// @Success     200 {string} string "Memory profile written"
func memProfile(w http.ResponseWriter, r *http.Request) {
	os.Remove("/root/data/mem.prof")
	logic.StartMemProfiling()
}

// @Summary     Get current server usage limits
// @Router      /api/server/usage [get]
// @Tags        Server
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.SuccessResponse
func getUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(models.SuccessResponse{
		Code:     http.StatusOK,
		Response: logic.GetCurrentServerUsage(r.Context()),
	})
}

// @Summary     Health check
// @Router      /api/server/health [get]
// @Tags        Server
// @Produce     plain
// @Success     200 {string} string "Server is up and running!!"
func health(resp http.ResponseWriter, req *http.Request) {
	resp.WriteHeader(http.StatusOK)
	resp.Write([]byte("Server is up and running!!"))
}

// @Summary     Get the server status
// @Router      /api/server/status [get]
// @Tags        Server
// @Produce     json
// @Success     200 {object} object "Server status"
func getStatus(w http.ResponseWriter, r *http.Request) {
	type status struct {
		IsMSP            bool      `json:"is_msp"`
		DB               bool      `json:"db_connected"`
		Broker           bool      `json:"broker_connected"`
		IsBrokerConnOpen bool      `json:"is_broker_conn_open"`
		LicenseError     string    `json:"license_error"`
		IsPro            bool      `json:"is_pro"`
		DeploymentMode   string    `json:"deployment_mode"`
		TrialEndDate     time.Time `json:"trial_end_date"`
		IsOnTrialLicense bool      `json:"is_on_trial_license"`
		Version          string    `json:"version"`
	}

	licenseErr := ""
	// todo(nm-341): get status is public/global api. r.Context() doesn't have a tenant.
	if err := servercfg.ErrLicenseValidation(r.Context()); err != nil {
		licenseErr = err.Error()
	}
	//var trialEndDate time.Time
	//var err error
	// isOnTrial := false
	// if servercfg.IsPro &&
	// 	(servercfg.GetLicenseKey() == "" || servercfg.GetNetmakerTenantID() == "") {
	// 	trialEndDate, err = logic.GetTrialEndDate()
	// 	if err != nil {
	// 		slog.Error("failed to get trial end date", "error", err)
	// 	} else {
	// 		isOnTrial = true
	// 	}
	// }
	// With SQLite MaxOpenConns(1), a timed Ping can fail while the DB is healthy
	// but the single connection is held by check-in flush / peer updates.
	// Treat the pool as connected unless we get a hard connection error.
	isDBConnected := false
	sqldb, err := db.FromContext(r.Context()).DB()
	if err == nil {
		stats := sqldb.Stats()
		if stats.OpenConnections == 0 || stats.InUse == 0 {
			ctx, cancel := context.WithTimeout(context.TODO(), 2*time.Second)
			defer cancel()
			if pingErr := sqldb.PingContext(ctx); pingErr == nil {
				isDBConnected = true
			}
		} else {
			// Connection is in use — DB is up; avoid false negatives under load.
			isDBConnected = true
		}
	}

	currentServerStatus := status{
		IsMSP:            logic.IsMSP(r.Context()),
		DB:               isDBConnected,
		Broker:           mq.IsConnected(),
		IsBrokerConnOpen: mq.IsConnectionOpen(),
		LicenseError:     licenseErr,
		IsPro:            servercfg.IsPro,
		DeploymentMode:   logic.GetDeploymentMode(),
		Version:          servercfg.Version,
		//TrialEndDate:     trialEndDate,
		//IsOnTrialLicense: isOnTrial,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(&currentServerStatus)
}

// allowUsers - allow all authenticated (valid) users - only used by getConfig, may be able to remove during refactor
func allowUsers(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		errorResponse := models.ErrorResponse{
			Code: http.StatusUnauthorized, Message: logic.Unauthorized_Msg,
		}
		bearerToken := r.Header.Get("Authorization")
		tokenSplit := strings.Split(bearerToken, " ")
		authToken := ""
		if len(tokenSplit) < 2 {
			logic.ReturnErrorResponse(w, r, errorResponse)
			return
		} else {
			authToken = tokenSplit[1]
		}
		// pre-MFA tokens are accepted so that clients can tell if MFA is enforced.
		user, _, _, err := logic.VerifyUserToken(r.Context(), authToken, true)
		if err != nil || user == "" {
			if err != nil {
				logger.Log(4, "unauthorized:", err.Error())
			}
			logic.ReturnErrorResponse(w, r, errorResponse)
			return
		}
		next.ServeHTTP(w, r)
	}
}

// @Summary     Get the server information
// @Router      /api/server/getserverinfo [get]
// @Tags        Server
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.ServerConfig
func getServerInfo(w http.ResponseWriter, r *http.Request) {
	// Set header
	w.Header().Set("Content-Type", "application/json")

	// get params

	json.NewEncoder(w).Encode(logic.GetServerInfo(r.Context()))
	// w.WriteHeader(http.StatusOK)
}

// @Summary     Get the server configuration
// @Router      /api/server/getconfig [get]
// @Tags        Server
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.ServerConfig
func getConfig(w http.ResponseWriter, r *http.Request) {
	// Set header
	w.Header().Set("Content-Type", "application/json")

	// get params

	scfg := logic.GetServerConfig(r.Context())
	scfg.IsPro = "no"
	if servercfg.IsPro {
		scfg.IsPro = "yes"
	}

	scfg.ClientID = logic.Mask()
	scfg.ClientSecret = logic.Mask()
	json.NewEncoder(w).Encode(scfg)
	// w.WriteHeader(http.StatusOK)
}

// @Summary     Get the server settings
// @Router      /api/server/settings [get]
// @Tags        Server
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.ServerSettings
func getSettings(w http.ResponseWriter, r *http.Request) {
	scfg := logic.GetServerSettings(r.Context())

	if scfg.ClientSecret != "" {
		scfg.ClientSecret = logic.Mask()
	}
	if scfg.GoogleSACredsJson != "" {
		scfg.GoogleSACredsJson = logic.Mask()
	}
	if scfg.OktaAPIToken != "" {
		scfg.OktaAPIToken = logic.Mask()
	}
	if scfg.EmailSenderPassword != "" {
		scfg.EmailSenderPassword = logic.Mask()
	}

	logic.ReturnSuccessResponseWithJson(w, r, scfg, "fetched server settings successfully")
}

// @Summary     Update the server settings
// @Router      /api/server/settings [put]
// @Tags        Server
// @Security    oauth
// @Accept      json
// @Produce     json
// @Param       body body models.ServerSettings true "Server settings"
// @Success     200 {object} models.ServerSettings
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func updateSettings(w http.ResponseWriter, r *http.Request) {
	var req models.ServerSettings
	force := r.URL.Query().Get("force")
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		logger.Log(0, r.Header.Get("user"), "error decoding request body: ", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
		return
	}
	if err := logic.ValidateNewSettings(r.Context(), req); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid settings: %w", err), "badrequest"))
		return
	}
	currSettings := logic.GetServerSettings(r.Context())

	if req.AuthProvider != currSettings.AuthProvider && req.AuthProvider == "" {
		superAdmin, err := logic.GetSuperAdmin(r.Context())
		if err != nil {
			err = fmt.Errorf("failed to get super admin: %v", err)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
			return
		}

		if superAdmin.AuthType == schema.OAuth {
			err := fmt.Errorf(
				"cannot remove IdP integration because an OAuth user has the super-admin role; transfer the super-admin role to another user first",
			)
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
	}

	if currSettings.EnableFlowLogs != req.EnableFlowLogs {
		if req.EnableFlowLogs {
			err := ch.Initialize()
			if err != nil {
				err = fmt.Errorf("failed to enable flow logs: %v", err)
				logic.ReturnErrorResponse(w, r, logic.FormatError(err, logic.Internal))
				return
			}
			logic.StartFlowCleanupLoop()
		} else {
			logic.StopFlowCleanupLoop()
			ch.Close()
		}
	}

	err := logic.UpsertServerSettings(r.Context(), req)
	if err != nil {
		if req.EnableFlowLogs {
			logic.StopFlowCleanupLoop()
			ch.Close()
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("failed to update server settings "+err.Error()), "internal"))
		return
	}
	logic.LogEvent(r.Context(), &models.Event{
		Action: identifySettingsUpdateAction(currSettings, req),
		Source: models.Subject{
			ID:   r.Header.Get("user"),
			Name: r.Header.Get("user"),
			Type: schema.UserSub,
		},
		TriggeredBy: r.Header.Get("user"),
		Target: models.Subject{
			ID:   schema.SettingSub.String(),
			Name: schema.SettingSub.String(),
			Type: schema.SettingSub,
		},
		Diff: models.Diff{
			Old: currSettings,
			New: req,
		},
		Origin: schema.Dashboard,
	})

	ctx := scope.WithContext(db.WithContext(context.Background()), scope.Level(r.Context()), scope.ID(r.Context()))
	go reInit(ctx, currSettings, req, force == "true")
	logic.ReturnSuccessResponseWithJson(w, r, req, "updated server settings successfully")
}

func reInit(ctx context.Context, curr, new models.ServerSettings, force bool) {
	logic.SettingsMutex.Lock()
	defer logic.SettingsMutex.Unlock()
	logic.ResetAuthProvider(ctx)
	logic.EmailInit(ctx)
	logic.SetVerbosity(int(logic.GetServerSettings(ctx).Verbosity))
	logic.ResetIDPSyncHook(ctx)
	if curr.MetricInterval != new.MetricInterval {
		logic.GetMetricsMonitor(ctx).Stop()
		logic.GetMetricsMonitor(ctx).Start()
		logic.NotifyMetricExportIntervalChanged(ctx)
	}

	// On force AutoUpdate change, change AutoUpdate for all hosts.
	// On force FlowLogs enable, enable FlowLogs for all hosts.
	// On FlowLogs disable, forced or not, disable FlowLogs for all hosts.
	// On NetclientAutoUpdate disable, forced or not, disable AutoUpdate for all hosts.
	// On force ManageSSH enable, enable ManageSSH for all hosts.
	// On ManageSSH disable, forced or not, disable ManageSSH for all hosts.
	// On force EnablePQC enable, enable EnablePQC for hosts that support it.
	// On EnablePQC disable, forced or not, disable EnablePQC for all hosts.
	// Each setting is checked on its own, so one that is off does not let
	// another one reach the hosts without force.
	autoUpdate := appliesToHosts(curr.NetclientAutoUpdate, new.NetclientAutoUpdate, force)
	flowLogs := appliesToHosts(curr.EnableFlowLogs, new.EnableFlowLogs, force)
	manageSSH := appliesToHosts(curr.ManageSSH, new.ManageSSH, force)
	enablePQC := appliesToHosts(curr.EnablePQC, new.EnablePQC, force)
	if autoUpdate || flowLogs || manageSSH || enablePQC {
		hosts, _ := (&schema.Host{}).ListAll(ctx)
		for _, host := range hosts {
			if autoUpdate {
				host.AutoUpdate = new.NetclientAutoUpdate
			}
			if flowLogs {
				host.EnableFlowLogs = new.EnableFlowLogs
			}
			if manageSSH {
				host.ManageSSH = new.ManageSSH
			}
			if enablePQC {
				host.EnablePQC = new.EnablePQC && logic.HostSupportsPQC(host.Version)
			}
			_ = host.Upsert(ctx)
			_ = mq.HostUpdate(&models.HostUpdate{
				Action: models.UpdateHost,
				Host:   host,
			})
		}
	}
	if new.CleanUpInterval != curr.CleanUpInterval {
		logic.RestartHook(logic.GetTenantNetworkHookID(ctx), time.Duration(new.CleanUpInterval)*time.Minute)
	}
	go mq.PublishPeerUpdate(ctx, false)
}

// appliesToHosts reports whether a changed tenant setting is written to the
// existing hosts: always when it is turned off, only with force when turned on.
func appliesToHosts(curr, new, force bool) bool {
	return curr != new && (force || !new)
}

func identifySettingsUpdateAction(old, new models.ServerSettings) schema.Action {
	// TODO: here we are relying on the dashboard to only
	// make singular updates, but it's possible that the
	// API can be called to make multiple changes to the
	// server settings. We should update it to log multiple
	// events or create singular update APIs.
	if old.MFAEnforced != new.MFAEnforced {
		if new.MFAEnforced {
			return schema.EnforceMFA
		} else {
			return schema.UnenforceMFA
		}
	}

	if old.BasicAuth != new.BasicAuth {
		if new.BasicAuth {
			return schema.EnableBasicAuth
		} else {
			return schema.DisableBasicAuth
		}
	}

	if old.Telemetry != new.Telemetry {
		if new.Telemetry == "off" {
			return schema.DisableTelemetry
		} else {
			return schema.EnableTelemetry
		}
	}

	if old.EnableFlowLogs != new.EnableFlowLogs {
		if new.EnableFlowLogs {
			return schema.EnableFlowLogs
		} else {
			return schema.DisableFlowLogs
		}
	}

	if old.NetclientAutoUpdate != new.NetclientAutoUpdate ||
		old.RacRestrictToSingleNetwork != new.RacRestrictToSingleNetwork ||
		old.ManageDNS != new.ManageDNS ||
		old.ManageSSH != new.ManageSSH ||
		old.EnablePQC != new.EnablePQC ||
		old.DefaultDomain != new.DefaultDomain ||
		old.EndpointDetection != new.EndpointDetection {
		return schema.UpdateClientSettings
	}

	if old.AllowedEmailDomains != new.AllowedEmailDomains ||
		old.JwtValidityDuration != new.JwtValidityDuration {
		return schema.UpdateAuthenticationSecuritySettings
	}

	if old.Verbosity != new.Verbosity ||
		old.MetricsPort != new.MetricsPort ||
		old.MetricInterval != new.MetricInterval ||
		old.AuditLogsRetentionPeriodInDays != new.AuditLogsRetentionPeriodInDays {
		return schema.UpdateMonitoringAndDebuggingSettings
	}

	if old.AuthProvider != new.AuthProvider ||
		old.OIDCIssuer != new.OIDCIssuer ||
		old.ClientID != new.ClientID ||
		old.ClientSecret != new.ClientSecret ||
		old.SyncEnabled != new.SyncEnabled ||
		old.IDPSyncInterval != new.IDPSyncInterval ||
		old.GoogleAdminEmail != new.GoogleAdminEmail ||
		old.GoogleSACredsJson != new.GoogleSACredsJson ||
		old.AzureTenant != new.AzureTenant ||
		!cmp.Equal(old.GroupFilters, new.GroupFilters) ||
		cmp.Equal(old.UserFilters, new.UserFilters) {
		return schema.UpdateIDPSettings
	}

	return schema.Update
}

// @Summary     Get feature flags for this server
// @Router      /api/server/feature_flags [get]
// @Tags        Server
// @Produce     json
// @Success     200 {object} models.FeatureFlags
func getFeatureFlags(w http.ResponseWriter, r *http.Request) {
	logic.ReturnSuccessResponseWithJson(w, r, logic.GetFeatureFlags(r.Context()), "")
}

// @Summary     Get onboarding status for the UI
// @Router      /api/server/onboarding [get]
// @Tags        Server
// @Security    oauth
// @Produce     json
// @Success     200 {object} models.OnboardingStatus
// @Failure     401 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func getOnboarding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	username, err := logic.GetUserNameFromToken(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "unauthorized"))
		return
	}

	status, err := logic.GetOnboardingStatus(r.Context(), username)
	if err != nil {
		slog.Error("failed to get onboarding status", "error", err.Error())
		logic.ReturnErrorResponse(w, r, logic.FormatError(err, "internal"))
		return
	}

	json.NewEncoder(w).Encode(status)
}
