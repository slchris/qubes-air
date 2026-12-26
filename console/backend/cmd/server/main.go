// Package main provides the entry point for the Qubes Air console backend.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto/tls"
	"crypto/x509"

	"github.com/gin-gonic/gin"
	"github.com/slchris/qubes-air/console/internal/audit"
	"github.com/slchris/qubes-air/console/internal/buildinfo"
	"github.com/slchris/qubes-air/console/internal/config"
	"github.com/slchris/qubes-air/console/internal/database"
	"github.com/slchris/qubes-air/console/internal/desktopaccess"
	"github.com/slchris/qubes-air/console/internal/handler"
	"github.com/slchris/qubes-air/console/internal/hostallowlist"
	"github.com/slchris/qubes-air/console/internal/lockfile"
	"github.com/slchris/qubes-air/console/internal/middleware"
	"github.com/slchris/qubes-air/console/internal/models"
	"github.com/slchris/qubes-air/console/internal/orchestrator"
	"github.com/slchris/qubes-air/console/internal/provider"
	"github.com/slchris/qubes-air/console/internal/provider/proxmox"
	"github.com/slchris/qubes-air/console/internal/qrexec"
	"github.com/slchris/qubes-air/console/internal/repository"
	"github.com/slchris/qubes-air/console/internal/service"
	"github.com/slchris/qubes-air/console/internal/transport"
	transportgrpc "github.com/slchris/qubes-air/console/internal/transport/grpc"
	"github.com/slchris/qubes-air/console/internal/zoneendpoint"
)

const (
	appName = "qubes-air-console"

	// orchestratorShutdownGrace is how long an orchestration job may finish
	// during shutdown. A real provision takes minutes; cutting one short is what
	// leaves infrastructure the console has no record of.
	orchestratorShutdownGrace = 10 * time.Minute

	// agentHealthShutdownGrace is how long in-flight agent probes may finish.
	// Seconds, not minutes: a probe writes one row and abandoning it costs a
	// health reading that the next sweep takes anyway, so there is nothing here
	// worth delaying a restart for.
	agentHealthShutdownGrace = 5 * time.Second
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// Parse command line flags
	configPath := flag.String("config", "", "Path to configuration file (YAML)")
	showVersion := flag.Bool("version", false, "Show version and exit")
	var checkDatabase string
	flag.Func("check-database", "Check an existing database schema read-only and exit", func(path string) error {
		if path == "" {
			return errors.New("database preflight: a database path is required")
		}
		checkDatabase = path
		return nil
	})
	flag.Parse()

	// The build reports its own provenance (internal/buildinfo), from the linker
	// stamps rather than from a constant: --version for a release artifact on
	// disk, the startup line for a service already running.
	if *showVersion {
		fmt.Printf("%s %s\n", appName, buildinfo.Get())
		os.Exit(0)
	}
	if checkDatabase != "" {
		if err := preflightDatabase(checkDatabase); err != nil {
			log.Fatal(err)
		}
		return
	}

	log.Printf("%s starting: %s", appName, buildinfo.Get())

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	logConfig(cfg)
	logStartupWarnings(cfg)

	// Build the dependencies under the single-instance lock: building them is
	// what reconciles state that may belong to a live process (see bootLocked).
	var deps *Dependencies
	instanceLock, err := bootLocked(cfg.LockFilePath(), func() error {
		var bootErr error
		deps, bootErr = initDependencies(cfg)
		return bootErr
	})
	if err != nil {
		log.Fatalf("Failed to start: %v", err)
	}
	// Declared before deps.Close so that it runs AFTER it: the lock is held
	// until the database is closed. The failure paths need no cleanup — a fatal
	// log exits the process, which closes every descriptor and releases the
	// flock with it.
	defer func() {
		if err := instanceLock.Release(); err != nil {
			log.Printf("Single-instance: releasing %s: %v", instanceLock.Path(), err)
		}
	}()
	defer deps.Close()

	// Setup router and run server
	router := setupRouter(cfg, deps)
	runServer(cfg, router)
}

// bootLocked takes the process-lifetime exclusive single-instance lock at
// lockPath and only then runs boot.
//
// The order is the whole point. boot builds the dependencies, and building them
// runs reconcileStrandedQubes and ReconcileUnfinishedJobs — both of which assume
// every transient they find was left by a process that is GONE, so they mark
// qubes error and unfinished jobs failed/unknown. A second console started next
// to a live one would therefore rewrite that instance's in-flight state. Taking
// the lock first turns the overlap into a refusal to start that names the lock
// file and, when the holder wrote one, its pid.
//
// An empty lockPath means the database is not a file (in-memory or unset) and no
// other process could be sharing it, so there is nothing to exclude.
//
// boot is a parameter rather than inlined so the refusal is provable without a
// real second process: a test injects a boot that records whether it ran.
func bootLocked(lockPath string, boot func() error) (*lockfile.Lock, error) {
	if lockPath == "" {
		log.Printf("Single-instance: database is not a file; no lock needed")
		return nil, boot()
	}
	lock, err := lockfile.Acquire(lockPath)
	if err != nil {
		return nil, err
	}
	if err := boot(); err != nil {
		// Nothing is serving under this lock, so hand it back rather than
		// making the next start wait for this process to exit.
		_ = lock.Release()
		return nil, err
	}
	log.Printf("Single-instance lock held: %s", lock.Path())
	return lock, nil
}

// logConfig logs the current configuration (without sensitive data).
func logConfig(cfg *config.Config) {
	lockPath := cfg.LockFilePath()
	if lockPath == "" {
		lockPath = "(none: database is not a file)"
	}
	log.Printf("Configuration:")
	log.Printf("  Listen: %s", cfg.Address())
	log.Printf("  TLS: %v", cfg.IsTLSEnabled())
	log.Printf("  Database: %s", cfg.Database.DSN)
	log.Printf("  Instance lock: %s", lockPath)
	log.Printf("  CORS Origins: %v", cfg.CORS.AllowedOrigins)
	log.Printf("  Auth: %v", authStatus(cfg))
}

// authStatus returns a human-readable auth status for logging.
func authStatus(cfg *config.Config) string {
	if !cfg.IsAuthEnabled() {
		return "DISABLED"
	}
	msg := "enabled (Bearer"
	if cfg.Auth.APIToken != "" {
		msg += "; administrator api_token"
	}
	if n := len(cfg.Auth.Tokens); n > 0 {
		msg += fmt.Sprintf("; %d scoped token(s)", n)
	}
	return msg + ")"
}

// scopedTokens adapts the configured token list to the middleware's shape.
// The legacy single api_token is handled inside ScopedAuth itself (control).
func scopedTokens(cfg *config.Config) []middleware.Token {
	tokens := make([]middleware.Token, 0, len(cfg.Auth.Tokens))
	for _, t := range cfg.Auth.Tokens {
		tokens = append(tokens, middleware.Token{
			Name:  t.Name,
			Value: t.Token,
			Scope: middleware.Scope(t.Scope),
			Zones: append([]string(nil), t.Zones...),
		})
	}
	return tokens
}

// logSecurityWarnings emits prominent warnings for insecure configurations so
// that an operator does not unknowingly expose the console.
func logSecurityWarnings(cfg *config.Config) {
	if !cfg.IsAuthEnabled() {
		log.Printf("SECURITY WARNING: API authentication is DISABLED. " +
			"All /api/v1 endpoints (including credential management) are open. " +
			"Set auth.api_token (or QUBES_AIR_API_TOKEN) or auth.tokens before exposing beyond localhost.")
	}
	if cfg.UsesDevEncryptionKey() {
		log.Printf("SECURITY WARNING: using the built-in development encryption key. " +
			"Stored credential secrets are NOT securely encrypted. " +
			"Set a real 32-byte security.encryption_key (or QUBES_AIR_ENCRYPTION_KEY) in production.")
	}
	if slices.Contains(cfg.CORS.AllowedOrigins, "*") {
		log.Printf("SECURITY WARNING: CORS allows all origins (\"*\"). " +
			"Restrict cors.allowed_origins (or QUBES_AIR_CORS_ORIGINS) in production.")
	}
}

// Dependencies holds all application dependencies.
type Dependencies struct {
	revocations       handler.RevocationSource
	db                *database.DB
	zoneHandler       *handler.ZoneHandler
	qubeHandler       *handler.QubeHandler
	infraHandler      *handler.InfraHandler
	credentialHandler *handler.CredentialHandler
	billingHandler    *handler.BillingHandler
	monitoringHandler *handler.MonitoringHandler
	settingsHandler   *handler.SettingsHandler
	// sessionHandler issues/clears browser session cookies (token exchange).
	sessionHandler *handler.SessionHandler
	// sessions backs cookie auth; shared with ScopedAuth.
	sessions *middleware.SessionStore
	// jobHandler serves the orchestration audit trail.
	jobHandler *handler.JobHandler
	// desktopAccess serves MCP desktop consent: grant requests, one-frame
	// captures and the Console operator's approval queue.
	desktopAccess *handler.DesktopAccessHandler
	// bootstrapTokens mints the tokens cloud-init delivers.
	bootstrapTokens *repository.BootstrapTokenRepository
	// transport is the cross-machine gRPC transport (NoopTransport by default).
	// Held here so it stays a live, injectable dependency; a service will consume
	// it in the next stage-T wiring step.
	transport transport.Transport
	// qubeRepo and jobRepo answer the object-level zone questions RequireZones
	// asks; they are held here because the middleware is built after them.
	qubeRepo repository.QubeRepository
	jobRepo  *repository.JobRepository
	// runner serializes provider work onto one goroutine. Nil when
	// orchestration is disabled, in which case the service runs inline.
	runner *orchestrator.Runner
	// agents re-probes qube agents in the background so a dead one is noticed
	// without anyone asking. Nil-safe: its methods tolerate a nil receiver.
	agents *service.AgentHealthMonitor
	// certRenewals replaces agent certificates before they expire, over the
	// mTLS channel the agent already holds. Without it the only way to rotate a
	// certificate is to rebuild the qube. Nil-safe.
	certRenewals *service.CertRenewalMonitor
	// bootstraps issues a first certificate to qubes that hold none. Without it
	// a qube provisioned under the token design NEVER obtains an identity — it
	// boots, looks provisioned, and its agent refuses to serve. Nil-safe.
	bootstraps *service.BootstrapMonitor
	// auditTrail records every mutating API request to stderr and persists it.
	auditTrail auditTrail
	// alertWebhooks delivers the durable alert-event outbox. Cancel and wait
	// before the database closes: an in-flight delivery writes its retry state.
	alertWebhookCancel context.CancelFunc
	alertWebhookDone   chan struct{}
	// jobLogRetention prunes old job logs. Stop it before the database closes
	// because each removal writes log_pruned_at on the job row.
	jobLogRetentionCancel context.CancelFunc
	jobLogRetentionDone   chan struct{}
}

// Close releases all resources.
func (d *Dependencies) Close() {
	// The audit trail first: its queue holds events of requests that have
	// already been answered, and they must reach the database before it closes.
	d.auditTrail.stop()
	// Drain orchestration before the database goes away: the completion hook
	// writes a qube's terminal status, and an in-flight provider call is
	// allowed to finish rather than being killed mid-operation.
	if d.runner != nil {
		d.runner.Shutdown(orchestratorShutdownGrace)
	}
	// Probes second, and on a short grace. They must stop before the database
	// closes — a probe writing agent health into a closed handle would log an
	// error on every shutdown — but nothing about a probe is worth waiting for.
	d.agents.Shutdown(agentHealthShutdownGrace)
	// Renewals on the same short grace and for the same reason: an abandoned
	// renewal leaves the agent holding the certificate it already had, so there
	// is nothing to finish and nothing to strand.
	d.certRenewals.Shutdown(agentHealthShutdownGrace)
	// Bootstraps on the same grace: an abandoned one either never redeemed its
	// token, in which case the next sweep starts over, or did, in which case the
	// certificate is registered and the next sweep skips the qube.
	d.bootstraps.Shutdown(agentHealthShutdownGrace)
	// Stop webhook delivery before the database closes: a delivery in flight
	// writes its retry state, and abandoning it would just be retried next boot.
	if d.alertWebhookCancel != nil {
		d.alertWebhookCancel()
		<-d.alertWebhookDone
	}
	if d.jobLogRetentionCancel != nil {
		d.jobLogRetentionCancel()
		<-d.jobLogRetentionDone
	}
	if d.db != nil {
		if err := d.db.Close(); err != nil {
			log.Printf("Error closing database: %v", err)
		}
	}
}

// initDependencies creates and wires all application dependencies.
// startBackgroundMaintenance starts work that keeps stored state bounded and
// truthful. The retention cancel/done are returned so Close can stop the prune
// before the database closes.
func startBackgroundMaintenance(
	jobLogs *orchestrator.JobLogStore,
	jobRepo *repository.JobRepository,
	bootstrapTokens *repository.BootstrapTokenRepository,
	qubeRepo repository.QubeRepository,
) (context.CancelFunc, chan struct{}) {
	cancel, done := startJobLogRetention(jobLogs, jobRepo)

	// Spent and expired tokens can no longer authorize anything, so retention
	// costs only history. Run once at startup rather than on a timer: the table
	// gains one row per provision, so it grows at human speed, and restarts are
	// frequent enough to keep it bounded without another goroutine to own.
	go pruneBootstrapTokens(bootstrapTokens)

	// A qube left in a transient status belongs to a job that died with a
	// previous process — the queue is in memory, so nothing will ever finish it.
	// Without this they stay "busy" forever and every later operation is refused.
	reconcileStrandedQubes(context.Background(), qubeRepo)
	return cancel, done
}

func initDependencies(cfg *config.Config) (*Dependencies, error) {
	dbCfg := database.DefaultConfig()
	dbCfg.DSN = cfg.Database.DSN

	db, err := database.New(dbCfg)
	if err != nil {
		return nil, err
	}

	// Cross-machine gRPC transport (NoopTransport by default). Built once and
	// shared: consumed by QubeService.CheckReachable and held on Dependencies.
	xport := buildTransport(context.Background(), cfg.Transport)

	// Zone and Qube repositories. The zone service is built once the provider
	// registry exists, below.
	zoneRepo := repository.NewZoneRepository(db)
	qubeRepo := repository.NewQubeRepository(db)
	allowedProxmoxHosts, err := hostallowlist.New(cfg.Orchestrator.ProxmoxAllowedHosts)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", zoneendpoint.ConfigKey, err)
	}
	warnUnlistedZoneEndpoints(zoneRepo, allowedProxmoxHosts)

	// The keyring is validated in cfg.Validate() at load time, so a
	// misconfigured key fails startup rather than silently falling back to the
	// insecure default. It supports multiple key versions for rotation
	// (see cmd/rotate-key). Built here because the scheduler needs the
	// credential store to reach the cluster.
	kr, err := cfg.Keyring()
	if err != nil {
		return nil, err
	}
	credentialRepo := repository.NewCredentialRepository(db, kr)
	agentCertRepo := repository.NewAgentCertRepository(db)
	bootstrapTokenRepo := repository.NewBootstrapTokenRepository(db)
	certIssuer := newCertIssuer(cfg, credentialRepo, agentCertRepo, bootstrapTokenRepo)
	warnAgentDeliveryConfig(cfg.Orchestrator)

	// The native provider executor is the default and only real orchestration
	// path. The database (qube_infra) is the single source of truth for what
	// exists — there is no external state file, generated var-file, or
	// subprocess. Adapters are selected by zone type; a zone with no registered
	// adapter fails loudly instead of silently doing nothing.
	qubeInfraRepo := repository.NewQubeInfraRepository(db)
	providerRegistry := provider.NewRegistry()
	if err := registerProxmoxAdapter(providerRegistry, zoneRepo, credentialRepo, certIssuer,
		cfg.Orchestrator, allowedProxmoxHosts); err != nil {
		return nil, err
	}
	// Zone creation asks the same registry the executor dispatches through, so
	// a type with no adapter is refused when the zone is created instead of at
	// its first provision job.
	// A zone's credential_id is checked against the operator's view of the
	// store, so a zone can reference neither a missing row nor a console one.
	credentialSvc := service.NewCredentialService(credentialRepo)
	zoneSvc := service.NewZoneService(zoneRepo, qubeRepo, providerRegistry,
		service.WithCredentialRefs(credentialSvc),
		service.WithProxmoxAllowedHosts(allowedProxmoxHosts))
	exec := buildExecutor(cfg.Orchestrator, providerRegistry,
		service.NewNativeQubeZoneResolver(qubeRepo, zoneRepo), qubeInfraRepo)

	// One scheduler instance, shared by placement (qube service) and the
	// capacity endpoint (zone handler).
	clusterScheduler := service.NewClusterScheduler(zoneRepo,
		service.NewZoneCredentialResolver(zoneRepo, credentialRepo, allowedProxmoxHosts))

	// The prober dials each qube's OWN address. It is what makes agent health a
	// per-qube fact; the global transport below is pinned to a single
	// configured endpoint and cannot answer for an arbitrary qube.
	agentProber := service.NewAgentProber(certIssuer, agentCertRepo,
		cfg.Orchestrator.AgentListen,
		time.Duration(cfg.Orchestrator.AgentProbeTimeoutSeconds)*time.Second)

	// Provision waits for the agent to answer before it reports success. A VM
	// that was created but whose agent never comes up (a failed install, or an
	// address another host already holds) would otherwise finish "successfully"
	// as a qube that reads running and is silently dead.
	if native, ok := exec.(*orchestrator.NativeExecutor); ok {
		native.WithReachability(service.NewAgentReachability(agentProber))
		// The reachability loop is the first component to learn a new VM's
		// address. Recording it there lets bootstrap dial the qube on its next
		// sweep instead of waiting for the health monitor's separate read.
		native.WithAddressRecorder(qubeRepo)
	}

	certRenewals, bootstraps := newFleetMonitors(cfg, certIssuer, credentialRepo, agentCertRepo, bootstrapTokenRepo, qubeRepo)

	qubeSvcOpts := newQubeServiceOptions(cfg, exec, xport, agentProber, clusterScheduler, certRenewals, certIssuer, qubeInfraRepo, service.NewDataKeyManager(credentialRepo))

	jobRepo := repository.NewJobRepository(db)
	qubeSvc, runner, agents, jobLogs := startOrchestration(
		cfg.Orchestrator, cfg.JobLogDir(), jobRepo, qubeRepo, zoneRepo, exec, qubeSvcOpts, certIssuer)
	jobLogRetentionCancel, jobLogRetentionDone := startBackgroundMaintenance(
		jobLogs, jobRepo, bootstrapTokenRepo, qubeRepo)

	certRenewals.Start()
	bootstraps.Start()

	// Infrastructure repository and service
	infraRepo := repository.NewInfraRepository(db)
	infraSvc := service.NewInfraService(infraRepo)

	settingsSvc, sessionStore := newSettingsAndSessions(context.Background(), db, credentialRepo, cfg.Notifications.WebhookAllowedHosts)
	alertWebhookCancel, alertWebhookDone := startAlertWebhookDispatcher(
		repository.NewMonitoringAlertWebhookRepository(db), settingsSvc, cfg.Notifications.WebhookAllowedHosts)
	return &Dependencies{
		qubeRepo:              qubeRepo,
		jobRepo:               jobRepo,
		db:                    db,
		zoneHandler:           handler.NewZoneHandler(zoneSvc, handler.WithCapacityReader(clusterScheduler)),
		qubeHandler:           handler.NewQubeHandler(qubeSvc, handler.WithCertRepository(agentCertRepo)),
		infraHandler:          handler.NewInfraHandler(infraSvc),
		credentialHandler:     handler.NewCredentialHandler(credentialSvc),
		billingHandler:        handler.NewBillingHandler(),
		monitoringHandler:     newMonitoringHandler(db, zoneRepo, qubeRepo, qubeInfraRepo, providerRegistry),
		settingsHandler:       handler.NewSettingsHandler(settingsSvc, sessionStore),
		revocations:           certIssuer,
		sessionHandler:        handler.NewSessionHandler(cfg.Auth.APIToken, scopedTokens(cfg), sessionStore, cfg.Server.TLS.Enabled),
		sessions:              sessionStore,
		jobHandler:            handler.NewJobHandler(jobRepo, jobLogs),
		desktopAccess:         newDesktopAccessHandler(qubeSvc),
		bootstraps:            bootstraps,
		bootstrapTokens:       bootstrapTokenRepo,
		transport:             xport,
		runner:                runner,
		agents:                agents,
		certRenewals:          certRenewals,
		auditTrail:            startAuditTrail(db, os.Stderr),
		alertWebhookCancel:    alertWebhookCancel,
		alertWebhookDone:      alertWebhookDone,
		jobLogRetentionCancel: jobLogRetentionCancel,
		jobLogRetentionDone:   jobLogRetentionDone,
	}, nil
}

// newSettingsAndSessions builds the settings service and the browser session
// store whose lifetime it holds. The store is shared with ScopedAuth (cookie
// authentication), the session handler (login) and the settings handler (which
// applies a newly saved timeout without a restart).
func newSettingsAndSessions(
	ctx context.Context,
	db *database.DB,
	credentials *repository.CredentialRepository,
	webhookHosts []string,
) (*service.SettingsService, *middleware.SessionStore) {
	settingsSvc := service.NewSettingsService(repository.NewSettingsRepository(db)).
		WithWebhookAllowedHosts(webhookHosts).
		WithWebhookCredentials(credentials)
	return settingsSvc, newConfiguredSessionStore(ctx, settingsSvc)
}

// startAlertWebhookDispatcher runs the outbox sender for the life of the
// process. The target is read from the settings service on every sweep, so a
// destination saved in the UI takes effect without a restart.
func startAlertWebhookDispatcher(
	repo *repository.MonitoringAlertWebhookRepository,
	target service.AlertWebhookTargetProvider,
	allowedHosts []string,
) (context.CancelFunc, chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	dispatcher := service.NewAlertWebhookDispatcher(repo, target, allowedHosts)
	go func() {
		defer close(done)
		dispatcher.Run(ctx)
	}()
	return cancel, done
}

// newConfiguredSessionStore builds the session store with the timeout an
// operator saved in Settings.
//
// It never stops the console from starting. Releases before the 5-1440 minute
// range was enforced stored whatever integer the settings page sent, so an
// upgraded console can read one that is out of range (or a row that does not
// parse); refusing to boot over a preference would be an outage the UI cannot
// fix. Sessions use the default lifetime instead, the warning says so, and the
// settings page shows that default until an operator saves a valid value.
func newConfiguredSessionStore(ctx context.Context, settings *service.SettingsService) *middleware.SessionStore {
	ttl, err := settings.SessionTTL(ctx)
	if err != nil {
		log.Printf("WARNING: settings: %v; browser sessions last the default %s until a timeout of %d-%d minutes is saved in Settings",
			err, middleware.DefaultSessionTTL, service.MinSessionTimeoutMinutes, service.MaxSessionTimeoutMinutes)
		return middleware.NewSessionStore(middleware.DefaultSessionTTL)
	}
	return middleware.NewSessionStore(ttl)
}

// newCertIssuer wires agent-identity issuance around the console CA, which
// lives in the encrypted credential store and which every minted or renewed
// certificate is rooted in.
//
// The agent package is pinned by digest: the artifact store it comes from is
// unauthenticated plain HTTP, so the hash carried in the identity document is
// the only thing that makes the download safe to install.
func newCertIssuer(
	cfg *config.Config,
	credentialRepo *repository.CredentialRepository,
	agentCertRepo *repository.AgentCertRepository,
	bootstrapTokenRepo *repository.BootstrapTokenRepository,
) *service.CertIssuer {
	return service.NewCertIssuer(credentialRepo, agentCertRepo,
		cfg.Orchestrator.AgentIdentityDir, cfg.Orchestrator.AgentListen,
		service.AgentPackage{
			RevocationURL:     cfg.Orchestrator.AgentRevocationURL,
			AptMirror:         cfg.Orchestrator.AptMirror,
			AptSecurityMirror: cfg.Orchestrator.AptSecurityMirror,
			URL:               cfg.Orchestrator.AgentPackageURL,
			SHA256:            cfg.Orchestrator.AgentPackageSHA256,
			Version:           cfg.Orchestrator.AgentPackageVersion,
			AllowedServices:   cfg.Orchestrator.AgentAllowedServices,
			ExecAllow:         cfg.Orchestrator.AgentExecAllow,
			FileCopyRoots:     cfg.Orchestrator.AgentFileCopyRoots,
		}).WithSnippetDatastore(cfg.Orchestrator.AgentSnippetDatastore).
		WithBootstrapTokens(bootstrapTokenRepo, 0)
}

// newFleetMonitors wires the background monitors that keep the fleet reachable
// and its identities current: certificate renewal over an agent's existing mTLS
// channel, and the sweep that issues a first certificate to qubes holding none.
//
// Data-disk unlocking rides on bootstrap: after a qube installs its identity
// (first provision, and again on every resume) the console derives the qube's
// LUKS key from its master secret and pushes it over verified mTLS to open
// /data. The master lives in the same encrypted credential store as the CA key
// and never leaves the console, so an encrypted qube's disk is only ever
// ciphertext on the remote. Non-encrypted qubes never trigger it.
func newFleetMonitors(
	cfg *config.Config,
	certIssuer *service.CertIssuer,
	credentialRepo *repository.CredentialRepository,
	agentCertRepo *repository.AgentCertRepository,
	bootstrapTokenRepo *repository.BootstrapTokenRepository,
	qubeRepo repository.QubeRepository,
) (*service.CertRenewalMonitor, *service.BootstrapMonitor) {
	certRenewals := buildCertRenewals(cfg, certIssuer, qubeRepo, agentCertRepo)
	bootstraps := buildBootstrapMonitor(cfg, certIssuer, bootstrapTokenRepo, agentCertRepo, qubeRepo)
	dataUnlocker := service.NewAgentDataUnlocker(
		certIssuer, service.NewDataKeyManager(credentialRepo),
		cfg.Orchestrator.AgentListen, service.DefaultDataUnlockTimeout)
	bootstraps.WithAfterBootstrap(dataUnlocker.UnlockData)
	return certRenewals, bootstraps
}

// newQubeServiceOptions lists the cross-cutting wiring every qube operation
// carries: the executor, the transport, agent health probing, certificate
// issuance and renewal, automatic node selection, and the fleet default for
// encrypt_data.
func newQubeServiceOptions(
	cfg *config.Config,
	exec orchestrator.Executor,
	xport transport.Transport,
	agentProber *service.AgentProber,
	clusterScheduler *service.ClusterScheduler,
	certRenewals *service.CertRenewalMonitor,
	certIssuer *service.CertIssuer,
	infraRepo *repository.QubeInfraRepository,
	dataKeys service.DataKeyStore,
) []service.QubeServiceOption {
	return []service.QubeServiceOption{
		service.WithExecutor(exec),
		service.WithTransport(xport),
		service.WithAgentProber(agentProber),
		// Keeps a renewal failure attached to the qube's health on every probe,
		// so it stays visible for the weeks between "renewal broke" and "the
		// certificate expired" instead of for one minute.
		service.WithRenewalWatch(certRenewals),
		// Automatic node selection. Cluster credentials are resolved from the
		// encrypted credential store via the zone's credential_id — never from
		// the environment, so they can be rotated, scoped and audited in one
		// place rather than living in a process's env.
		service.WithPlacementDecider(clusterScheduler),
		// Mint each agent's client certificate at qube creation. The CA lives in
		// the credential store and is created on first use.
		service.WithCertIssuer(certIssuer),
		// Fleet default for encrypt_data when a create request omits it. Config
		// decides, so flipping the fleet from plaintext to encrypted (or back)
		// is a config change, not a code change.
		service.WithEncryptDataDefault(cfg.Orchestrator.EncryptDataDefault),
		// Bounds on every resource size a create/update may carry (G-H10).
		// Config decides, so a deployment whose hardware is larger than the
		// defaults raises the ceiling without a code change. A set that cannot be
		// enforced is refused at startup by config.Validate, and the service keeps
		// its own defaults if such a set reaches it anyway.
		service.WithSpecBounds(specBoundsFromConfig(cfg.QubeSpec)),
		// Purge uses this to lift the data disk's `protected` flag, which the
		// executor's Destroy requires before it will destroy the disk.
		service.WithInfraStore(infraRepo),
		// Per-qube data keys: minted at creation, deleted on purge (crypto-shred).
		service.WithDataKeyStore(dataKeys),
		// Desktop frames are read over a per-qube stream under the
		// console-desktop identity, never over the general transport.
		service.WithDesktopStreamer(service.NewAgentDesktopStreamer(certIssuer, cfg.Orchestrator.AgentListen)),
	}
}

// newDesktopAccessHandler wires MCP desktop consent to the qube service. The
// consent store lives in this process only: a restart drops every pending
// request and grant. A qube service that cannot capture frames leaves the
// handler refusing frame requests with 503 before any operator is asked.
func newDesktopAccessHandler(qubes service.QubeService) *handler.DesktopAccessHandler {
	frames, _ := qubes.(service.DesktopFrameCapturer)
	return handler.NewDesktopAccessHandler(desktopaccess.NewStore(), qubes, frames)
}

// specBoundsFromConfig maps the configured qube_spec limits onto the service's
// enforcement type. TestSpecBoundsFromConfigMatchesServiceDefaults pins the
// mapping and both default sets together: a console with no config file must
// enforce exactly service.DefaultSpecBounds, and a key that stops being read
// would otherwise leave an operator tuning a value nothing consults.
func specBoundsFromConfig(q config.QubeSpecConfig) service.SpecBounds {
	return service.SpecBounds{
		MinVCPU:       q.MinVCPU,
		MaxVCPU:       q.MaxVCPU,
		MinMemoryMB:   q.MinMemoryMB,
		MaxMemoryMB:   q.MaxMemoryMB,
		MinDiskGB:     q.MinDiskGB,
		MaxDiskGB:     q.MaxDiskGB,
		MinDataDiskGB: q.MinDataDiskGB,
		MaxDataDiskGB: q.MaxDataDiskGB,
		MinGPUCount:   q.MinGPUCount,
		MaxGPUCount:   q.MaxGPUCount,
	}
}

// startOrchestration builds and starts the qube service, the orchestration runner
// and the agent-health monitor.
//
// The three are constructed together because they refer to one another: the
// service submits jobs to the runner, the monitor probes through the service,
// and the runner's completion hook schedules a probe on the monitor when an
// apply finishes. That last edge is what forces the ordering below.
//
// The runner turns orchestration asynchronous. Without it the service falls
// back to running provider calls inline, which cannot work for real provisions:
// they take minutes against a 15s server write deadline.
func startOrchestration(
	cfg config.OrchestratorConfig,
	jobLogDir string,
	jobRepo *repository.JobRepository,
	qubeRepo repository.QubeRepository,
	zoneRepo repository.ZoneRepository,
	exec orchestrator.Executor,
	qubeSvcOpts []service.QubeServiceOption,
	identities identityCleaner,
) (service.QubeService, *orchestrator.Runner, *service.AgentHealthMonitor, *orchestrator.JobLogStore) {
	// agents is assigned below, once the service it probes through exists, but
	// the completion hook has to be handed to the runner before that. The hook
	// therefore reads it through a getter rather than capturing a value.
	//
	// This is safe without a lock only because runner.Start() is deliberately
	// deferred to the end: creating the worker goroutine is the synchronization
	// point that publishes the write to it.
	var agents *service.AgentHealthMonitor
	var runner *orchestrator.Runner
	var jobLogs *orchestrator.JobLogStore

	if cfg.Enabled {
		// Jobs are persisted, not held in memory: they are the audit record of
		// every infrastructure change this console made.
		//
		// A job left queued or running belongs to a process that is gone. With a
		// real executor queued work is failed and running work becomes UNKNOWN.
		// Compute status is diagnostic, not proof that all steps completed.
		// A no-op executor has nothing to ask, so it
		// keeps the flat "mark failed" behavior.
		if _, isNoop := exec.(orchestrator.NoopExecutor); isNoop {
			if n, err := jobRepo.FailUnfinished(context.Background(),
				"console restarted while this job was in flight; outcome unknown"); err != nil {
				log.Printf("orchestrator: could not reconcile unfinished jobs: %v", err)
			} else if n > 0 {
				log.Printf("orchestrator: marked %d unfinished job(s) failed after restart", n)
			}
		} else {
			service.ReconcileUnfinishedJobs(context.Background(), jobRepo, exec, qubeRepo)
		}

		// Job logs live beside the database, under the same data directory that
		// already holds everything else this console must not lose. A failure
		// to create the directory is logged, not fatal: an operator who cannot
		// tail an apply is worse off than one who can, but an operator whose
		// console refuses to start is worse off than either.
		if dir := jobLogDir; dir != "" {
			if store, lerr := orchestrator.NewJobLogStore(dir); lerr == nil {
				jobLogs = store
			} else {
				log.Printf("orchestrator: job logs disabled: %v", lerr)
			}
		}

		// Registers each provisioned qube as a RemoteVM with dom0 over qrexec.
		// Off unless configured, because it needs the dom0 service and policy
		// from mgmt.remotevm.register to exist.
		registrar := service.NewRemoteVMRegistrar(
			qrexec.NewClient(qrexec.WithTimeout(service.RemoteVMCallTimeout)), cfg.RegisterRemoteVM)
		if cfg.RegisterRemoteVM {
			log.Printf("orchestrator: RemoteVM registration enabled (dom0 %s)",
				"qubesair.RegisterRemoteVM")
		}

		runner = orchestrator.NewRunner(orchestrator.RunnerConfig{
			Executor: exec,
			Store:    jobRepo,
			OnDone: makeCompletionHook(qubeRepo,
				func() *service.AgentHealthMonitor { return agents }, registrar, identities),
			Logs: jobLogs,
			// Bounds one job end to end. Wiring it explicitly keeps the
			// configured value and the runner's fallback from drifting apart,
			// which is how a 15-minute bound ended up under a 15-25 minute
			// provision.
			Timeout: time.Duration(cfg.JobTimeoutSeconds) * time.Second,
		})
		qubeSvcOpts = append(qubeSvcOpts, service.WithJobSubmitter(runner))
	}

	qubeSvc := service.NewQubeService(qubeRepo, zoneRepo, qubeSvcOpts...)

	agents = buildAgentHealthMonitor(cfg, qubeRepo, qubeSvc, exec)
	agents.Start()

	// Started only now: its worker calls the completion hook, which reaches
	// `agents`. Starting it before the line above would race that assignment.
	if runner != nil {
		runner.Start()
	}
	return qubeSvc, runner, agents, jobLogs
}

// buildAgentHealthMonitor wires the background agent prober.
//
// exec is passed so the monitor can read a qube's IP address back from the
// provider (Describe): the console has no other source for it, and without an
// address there is nothing to probe. An executor that cannot report addresses
// simply does not satisfy the interface, and the monitor degrades to probing
// whatever addresses are already recorded.
func buildAgentHealthMonitor(
	cfg config.OrchestratorConfig,
	qubeRepo repository.QubeRepository,
	prober service.AgentProbeRunner,
	exec orchestrator.Executor,
) *service.AgentHealthMonitor {
	opts := []service.AgentHealthOption{}
	if reader, ok := exec.(service.AgentAddressReader); ok {
		opts = append(opts, service.WithAgentAddressReader(reader))
	} else {
		log.Printf("agenthealth: this executor cannot report qube addresses; " +
			"qubes with no recorded ip_address will report agent health as unknown")
	}

	return service.NewAgentHealthMonitor(qubeRepo, prober, service.AgentHealthConfig{
		Interval:     time.Duration(cfg.AgentProbeIntervalSeconds) * time.Second,
		SettleBudget: time.Duration(cfg.AgentProbeSettleSeconds) * time.Second,
		SettleRetry:  service.DefaultAgentSettleRetry,
	}, opts...)
}

// makeCompletionHook returns the callback that records a job's outcome on the
// qube. It is the only writer of a terminal status once operations are
// asynchronous: nothing else is still around when an operation finishes.
//
// It is also where the agent probe is triggered, rather than terminalStatusFor
// in the service. Two reasons, both concrete:
//
//   - terminalStatusFor's only remaining caller is the INLINE path, used when no
//     job submitter is configured. That path runs a no-op executor: there is no
//     VM there and nothing to probe.
//   - this hook is the one place that knows a real apply just finished, for
//     which qube, and whether it succeeded. That is exactly the trigger
//     condition, and duplicating it in the service would give two places that
//     have to agree about when a qube became probeable.
//
// The probe is scheduled, never performed here: this runs on the single
// orchestration worker goroutine, so waiting for an agent to boot would stall
// every queued job behind it.
// terminalStatusForJob maps a finished job onto the status its qube lands on. A
// failed job is an error whatever the action; a successful one depends on what
// the action did — Destroy is the irreversible purge, so it lands on "purged"
// while Release keeps the disk and lands on "released".
func terminalStatusForJob(j *orchestrator.Job) models.QubeStatus {
	if j.State != orchestrator.JobSucceeded {
		return models.QubeStatusError
	}
	switch j.Action {
	case orchestrator.ActionProvision, orchestrator.ActionResume:
		return models.QubeStatusRunning
	case orchestrator.ActionSuspend:
		return models.QubeStatusSuspended
	case orchestrator.ActionRelease:
		return models.QubeStatusReleased
	case orchestrator.ActionDestroy:
		return models.QubeStatusPurged
	default:
		return models.QubeStatusError
	}
}

// completionStatusTimeout bounds the qube status writes in the completion hook.
// They are detached from the hook's context on purpose: a cleanup call (dom0
// RemoteVM deregistration) can consume the whole completion budget, and the
// status is the durable record of what happened — it must still land. Without
// this, a timed-out deregistration left the qube stuck on "deleting" with no
// terminal state at all.
const completionStatusTimeout = 5 * time.Second

type identityCleaner interface {
	RemoveIdentityFor(context.Context, string, string) error
}

func makeCompletionHook(
	qubeRepo repository.QubeRepository, agents func() *service.AgentHealthMonitor,
	registrar *service.RemoteVMRegistrar,
	identities identityCleaner,
) orchestrator.Completion {
	return func(ctx context.Context, j *orchestrator.Job) (result error) {
		// A cleanup failure must leave a retryable error, never a terminal purge.
		defer func() {
			if result != nil {
				statusCtx, statusCancel := context.WithTimeout(context.WithoutCancel(ctx), completionStatusTimeout)
				defer statusCancel()
				result = errors.Join(result, qubeRepo.UpdateStatus(statusCtx, j.QubeID, models.QubeStatusError))
			}
		}()
		if j.State == orchestrator.JobSucceeded {
			if err := cleanupCompletedAction(ctx, j, qubeRepo, registrar, identities); err != nil {
				return err
			}
		}
		statusCtx, statusCancel := context.WithTimeout(context.WithoutCancel(ctx), completionStatusTimeout)
		defer statusCancel()
		if err := qubeRepo.UpdateStatus(statusCtx, j.QubeID, terminalStatusForJob(j)); err != nil {
			return err
		}
		if j.State == orchestrator.JobSucceeded &&
			(j.Action == orchestrator.ActionProvision || j.Action == orchestrator.ActionResume) {
			registrar.RegisterQuietly(ctx, j.QubeName)
			agents().Settle(j.QubeID, j.QubeName, string(j.Action))
		}
		return nil
	}
}

func cleanupCompletedAction(ctx context.Context, j *orchestrator.Job, qubes repository.QubeRepository,
	registrar *service.RemoteVMRegistrar, identities identityCleaner,
) error {
	if !service.ComputeDestroyingAction(j.Action) {
		return nil
	}
	// Clear the authoritative endpoint before asking Relay to reconcile. Its
	// completion acknowledgement proves the retiring target was absent.
	if err := qubes.UpdateIPAddress(ctx, j.QubeID, ""); err != nil {
		return fmt.Errorf("clear endpoint: %w", err)
	}
	if registrar.Enabled() && (j.Action == orchestrator.ActionRelease || j.Action == orchestrator.ActionDestroy) {
		if err := registrar.Deregister(ctx, j.QubeName); err != nil {
			return fmt.Errorf("remove RemoteVM: %w", err)
		}
	}
	if j.Action == orchestrator.ActionDestroy && identities != nil {
		if err := identities.RemoveIdentityFor(ctx, j.QubeID, j.QubeName); err != nil {
			return fmt.Errorf("remove identity delivery files: %w", err)
		}
	}
	return nil
}

// reconcileStrandedQubes clears transient statuses left behind by a process
// that died mid-operation. The real infrastructure state is unknown at this
// point, so they are marked error rather than guessed at — error is a valid
// source status, so the operator can simply retry.
func reconcileStrandedQubes(ctx context.Context, qubeRepo repository.QubeRepository) {
	transient := []models.QubeStatus{
		models.QubeStatusPending, models.QubeStatusCreating, models.QubeStatusResuming,
		models.QubeStatusSuspending, models.QubeStatusDeleting,
	}
	stranded, err := qubeRepo.ListByStatus(ctx, transient)
	if err != nil {
		log.Printf("orchestrator: could not scan for stranded qubes: %v", err)
		return
	}
	for _, q := range stranded {
		log.Printf("orchestrator: qube %q was left in %q by a previous process; marking error for retry",
			q.Name, q.Status)
		if err := qubeRepo.UpdateStatus(ctx, q.ID, models.QubeStatusError); err != nil {
			log.Printf("orchestrator: reconciling qube %q failed: %v", q.Name, err)
		}
	}
}

// buildExecutor selects the orchestration executor from configuration. Without
// orchestration, a NoopExecutor keeps start/stop as DB-only status flips so the
// console runs on a machine with no cloud. With orchestration enabled, the
// NativeExecutor drives each zone's provider API directly; a zone with no
// registered adapter is refused loudly at operation time.
func buildExecutor(
	cfg config.OrchestratorConfig,
	registry *provider.Registry,
	resolver orchestrator.QubeZoneResolver,
	store orchestrator.InfraStore,
) orchestrator.Executor {
	if !cfg.Enabled {
		log.Printf("Orchestrator: DISABLED (start/stop only update DB status; " +
			"set orchestrator.enabled=true to drive providers natively)")
		return orchestrator.NewNoopExecutor()
	}
	log.Printf("Orchestrator: ENABLED (native provider executor; zones with no adapter are refused)")
	native := orchestrator.NewNativeExecutor(registry, resolver, store)
	native.WithProvisionWait(time.Duration(cfg.ProvisionWaitSeconds) * time.Second)
	return native
}

// warnAgentDeliveryConfig reports the two agent-delivery settings that are
// invisible from outside once the console is running.
func warnAgentDeliveryConfig(cfg config.OrchestratorConfig) {
	if ds := cfg.AgentSnippetDatastore; ds != "" {
		// Said at startup because the two delivery paths are invisible from the
		// outside once running, and they fail in completely different places: a
		// broken SSH upload fails the provision, a broken share fails the VM's boot.
		log.Printf("pki: delivering agent identities through datastore %q on %s; "+
			"the console references the snippet and needs no SSH to a node",
			ds, cfg.AgentIdentityDir)
	}
	if cfg.AgentPackageURL == "" {
		log.Printf("WARNING: orchestrator.agent_package_url is not set; " +
			"new qubes will boot without an agent (set QUBES_AIR_AGENT_PACKAGE_URL and _SHA256)")
	}
}

// warnUnlistedZoneEndpoints names every stored Proxmox zone whose endpoint is
// not permitted by the configured allowlist. These rows are refused by the
// credential resolver; logging them at startup tells the operator which zones
// to fix before the allowlist is populated.
func warnUnlistedZoneEndpoints(zoneRepo repository.ZoneRepository, allowed *hostallowlist.Allowlist) {
	opts := repository.DefaultZoneListOptions()
	for {
		zones, err := zoneRepo.List(context.Background(), opts)
		if err != nil {
			log.Printf("zones: could not check Proxmox endpoints against %s: %v", zoneendpoint.ConfigKey, err)
			return
		}
		for _, zone := range zones {
			if zone.Type != models.ZoneTypeProxmox {
				continue
			}
			if err := zoneendpoint.Validate(zone.Config.Endpoint, allowed); err != nil {
				if errors.Is(err, zoneendpoint.ErrHostNotAllowed) {
					logWarningUnlistedZone(zone)
				} else {
					logWarningInvalidZoneEndpoint(zone, err)
				}
			}
		}
		if len(zones) < opts.Limit {
			return
		}
		opts.Offset += opts.Limit
	}
}

func logWarningInvalidZoneEndpoint(zone *models.Zone, err error) {
	hostPort := zoneEndpointHostPort(zone.Config.Endpoint)
	if hostPort == "" {
		log.Printf("WARNING: zone %q (%s) endpoint is invalid: %v",
			zone.Name, zone.ID, err)
		return
	}
	log.Printf("WARNING: zone %q (%s) endpoint %s is invalid: %v",
		zone.Name, zone.ID, hostPort, err)
}

func logWarningUnlistedZone(zone *models.Zone) {
	hostPort := zoneEndpointHostPort(zone.Config.Endpoint)
	if hostPort == "" {
		log.Printf("WARNING: zone %q (%s) endpoint is not permitted by %s",
			zone.Name, zone.ID, zoneendpoint.ConfigKey)
		return
	}
	log.Printf("WARNING: zone %q (%s) endpoint %s is not permitted by %s",
		zone.Name, zone.ID, hostPort, zoneendpoint.ConfigKey)
}

func zoneEndpointHostPort(endpoint string) string {
	if strings.Contains(endpoint, "@") {
		return ""
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	if port := u.Port(); port != "" {
		return net.JoinHostPort(u.Hostname(), port)
	}
	return u.Hostname()
}

// registerProxmoxAdapter wires the Proxmox provider adapter.
//
// Zone credentials are decrypted from the store on every call, and the SSH key
// used for cloud-init snippet upload is read at call time, so both can be
// rotated without restarting the console. The identity resolver is the same
// CertIssuer that renders every other agent identity.
func registerProxmoxAdapter(
	registry *provider.Registry,
	zoneRepo repository.ZoneRepository,
	credentialRepo *repository.CredentialRepository,
	identities proxmox.IdentityResolver,
	cfg config.OrchestratorConfig,
	allowedHosts *hostallowlist.Allowlist,
) error {
	credentials := service.NewZoneCredentialResolver(zoneRepo, credentialRepo, allowedHosts)
	ctor := func(ctx context.Context, zone *models.Zone) (provider.Adapter, error) {
		creds, err := credentials(ctx, zone.ID)
		if err != nil {
			return nil, err
		}
		var sshCfg *proxmox.SSHConfig
		if cfg.ProxmoxSSHKeyFile != "" {
			key, err := os.ReadFile(cfg.ProxmoxSSHKeyFile)
			if err != nil {
				return nil, fmt.Errorf("proxmox: read SSH key %q: %w", cfg.ProxmoxSSHKeyFile, err)
			}
			sshCfg = &proxmox.SSHConfig{Username: cfg.ProxmoxSSHUsername, PrivateKey: string(key), KnownHostsFile: cfg.ProxmoxSSHKnownHostsFile}
		}
		return proxmox.New(
			proxmox.Config{
				Endpoint: creds.Endpoint,
				APIToken: creds.APIToken,
				Username: creds.Username,
				Password: creds.Password,
				CAPEM:    creds.CAPEM,
			},
			proxmox.Options{
				SSH:              sshCfg,
				Identity:         identities,
				SnippetDatastore: cfg.AgentSnippetDatastore,
				Logf:             log.Printf,
			},
		)
	}
	return registry.Register(models.ZoneTypeProxmox, ctor)
}

// buildTransport wires the cross-machine gRPC transport. Disabled by default it
// returns a NoopTransport. When enabled it obtains mTLS material (from vault via
// qrexec, or from files), wires the reverse handler (routes remote→local calls
// to the local dom0, policy C: ask), starts the outbound dial loop, and returns
// the gRPC client (a transport.Transport).
//
// The returned Transport is a first-class injectable dependency; a service will
// consume it for cross-machine qrexec in the next wiring step (design §6).
func buildTransport(ctx context.Context, cfg config.TransportConfig) transport.Transport {
	if !cfg.Enabled {
		log.Printf("Transport: DISABLED (no gRPC transport; set transport.enabled=true, " +
			"transport.remote_endpoint and mTLS material to drive cross-machine qrexec)")
		return transport.NoopTransport{}
	}

	tlsCfg, err := obtainClientMTLS(ctx, cfg)
	if err != nil {
		log.Printf("Transport: mTLS setup failed (%v); falling back to NoopTransport", err)
		return transport.NoopTransport{}
	}

	// Reverse handler: deliver remote→local calls to the configured local target
	// (e.g. vault-cloud), gated by local dom0 policy C (ask). nil disables reverse.
	reverse := transportgrpc.NewReverseHandler(transportgrpc.ReverseConfig{
		LocalTarget: cfg.ReverseLocalTarget,
	})

	client := transportgrpc.NewClient(transportgrpc.ClientConfig{
		RemoteEndpoint: cfg.RemoteEndpoint,
		RelayName:      cfg.RelayName,
		RemoteName:     cfg.RemoteName,
		KeepAlive:      time.Duration(cfg.KeepAliveSeconds) * time.Second,
		ReconnectMin:   time.Duration(cfg.ReconnectMinSeconds) * time.Second,
		ReconnectMax:   time.Duration(cfg.ReconnectMaxSeconds) * time.Second,
		TLS:            tlsCfg,
	}, reverse)

	go func() {
		if err := client.Start(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Transport: gRPC client stopped: %v", err)
		}
	}()
	log.Printf("Transport: ENABLED (gRPC → %s, relay=%s, remote=%s, reverse_target=%q)",
		cfg.RemoteEndpoint, cfg.RelayName, cfg.RemoteName, cfg.ReverseLocalTarget)
	return client
}

// obtainClientMTLS gets the client TLS config either from vault-cloud (via
// qrexec ask, in memory) when VaultCerts is set, or from the configured files.
func obtainClientMTLS(ctx context.Context, cfg config.TransportConfig) (*tls.Config, error) {
	if cfg.VaultCerts {
		return transportgrpc.FetchClientMTLS(ctx, transportgrpc.VaultCertConfig{
			VaultQube:  cfg.VaultQube,
			CertName:   cfg.VaultCertName,
			KeyName:    cfg.VaultKeyName,
			CAName:     cfg.VaultCAName,
			ServerName: cfg.RemoteName,
		})
	}
	return loadClientMTLS(cfg)
}

// loadClientMTLS builds the client TLS config from the configured cert/key/CA
// file paths (provisioned from vault-cloud via qrexec ask; this only reads the
// paths). CAFile is optional — if empty, the system roots are used.
func loadClientMTLS(cfg config.TransportConfig) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load client cert/key: %w", err)
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA file %q has no valid certificates", cfg.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	return tlsCfg, nil
}

// bootstrapTokenRetention is how long a spent or expired token stays on record.
//
// Those rows can no longer authorize anything, so this is purely an audit
// trail: a row that exists and is spent says a token was issued for that qube,
// which a missing row does not.
const bootstrapTokenRetention = 30 * 24 * time.Hour

// pruneBootstrapTokens drops tokens past retention.
//
// Failure is logged and dropped. A table holding a few thousand dead rows is a
// housekeeping problem; refusing to start the console over one would be worse
// than the problem.
func pruneBootstrapTokens(tokens *repository.BootstrapTokenRepository) {
	n, err := tokens.DeleteSpent(context.Background(), time.Now().Add(-bootstrapTokenRetention))
	if err != nil {
		log.Printf("bootstrap: could not prune spent tokens: %v", err)
		return
	}
	if n > 0 {
		log.Printf("bootstrap: pruned %d spent or expired token(s) older than %s", n, bootstrapTokenRetention)
	}
}

// buildCertRenewals wires background certificate renewal.
func buildCertRenewals(
	cfg *config.Config,
	certIssuer *service.CertIssuer,
	qubeRepo repository.QubeRepository,
	certs *repository.AgentCertRepository,
) *service.CertRenewalMonitor {
	return service.NewCertRenewalMonitor(
		qubeRepo, certs,
		service.NewCertRenewer(certIssuer, certIssuer, certs, certs,
			cfg.Orchestrator.AgentListen, service.DefaultCertRenewalTimeout),
		qubeRepo,
		service.CertRenewalConfig{
			Interval:  time.Duration(cfg.Orchestrator.AgentCertRenewIntervalSeconds) * time.Second,
			Threshold: float64(cfg.Orchestrator.AgentCertRenewThresholdPercent) / 100,
		})
}

// buildBootstrapMonitor wires the sweep that issues first certificates.
func buildBootstrapMonitor(
	cfg *config.Config,
	certIssuer *service.CertIssuer,
	tokens *repository.BootstrapTokenRepository,
	certs *repository.AgentCertRepository,
	qubes repository.QubeRepository,
) *service.BootstrapMonitor {
	return service.NewBootstrapMonitor(qubes, certs,
		buildBootstrapper(cfg, certIssuer, tokens, certs),
		time.Duration(cfg.Orchestrator.AgentBootstrapIntervalSeconds)*time.Second)
}

// buildBootstrapper wires first-certificate issuance.
//
// The console dials a qube that has no identity yet and trades its one-shot
// token for a certificate, so no private key is ever shipped in cloud-init.
// It shares the CA and the certificate registry with renewal, because a
// bootstrapped certificate and a renewed one must be indistinguishable to
// everything downstream — the prober, the registry, the revocation path.
func buildBootstrapper(
	cfg *config.Config,
	certIssuer *service.CertIssuer,
	tokens *repository.BootstrapTokenRepository,
	certs *repository.AgentCertRepository,
) *service.AgentBootstrapper {
	return service.NewAgentBootstrapper(
		certIssuer,
		service.NewBootstrapIssuer(tokens, certIssuer, certs),
		cfg.Orchestrator.AgentListen,
		service.DefaultBootstrapTimeout).WithBootstrapPeerPinProvider(tokens) // first-contact pins
}

// configureTrustedProxies makes c.ClientIP() report the peer address instead of
// a header the caller controls.
//
// gin trusts every proxy by default (0.0.0.0/0 and ::/0), so X-Forwarded-For was
// believed from anyone who sent it. Both consumers of ClientIP are affected and
// both are security-relevant: the rate limiter keys its bucket on it, so an
// unauthenticated caller could take a fresh bucket per request by rotating the
// header, and the audit trail recorded whatever address the caller claimed.
//
// No proxy is trusted because nothing in front of the console rewrites the
// header: it is reached directly on its LAN address, or through the qrexec TCP
// forward, which forwards bytes without adding HTTP headers. A deployment that
// does put an HTTP proxy in front should pass that proxy's address here rather
// than restoring the default.
func configureTrustedProxies(r *gin.Engine) error {
	if err := r.SetTrustedProxies(nil); err != nil {
		return fmt.Errorf("configure trusted proxies: %w", err)
	}
	return nil
}

// setupRouter creates and configures the Gin router.
func setupRouter(cfg *config.Config, deps *Dependencies) *gin.Engine {
	gin.SetMode(cfg.Server.Mode)

	r := gin.New()
	if err := configureTrustedProxies(r); err != nil {
		log.Fatalf("server: %v", err)
	}
	// Metrics wraps Recovery so a panic that Recovery turns into a 500 is
	// recorded as a server error instead of a status-less 200.
	requestMetrics := middleware.NewRequestMetrics()
	r.Use(requestMetrics.Middleware())
	r.Use(gin.Recovery())
	if deps.monitoringHandler != nil {
		deps.monitoringHandler.WithRequestMetrics(requestMetrics)
	}
	r.Use(gin.Logger())
	r.Use(securityHeaders())
	r.Use(corsMiddleware(cfg))

	// Read once and hand the same report to every route that serves it: two
	// readers of the linker stamps could disagree only by drifting apart.
	build := buildinfo.Get()

	// /health is intentionally left unauthenticated for liveness probes.
	r.GET("/health", healthHandler(deps.db, deps.runner, deps.auditTrail, build))
	handler.RegisterRevocations(r, deps.revocations)

	// There is deliberately NO /bootstrap route. The HTTP endpoint that used to
	// hang here required the agent to dial the console — the only thing in the
	// system that would have needed that direction — and stood open,
	// unauthenticated, on the same listener as everything else. Bootstrap now
	// runs over a connection the console makes TO the agent, like renewal and
	// probing (docs/bootstrap-design.md §9.3); the issuance logic lives in
	// service.BootstrapIssuer.

	v1 := r.Group("/api/v1")
	v1.Use(apiMiddleware(cfg, deps.sessions,
		objectZoneResolver{qubes: deps.qubeRepo, jobs: deps.jobRepo},
		deps.auditTrail.recorder)...)
	deps.sessionHandler.RegisterRoutes(v1)
	deps.zoneHandler.RegisterRoutes(v1)
	deps.qubeHandler.RegisterRoutes(v1)
	deps.infraHandler.RegisterRoutes(v1)
	deps.credentialHandler.RegisterRoutes(v1)
	deps.jobHandler.RegisterRoutes(v1)
	deps.billingHandler.RegisterRoutes(v1)
	deps.monitoringHandler.RegisterRoutes(v1)
	deps.settingsHandler.RegisterRoutes(v1)
	deps.desktopAccess.RegisterRoutes(v1)

	v1.GET("/status", statusHandler(deps.db, build))

	registerWebUI(r, cfg)

	return r
}

// apiMiddleware returns the /api/v1 middleware chain in the order the security
// controls depend on.
//
// Audit is FIRST so it wraps every refusal below it: a mutating request turned
// away by authentication (401), rate limiting (429), the method scope rule
// (403) or the zone allowlist (403/404) leaves the same one audit line as a
// request that reached its handler. It reads the subject and zone scope after
// the chain has run, so the identity ScopedAuth resolves is still attributed.
//
// All /api/v1 routes require a valid Bearer token or session when a token is
// configured (the legacy single api_token or the scoped list). When none is
// configured, ScopedAuth is a pass-through and a warning is logged at startup
// (see logSecurityWarnings). RequireControl then enforces the fail-closed
// method rule on top of the resolved scope: GET/HEAD/OPTIONS are open to any
// authenticated scope, every other method needs control. RequireZones runs
// last because it needs the zone restriction ScopedAuth stored.
func apiMiddleware(
	cfg *config.Config,
	sessions *middleware.SessionStore,
	zones middleware.ObjectResolver,
	rec *audit.Recorder,
) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		middleware.Audit(rec),
		middleware.BodyLimit(cfg.Server.MaxBodyBytes),
		middleware.ScopedAuth(cfg.Auth.APIToken, scopedTokens(cfg), sessions),
		middleware.RateLimit(middleware.NewRateLimiter(cfg.Server.RateLimitPerSec, cfg.Server.RateLimitBurst)),
		middleware.RequireControl(),
		middleware.RequireZones(zones),
	}
}

// registerWebUI serves the built frontend from cfg.Server.WebRoot, at the same
// origin as the API.
//
// No-op when WebRoot is empty or missing. A console with no UI still manages the
// fleet through /api/v1; refusing to start because a directory of static files
// is absent would turn a cosmetic gap into an outage.
func registerWebUI(r *gin.Engine, cfg *config.Config) {
	root := cfg.Server.WebRoot
	if root == "" {
		return
	}
	index := filepath.Join(root, "index.html")
	if _, err := os.Stat(index); err != nil {
		log.Printf("web UI disabled: %s not readable: %v", index, err)
		return
	}

	r.Static("/assets", filepath.Join(root, "assets"))
	r.StaticFile("/favicon.ico", filepath.Join(root, "favicon.ico"))
	r.GET("/", func(c *gin.Context) { c.File(index) })

	// SPA fallback: the frontend routes client-side, so a reload on /qubes must
	// return index.html rather than 404.
	//
	// The API prefixes are excluded deliberately. Without this, an unknown
	// /api/v1 path would return 200 and a page of HTML, and a caller expecting
	// JSON gets a parse error somewhere far from the wrong URL that caused it —
	// including the frontend's own client, which would report the console as
	// broken rather than the request as misspelled.
	r.NoRoute(func(c *gin.Context) {
		p := c.Request.URL.Path
		if strings.HasPrefix(p, "/api/") || p == "/health" {
			c.JSON(http.StatusNotFound, gin.H{"code": http.StatusNotFound, "error": "Not Found"})
			return
		}
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.JSON(http.StatusNotFound, gin.H{"code": http.StatusNotFound, "error": "Not Found"})
			return
		}
		c.File(index)
	})

	log.Printf("web UI served from %s", root)
}

// corsMiddleware adds CORS headers based on configuration.
func corsMiddleware(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")
		// The response varies by Origin, so shared caches must key on it; without
		// this one client's allowed response can be served to another origin.
		c.Header("Vary", "Origin")

		allowedOrigin := getAllowedOrigin(origin, cfg.CORS.AllowedOrigins)
		if allowedOrigin != "" {
			c.Header("Access-Control-Allow-Origin", allowedOrigin)
			c.Header("Access-Control-Allow-Methods", strings.Join(cfg.CORS.AllowedMethods, ", "))
			c.Header("Access-Control-Allow-Headers", strings.Join(cfg.CORS.AllowedHeaders, ", "))
			// Per the CORS spec, "Allow-Credentials: true" MUST NOT be combined
			// with a wildcard origin. Only advertise credentials support when a
			// specific origin is echoed back.
			if allowedOrigin != "*" {
				c.Header("Access-Control-Allow-Credentials", "true")
			}
		}

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// securityHeaders sets conservative response headers for the API and the served
// UI. HSTS is only set over TLS: sending it on plain HTTP is ignored by browsers
// and misleading in logs.
func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "no-referrer")
		// The SPA is same-origin and loads only its own bundle; inline styles are
		// allowed because Svelte can emit them, inline scripts are not.
		c.Header("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; "+
				"base-uri 'self'; form-action 'self'")
		if c.Request.TLS != nil {
			c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		c.Next()
	}
}

// getAllowedOrigin checks if the origin is allowed and returns appropriate value.
func getAllowedOrigin(origin string, allowedOrigins []string) string {
	for _, allowed := range allowedOrigins {
		if allowed == "*" {
			return "*"
		}
		if allowed == origin {
			return origin
		}
	}
	// A disallowed origin gets NO Access-Control-Allow-Origin. Echoing the first
	// configured origin (the old behavior) tells the browser a cross-origin
	// response came from a site it did not, which is worse than sending nothing.
	return ""
}

// Health states reported by /health. Only "unhealthy" is a failure — and
// "disabled" is not one at all: with orchestration off there is no worker to be
// late, and operations run inline by design.
const (
	statusHealthy   = "healthy"
	statusUnhealthy = "unhealthy"

	dbConnected    = "connected"
	dbDisconnected = "disconnected"

	dispatcherAlive    = "alive"
	dispatcherStale    = "stale"
	dispatcherDisabled = "disabled"
)

// healthWorker is the worker/queue section of the /health body.
type healthWorker struct {
	// Dispatcher is whether the job worker reported for duty recently.
	Dispatcher string `json:"dispatcher"`
	// Queued and Running describe the queue. Informational: with a finite worker
	// pool a legitimately queued job can wait a long time, so neither is a
	// failure signal.
	Queued  int `json:"queued"`
	Running int `json:"running"`
}

// healthBody is the body of GET /health. It has the same shape whether or not
// the console is healthy, so a probe never parses two schemas.
//
// The four build fields are what an operator compares between a running service
// and a release artifact (`--version` reports the same values, same names).
// They are additive: `version` stayed a string, because the frontend
// (console/frontend/src/lib/types.ts) and the compose liveness probe already
// read this body. `unknown` in any of them means the binary was built without
// the linker stamps — see internal/buildinfo.
type healthBody struct {
	Status    string              `json:"status"`
	Database  string              `json:"database"`
	Worker    healthWorker        `json:"worker"`
	Version   string              `json:"version"`
	Revision  string              `json:"revision"`
	BuildTime string              `json:"build_time"`
	Tree      buildinfo.TreeState `json:"tree"`

	// AuditTrail is whether the persisted audit trail is keeping up ("ok",
	// "degraded", "disabled"). Informational like Queued/Running: the log
	// lines are written either way, so it never turns the probe red.
	AuditTrail string `json:"audit_trail"`
}

// healthHandler returns a health check endpoint handler.
//
// It is the docker-compose liveness probe and the criterion
// docs/disaster-recovery.md uses before trusting a restored database, so it has
// to be able to go red for the failures that actually stop the console working:
// the database cannot be written (a Ping cannot see that — see
// database.HealthCheck) and the job dispatcher is gone, which leaves queued work
// never running while the process answers every request.
//
// The failure detail stops at the status words: /health is unauthenticated so a
// probe needs no token, and the underlying errors carry filesystem paths.
//
// The probe is throttled (see healthProbe): the route cannot require a token, so
// anyone who can reach the port can ask for a database write, and those writes
// take SQLite's single writer lock away from real job traffic.
//
// build is a parameter rather than a call to buildinfo.Get here so the build
// report is testable at the wire level, and so this route and /status cannot
// report two different builds.
func healthHandler(db *database.DB, runner *orchestrator.Runner, trail auditTrail, build buildinfo.Info) gin.HandlerFunc {
	probe := newHealthProbe(db.HealthCheck, healthProbeInterval, time.Now)
	return func(c *gin.Context) {
		body := healthBody{
			Status:    statusHealthy,
			Database:  dbConnected,
			Worker:    reportWorker(runner),
			Version:   build.Version,
			Revision:  build.Revision,
			BuildTime: build.BuildTime,
			Tree:      build.Tree,

			AuditTrail: trail.health(),
		}
		if err := probe.check(c.Request.Context()); err != nil {
			body.Status, body.Database = statusUnhealthy, dbDisconnected
		}
		if body.Worker.Dispatcher == dispatcherStale {
			body.Status = statusUnhealthy
		}

		code := http.StatusOK
		if body.Status != statusHealthy {
			code = http.StatusServiceUnavailable
		}
		c.JSON(code, body)
	}
}

// reportWorker maps the runner's liveness snapshot onto the response body. A nil
// runner means orchestration is disabled, which is a configuration, not an
// outage, so it must not make the endpoint red.
func reportWorker(runner *orchestrator.Runner) healthWorker {
	h := runner.Health()
	if !h.Enabled {
		return healthWorker{Dispatcher: dispatcherDisabled}
	}
	state := dispatcherStale
	if h.DispatcherAlive {
		state = dispatcherAlive
	}
	return healthWorker{Dispatcher: state, Queued: h.Queued, Running: h.Running}
}

// healthProbeInterval bounds how often /health may write to the database.
//
// Shorter than any sane probe interval (docker-compose polls every 5s), so a
// probe still sees a fresh write in practice; long enough that a stream of
// requests — from a broken monitor or from someone who can reach an
// unauthenticated port — cannot turn into a stream of write transactions
// competing with job traffic for SQLite's single writer lock.
const healthProbeInterval = 2 * time.Second

// healthProbe runs the database probe at most once per interval, and never
// caches a failure.
//
// The cost of throttling is the staleness it buys: a database that stops being
// writable is noticed on the next probe after the window, not on the next
// request. That is bounded by the interval and far below docker-compose's own
// restart threshold.
//
// Only success is cached: a database that stops being writable must go red as
// soon as a probe sees it, rather than after the window expires, and caching a
// failure would hide the recovery just as badly.
type healthProbe struct {
	mu       sync.Mutex
	probe    func(context.Context) error
	interval time.Duration
	now      func() time.Time
	lastOK   time.Time
}

func newHealthProbe(probe func(context.Context) error, interval time.Duration, now func() time.Time) *healthProbe {
	return &healthProbe{probe: probe, interval: interval, now: now}
}

// check probes if the last success has aged out, and returns the probe's error
// otherwise. The mutex is held across the probe so a burst of concurrent
// requests produces one write, not one each.
func (p *healthProbe) check(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.lastOK.IsZero() && p.now().Sub(p.lastOK) < p.interval {
		return nil
	}
	if err := p.probe(ctx); err != nil {
		p.lastOK = time.Time{}
		return err
	}
	p.lastOK = p.now()
	return nil
}

// statusHandler returns system status information.
//
// The version is the same stamped string /health reports, for the same reason:
// a status route that answered from a different source would be the second
// source of truth this change exists to remove.
func statusHandler(_ *database.DB, build buildinfo.Info) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"version": build.Version,
			"name":    appName,
		})
	}
}

// runServer starts the HTTP/HTTPS server with graceful shutdown support.
func runServer(cfg *config.Config, handler http.Handler) {
	srv := &http.Server{
		Addr:         cfg.Address(),
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	pprofServer, _, err := startPprofServer(cfg)
	if err != nil {
		// Profiling is diagnostic: a busy port must not take down the console.
		log.Printf("Profiling disabled: %v", err)
	}

	go func() {
		if cfg.IsTLSEnabled() {
			log.Printf("Server listening on https://%s", cfg.Address())
			if err := srv.ListenAndServeTLS(
				cfg.Server.TLS.CertFile,
				cfg.Server.TLS.KeyFile,
			); err != nil && err != http.ErrServerClosed {
				log.Fatalf("Server error: %v", err)
			}
		} else {
			log.Printf("Server listening on http://%s", cfg.Address())
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("Server error: %v", err)
			}
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")

	shutdownPprof(pprofServer)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("Server forced to shutdown: %v", err)
	}

	log.Println("Server stopped")
}

// objectZoneResolver answers "which zone owns this object" for the zone
// middleware. A missing object is not an error: the middleware answers 404 for
// both missing and foreign objects so a restricted caller cannot probe which
// IDs exist.
type objectZoneResolver struct {
	qubes repository.QubeRepository
	jobs  *repository.JobRepository
}

func (r objectZoneResolver) ZoneOfQube(ctx context.Context, qubeID string) (string, bool, error) {
	if r.qubes == nil || qubeID == "" {
		return "", false, nil
	}
	qube, err := r.qubes.GetByID(ctx, qubeID)
	if errors.Is(err, repository.ErrQubeNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return qube.ZoneID, true, nil
}

func (r objectZoneResolver) ZoneOfJob(ctx context.Context, jobID string) (string, bool, error) {
	if r.jobs == nil || jobID == "" {
		return "", false, nil
	}
	job, err := r.jobs.GetByID(ctx, jobID)
	if errors.Is(err, repository.ErrJobNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return r.ZoneOfQube(ctx, job.QubeID)
}

// logStartupWarnings logs everything about the loaded configuration that is
// allowed to start but should not go unnoticed: the insecure settings first,
// then agent grants that are valid but inert (a path allowlist whose qrexec
// service the agents may not run, so it grants nothing in the guest).
func logStartupWarnings(cfg *config.Config) {
	logSecurityWarnings(cfg)
	for _, w := range cfg.AgentGrantWarnings() {
		log.Printf("WARNING: agent grants: %s", w)
	}
}
