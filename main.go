// -build ee
package main

import (
	"context"
	"crypto/mlkem"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	ch "github.com/gravitl/netmaker/clickhouse"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/orchestrator"
	"github.com/gravitl/netmaker/orchestrator/extensions"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/gorm"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/config"
	controller "github.com/gravitl/netmaker/controllers"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/migrate"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/mq"
	"github.com/gravitl/netmaker/netclient/ncutils"
	"github.com/gravitl/netmaker/servercfg"
	_ "go.uber.org/automaxprocs"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/exp/slog"
)

var version = "v1.8.5"

//	@title			NetMaker
//	@version		1.8.5
//	@description	NetMaker API Docs
//	@tag.name	    APIUsage
//	@tag.description.markdown
//	@tag.name	    Authentication
//	@tag.description.markdown
//	@tag.name	    Pricing
//	@tag.description.markdown
//  @host      api.demo.netmaker.io

// Start DB Connection and start API Request Handler
func main() {
	// Initializes repository with a CE extensions factory as the default. If built with 'ee' tag, the EE init()
	// will have already registered the Pro factory and this call will be a no-op.
	orchestrator.InitializeRepository(extensions.NewCEFactory())

	absoluteConfigPath := flag.String("c", "", "absolute path to configuration file")
	flag.Parse()
	setVerbosity()
	setupConfig(*absoluteConfigPath)
	servercfg.SetVersion(version)
	fmt.Println(models.RetrieveLogo()) // print the logo
	initialize()                       // initial db and acls
	setGarbageCollection()

	ctx, stop := signal.NotifyContext(db.WithContext(context.Background()), syscall.SIGTERM, os.Interrupt)
	defer stop()
	var waitGroup sync.WaitGroup

	startControllers(&waitGroup, ctx) // start the api endpoint and mq and stun
	startHooks(ctx, &waitGroup)

	<-ctx.Done()
	logger.Log(0, "Shutdown signal received, waiting for background processes to finish...")

	waitGroup.Wait()

	// Explicitly close database connections in order
	logger.Log(0, "Closing database connections...")

	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Log(0, fmt.Sprintf("Recovered from panic during clickhouse shutdown: %v", r))
			}
		}()
		ch.Close()
	}()

	db.CloseDB()
	logger.Log(0, "Shutdown complete.")
}

func setupConfig(absoluteConfigPath string) {
	if len(absoluteConfigPath) > 0 {
		cfg, err := config.ReadConfig(absoluteConfigPath)
		if err != nil {
			logger.Log(0, fmt.Sprintf("failed parsing config at: %s", absoluteConfigPath))
			return
		}
		config.Config = cfg
	}
}

func startHooks(ctx context.Context, wg *sync.WaitGroup) {
	// Only run timer checkpoint (telemetry) on master pod
	if servercfg.IsMasterPod() {
		err := logic.TimerCheckpoint()
		if err != nil {
			logger.Log(1, "Timer error occurred: ", err.Error())
		}
	}
	logic.EnterpriseCheck(ctx, wg)
}

func initialize() { // Client Mode Prereq Check
	var err error

	if servercfg.GetMasterKey() == "" {
		logger.Log(0, "warning: MASTER_KEY not set, this could make account recovery difficult")
	}

	// Log master/worker mode for K8s HA setup
	if servercfg.IsHA() {
		// replicas share state through the database, which requires postgres.
		if servercfg.GetDB() != "postgres" {
			logger.FatalLog("HA mode requires postgres as the database, found: " + servercfg.GetDB())
		}
		if servercfg.IsMasterPod() {
			logger.Log(0, "HA mode: running as MASTER pod - will run migrations and singleton operations")
		} else {
			logger.Log(0, "HA mode: running as WORKER pod - skipping migrations and singleton operations")
		}
	}

	// initialize sql schema db.
	err = db.InitializeDB(schema.ListModels()...)
	if err != nil {
		logger.FatalLog("error connecting to database: ", err.Error())
	}

	logger.Log(0, "database successfully connected")

	// Only run migrations on master pod to avoid conflicts in HA setup
	if servercfg.IsMasterPod() {
		err = migrate.ToSQLSchema()
		if errors.Is(err, migrate.ErrMigrationV180Required) {
			logger.FatalLog(
				"Only v1.8.0 can upgrade directly to v1.8.5.\n" +
					"Upgrade your Netmaker server first to v1.8.0 before upgrading to v1.8.5",
			)
		} else if err != nil {
			logger.FatalLog("schema migration failed: ", err.Error())
		}

		migrate.Run()

		err = setServerID()
		if err != nil {
			logger.Log(0, "error setting server id: ", err.Error())
		}

		err = setServerVersion()
		if err != nil {
			logger.Log(0, "error setting server version: ", err.Error())
		}

		logic.SetJWTSecret()

		err = logic.SetOAuthSecret(logic.RandomString(64))
		if err != nil {
			logger.Log(0, "error setting oauth secret: ", err.Error())
		}

		err = setMqKeys()
		if err != nil {
			logger.Log(0, "error setting mq keys: ", err.Error())
		}

		err = setMLKEMKey()
		if err != nil {
			logger.Log(0, "error setting ML-KEM key: ", err.Error())
		}

	} else {
		if err := logic.LoadJWTSecret(); err != nil {
			logger.Log(0, "JWT secret not yet available from master pod, retrying in background: ", err.Error())
			go retryLoadJWTSecret()
		}
	}

	//initialize cache
	initCache()
	_ = logic.CleanExpiredSSOStates()
}

func retryLoadJWTSecret() {
	const retryInterval = 5 * time.Second
	for {
		time.Sleep(retryInterval)
		err := logic.LoadJWTSecret()
		if err == nil {
			logger.Log(0, "JWT secret loaded from master pod")
			return
		}
	}
}

func initCache() {
	tenants, err := (&schema.Tenant{}).List(db.WithContext(context.TODO()))
	if err != nil {
		return
	}
	for _, t := range tenants {
		ctx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, t.ID)
		_ = logic.ListAcls(ctx)
		_, _ = logic.GetAllExtClients(ctx)
		_ = logic.LoadMetricsIntoCache(ctx)
	}
}

func startControllers(wg *sync.WaitGroup, ctx context.Context) {
	//Run Rest Server
	if servercfg.IsRestBackend() {
		if !servercfg.DisableRemoteIPCheck() && servercfg.GetAPIHost() == "127.0.0.1" {
			err := servercfg.SetHost()
			if err != nil {
				logger.FatalLog("Unable to Set host. Exiting...", err.Error())
			}
		}
		wg.Add(1)
		go controller.HandleRESTRequests(wg, ctx)
	}
	//Run MessageQueue
	if servercfg.IsMessageQueueBackend() {
		brokerHost, _ := servercfg.GetMessageQueueEndpoint()
		logger.Log(0, "connecting to mq broker at", brokerHost)
		mq.SetupMQTT(true)
		if mq.IsConnected() {
			logger.Log(0, "connected to MQ Broker")
		} else {
			logger.FatalLog("error connecting to MQ Broker")
		}

		wg.Add(1)
		go runMessageQueue(wg, ctx)
	}

	if !servercfg.IsRestBackend() && !servercfg.IsMessageQueueBackend() {
		logger.Log(
			0,
			"No Server Mode selected, so nothing is being served! Set Rest mode (REST_BACKEND) or MessageQueue (MESSAGEQUEUE_BACKEND) to 'true'.",
		)
	}

	wg.Add(1)
	go logic.StartHookManager(ctx, wg)
	// Only run network cleanup hooks on master pod
	if servercfg.IsMasterPod() {
		tenants, err := (&schema.Tenant{}).List(db.WithContext(ctx))
		if err != nil {
			logger.Log(0, "error listing tenants when starting network hooks: ", err.Error())
		} else {
			for _, tenant := range tenants {
				ctx := scope.WithContext(db.WithContext(ctx), scope.TenantScope, tenant.ID)
				logic.InitNetworkHooks(ctx)
			}
		}

		networkOrch := orchestrator.GetRepository().NetworkOrchestrator()
		networkOrch.SyncIPAllocations(db.WithContext(ctx))
		networkOrch.StartIPAllocationHook()
	}
	logic.AddSSOStateCleanupHook()
}

// Should we be using a context vice a waitgroup????????????
func runMessageQueue(wg *sync.WaitGroup, ctx context.Context) {
	defer wg.Done()
	defer mq.CloseClient()

	go mq.Keepalive(ctx)
	go func() {
		// Only run zombie management and expired node deletion on master pod
		// to avoid duplicate operations in HA setup
		if servercfg.IsMasterPod() {
			go logic.ManageZombies(ctx)
			go logic.DeleteExpiredNodes(ctx)
			go logic.MarkStaleNodesOffline(ctx)
		}
		for nodeUpdate := range logic.DeleteNodesCh {
			if nodeUpdate == nil {
				continue
			}
			node := nodeUpdate
			node.Action = schema.NODE_DELETE
			node.PendingDelete = true
			if err := mq.NodeUpdate(node); err != nil {
				logger.Log(
					0,
					"failed to send peer update for deleted node: ",
					node.ID.String(),
					err.Error(),
				)
			}
			// scoped to the node's tenant, so that its metrics, and the
			// cached metrics of its peers, are cleaned up.
			nodeCtx := scope.WithContext(ctx, scope.TenantScope, node.TenantID)
			if err := logic.DeleteNode(nodeCtx, node, true); err != nil {
				slog.Error(
					"error deleting expired node",
					"nodeid",
					node.ID,
					"error",
					err.Error(),
				)
			}
			host := &schema.Host{ID: node.HostID}
			ctx := db.WithContext(context.Background())
			if err := host.Get(ctx); err == nil {
				ctx = scope.WithContext(ctx, scope.TenantScope, host.TenantID)
				go mq.PublishDeletedNodePeerUpdate(ctx, nil, node)
			}
		}
	}()
	<-ctx.Done()
	logger.Log(0, "Message Queue shutting down")
}

func setVerbosity() {
	verbose := int(servercfg.GetVerbosity())
	logger.SetVerbosity(verbose)
	logLevel := &slog.LevelVar{}
	replace := func(groups []string, a slog.Attr) slog.Attr {
		if a.Key == slog.SourceKey {
			a.Value = slog.StringValue(filepath.Base(a.Value.String()))
		}
		return a
	}
	logger := slog.New(
		slog.NewJSONHandler(
			os.Stderr,
			&slog.HandlerOptions{AddSource: true, ReplaceAttr: replace, Level: logLevel},
		),
	)
	slog.SetDefault(logger)
	switch verbose {
	case 4:
		logLevel.Set(slog.LevelDebug)
	case 3:
		logLevel.Set(slog.LevelInfo)
	case 2:
		logLevel.Set(slog.LevelWarn)
	default:
		logLevel.Set(slog.LevelError)
	}
}

func setGarbageCollection() {
	_, gcset := os.LookupEnv("GOGC")
	if !gcset {
		debug.SetGCPercent(ncutils.DEFAULT_GC_PERCENT)
	}
}

func setServerID() error {
	serverID := &schema.Internal{
		Key: schema.InternalKey_ServerID,
	}
	err := serverID.Get(db.WithContext(context.TODO()))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	if serverID.Value != "" {
		return nil
	}

	serverID.Value = uuid.NewString()
	return serverID.Set(db.WithContext(context.TODO()))
}

func setServerVersion() error {
	serverVersion := &schema.Internal{
		Key:   schema.InternalKey_ServerVersion,
		Value: servercfg.GetVersion(),
	}
	return serverVersion.Set(db.WithContext(context.TODO()))
}

func setMqKeys() error {
	mqPrivateKey := &schema.Internal{
		Key: schema.InternalKey_MqPrivateKey,
	}
	err := mqPrivateKey.Get(db.WithContext(context.TODO()))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	mqPublicKey := &schema.Internal{
		Key: schema.InternalKey_MqPublicKey,
	}
	err = mqPublicKey.Get(db.WithContext(context.TODO()))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	if mqPrivateKey.Value != "" && mqPublicKey.Value != "" {
		return nil
	}

	publicKey, privateKey, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}

	privateKeyBytes, err := ncutils.ConvertKeyToBytes(privateKey)
	if err != nil {
		return err
	}

	publicKeyBytes, err := ncutils.ConvertKeyToBytes(publicKey)
	if err != nil {
		return err
	}

	mqPrivateKey.Value = base64.StdEncoding.EncodeToString(privateKeyBytes)
	mqPublicKey.Value = base64.StdEncoding.EncodeToString(publicKeyBytes)

	ctx := db.WithContext(context.TODO())
	err = mqPrivateKey.Set(ctx)
	if err != nil {
		return err
	}

	return mqPublicKey.Set(ctx)
}

// setMLKEMKey creates the server's ML-KEM key for hybrid traffic keys on first run.
func setMLKEMKey() error {
	ctx := db.WithContext(context.TODO())
	seed := &schema.Internal{
		Key: schema.InternalKey_MqMLKEMSeed,
	}
	err := seed.Get(ctx)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if seed.Value != "" {
		return nil
	}

	key, err := mlkem.GenerateKey768()
	if err != nil {
		return err
	}
	seed.Value = base64.StdEncoding.EncodeToString(key.Bytes())
	return seed.Set(ctx)
}
