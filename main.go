package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	sentry "github.com/getsentry/sentry-go"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Skookum-Infotech/go-rag/provider/ollama"
	"github.com/Skookum-Infotech/go-rag/provider/tei"

	"stonesuite-backend/agentaction"
	"stonesuite-backend/aisettings"
	"stonesuite-backend/automation"
	"stonesuite-backend/config"
	"stonesuite-backend/controllers"
	"stonesuite-backend/database"
	"stonesuite-backend/docextractjob"
	"stonesuite-backend/docpdf"
	"stonesuite-backend/domainevent"
	"stonesuite-backend/estimate"
	"stonesuite-backend/hubspot"
	"stonesuite-backend/importer"
	"stonesuite-backend/invoice"
	"stonesuite-backend/jobqueue"
	"stonesuite-backend/logship"
	"stonesuite-backend/malware"
	"stonesuite-backend/metrics"
	"stonesuite-backend/middleware"
	"stonesuite-backend/models"
	"stonesuite-backend/portal"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/proposedentity"
	"stonesuite-backend/provisioning"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/quickbooks"
	"stonesuite-backend/quote"
	"stonesuite-backend/ramp"
	"stonesuite-backend/recordemail"
	"stonesuite-backend/salesforce"
	"stonesuite-backend/salesorder"
	"stonesuite-backend/secret"
	"stonesuite-backend/services"
	"stonesuite-backend/square"
	"stonesuite-backend/storage"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
	"stonesuite-backend/usage"
	"stonesuite-backend/vendorbill"
	"stonesuite-backend/vendorcredit"
	"stonesuite-backend/vendorpayment"
	"stonesuite-backend/vendors"
	"stonesuite-backend/workflow"
)

// corsAllowedHeaders lists the request headers a browser may send cross-origin.
// Idempotency-Key must stay here: without it the preflight for a replay-safe
// settlement call is rejected and the browser never sends the request.
const corsAllowedHeaders = "Content-Type, Authorization, X-CSRF-Token, Idempotency-Key"

func main() {
	// 1. Load Configurations and fail fast on insecure/invalid config.
	config.Load()
	if err := config.AppConfig.Validate(); err != nil {
		log.Fatalf("CRITICAL ERROR: %v", err)
	}

	// Graceful shutdown context: SIGTERM or Ctrl-C cancels this context. All
	// background goroutines (rate-limiter eviction, log shipper, etc.) derive
	// their lifetime from it. Created first so they can all share it.
	shutdownCtx, stopSignal := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	// Structured JSON logging: one machine-parseable line per event. slog.Default()
	// is used by the request logger, panic-recovery, and security-event middleware.
	logLevel := slog.LevelInfo
	if !config.AppConfig.IsProduction() {
		logLevel = slog.LevelDebug
	}
	// Optional log shipping (U4): when AXIOM_TOKEN+AXIOM_DATASET are set, logs go
	// to Axiom in addition to stdout — no shipper VM, so scale-to-zero is intact.
	var logDst io.Writer = os.Stdout
	shipper := logship.New(config.AppConfig.AxiomToken, config.AppConfig.AxiomDataset)
	if shipper != nil {
		shipper.Start(shutdownCtx)
		logDst = io.MultiWriter(os.Stdout, shipper)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logDst, &slog.HandlerOptions{Level: logLevel})))
	if shipper != nil {
		slog.Info("log shipping enabled", slog.String("sink", "axiom"))
	}

	// Error tracking (optional): when SENTRY_DSN is set, panics recovered by
	// middleware.Recover are reported to Sentry. No-op when unset.
	if dsn := config.AppConfig.SentryDSN; dsn != "" {
		if err := sentry.Init(sentry.ClientOptions{
			Dsn:         dsn,
			Environment: config.AppConfig.Environment,
		}); err != nil {
			slog.Warn("sentry init failed", slog.String("error", err.Error()))
		} else {
			slog.Info("sentry error tracking enabled")
			// Flush buffered events on shutdown.
			defer sentry.Flush(2 * time.Second)
		}
	}

	// readyCheck backs the /readyz probe. Set once the control plane is up so
	// readiness reflects database reachability; nil means "process up" only.
	var readyCheck func(context.Context) error

	// Auth rate limiter: per-IP brute-force guard for unauthenticated endpoints
	// (login, password reset, activation). Token bucket: 10 immediate attempts,
	// then refills at 1 every 5s (~12/min sustained) per client IP.
	authRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.2, 10)
	// Refresh gets its own, looser bucket: it is called automatically by every
	// open tab, so sharing the login bucket let one busy office (many users
	// behind one NAT IP) exhaust it and lock its own users out of login too.
	refreshRateLimiter := middleware.NewRateLimiter(shutdownCtx, 1, 30)

	// 2. Initialize the multi-tenant control plane (required).
	// When CONTROL_PLANE_DB_URL is set, requests can be resolved to a tenant and
	// routed to that tenant's isolated database. Until then, legacy routes work
	// unchanged so existing functionality is not disrupted during the migration.
	var resolver *tenancy.Resolver
	// sessionGuard refuses requests from sessions another sign-in replaced
	// (single active session per licensed user); nil without a control plane.
	var sessionGuard *tenancy.SessionGuard
	// migrationGate 503s requests for tenants still migrating at boot; bootStale
	// is that set; ragRescan is signalled (non-blocking) as each tenant finishes.
	migrationGate := tenancy.NewMigrationGate()
	var bootStale []tenancy.Tenant
	ragRescan := make(chan struct{}, 1)
	var tenantOps *controllers.TenantOps
	var userOps *controllers.UserOps
	var portalAuthOps *controllers.PortalAuthOps
	var portalAccessOps *controllers.PortalAccessOps
	var crmAdminOps *controllers.CRMAdminOps
	var customerAuthOps *controllers.CustomerAuthOps
	var provisioner *provisioning.Provisioner
	var importWorker *importer.Worker
	var docExtractWorker *docextractjob.Worker
	var tenantRouter *tenancy.Router // also used below by importWorker construction, outside this block
	var jobQueue *jobqueue.Queue     // also used below by importWorker construction, outside this block
	var cpPool *pgxpool.Pool         // control-plane pool; used by AIOps for cp_rag_chunks
	var cp *tenancy.ControlPlane     // control-plane handle; also used by AIOps for the reindex-help platform-admin check
	var cipher *secret.Cipher        // field-level secret cipher; also used by SSOOps to encrypt client secrets
	var ollamaLifecycle *services.OllamaLifecycle
	// usageRecorder meters per-tenant LLM tokens; flushed on shutdown.
	var usageRecorder *usage.Recorder
	// qboAutoSync syncs QuickBooks customers shortly after an approval; stopped at shutdown.
	var qboAutoSync *quickbooks.AutoSyncTrigger
	// hsAutoSync pushes leads, prospects and customers to HubSpot shortly after they
	// change; stopped at shutdown.
	var hsAutoSync *hubspot.AutoSyncTrigger
	// sfAutoSync pushes leads, prospects and customers to Salesforce shortly after
	// they change; stopped at shutdown.
	var sfAutoSync *salesforce.AutoSyncTrigger
	// rampAutoSync syncs vendor bills with Ramp shortly after they change; stopped at shutdown.
	var rampAutoSync *ramp.AutoSyncTrigger
	// stripeAutoSync keeps invoice pay links matching what is owed; stopped at shutdown.
	var stripeAutoSync *stripe.AutoSyncTrigger
	// requestMeter aggregates per-tenant request counts hourly; nil without a control plane.
	var requestMeter *usage.RequestMeter
	// aiToggler implements controllers.PlatformToggleListener: it owns the
	// shared Ollama Machine's start/stop + lease-renew lifecycle and the RAG
	// index catch-up nudge on every platform AI-switch flip, including the
	// one this boot sequence performs below. Always constructed (nil
	// lifecycle/lease/waker when Ollama lifecycle control isn't configured)
	// so aiOps.WithPlatformToggleListener always has a receiver.
	var aiToggler *aiPlatformToggler
	// aiSettingsCache is the single platform+tenant AI-toggle cache shared by
	// every RAG index worker/maintenance loop (rag_indexing.go) — one 30s-TTL
	// cache passed to every tenant's goroutines, not one per tenant and not a
	// package-level global.
	aiSettingsCache := aisettings.NewCache(nil)
	// indexCoordinator lets a tenant's AI switch turning back on (or the
	// platform switch, in a later step) nudge that tenant's RAG index
	// maintenance loop to catch up immediately instead of waiting out
	// ragMaintenanceInterval. Registered per tenant by startRAGIndexing;
	// always constructed (even if RAG indexing itself never starts) so
	// AIOps.WithCatchUpNotifier below always has a non-nil receiver.
	indexCoordinator := NewIndexCoordinator()
	if config.AppConfig.ControlPlaneDBURL != "" {
		var err error
		cp, err = tenancy.NewControlPlaneWithTimeouts(context.Background(), config.AppConfig.ControlPlaneDBURL, dbSessionTimeouts())
		if err != nil {
			log.Fatalf("CRITICAL ERROR: Failed to initialize control plane: %v", err)
		}
		cpPool = cp.Pool()

		// Readiness now reflects control-plane DB reachability.
		readyCheck = func(ctx context.Context) error { return cp.Pool().Ping(ctx) }

		// Auto-apply control-plane migrations on every startup (idempotent).
		// This creates tenants/identities/invites/etc. tables on a fresh Neon DB
		// and applies any new migrations on subsequent deploys.
		if err := database.ApplyControlPlaneMigrations(context.Background(), cp.Pool()); err != nil {
			log.Fatalf("CRITICAL ERROR: control-plane migrations failed: %v", err)
		}
		log.Println("Control-plane migrations: ok")

		// First-boot: if PLATFORM_ADMIN_EMAIL is set and no owner exists, create
		// the owner tenant + identity and print a one-time setup token to stdout.
		seedPlatformOwner(context.Background(), cp)

		// Secret cipher (optional): when configured, tenant DSNs are encrypted
		// at rest and decrypted on use; otherwise DSNs are stored in plaintext (dev).
		var dsnResolver tenancy.DSNResolver
		if config.AppConfig.SecretEncryptionKey != "" {
			cipher, err = secret.New(config.AppConfig.SecretEncryptionKey)
			if err != nil {
				log.Fatalf("CRITICAL ERROR: invalid SECRET_ENCRYPTION_KEY: %v", err)
			}
			dsnResolver = func(_ context.Context, t *tenancy.Tenant) (string, error) {
				return cipher.Decrypt(t.DBConnectionRef)
			}
			log.Println("Tenant DSN encryption: enabled.")
		} else {
			log.Println("Tenant DSN encryption: disabled (plaintext DSNs — development only).")
		}
		tenantRouter = tenancy.NewRouterWithTimeouts(dsnResolver, dbSessionTimeouts()) // nil resolver -> PlainDSNResolver
		sessionGuard = tenancy.NewSessionGuard(cp)
		// Staff tokens without a session id predate the single-session
		// release; refuse any issued after sessions began plus a margin
		// longer than any access token's lifetime.
		epochCtx, cancelEpoch := context.WithTimeout(context.Background(), legacyCutoffLookupTimeout)
		if epoch, err := cp.SessionsEpoch(epochCtx); err != nil {
			slog.Warn("session guard: no legacy-token cutoff", "error", err)
		} else {
			sessionGuard.WithLegacyCutoff(epoch.Add(legacyTokenCutoffMargin))
		}
		cancelEpoch()
		resolver = tenancy.NewResolver(cp, tenantRouter).WithMigrationGate(migrationGate).
			WithSessionGuard(sessionGuard)

		// Durable job queue (async_jobs table): backs tenant provisioning and
		// future long-running work (e.g. workflow transition actions).
		jobQueue = jobqueue.New(cp.Pool())

		// Per-tenant token metering: every chat client (usage.MeteredLLM) and
		// tenant embedder (usage.MeteredEmbedder) reports here, and the totals
		// reach the Subscription page. Started before the index workers use it.
		usageRecorder = usage.NewRecorder(usage.NewStore(cp.Pool()), usage.DefaultRecorderBuffer)
		usageRecorder.Start()

		// Cloudflare client — shared by provisioner and admin repair endpoints.
		cfClient := storage.NewCFClient(config.AppConfig.CloudflareAccountID, config.AppConfig.CloudflareAPIToken, config.AppConfig.R2HTTPTimeout)
		if cfClient.IsConfigured() {
			log.Println("R2 per-tenant buckets: Cloudflare API configured.")
		}
		corsOrigins := []string{}
		for _, o := range strings.Split(config.AppConfig.CorsOrigin, ",") {
			if o = strings.TrimSpace(o); o != "" {
				corsOrigins = append(corsOrigins, o)
			}
		}

		// Provisioner (optional): requires an admin DSN to create tenant databases.
		if config.AppConfig.ProvisionAdminDBURL != "" {
			provider, perr := provisioning.NewSQLProvider(config.AppConfig.ProvisionAdminDBURL)
			if perr != nil {
				log.Fatalf("CRITICAL ERROR: invalid PROVISION_ADMIN_DB_URL: %v", perr)
			}
			provisioner = provisioning.New(cp, provider, cipher, jobQueue)
			provisioner.WithCFClient(cfClient, corsOrigins)
			provisioner.Start(2)
			log.Println("Tenant provisioner started (2 workers, durable queue).")

			// Self-heal: the platform owner is a first-class tenant too. If its
			// workspace database was never provisioned (e.g. the owner was seeded
			// by hand), provision it now so platform admins get a working
			// workspace (workflows/roles) like any tenant.
			ensureOwnerWorkspace(context.Background(), cp, provisioner)

			// Boot migrations: tenants whose schema hash is stale (or whose
			// migration_status is stuck) are gated with a 503 and migrated in the
			// background after the HTTP server starts listening, so cold start
			// never waits on tenant DBs. RAG workers started below tolerate a
			// tenant that has not yet picked up new tables (e.g. rag_index_queue);
			// they are re-scanned via ragRescan as each tenant finishes.
			var serr error
			bootStale, serr = staleTenants(context.Background(), cp, migrationGate)
			if serr != nil {
				log.Printf("boot-migrate: %v", serr)
			}

			// Ollama box lifecycle: started on demand by the waker (never at boot,
			// it is too expensive to run unused), stopped by its own idle timeout
			// and on graceful shutdown below. Skipped entirely if unconfigured
			// (e.g. local dev).
			//
			// The platform AI switch gates whether Ollama may start at all: read
			// once here (defaulting to enabled on a read failure, same as
			// aisettings.PlatformEnabled's own missing-row default) and drive
			// boot through the same aiPlatformToggler.OnPlatformToggle path a
			// later runtime PUT /api/platform/ai/settings uses, so there is
			// exactly one place that knows how to start vs. stop this box.
			if config.AppConfig.FlyOllamaAPIToken != "" {
				ollamaLifecycle = services.NewOllamaLifecycle(config.AppConfig.FlyOllamaAppName, config.AppConfig.FlyOllamaAPIToken)
				lease := services.NewOllamaLease(ollamaLifecycle, config.AppConfig.AppName)
				waker := services.NewOllamaWaker(ollamaLifecycle, config.AppConfig.OllamaBaseURL)
				aiToggler = newAIPlatformToggler(ollamaLifecycle, lease, waker, indexCoordinator, cp.Pool(), shutdownCtx)

				platformAIEnabled, perr := aisettings.PlatformEnabled(context.Background(), cp.Pool())
				if perr != nil {
					log.Printf("ai-platform-toggle: failed to read platform AI switch at boot, defaulting to enabled: %v", perr)
					platformAIEnabled = true
				}
				if platformAIEnabled {
					go aiToggler.OnPlatformToggle(context.Background(), true)
				} else {
					waker.SetEnabled(false)
					log.Println("AI assistant disabled by platform switch; Ollama not started")
				}
			} else {
				// No Fly Ollama lifecycle configured (local dev, or an
				// always-on embedder box) — there is no warmup step to hang
				// this off, so sync at boot directly. Best-effort: a slow or
				// unreachable local embedder must not block or crash boot.
				aiToggler = newAIPlatformToggler(nil, nil, nil, indexCoordinator, cp.Pool(), shutdownCtx)
				aiToggler.startHelpSync(shutdownCtx)
			}

			// RAG index workers: one per active tenant, draining rag_index_queue
			// on a ticker so record writes become fresh vectors within seconds
			// (see ai/index.Worker). Tied to shutdownCtx since these are
			// long-running loops that must stop on server shutdown.
			workflow.RegisterAuditObserver(ragAuditObserver)
			go startRAGIndexing(shutdownCtx, cp, tenantRouter, aiSettingsCache, indexCoordinator, migrationGate, (<-chan struct{})(ragRescan), usageRecorder)
		} else {
			log.Println("Note: PROVISION_ADMIN_DB_URL not set — tenant provisioning disabled.")
		}

		tenantOps = controllers.NewTenantOps(cp, provisioner, tenantRouter, jobQueue).
			WithCFClient(cfClient, corsOrigins).WithSessionGuard(sessionGuard)
		userOps = controllers.NewUserOps(cp, tenantRouter)
		portalAuthOps = controllers.NewPortalAuthOps(cp, tenantRouter)
		portalAccessOps = controllers.NewPortalAccessOps(cp, tenantRouter)
		crmAdminOps = controllers.NewCRMAdminOps(cp)
		customerAuthOps = controllers.NewCustomerAuthOps(cp, tenantRouter)
		log.Println("Multi-tenant control plane initialized.")
	} else {
		log.Fatalf("CRITICAL ERROR: CONTROL_PLANE_DB_URL is required (the legacy single-tenant backend has been removed).")
	}

	// 3. Setup HTTP Routing
	mux := http.NewServeMux()

	// Root API Info Route
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(models.APIResponse{Success: false, Message: "Method not allowed"})
			return
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
			Version string `json:"version"`
		}{
			Success: true,
			Message: "Welcome to the StoneSuite Go Authentication Backend API.",
			Version: "1.0.0",
		})
	})

	// Observability probes (U1/U2). Liveness never touches the DB; readiness
	// pings the control-plane pool; metrics is the Prometheus scrape target.
	health := controllers.NewHealthOps(readyCheck)
	mux.HandleFunc("GET /api/healthz", health.Healthz)
	mux.HandleFunc("GET /api/readyz", health.Readyz)
	mux.HandleFunc("GET "+services.EmailLogoPath, services.EmailLogoHandler)
	mux.HandleFunc(services.EmailIconRoute, services.EmailIconHandler)

	// /api/metrics — Prometheus exposition. Optionally bearer-token protected
	// (METRICS_TOKEN); Fly's built-in Prometheus scrapes this for free.
	metricsHandler := metrics.Handler()
	if tok := config.AppConfig.MetricsToken; tok != "" {
		inner := metricsHandler
		metricsHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+tok)) != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			inner.ServeHTTP(w, r)
		})
	}
	mux.Handle("GET /api/metrics", metricsHandler)

	// QuickBooks Online (Configuration -> Integrations). Tokens are stored encrypted
	// with the secret cipher; connecting fails closed without it. Built before the
	// tenant blocks because both the routes and the automation tick use it.
	qboService := quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{
		ClientID:     config.AppConfig.QBOClientID,
		ClientSecret: config.AppConfig.QBOClientSecret,
		Environment:  config.AppConfig.QBOEnvironment,
		RedirectURI:  config.AppConfig.QBORedirectURI,
		// Empty until the Intuit app's webhook is set up; the route then answers
		// 503 and QuickBooks changes wait for the next sync.
		WebhookVerifierToken: config.AppConfig.QBOWebhookVerifierToken,
	}), cipher)
	qboAutoSync = quickbooks.NewAutoSyncTrigger(qboService)

	// HubSpot (Configuration -> Integrations). Same token handling as QuickBooks:
	// stored encrypted with the secret cipher, connecting fails closed without it.
	hubspotService := hubspot.NewService(hubspot.NewClient(hubspot.Config{
		ClientID:     config.AppConfig.HubSpotClientID,
		ClientSecret: config.AppConfig.HubSpotClientSecret,
		RedirectURI:  config.AppConfig.HubSpotRedirectURI,
	}), cipher)
	hsAutoSync = hubspot.NewAutoSyncTrigger(hubspotService)

	// Salesforce (Configuration -> Integrations). Same token handling as
	// HubSpot/QuickBooks: stored encrypted with the secret cipher, connecting
	// fails closed without it. The External Client App is created by hand in
	// each org (Setup > External Client App Manager), not uploaded like HubSpot's.
	salesforceService := salesforce.NewService(salesforce.NewClient(salesforce.Config{
		ClientID:     config.AppConfig.SalesforceClientID,
		ClientSecret: config.AppConfig.SalesforceClientSecret,
		RedirectURI:  config.AppConfig.SalesforceRedirectURI,
		LoginURL:     config.AppConfig.SalesforceLoginURL,
	}), cipher)
	sfAutoSync = salesforce.NewAutoSyncTrigger(salesforceService)
	// An edit pulled from any of them goes on to the others like one made here:
	// Salesforce and HubSpot tell QuickBooks about customers and each other about
	// every lead, prospect and customer; QuickBooks tells both about customers.
	salesforceService.WithPulledHooks(qboAutoSync.Trigger, hsAutoSync.Trigger)
	hubspotService.WithPulledHooks(qboAutoSync.Trigger, sfAutoSync.Trigger)
	qboService.WithCustomerPulledHook(triggerBoth(hsAutoSync.Trigger, sfAutoSync.Trigger))
	// (hooks are set once at boot, before any request or scheduled sync runs)

	// Ramp (Configuration -> Integrations): accounts payable. Same token handling as
	// the others. The app is created by hand in Ramp's Developer Console.
	rampService := ramp.NewService(ramp.NewClient(ramp.Config{
		ClientID:     config.AppConfig.RampClientID,
		ClientSecret: config.AppConfig.RampClientSecret,
		RedirectURI:  config.AppConfig.RampRedirectURI,
		Environment:  config.AppConfig.RampEnvironment,
		// Ramp posts events here; a localhost address means no webhook (Sync now only).
		WebhookBaseURL: config.AppConfig.RampWebhookBaseURL,
	}), cipher)
	rampAutoSync = ramp.NewAutoSyncTrigger(rampService)

	// Stripe (Configuration -> Integrations): pay-online links on invoices. Each tenant
	// enters their own keys in the app; the server needs only the secret cipher and
	// its own public address, which Stripe posts payment events to.
	stripeService := stripe.NewService(stripe.NewClient(stripe.Config{
		WebhookBaseURL: config.AppConfig.APIBaseURL,
		AppBaseURL:     config.AppConfig.FrontendURL,
	}), cipher)
	// Square: the same, in the tenant's own Square account. A tenant may have both.
	squareService := square.NewService(square.NewClient(square.Config{
		WebhookBaseURL: config.AppConfig.APIBaseURL,
		AppBaseURL:     config.AppConfig.FrontendURL,
	}), cipher)
	// One trigger keeps every provider's links matching what is owed, so a payment through
	// one retires the invoice's link at the other.
	stripeAutoSync = stripe.NewAutoSyncTriggerFor(func(ctx context.Context, pool *pgxpool.Pool) error {
		return errors.Join(stripeService.SyncPending(ctx, pool), squareService.SyncPending(ctx, pool))
	})
	// What changes an invoice's balance: QuickBooks pushes it, Stripe re-prices its link.
	moneyChanged := func(pool *pgxpool.Pool) {
		qboAutoSync.Trigger(pool)
		stripeAutoSync.Trigger(pool)
	}

	// Multi-tenant routes (the control plane is always configured at this point).
	if tenantOps != nil {
		// Internal: date-triggered automation (scheduled vendor payments, ...).
		// Called by a Cloudflare Cron Trigger once a day (14:00 UTC), which also wakes the
		// scale-to-zero machine. HMAC-signed (AUTOMATION_TICK_SECRET; route 404s
		// while unset), no JWT/TenantResolver — it fans out across tenants itself.
		// Its own per-IP limiter so it never shares a bucket with login traffic.
		// Validate() already rejected an invalid zone; "" leaves nil (UTC).
		var automationTZ *time.Location
		if tz := config.AppConfig.AutomationDefaultTimezone; tz != "" {
			automationTZ, _ = time.LoadLocation(tz)
		}
		automationRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.1, 5)
		// Platform-wide on/off (default off): the tick re-checks it here as a
		// backstop; the Worker normally never calls while it is off (KV mirror).
		automationSwitch := automation.NewPlatformStore(cp.Pool())
		automationKV := automation.NewKVMirror(config.AppConfig.CloudflareAccountID,
			config.AppConfig.AutomationKVAPIToken, config.AppConfig.AutomationKVNamespaceID)
		// No domain-event consumers are registered yet (ships dark); future
		// features call domainEvents.Register at boot, before the first tick.
		domainEvents := domainevent.NewRegistry()
		automationDeps := automation.Deps{Send: automation.NotifySender{}, LinkURL: controllers.DocLinkURL, Events: domainEvents, QuickBooks: qboService, HubSpot: hubspotService, Salesforce: salesforceService, Ramp: rampService}
		if cp != nil {
			automationDeps.Portal = automation.ControlPlanePortalLookup(cp)
		}
		automationOps := controllers.NewAutomationOps(
			automation.NewRunner(cp, tenantRouter, automationTZ, automation.DefaultJobs(automationDeps)...),
			automationSwitch, automationKV,
			config.AppConfig.AutomationTickSecret)
		automationPlatformOps := controllers.NewAutomationPlatformOps(cp, automationSwitch, automationKV,
			config.AppConfig.IsProduction())
		mux.Handle("GET /api/platform/automation", middleware.RequireAuth(http.HandlerFunc(automationPlatformOps.Get)))
		mux.Handle("PUT /api/platform/automation", middleware.RequireAuth(http.HandlerFunc(automationPlatformOps.Update)))
		// Platform admin: latest stonesuite-watchdog snapshot (Neon usage, Fly
		// crashes/awake time, website checks). Reads Cloudflare KV only.
		systemHealthOps := controllers.NewSystemHealthPlatformOps(cp, automationKV)
		mux.Handle("GET /api/platform/system-health", middleware.RequireAuth(http.HandlerFunc(systemHealthOps.Get)))
		// Platform-admin tenant usage (control-plane reads only, no tenant chain).
		platformUsageOps := controllers.NewPlatformUsageOps(cp, usage.NewFleetStore(cp.Pool()), time.Now)
		mux.Handle("GET /api/platform/usage/overview", middleware.RequireAuth(http.HandlerFunc(platformUsageOps.Overview)))
		mux.Handle("GET /api/platform/usage/watchlist", middleware.RequireAuth(http.HandlerFunc(platformUsageOps.Watchlist)))
		mux.Handle("GET /api/platform/usage/tenants/{tenantId}", middleware.RequireAuth(http.HandlerFunc(platformUsageOps.TenantDetail)))
		mux.Handle("POST /api/platform/usage/alerts/{alertId}/ack", middleware.RequireAuth(http.HandlerFunc(platformUsageOps.Ack)))
		mux.Handle("POST /api/internal/automation/tick", automationRateLimiter.PerIPFunc(automationOps.Tick))
		// Public: tenant-scoped login + password recovery. All credential-checking
		// endpoints sit behind the per-IP rate limiter to blunt brute-force and
		// credential-stuffing attacks (no tenant id exists yet to key on).
		mux.Handle("/api/auth/tenant-login", authRateLimiter.PerIPFunc(tenantOps.TenantLogin))
		mux.Handle("POST /api/auth/identify", authRateLimiter.PerIPFunc(tenantOps.Identify))
		mux.Handle("POST /api/auth/refresh", refreshRateLimiter.PerIPFunc(tenantOps.RefreshSession))
		mux.HandleFunc("POST /api/auth/logout", tenantOps.Logout)
		// Single active session per licensed user: confirm ending the other
		// browser's session (public, rate-limited like sign-in), and the status a
		// replaced browser polls to show its countdown.
		mux.Handle("POST /api/auth/session/takeover", authRateLimiter.PerIPFunc(tenantOps.SessionTakeover))
		mux.Handle("GET /api/auth/session", middleware.RequireAuth(http.HandlerFunc(tenantOps.SessionStatus)))
		mux.Handle("POST /api/auth/change-password", middleware.RequireAuth(sessionGuard.Require(http.HandlerFunc(tenantOps.ChangePassword))))
		mux.Handle("POST /api/auth/forgot-password", authRateLimiter.PerIPFunc(tenantOps.ForgotPassword))
		mux.HandleFunc("GET /api/auth/reset-password/{token}", tenantOps.ValidateResetToken)
		mux.Handle("POST /api/auth/reset-password", authRateLimiter.PerIPFunc(tenantOps.ResetPassword))
		// Two-step verification: the emailed-code step of sign-in (public, and
		// rate-limited like the password step it follows), then turning it on
		// and off from Account Settings (signed-in staff).
		mux.Handle("POST /api/auth/mfa/verify", authRateLimiter.PerIPFunc(tenantOps.MFAVerify))
		mux.Handle("POST /api/auth/mfa/resend", authRateLimiter.PerIPFunc(tenantOps.MFAResend))
		mux.Handle("GET /api/auth/mfa", middleware.RequireAuth(http.HandlerFunc(tenantOps.MFAStatus)))
		mux.Handle("POST /api/auth/mfa/enable/start", middleware.RequireAuth(sessionGuard.Require(http.HandlerFunc(tenantOps.MFAEnableStart))))
		mux.Handle("POST /api/auth/mfa/enable/confirm", middleware.RequireAuth(sessionGuard.Require(http.HandlerFunc(tenantOps.MFAEnableConfirm))))
		mux.Handle("POST /api/auth/mfa/disable", middleware.RequireAuth(sessionGuard.Require(http.HandlerFunc(tenantOps.MFADisable))))

		// Public: self-service onboarding (fill form → approval → set password).
		mux.HandleFunc("/api/onboarding/form-schema", tenantOps.FormSchema)
		mux.HandleFunc("/api/onboarding/lookups", tenantOps.OnboardingLookups)
		mux.HandleFunc("/api/onboarding/apply/", tenantOps.GetApply) // GET /{token}
		mux.HandleFunc("/api/onboarding/apply", tenantOps.SubmitApply)
		mux.HandleFunc("/api/onboarding/set-password/", tenantOps.GetSetPassword) // GET /{token}
		mux.HandleFunc("/api/onboarding/set-password", tenantOps.SetPassword)

		// Platform setup: status probe + one-shot token activation (no auth).
		mux.HandleFunc("GET /api/platform/setup/status", tenantOps.SetupStatus)
		mux.Handle("POST /api/platform/activate", authRateLimiter.PerIPFunc(tenantOps.Activate))

		// Platform-admin: tenant management (auth required; admin checked inside).
		mux.Handle("PUT /api/platform/tenants/{id}/single-session", middleware.RequireAuth(http.HandlerFunc(tenantOps.SetSingleSession)))
		mux.Handle("POST /api/platform/tenants/{id}/repair-cors", middleware.RequireAuth(http.HandlerFunc(tenantOps.RepairBucketCORS)))
		mux.Handle("POST /api/platform/tenants/{id}/repair-bucket", middleware.RequireAuth(http.HandlerFunc(tenantOps.RepairBucket)))
		mux.Handle("/api/platform/invites", middleware.RequireAuth(http.HandlerFunc(tenantOps.InviteCustomer)))
		mux.Handle("/api/platform/tenants", middleware.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				tenantOps.ListTenants(w, r)
			case http.MethodPost:
				tenantOps.CreateTenant(w, r)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
		})))
		mux.Handle("/api/platform/tenants/", middleware.RequireAuth(http.HandlerFunc(tenantOps.TenantLifecycle)))
	}

	// Tenant-scoped demo route: JWT -> tenant resolution -> per-tenant DB query.
	if resolver != nil {
		tenantMe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenant, err := tenancy.TenantFromContext(r.Context())
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(models.APIResponse{Success: false, Message: "tenant not resolved"})
				return
			}
			pool, err := tenancy.PoolFromContext(r.Context())
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(models.APIResponse{Success: false, Message: "tenant pool not resolved"})
				return
			}
			// Prove we are querying THIS tenant's isolated database.
			var userCount int
			if err := pool.QueryRow(r.Context(), "SELECT COUNT(*) FROM users").Scan(&userCount); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(models.APIResponse{Success: false, Message: "tenant db query failed: " + err.Error()})
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(struct {
				Success      bool   `json:"success"`
				TenantID     string `json:"tenantId"`
				TenantSlug   string `json:"tenantSlug"`
				TenantName   string `json:"tenantName"`
				TenantDBName string `json:"tenantDbName"`
				UserCount    int    `json:"userCount"`
			}{true, tenant.ID, tenant.Slug, tenant.DisplayName, tenant.DBName, userCount})
		})
		// Per-tenant rate limit: 20 req/sec sustained, bursts up to 40, before
		// any tenant DB work happens (ADR-3). Platform-admin/legacy requests
		// (no tenant_id) pass through unlimited.
		// shutdownCtx is defined below; the rate limiter's eviction goroutine
		// exits when the server shuts down.
		tenantRateLimiter := middleware.NewRateLimiter(shutdownCtx, 20, 40)

		// AI-specific rate limit: 0.5 req/sec sustained (30/min), bursts up to 5,
		// per tenant. The generic tenantRateLimiter above is calibrated for cheap
		// CRUD calls; every /ai/ask request costs a real embedding + LLM call, so
		// it needs its own, much tighter budget to bound a single tenant's AI
		// spend rather than relying on the CRUD-sized limit above.
		aiRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.5, 5)

		// Per-user AI rate limit, beneath the per-tenant one above: without
		// this, one user could consume their whole tenant's 0.5 req/sec AI
		// budget alone, starving every other user in the same tenant. Tighter
		// than the tenant bucket since it bounds a single person rather than
		// everyone sharing it.
		aiUserRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.2, 3)

		// Per-user rate limit for POST /ai/warm specifically — deliberately
		// NOT aiUserRateLimiter/aiRateLimiter (see warmChain below): warm-up
		// is meant to be hit on every app open, so sharing the same tight
		// per-request AI budget as a real ask would make a normal user's
		// first /ai/ask of the session compete with their own warm-up call
		// for the same bucket. 1 request per 30s, burst 1, is generous for
		// its actual purpose (avoid re-warming an already-warm box) while
		// still bounding a caller hammering the endpoint.
		warmUserRateLimiter := middleware.NewRateLimiter(shutdownCtx, 1.0/30.0, 1)

		mux.Handle("/api/tenant/me", middleware.RequireAuth(tenantRateLimiter.PerTenant(resolver.Middleware(tenantMe))))

		// tenantChain applies RequireAuth → per-tenant rate limit → tenancy
		// resolver before every handler.
		tenantChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(tenantRateLimiter.PerTenant(resolver.Middleware(h)))
		}

		// Per-user global-search rate limit, beneath the generic per-tenant one:
		// each /tenant/search request fans a leading-wildcard ILIKE out to ~28
		// modules in parallel, far heavier than a CRUD call, so a single user's
		// type-ahead (or a script) shouldn't get the full tenant budget. 2
		// req/sec sustained, burst 6 — comfortably above a 300ms-debounced box.
		searchUserRateLimiter := middleware.NewRateLimiter(shutdownCtx, 2, 6)
		searchChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(searchUserRateLimiter.PerUser(tenantRateLimiter.PerTenant(resolver.Middleware(h))))
		}

		// ---- Customer portal ------------------------------------------------
		//
		// A separate route tree with its own chain. Portal tokens carry
		// kind="portal"; middleware.RequireAuth confines those tokens to this
		// /api/portal/ prefix, and middleware.RequirePortal keeps staff tokens
		// out of it. A portal identity has no users row and no employee row, so
		// even if a token reached an internal handler it would resolve zero
		// grants — the chain below is the first of several independent layers,
		// not the only one.
		portalDocOps := controllers.NewPortalDocumentOps().WithPayLinkers(stripeService, squareService)
		portalMessageOps := controllers.NewPortalMessageOps()
		portalCreatedOrderOps := controllers.NewPortalCreatedOrderOps()

		// Unauthenticated portal endpoints: per-IP limited on the same budget
		// as staff credential endpoints (0.2 req/s, burst 10).
		portalPublic := func(h http.HandlerFunc) http.Handler {
			return authRateLimiter.PerIPFunc(h)
		}
		// Authenticated portal endpoints that must NOT resolve a tenant pool,
		// because they operate across workspaces (the switcher) or before one
		// is chosen.
		portalCrossTenant := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(middleware.RequirePortal(http.HandlerFunc(h)))
		}
		// The main portal chain: authenticated, portal-only, tenant-resolved,
		// per-tenant rate limited.
		portalChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(middleware.RequirePortal(
				tenantRateLimiter.PerTenant(resolver.Middleware(h))))
		}
		// Placing a portal order drafts a Sales Order and can create dozens of
		// catalogue items and kits, so one login gets a tighter budget than the
		// workspace-wide one: a burst of 5 orders, then one every 15 seconds.
		portalOrderUserRateLimiter := middleware.NewRateLimiter(shutdownCtx, 1.0/15.0, 5)
		portalOrderChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(middleware.RequirePortal(
				portalOrderUserRateLimiter.PerUser(tenantRateLimiter.PerTenant(resolver.Middleware(h)))))
		}

		// No portal login route: customers sign in at /api/auth/tenant-login
		// (TenantOps.tryPortalLogin), the one place every login check lives.
		mux.Handle("POST /api/portal/auth/refresh", portalPublic(portalAuthOps.Refresh))
		mux.Handle("POST /api/portal/auth/logout", portalPublic(portalAuthOps.Logout))
		mux.Handle("GET /api/portal/auth/invite/{token}", portalPublic(portalAuthOps.GetInvite))
		mux.Handle("POST /api/portal/auth/accept-invite", portalPublic(portalAuthOps.AcceptInvite))
		mux.Handle("POST /api/portal/auth/forgot-password", portalPublic(portalAuthOps.ForgotPassword))
		mux.Handle("GET /api/portal/auth/reset-password/{token}", portalPublic(portalAuthOps.ValidateResetToken))
		mux.Handle("POST /api/portal/auth/reset-password", portalPublic(portalAuthOps.ResetPassword))

		mux.Handle("POST /api/portal/auth/change-password", portalCrossTenant(portalAuthOps.ChangePassword))
		mux.Handle("POST /api/portal/auth/switch-workspace", portalCrossTenant(portalAuthOps.SwitchWorkspace))
		mux.Handle("GET /api/portal/workspaces", portalCrossTenant(portalAuthOps.Workspaces))

		mux.Handle("/api/portal/me", portalChain(portalDocOps.Me))
		mux.Handle("GET /api/portal/fabrication-jobs/{uuid}/templates/{revision}", portalChain(portalDocOps.GetFabricationTemplate))
		mux.Handle("POST /api/portal/fabrication-jobs/{uuid}/templates/{revision}/approve", portalChain(portalDocOps.ApproveFabricationTemplate))

		mux.Handle("GET /api/portal/sales-orders", portalChain(portalDocOps.ListSalesOrders))
		mux.Handle("POST /api/portal/sales-orders/search", portalChain(portalDocOps.SearchSalesOrders))
		mux.Handle("GET /api/portal/sales-orders/{uuid}", portalChain(portalDocOps.GetSalesOrder))
		mux.Handle("GET /api/portal/invoices", portalChain(portalDocOps.ListInvoices))
		mux.Handle("POST /api/portal/invoices/search", portalChain(portalDocOps.SearchInvoices))
		mux.Handle("GET /api/portal/invoices/{uuid}", portalChain(portalDocOps.GetInvoice))
		mux.Handle("GET /api/portal/invoices/{uuid}/pay-link", portalChain(portalDocOps.InvoicePayLink))
		mux.Handle("GET /api/portal/payments", portalChain(portalDocOps.ListPayments))
		mux.Handle("POST /api/portal/payments/search", portalChain(portalDocOps.SearchPayments))
		mux.Handle("GET /api/portal/payments/{uuid}", portalChain(portalDocOps.GetPayment))
		mux.Handle("GET /api/portal/refunds", portalChain(portalDocOps.ListRefunds))
		mux.Handle("POST /api/portal/refunds/search", portalChain(portalDocOps.SearchRefunds))
		mux.Handle("GET /api/portal/refunds/{uuid}", portalChain(portalDocOps.GetRefund))

		// The countertop order form a customer files from the portal, and the list
		// of what they have filed. Placing one also drafts a Sales Order for staff.
		mux.Handle("GET /api/portal/created-orders", portalChain(portalCreatedOrderOps.List))
		mux.Handle("GET /api/portal/created-orders/{id}", portalChain(portalCreatedOrderOps.Get))
		mux.Handle("POST /api/portal/created-orders", portalOrderChain(portalCreatedOrderOps.Create))
		mux.Handle("PUT /api/portal/created-orders/{id}", portalOrderChain(portalCreatedOrderOps.Update))

		// Message threads are registered per module rather than with a
		// {module} wildcard. A wildcard segment here is five segments deep and
		// collides with /api/portal/auth/invite/{token}; neither pattern is more
		// specific than the other, so ServeMux panics at registration. Explicit
		// paths also keep the thread URL matching its document's URL.
		for slug, mod := range map[string]portal.Module{
			"sales-orders": portal.ModuleSalesOrder,
			"invoices":     portal.ModuleInvoice,
			"payments":     portal.ModulePayment,
			"refunds":      portal.ModuleRefund,
		} {
			mux.Handle("/api/portal/"+slug+"/{uuid}/messages", portalChain(portalDocOps.MessagesFor(mod)))
			mux.Handle("/api/tenant/"+slug+"/{uuid}/portal-messages", tenantChain(portalMessageOps.MessagesFor(mod)))
		}

		automationRuleOps := controllers.NewAutomationRuleOps(automation.NewPlatformStore(cp.Pool()))
		mux.Handle("GET /api/tenant/automation/rules", tenantChain(automationRuleOps.List))
		mux.Handle("PUT /api/tenant/automation/rules/{key}", tenantChain(automationRuleOps.SetEnabled))
		digestOps := controllers.NewAutomationDigestOps()
		mux.Handle("GET /api/tenant/automation/digest/me", tenantChain(digestOps.Get))
		mux.Handle("PUT /api/tenant/automation/digest/me", tenantChain(digestOps.Put))
		var previewTZ *time.Location
		if tz := config.AppConfig.AutomationDefaultTimezone; tz != "" {
			previewTZ, _ = time.LoadLocation(tz)
		}
		mux.Handle("POST /api/tenant/automation/rules/{key}/preview", tenantChain(controllers.NewAutomationPreviewOps(previewTZ).Preview))
		automationSettingsOps := controllers.NewAutomationSettingsOps(automation.NewPlatformStore(cp.Pool()))
		mux.Handle("GET /api/tenant/automation/settings", tenantChain(automationSettingsOps.Get))
		mux.Handle("PUT /api/tenant/automation/settings", tenantChain(automationSettingsOps.Put))
		automationDeliveryOps := controllers.NewAutomationDeliveryOps()
		mux.Handle("GET /api/tenant/automation/deliveries", tenantChain(automationDeliveryOps.List))
		anomalyOps := controllers.NewAnomalyOps(automation.NewAnomalyScan(automation.Deps{Send: automation.NotifySender{}, LinkURL: controllers.DocLinkURL}), previewTZ)
		mux.Handle("GET /api/tenant/anomalies", tenantChain(anomalyOps.List))
		// Approvals inbox: records waiting for the caller's sign-off across every approvalchain module.
		approvalInboxOps := controllers.NewApprovalInboxOps()
		mux.Handle("GET /api/tenant/approvals/inbox", tenantChain(approvalInboxOps.List))
		mux.Handle("POST /api/tenant/anomalies/scan", tenantChain(anomalyOps.ScanNow))
		mux.Handle("PATCH /api/tenant/anomalies/{uuid}", tenantChain(anomalyOps.UpdateStatus))

		var replenishmentOps controllers.ReplenishmentOps
		mux.Handle("GET /api/tenant/replenishment", tenantChain(replenishmentOps.List))
		mux.Handle("POST /api/tenant/replenishment/draft", tenantChain(replenishmentOps.Draft))

		// Executors are registered before the ops are built. The docextract create
		// executors are inert until DOC_EXTRACT_PROPOSE_ENTITIES_ENABLED lets
		// document extraction create proposals; later features add their own here.
		proposedActionRegistry := proposedaction.NewRegistry()
		if err := proposedentity.Register(proposedActionRegistry); err != nil {
			log.Fatalf("CRITICAL ERROR: register proposed-action executors: %v", err)
		}
		if err := agentaction.Register(proposedActionRegistry); err != nil {
			log.Fatalf("CRITICAL ERROR: register agent-action executors: %v", err)
		}
		proposedActionTTL := time.Duration(config.AppConfig.ProposedActionTTLMinutes) * time.Minute
		proposedActionOps := controllers.NewProposedActionOps(proposedActionRegistry, proposedActionTTL)
		mux.Handle("GET /api/tenant/actions", tenantChain(proposedActionOps.List))
		mux.Handle("GET /api/tenant/actions/{id}", tenantChain(proposedActionOps.Get))
		mux.Handle("POST /api/tenant/actions/{id}/confirm", tenantChain(proposedActionOps.Confirm))
		mux.Handle("POST /api/tenant/actions/{id}/cancel", tenantChain(proposedActionOps.Cancel))

		// Staff side of the portal: who may sign in as this customer.
		mux.Handle("GET /api/tenant/customers/{customerUuid}/portal-users", tenantChain(portalAccessOps.ListPortalUsers))
		mux.Handle("POST /api/tenant/customers/{customerUuid}/portal-users", tenantChain(portalAccessOps.CreatePortalUser))
		mux.Handle("DELETE /api/tenant/customers/{customerUuid}/portal-users/{id}", tenantChain(portalAccessOps.RevokePortalUser))
		mux.Handle("POST /api/tenant/customers/{customerUuid}/portal-users/{id}/resend", tenantChain(portalAccessOps.ResendPortalInvite))
		mux.Handle("POST /api/tenant/customers/{customerUuid}/portal-users/{id}/suspend", tenantChain(portalAccessOps.SuspendPortalUser))
		mux.Handle("POST /api/tenant/customers/{customerUuid}/portal-users/{id}/resume", tenantChain(portalAccessOps.ResumePortalUser))
		// Tenant-wide roster across every customer, for Config > Customer Portal
		// Users — distinct from the per-customer list above.
		mux.Handle("GET /api/tenant/portal-users", tenantChain(portalAccessOps.ListAllPortalUsers))
		// The staff side of each document's customer conversation is registered
		// alongside the portal side, in the loop above. It is gated on the
		// document's own resource (invoice:read to read the thread,
		// invoice:update to reply), so message access follows document access.

		// aiChain layers the AI-specific rate limits on top of tenantChain's
		// generic one, for routes that make a synchronous embedding/LLM call:
		// per-user (tightest, innermost) inside per-tenant inside the generic
		// tenant limit. Each layer enforces its own bucket independently, so
		// any one of them can reject a request the others would allow.
		aiChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(aiRateLimiter.PerTenant(aiUserRateLimiter.PerUser(tenantRateLimiter.PerTenant(resolver.Middleware(h)))))
		}

		// warmChain is tenantChain plus warmUserRateLimiter — deliberately
		// NOT aiChain: POST /ai/warm makes no embedding/LLM call of its own
		// on the request path (it only kicks off a detached goroutine), so it
		// doesn't need the tight AI-specific tenant/user budgets aiChain
		// exists to protect; it needs its own much lighter limit instead.
		warmChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireAuth(warmUserRateLimiter.PerUser(tenantRateLimiter.PerTenant(resolver.Middleware(h))))
		}

		// Public: customer-portal auth. A separate rate limiter from
		// authRateLimiter above so a customer-login brute force can never
		// throttle staff logins (customer credentials are a lower-trust,
		// externally-facing surface).
		customerAuthRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.2, 10)
		mux.Handle("POST /api/customer/auth/login", customerAuthRateLimiter.PerIPFunc(customerAuthOps.Login))
		mux.Handle("POST /api/customer/auth/accept-invite", customerAuthRateLimiter.PerIPFunc(customerAuthOps.AcceptInvite))

		// customerChain applies RequireCustomerAuth → per-IP rate limit →
		// tenancy resolver before every customer-portal handler, mirroring
		// tenantChain's shape. Uses customerAuthRateLimiter.PerIP rather than
		// PerTenant: PerTenant keys off middleware.UserContextPayload (the
		// staff context), which a customer request never populates, so it
		// would silently pass through unthrottled.
		customerChain := func(h http.HandlerFunc) http.Handler {
			return middleware.RequireCustomerAuth(customerAuthRateLimiter.PerIP(resolver.CustomerMiddleware(h)))
		}
		customerPortal := controllers.NewCustomerPortalOps()
		mux.Handle("POST /api/customer/notes", customerChain(customerPortal.CreateNote))
		mux.Handle("GET /api/customer/notes", customerChain(customerPortal.ListMyNotes))

		// Tenant-scoped RBAC management (role editor API). Each handler runs
		// after RequireAuth + the tenancy resolver, then enforces the relevant
		// catalog permission (role:read / role:create / role:update / role:delete) per method.
		rbac := controllers.NewRBACOps()
		mux.Handle("/api/tenant/permissions/catalog", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(rbac.Catalog))))
		mux.Handle("/api/tenant/roles", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(rbac.Roles))))
		mux.Handle("/api/tenant/roles/", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(rbac.Role))))
		// Active-role context switching: sets/clears which one of the caller's
		// assigned roles is currently enforced (see authz.EffectiveGrants).
		mux.Handle("POST /api/tenant/auth/switch-role", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(rbac.SwitchRole))))

		// Role-based dashboard widget allocation. Me is available to every
		// authenticated user (no dashboard_widget permission needed); the
		// admin allocation page's GET/PUT go through RoleAllocations, gated
		// by dashboard_widget:read / dashboard_widget:configure per method.
		dashboardUI := controllers.NewDashboardUIOps()
		mux.Handle("GET /api/tenant/dashboard/widgets/me", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.Me))))
		mux.Handle("/api/tenant/dashboard/widgets/roles", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.RoleAllocations))))

		// Widget data endpoints -- one per widget (see dashboard_pipeline.go).
		// No dashboard_widget permission gate: each widget enforces its own
		// underlying resource's RBAC (here, lead/prospect/customer read scope)
		// exactly as the CRM pages themselves do.
		mux.Handle("GET /api/tenant/dashboard/widgets/pipeline-donut/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.PipelineMix))))
		mux.Handle("GET /api/tenant/dashboard/widgets/kpi-strip/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.KpiStrip))))
		mux.Handle("GET /api/tenant/dashboard/widgets/recent-records/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.RecentRecords))))
		mux.Handle("GET /api/tenant/dashboard/widgets/sales-orders-snapshot/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.SalesOrdersSnapshot))))
		mux.Handle("GET /api/tenant/dashboard/widgets/top-customers/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.TopCustomers))))
		mux.Handle("GET /api/tenant/dashboard/widgets/inventory-alerts/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.InventoryAlerts))))
		mux.Handle("GET /api/tenant/dashboard/widgets/purchases-status/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.PurchasesStatus))))
		mux.Handle("GET /api/tenant/dashboard/widgets/material-consumption/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.MaterialConsumption))))
		mux.Handle("GET /api/tenant/dashboard/widgets/ar-outstanding/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.ArOutstanding))))
		mux.Handle("GET /api/tenant/dashboard/widgets/accounting-snapshot/data", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(dashboardUI.AccountingSnapshot))))

		// Reports module (Reports > Sales, ...): read-only aggregate endpoints,
		// each gated by its own report_<module>:read grant (see reports_sales.go).
		reportsOps := controllers.NewReportsOps()
		mux.Handle("GET /api/tenant/reports/sales/by-customer", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.SalesByCustomer))))
		mux.Handle("GET /api/tenant/reports/sales/by-item", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.SalesByItem))))
		mux.Handle("GET /api/tenant/reports/sales/trend", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.SalesTrend))))
		mux.Handle("GET /api/tenant/reports/sales/records", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.SalesRecords))))
		mux.Handle("GET /api/tenant/reports/crm/funnel", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.ConversionFunnel))))
		mux.Handle("GET /api/tenant/reports/crm/lead-sources", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.LeadSources))))
		mux.Handle("GET /api/tenant/reports/crm/stale", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.StaleRecords))))
		mux.Handle("GET /api/tenant/reports/purchases/by-vendor", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.PurchasesByVendor))))
		mux.Handle("GET /api/tenant/reports/purchases/by-item", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.PurchasesByItem))))
		mux.Handle("GET /api/tenant/reports/purchases/open-pos", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.OpenPurchaseOrders))))
		mux.Handle("GET /api/tenant/reports/purchases/ap-aging", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.APAging))))
		mux.Handle("GET /api/tenant/reports/inventory/stock", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.StockOnHand))))
		mux.Handle("GET /api/tenant/reports/inventory/slabs", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.SlabAvailability))))
		mux.Handle("GET /api/tenant/reports/inventory/low-stock", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.LowStock))))
		mux.Handle("GET /api/tenant/reports/inventory/movement", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.StockMovement))))
		mux.Handle("GET /api/tenant/reports/calendar/upcoming-installs", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.UpcomingInstalls))))
		mux.Handle("GET /api/tenant/reports/calendar/overdue", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.OverdueActivities))))
		mux.Handle("GET /api/tenant/reports/calendar/on-time", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.OnTimeCompletion))))
		mux.Handle("GET /api/tenant/reports/calendar/lead-time", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.OrderToInstallLeadTime))))
		mux.Handle("GET /api/tenant/reports/finance/profit-loss", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.ProfitAndLoss))))
		mux.Handle("GET /api/tenant/reports/finance/account-lines", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.AccountLines))))
		// Custom Reports: build, run, save and share reports over a fixed catalog of sources.
		mux.Handle("GET /api/tenant/reports/custom/catalog", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomCatalog))))
		mux.Handle("POST /api/tenant/reports/custom/run", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomRun))))
		mux.Handle("GET /api/tenant/reports/custom", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomList))))
		mux.Handle("POST /api/tenant/reports/custom", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomCreate))))
		mux.Handle("GET /api/tenant/reports/custom/{uuid}", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomGet))))
		mux.Handle("PUT /api/tenant/reports/custom/{uuid}", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomUpdate))))
		mux.Handle("DELETE /api/tenant/reports/custom/{uuid}", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomDelete))))
		mux.Handle("POST /api/tenant/reports/custom/{uuid}/copy", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(reportsOps.CustomCopy))))

		// Tenant-scoped user management. Method+path patterns are more specific
		// than the catch-all /api/tenant/users/ below and take precedence.
		mux.Handle("GET /api/tenant/users/me/permissions", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(rbac.MyPermissions))))
		// No permission gate (unlike ListUsers below) -- see ListAssignableUsers.
		mux.Handle("GET /api/tenant/users/assignable", tenantChain(userOps.ListAssignableUsers))
		// Self-service, like /assignable: any active member edits their own name.
		// Literal path, so it wins over PATCH /api/tenant/users/{id} below.
		mux.Handle("PATCH /api/tenant/users/me", tenantChain(userOps.UpdateMyProfile))
		mux.Handle("GET /api/tenant/users", tenantChain(userOps.ListUsers))
		mux.Handle("POST /api/tenant/users/invite", tenantChain(userOps.InviteUser))
		// Super admin only (checked in the handler): turn two-step verification
		// on or off for one or many members.
		mux.Handle("POST /api/tenant/users/mfa", tenantChain(userOps.SetUsersMFA))
		mux.Handle("GET /api/tenant/users/{id}", tenantChain(userOps.GetUser))
		mux.Handle("PATCH /api/tenant/users/{id}", tenantChain(userOps.UpdateUser))
		mux.Handle("DELETE /api/tenant/users/{id}", tenantChain(userOps.DeactivateUser))

		// Role assignment/revocation (existing, kept as catch-all for /users/{id}/roles paths).
		mux.Handle("/api/tenant/users/", middleware.RequireAuth(resolver.Middleware(http.HandlerFunc(rbac.UserRoles))))

		// Workspace invite management.
		mux.Handle("GET /api/tenant/invites", tenantChain(userOps.ListInvites))
		mux.Handle("POST /api/tenant/invites/{id}/resend", tenantChain(userOps.ResendInvite))
		mux.Handle("DELETE /api/tenant/invites/{id}", tenantChain(userOps.RevokeInvite))

		// Public: accept workspace user invite (no auth required).
		// /accept is registered first so it is not consumed by the token catch-all.
		mux.HandleFunc("POST /api/onboarding/user-invite/accept", userOps.AcceptUserInvite)
		mux.HandleFunc("GET /api/onboarding/user-invite/{token}", userOps.GetUserInvite)

		// Tenant configuration: SSO providers (control-plane backed, secrets
		// encrypted at rest), gated on the sso_config catalog permission.
		sso := controllers.NewSSOOps(cp, cipher)
		mux.Handle("GET /api/tenant/sso-configs", tenantChain(sso.ListConfigs))
		mux.Handle("POST /api/tenant/sso-configs", tenantChain(sso.CreateConfig))
		mux.Handle("GET /api/tenant/sso-configs/{id}", tenantChain(sso.GetConfig))
		mux.Handle("PUT /api/tenant/sso-configs/{id}", tenantChain(sso.UpdateConfig))
		mux.Handle("DELETE /api/tenant/sso-configs/{id}", tenantChain(sso.DeleteConfig))
		mux.Handle("POST /api/tenant/sso-configs/{id}/refresh-metadata", tenantChain(sso.RefreshMetadata))
		mux.Handle("GET /api/tenant/sso-configs/{id}/domains", tenantChain(sso.ListDomains))
		mux.Handle("POST /api/tenant/sso-configs/{id}/domains", tenantChain(sso.CreateDomain))
		mux.Handle("DELETE /api/tenant/sso-configs/{id}/domains/{domainId}", tenantChain(sso.DeleteDomain))

		// SAML authentication flow: metadata/initiate/acs/exchange are public
		// (rate-limited by IP, same as tenant-login); logout requires the JWT
		// already issued by exchange, so it goes through the full tenantChain.
		samlAuth := controllers.NewSAMLAuthOps(cp, tenantOps.Router, cipher).WithSessionGuard(sessionGuard)
		mux.Handle("GET /api/auth/saml/{provider}/metadata", http.HandlerFunc(samlAuth.Metadata))
		mux.Handle("GET /api/auth/saml/{provider}/sp-info", http.HandlerFunc(samlAuth.SPInfo))
		mux.Handle("POST /api/auth/saml/discover", authRateLimiter.PerIPFunc(samlAuth.Discover))
		mux.Handle("GET /api/auth/saml/{provider}/initiate", authRateLimiter.PerIPFunc(samlAuth.Initiate))
		mux.Handle("POST /api/auth/saml/{provider}/acs", authRateLimiter.PerIPFunc(samlAuth.ACS))
		mux.Handle("POST /api/auth/saml/exchange", authRateLimiter.PerIPFunc(samlAuth.Exchange))
		mux.Handle("POST /api/auth/saml/{provider}/logout", tenantChain(samlAuth.Logout))
		// One SP single-logout endpoint for both bindings and both directions (the
		// IdP's LogoutResponse to ours, and an IdP-initiated LogoutRequest). It does
		// signature checks and DB work for an unauthenticated caller, so it is
		// rate limited per IP like the other credential endpoints.
		mux.Handle("GET /api/auth/saml/{provider}/logout-response", authRateLimiter.PerIPFunc(samlAuth.LogoutResponse))
		mux.Handle("POST /api/auth/saml/{provider}/logout-response", authRateLimiter.PerIPFunc(samlAuth.LogoutResponse))

		// Tenant-wide audit-log browser (audit:read, scope-narrowed on the actor).
		auditOps := controllers.NewAuditOps()
		mux.Handle("GET /api/tenant/audit", tenantChain(auditOps.ListAudit))

		// My Transactions: the records the signed-in user created or last
		// updated, across every module they may read (each gated by its own
		// RBAC resource inside mytransactions.List).
		myTxOps := controllers.NewMyTransactionsOps()
		mux.Handle("GET /api/tenant/my-transactions", tenantChain(myTxOps.List))
		mux.Handle("GET /api/tenant/my-transactions/summary", tenantChain(myTxOps.Overview))

		// R2 client (Cloudflare). Nil when R2 env vars are absent -- R2-backed
		// endpoints below (attachments, tenant logo) return 503; everything
		// else still works.
		r2Client, r2Err := storage.New(config.AppConfig)
		if r2Err != nil {
			log.Printf("WARNING: R2 storage client failed to initialise: %v", r2Err)
		}
		if r2Client != nil {
			log.Println("R2 storage: configured.")
		} else {
			log.Println("R2 storage: not configured (R2-backed upload/download endpoints will return 503).")
		}
		// Lets a platform-admin tenant purge empty the tenant's bucket first.
		tenantOps.WithR2Client(r2Client)

		// Tenant's own Company Info (name/address -- Configuration -> Company Info).
		companyProfileOps := controllers.NewCompanyProfileOps(r2Client)
		mux.Handle("GET /api/tenant/company-profile", tenantChain(companyProfileOps.GetProfile))
		mux.Handle("PUT /api/tenant/company-profile", tenantChain(companyProfileOps.UpdateProfile))
		mux.Handle("PUT /api/tenant/company-profile/logo", tenantChain(companyProfileOps.UploadLogo))
		mux.Handle("DELETE /api/tenant/company-profile/logo", tenantChain(companyProfileOps.DeleteLogo))

		qboOps := controllers.NewQuickBooksOps(qboService)
		if cp != nil && tenantRouter != nil {
			// Keep the webhook's realm -> tenant index in step with connects and
			// disconnects, and take Intuit's notifications. The webhook route is
			// public: Intuit cannot carry a JWT, so the signature over the raw body
			// is its only gate, and it stays 503 until the verifier token is set.
			qboOps.WithRealmIndex(cp)
			qboWebhookOps := controllers.NewQuickBooksWebhookOps(
				qboService, qboService.WebhookVerifierToken(), cp, tenantRouter.PoolFor)
			// Its own per-IP bucket, generous enough for Intuit batching a busy
			// company's changes but still a cap on unsigned traffic, which costs an
			// HMAC before it is turned away. The path is spelled out rather than
			// built from the constant so cmd/gen-apidocs can see it.
			qboWebhookRateLimiter := middleware.NewRateLimiter(shutdownCtx, 5, 60)
			mux.Handle("POST /api/webhooks/quickbooks", qboWebhookRateLimiter.PerIPFunc(qboWebhookOps.Receive))
		}
		mux.Handle("GET /api/tenant/integrations/quickbooks", tenantChain(qboOps.GetStatus))
		mux.Handle("POST /api/tenant/integrations/quickbooks/connect", tenantChain(qboOps.Connect))
		mux.Handle("POST /api/tenant/integrations/quickbooks/callback", tenantChain(qboOps.Callback))
		mux.Handle("POST /api/tenant/integrations/quickbooks/check", tenantChain(qboOps.Check))
		mux.Handle("GET /api/tenant/integrations/quickbooks/sync-log", tenantChain(qboOps.SyncLog))
		mux.Handle("GET /api/tenant/integrations/quickbooks/record-status", tenantChain(qboOps.RecordStatus))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync-log/clear", tenantChain(qboOps.ClearAttention))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/customers", tenantChain(qboOps.SyncCustomers))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/items", tenantChain(qboOps.SyncItems))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/invoices", tenantChain(qboOps.SyncInvoices))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/payments", tenantChain(qboOps.SyncPayments))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/credit-memos", tenantChain(qboOps.SyncCreditMemos))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/refunds", tenantChain(qboOps.SyncRefunds))
		mux.Handle("POST /api/tenant/integrations/quickbooks/sync/record", tenantChain(qboOps.SyncRecord))
		mux.Handle("GET /api/tenant/integrations/quickbooks/accounts", tenantChain(qboOps.MatchedAccounts))
		mux.Handle("PUT /api/tenant/integrations/quickbooks/auto-sync", tenantChain(qboOps.SetAutoSync))
		mux.Handle("POST /api/tenant/integrations/quickbooks/disconnect", tenantChain(qboOps.Disconnect))

		hubspotOps := controllers.NewHubSpotOps(hubspotService)
		if cp != nil && tenantRouter != nil {
			// Public like the QuickBooks webhook above: HubSpot's signature over the
			// request is its only gate. HubSpot sends up to 10 requests at a time.
			hubspotOps.WithHubIndex(cp)
			hubspotWebhookOps := controllers.NewHubSpotWebhookOps(
				hubspotService, config.AppConfig.APIBaseURL, cp, tenantRouter.PoolFor)
			hubspotWebhookRateLimiter := middleware.NewRateLimiter(shutdownCtx, 10, 100)
			mux.Handle("POST /api/webhooks/hubspot", hubspotWebhookRateLimiter.PerIPFunc(hubspotWebhookOps.Receive))
		}
		mux.Handle("GET /api/tenant/integrations/hubspot", tenantChain(hubspotOps.GetStatus))
		mux.Handle("POST /api/tenant/integrations/hubspot/connect", tenantChain(hubspotOps.Connect))
		mux.Handle("POST /api/tenant/integrations/hubspot/callback", tenantChain(hubspotOps.Callback))
		mux.Handle("POST /api/tenant/integrations/hubspot/check", tenantChain(hubspotOps.Check))
		mux.Handle("POST /api/tenant/integrations/hubspot/disconnect", tenantChain(hubspotOps.Disconnect))
		mux.Handle("POST /api/tenant/integrations/hubspot/sync", tenantChain(hubspotOps.Sync))
		mux.Handle("POST /api/tenant/integrations/hubspot/sync/record", tenantChain(hubspotOps.SyncRecord))
		mux.Handle("GET /api/tenant/integrations/hubspot/log", tenantChain(hubspotOps.Log))
		mux.Handle("GET /api/tenant/integrations/hubspot/record-status", tenantChain(hubspotOps.RecordStatus))
		mux.Handle("PUT /api/tenant/integrations/hubspot/auto-sync", tenantChain(hubspotOps.SetAutoSync))

		salesforceOps := controllers.NewSalesforceOps(salesforceService)
		mux.Handle("GET /api/tenant/integrations/salesforce", tenantChain(salesforceOps.GetStatus))
		mux.Handle("POST /api/tenant/integrations/salesforce/connect", tenantChain(salesforceOps.Connect))
		mux.Handle("POST /api/tenant/integrations/salesforce/callback", tenantChain(salesforceOps.Callback))
		mux.Handle("POST /api/tenant/integrations/salesforce/check", tenantChain(salesforceOps.Check))
		mux.Handle("POST /api/tenant/integrations/salesforce/disconnect", tenantChain(salesforceOps.Disconnect))
		mux.Handle("POST /api/tenant/integrations/salesforce/sync", tenantChain(salesforceOps.Sync))
		mux.Handle("POST /api/tenant/integrations/salesforce/sync/record", tenantChain(salesforceOps.SyncRecord))
		mux.Handle("POST /api/tenant/integrations/salesforce/pull", tenantChain(salesforceOps.Pull))
		mux.Handle("GET /api/tenant/integrations/salesforce/log", tenantChain(salesforceOps.Log))
		mux.Handle("GET /api/tenant/integrations/salesforce/record-status", tenantChain(salesforceOps.RecordStatus))
		mux.Handle("PUT /api/tenant/integrations/salesforce/auto-sync", tenantChain(salesforceOps.SetAutoSync))
		stripeOps := controllers.NewStripeOps(stripeService)
		{
			// Unauthenticated but signed: each tenant posts to its own address and has its
			// own signing secret, checked against the signature over the raw body.
			stripeWebhookOps := controllers.NewStripeWebhookOps(stripeService, cp, cp, tenantRouter.PoolFor, moneyChanged)
			stripeWebhookRateLimiter := middleware.NewRateLimiter(shutdownCtx, 10, 100)
			mux.Handle("POST /api/webhooks/stripe/{tenant}", stripeWebhookRateLimiter.PerIPFunc(stripeWebhookOps.Receive))
		}
		mux.Handle("GET /api/tenant/integrations/stripe", tenantChain(stripeOps.GetStatus))
		mux.Handle("POST /api/tenant/integrations/stripe", tenantChain(stripeOps.Connect))
		mux.Handle("POST /api/tenant/integrations/stripe/check", tenantChain(stripeOps.Check))
		mux.Handle("POST /api/tenant/integrations/stripe/disconnect", tenantChain(stripeOps.Disconnect))
		squareOps := controllers.NewSquareOps(squareService)
		{
			// Unauthenticated but signed: each tenant posts to its own address and has its
			// own signature key, checked against the signature over URL + raw body.
			squareWebhookOps := controllers.NewSquareWebhookOps(squareService, cp, cp, tenantRouter.PoolFor, moneyChanged)
			squareWebhookRateLimiter := middleware.NewRateLimiter(shutdownCtx, 10, 100)
			mux.Handle("POST /api/webhooks/square/{tenant}", squareWebhookRateLimiter.PerIPFunc(squareWebhookOps.Receive))
		}
		mux.Handle("GET /api/tenant/integrations/square", tenantChain(squareOps.GetStatus))
		mux.Handle("POST /api/tenant/integrations/square", tenantChain(squareOps.Connect))
		mux.Handle("POST /api/tenant/integrations/square/check", tenantChain(squareOps.Check))
		mux.Handle("GET /api/tenant/integrations/square/locations", tenantChain(squareOps.Locations))
		mux.Handle("PUT /api/tenant/integrations/square/location", tenantChain(squareOps.SetLocation))
		mux.Handle("POST /api/tenant/integrations/square/disconnect", tenantChain(squareOps.Disconnect))

		rampOps := controllers.NewRampOps(rampService)
		if cp != nil && tenantRouter != nil {
			// Public like the QuickBooks and HubSpot webhooks: each tenant's subscription
			// has its own secret, checked against the signature over the raw body. Ramp
			// posts one event per request and retries failures with backoff.
			rampWebhookOps := controllers.NewRampWebhookOps(rampService, cp, tenantRouter.PoolFor)
			rampWebhookRateLimiter := middleware.NewRateLimiter(shutdownCtx, 10, 100)
			mux.Handle("POST /api/webhooks/ramp/{tenant}", rampWebhookRateLimiter.PerIPFunc(rampWebhookOps.Receive))
		}
		mux.Handle("GET /api/tenant/integrations/ramp", tenantChain(rampOps.GetStatus))
		mux.Handle("POST /api/tenant/integrations/ramp/connect", tenantChain(rampOps.Connect))
		mux.Handle("POST /api/tenant/integrations/ramp/callback", tenantChain(rampOps.Callback))
		mux.Handle("POST /api/tenant/integrations/ramp/check", tenantChain(rampOps.Check))
		mux.Handle("POST /api/tenant/integrations/ramp/disconnect", tenantChain(rampOps.Disconnect))
		mux.Handle("POST /api/tenant/integrations/ramp/webhook", tenantChain(rampOps.SetUpWebhook))
		mux.Handle("POST /api/tenant/integrations/ramp/sync", tenantChain(rampOps.Sync))
		mux.Handle("POST /api/tenant/integrations/ramp/sync/record", tenantChain(rampOps.SyncRecord))
		mux.Handle("POST /api/tenant/integrations/ramp/pull", tenantChain(rampOps.Pull))
		mux.Handle("GET /api/tenant/integrations/ramp/log", tenantChain(rampOps.Log))
		mux.Handle("GET /api/tenant/integrations/ramp/record-status", tenantChain(rampOps.RecordStatus))
		mux.Handle("PUT /api/tenant/integrations/ramp/auto-sync", tenantChain(rampOps.SetAutoSync))
		mux.Handle("GET /api/tenant/integrations/ramp/vendor-owners", tenantChain(rampOps.VendorOwners))
		mux.Handle("PUT /api/tenant/integrations/ramp/vendor-owner", tenantChain(rampOps.SetVendorOwner))
		// Which connected integration may change customers (Configuration -> Integrations, Sync rules).
		integrationRuleOps := controllers.NewIntegrationRuleOps()
		mux.Handle("GET /api/tenant/integrations/sync-rules", tenantChain(integrationRuleOps.List))
		mux.Handle("PUT /api/tenant/integrations/sync-rules", tenantChain(integrationRuleOps.Set))
		// Which providers invoices get pay-online links from (Configuration -> Integrations, Sync options).
		payLinkSettingOps := controllers.NewPayLinkSettingOps(stripeService, squareService, stripeAutoSync.Trigger)
		mux.Handle("GET /api/tenant/integrations/payment-links", tenantChain(payLinkSettingOps.Get))
		mux.Handle("PUT /api/tenant/integrations/payment-links", tenantChain(payLinkSettingOps.Set))

		// Subscription page usage: the caller's own tenant's R2 bucket size
		// (measured on demand, see usage.StorageRefresher) and LLM tokens for the
		// current billing period. Read-only; gated by subscription:read.
		usageStore := usage.NewStore(cpPool)
		subscriptionUsageOps := controllers.NewSubscriptionUsageOps(usageStore,
			usage.NewStorageRefresher(usageStore, usage.R2Measurer{Client: r2Client}))
		mux.Handle("GET /api/tenant/subscription/usage", tenantChain(subscriptionUsageOps.GetUsage))

		// Internal: daily per-tenant usage rollup, called by the automation-cron
		// Worker at 02:41 UTC. Same HMAC scheme/secret as the automation tick (route
		// 404s while unset) but deliberately NOT gated by the platform automation
		// switch -- metering runs while automation is off. Built here (not beside
		// the tick) because it needs r2Client. Own per-IP limiter, like the tick's.
		if cp != nil && cpPool != nil {
			var usageRollup *usage.Rollup
			if r2Client != nil {
				usageRollup = usage.NewRollup(cp, tenantRouter, usage.NewFleetStore(cpPool),
					usage.NewStorageRefresher(usageStore, usage.R2Measurer{Client: r2Client}), time.Now)
			} else {
				usageRollup = usage.NewRollup(cp, tenantRouter, usage.NewFleetStore(cpPool), nil, time.Now)
			}
			usageRollupOps := controllers.NewUsageRollupOps(usageRollup, config.AppConfig.AutomationTickSecret)
			usageRollupRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.1, 5)
			mux.Handle("POST /api/internal/usage/rollup", usageRollupRateLimiter.PerIPFunc(usageRollupOps.Rollup))
		}

		// Tenant's physical locations (Configuration -> Company Info -> Locations tab).
		companyLocationOps := controllers.NewCompanyLocationOps()
		mux.Handle("GET /api/tenant/company-locations", tenantChain(companyLocationOps.List))
		mux.Handle("POST /api/tenant/company-locations", tenantChain(companyLocationOps.Create))
		mux.Handle("PATCH /api/tenant/company-locations/{id}", tenantChain(companyLocationOps.Update))
		mux.Handle("DELETE /api/tenant/company-locations/{id}", tenantChain(companyLocationOps.Delete))
		mux.Handle("POST /api/tenant/company-locations/{id}/default", tenantChain(companyLocationOps.SetDefault))

		// Tenant-scoped workflow engine + records (Phase 3).
		wf := controllers.NewWorkflowOps()
		mux.Handle("PUT /api/tenant/config/fabrication-approval-policy", tenantChain(wf.SetFabricationApprovalPolicy))
		mux.Handle("GET /api/tenant/workflows", tenantChain(wf.ListWorkflows))
		mux.Handle("GET /api/tenant/workflows/enabled", tenantChain(wf.ListEnabledWorkflows))
		mux.Handle("GET /api/tenant/workflows/{id}", tenantChain(wf.GetWorkflow))
		mux.Handle("POST /api/tenant/workflows/{id}/enabled", tenantChain(wf.SetWorkflowEnabled))
		mux.Handle("POST /api/tenant/workflows/{id}/custom-fields/enabled", tenantChain(wf.SetCustomFieldsEnabled))
		mux.Handle("POST /api/tenant/workflows/{id}/fields", tenantChain(wf.CreateField))
		mux.Handle("DELETE /api/tenant/workflows/{id}/fields/{fieldId}", tenantChain(wf.DeleteField))
		mux.Handle("GET /api/tenant/workflows/{id}/numbering", tenantChain(wf.GetNumberingConfig))
		mux.Handle("GET /api/tenant/workflows/{id}/approvers", tenantChain(wf.GetWorkflowApprovers))
		mux.Handle("PATCH /api/tenant/workflows/{id}/approvers", tenantChain(wf.SetWorkflowApprovers))
		mux.Handle("GET /api/tenant/workflows/{id}/approval-chain", tenantChain(wf.GetApprovalChain))
		mux.Handle("PUT /api/tenant/workflows/{id}/approval-chain", tenantChain(wf.SetApprovalChain))
		mux.Handle("PUT /api/tenant/workflows/{id}/numbering", tenantChain(wf.SetNumberingConfig))
		mux.Handle("GET /api/tenant/workflows/{id}/records", tenantChain(wf.ListRecords))
		mux.Handle("POST /api/tenant/workflows/{id}/records/search", tenantChain(wf.SearchRecords))
		mux.Handle("POST /api/tenant/workflows/{id}/records", tenantChain(wf.CreateRecord))
		mux.Handle("GET /api/tenant/records/approvals/pending", tenantChain(wf.PendingApprovalsQueue))
		mux.Handle("GET /api/tenant/records/{id}", tenantChain(wf.GetRecord))
		mux.Handle("PATCH /api/tenant/records/{id}", tenantChain(wf.UpdateRecord))
		mux.Handle("POST /api/tenant/records/{id}/transition", tenantChain(wf.TransitionRecord))
		mux.Handle("POST /api/tenant/records/{id}/approve", tenantChain(wf.ApproveRecord))

		// Record attachments (Cloudflare R2). r2Client (constructed above) is nil
		// when R2 env vars are absent — presign/download endpoints return 503;
		// list/metadata still work.
		attachOps := controllers.NewAttachmentOps(r2Client)
		if addr := config.AppConfig.ClamAVAddr; addr != "" {
			attachOps.WithScanner(malware.NewClient(addr, config.AppConfig.ClamAVTimeout))
			log.Println("Record attachment malware scanning is on.")
		} else {
			log.Println("CLAMAV_ADDR is not set: record attachments are not scanned for malware.")
		}
		// presign-batch must be registered before the bare /attachments routes so
		// the more-specific pattern wins in Go's http.ServeMux.
		mux.Handle("POST /api/tenant/records/{id}/attachments/presign-batch", tenantChain(attachOps.PresignBatch))
		mux.Handle("POST /api/tenant/records/{id}/attachments", tenantChain(attachOps.ConfirmAttachments))
		mux.Handle("GET /api/tenant/records/{id}/attachments", tenantChain(attachOps.ListAttachments))
		mux.Handle("GET /api/tenant/records/{id}/attachments/{attachmentId}/download", tenantChain(attachOps.DownloadAttachment))
		mux.Handle("DELETE /api/tenant/records/{id}/attachments/{attachmentId}", tenantChain(attachOps.DeleteAttachment))

		// Document importer: CSV/XLSX/DOCX/PDF -> staged candidate CRM records
		// -> review -> commit (see importer/ package doc). The worker runs on
		// its own jobqueue worker pool (JobTypeImport only), so an import
		// backlog can never starve tenant provisioning above, or vice versa.
		// Uses the same Ollama chat model as the AI assistant for DOCX/PDF
		// field extraction (ollama.NewLLMClient implements the optional
		// rag.StructuredLLMClient — see ai/ollama_llm.go); import still works
		// for CSV/XLSX without it, since tabular staging never calls the LLM.
		importWorker = importer.NewWorker(cp, tenantRouter, jobQueue, r2Client,
			newMeteredChatClient(usageRecorder))
		if aiToggler != nil && aiToggler.waker != nil {
			importWorker = importWorker.WithWaker(aiToggler.waker)
		}
		importWorker.Start(2)
		log.Println("Import worker started (2 workers, durable queue).")

		importOps := controllers.NewImportOps(r2Client, jobQueue)
		mux.Handle("POST /api/tenant/import/presign", tenantChain(importOps.Presign))
		mux.Handle("POST /api/tenant/import/jobs", tenantChain(importOps.CreateJob))
		mux.Handle("GET /api/tenant/import/jobs", tenantChain(importOps.ListJobs))
		mux.Handle("GET /api/tenant/import/jobs/{jobId}", tenantChain(importOps.GetJob))
		mux.Handle("GET /api/tenant/import/jobs/{jobId}/rows", tenantChain(importOps.ListRows))
		mux.Handle("PATCH /api/tenant/import/jobs/{jobId}/rows/{rowId}", tenantChain(importOps.UpdateRow))
		mux.Handle("POST /api/tenant/import/jobs/{jobId}/commit", tenantChain(importOps.Commit))

		// Create from document: upload a PDF/DOCX -> parser-first extraction ->
		// pre-filled New form (see docextract/ and docextractjob/). The worker
		// (concurrency 1) starts only behind DOC_EXTRACT_ENABLED; with the flag
		// off every route below answers 404. Nil interfaces, never typed nils,
		// are passed for the optional Ollama waker.
		docExtractOps := controllers.NewDocExtractOps(r2Client, jobQueue, cpPool, aiSettingsCache,
			controllers.DocExtractSettingsFromApp(config.AppConfig)).
			WithProposedActions(proposedActionRegistry, proposedActionTTL)
		mux.Handle("POST /api/tenant/document-extractions", tenantChain(docExtractOps.Create))
		mux.Handle("GET /api/tenant/document-extractions", tenantChain(docExtractOps.List))
		mux.Handle("GET /api/tenant/document-extractions/{id}", tenantChain(docExtractOps.Get))
		mux.Handle("POST /api/tenant/document-extractions/{id}/presign", tenantChain(docExtractOps.Presign))
		mux.Handle("POST /api/tenant/document-extractions/{id}/start", tenantChain(docExtractOps.Start))
		mux.Handle("POST /api/tenant/document-extractions/{id}/notify", tenantChain(docExtractOps.Notify))
		mux.Handle("POST /api/tenant/document-extractions/{id}/discard", tenantChain(docExtractOps.Discard))
		mux.Handle("POST /api/tenant/document-extractions/{id}/complete", tenantChain(docExtractOps.Complete))
		mux.Handle("POST /api/tenant/document-extractions/{id}/proposed-entities/{key}/propose", tenantChain(docExtractOps.ProposeEntity))
		if config.AppConfig.DocExtractEnabled {
			var docExtractWaker docextractjob.Waker
			if aiToggler != nil && aiToggler.waker != nil {
				docExtractWaker = aiToggler.waker
			}
			docExtractWorker = docextractjob.NewWorker(cp, tenantRouter, jobQueue, r2Client,
				newMeteredChatClient(usageRecorder), docExtractWaker, services.SendNotification,
				docextractjob.ConfigFromApp(config.AppConfig))
			docExtractWorker.Start()
			log.Println("Document extraction worker started (concurrency 1, durable queue).")
		}

		// In-app feedback tickets (bugs / feature requests / UX / performance),
		// filed by tenant staff or customer-portal users, triaged by platform
		// admins. Tickets live in the control-plane DB (see package feedback),
		// so this reuses the same tenantChain/portalChain resolution every other
		// tenant/portal route uses purely for tenancy.TenantFromContext — not
		// for a tenant-DB pool. Reporter handlers are registered TWICE (staff +
		// portal) since RequireAuth confines a portal token to /api/portal/*.
		//
		// Every pattern below is a literal string, not built from a loop
		// variable — apidocs/routes.go's AST-based generator only recognises a
		// plain string literal or the specific "prefix"+slug+"suffix" shape it
		// expands against the portal-message loop's known slugs (see
		// documentSlugs there); anything else is silently skipped or, worse,
		// misidentified as one of those slugs. A loop here previously produced
		// exactly that: phantom "invoices"/"payments"/etc. routes.
		feedbackOps := controllers.NewFeedbackOps(cp, r2Client)
		mux.Handle("POST /api/tenant/feedback", tenantChain(feedbackOps.Submit))
		mux.Handle("GET /api/tenant/feedback", tenantChain(feedbackOps.ListMine))
		mux.Handle("GET /api/tenant/feedback/unread-count", tenantChain(feedbackOps.UnreadCount))
		mux.Handle("POST /api/tenant/feedback/mark-seen", tenantChain(feedbackOps.MarkSeen))
		mux.Handle("GET /api/tenant/feedback/{id}", tenantChain(feedbackOps.Get))
		mux.Handle("POST /api/tenant/feedback/{id}/comments", tenantChain(feedbackOps.AddComment))
		mux.Handle("POST /api/tenant/feedback/{id}/attachments/presign", tenantChain(feedbackOps.PresignAttachments))
		mux.Handle("POST /api/tenant/feedback/{id}/attachments", tenantChain(feedbackOps.ConfirmAttachments))
		mux.Handle("GET /api/tenant/feedback/{id}/attachments/{attachmentId}/download", tenantChain(feedbackOps.DownloadAttachment))

		mux.Handle("POST /api/portal/feedback", portalChain(feedbackOps.Submit))
		mux.Handle("GET /api/portal/feedback", portalChain(feedbackOps.ListMine))
		mux.Handle("GET /api/portal/feedback/unread-count", portalChain(feedbackOps.UnreadCount))
		mux.Handle("POST /api/portal/feedback/mark-seen", portalChain(feedbackOps.MarkSeen))
		mux.Handle("GET /api/portal/feedback/{id}", portalChain(feedbackOps.Get))
		mux.Handle("POST /api/portal/feedback/{id}/comments", portalChain(feedbackOps.AddComment))
		mux.Handle("POST /api/portal/feedback/{id}/attachments/presign", portalChain(feedbackOps.PresignAttachments))
		mux.Handle("POST /api/portal/feedback/{id}/attachments", portalChain(feedbackOps.ConfirmAttachments))
		mux.Handle("GET /api/portal/feedback/{id}/attachments/{attachmentId}/download", portalChain(feedbackOps.DownloadAttachment))

		// Platform-admin side: cross-tenant "Support Tickets" list + detail +
		// status/priority/assignment + replies. Auth required; admin checked
		// inside each handler (matches tenantOps.requirePlatformAdmin's convention).
		feedbackAdminOps := controllers.NewFeedbackAdminOps(cp, r2Client)
		mux.Handle("GET /api/platform/feedback", middleware.RequireAuth(http.HandlerFunc(feedbackAdminOps.List)))
		mux.Handle("GET /api/platform/feedback/stats", middleware.RequireAuth(http.HandlerFunc(feedbackAdminOps.Stats)))
		mux.Handle("GET /api/platform/feedback/{id}", middleware.RequireAuth(http.HandlerFunc(feedbackAdminOps.Get)))
		mux.Handle("PATCH /api/platform/feedback/{id}", middleware.RequireAuth(http.HandlerFunc(feedbackAdminOps.Patch)))
		mux.Handle("POST /api/platform/feedback/{id}/comments", middleware.RequireAuth(http.HandlerFunc(feedbackAdminOps.AddComment)))
		mux.Handle("GET /api/platform/feedback/{id}/attachments/{attachmentId}/download", middleware.RequireAuth(http.HandlerFunc(feedbackAdminOps.DownloadAttachment)))

		// Documents: generic PDF render/send/history endpoints for the four
		// document modules, dispatching by the record's resolved workflow key
		// to the owning module's ToPrintable/Recipient/Get adapters.
		docLoaders := map[string]controllers.DocumentLoader{
			"invoice": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				inv, err := invoice.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load invoice: %w", err)
				}
				email, name := invoice.Recipient(*inv)
				printable := invoice.ToPrintable(*inv, seller)
				// A missing pay link must never block the PDF.
				if printable.PayURL, err = stripe.PayURL(ctx, pool, uuid); err != nil {
					slog.WarnContext(ctx, "invoice printed without its pay link", "invoice", uuid, "error", err)
				}
				if printable.SquareURL, err = square.PayURL(ctx, pool, uuid); err != nil {
					slog.WarnContext(ctx, "invoice printed without its Square pay link", "invoice", uuid, "error", err)
				}
				return printable,
					controllers.DocMeta{WorkflowKey: "invoice", Number: inv.Number, CustomerID: inv.Customer.ID, CurrencyID: inv.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Your Invoice " + inv.Number}, nil
			},
			"quote": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				q, err := quote.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load quote: %w", err)
				}
				email, name := quote.Recipient(*q)
				return quote.ToPrintable(*q, seller),
					controllers.DocMeta{WorkflowKey: "quote", Number: q.Number, CustomerID: q.Customer.ID, CurrencyID: q.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Your Quote " + q.Number}, nil
			},
			"estimate": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				es, err := estimate.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load estimate: %w", err)
				}
				email, name := estimate.Recipient(*es)
				return estimate.ToPrintable(*es, seller),
					controllers.DocMeta{WorkflowKey: "estimate", Number: es.Number, CustomerID: es.Customer.ID, CurrencyID: es.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Your Estimate " + es.Number}, nil
			},
			"sales_order": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				so, err := salesorder.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load sales order: %w", err)
				}
				email, name := salesorder.Recipient(*so)
				return salesorder.ToPrintable(*so, seller),
					controllers.DocMeta{WorkflowKey: "sales_order", Number: so.Number, CustomerID: so.Customer.ID, CurrencyID: so.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Your Sales Order " + so.Number}, nil
			},
			// Purchase-side "Send to Vendor" loaders below -- same shape as the
			// sales-side loaders above, except Recipient needs ctx/pool: none of
			// these four modules snapshot a vendor email on the record itself
			// (only a light VendorRef{ID,Name[,Number]}), so Recipient looks the
			// vendor up via vendors.Get.
			"vendor": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				v, err := vendors.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load vendor: %w", err)
				}
				email, name := vendors.Recipient(*v)
				return vendors.ToPrintable(*v, seller),
					controllers.DocMeta{WorkflowKey: "vendor", Number: v.Number, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Vendor Profile " + v.Number}, nil
			},
			"purchase_order": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				po, err := purchaseorder.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load purchase order: %w", err)
				}
				email, name := purchaseorder.Recipient(ctx, pool, *po)
				return purchaseorder.ToPrintable(*po, seller),
					controllers.DocMeta{WorkflowKey: "purchase_order", Number: po.Number, CurrencyID: po.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Purchase Order " + po.Number}, nil
			},
			"vendor_bill": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				vb, err := vendorbill.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load vendor bill: %w", err)
				}
				email, name := vendorbill.Recipient(ctx, pool, *vb)
				return vendorbill.ToPrintable(*vb, seller),
					controllers.DocMeta{WorkflowKey: "vendor_bill", Number: vb.Number, CurrencyID: vb.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Vendor Bill " + vb.Number}, nil
			},
			"vendor_credit": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				vc, err := vendorcredit.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load vendor credit: %w", err)
				}
				email, name := vendorcredit.Recipient(ctx, pool, *vc)
				return vendorcredit.ToPrintable(*vc, seller),
					controllers.DocMeta{WorkflowKey: "vendor_credit", Number: vc.Number, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Vendor Credit " + vc.Number}, nil
			},
			"vendor_payment": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, controllers.DocMeta, error) {
				vp, err := vendorpayment.Get(ctx, pool, uuid)
				if err != nil {
					return docpdf.PrintableDoc{}, controllers.DocMeta{}, fmt.Errorf("load vendor payment: %w", err)
				}
				email, name := vendorpayment.Recipient(ctx, pool, *vp)
				return vendorpayment.ToPrintable(*vp, seller),
					controllers.DocMeta{WorkflowKey: "vendor_payment", Number: vp.Number, CurrencyID: vp.CurrencyID, DefaultRecipientEmail: email, DefaultRecipientName: name, DefaultSubject: "Vendor Payment " + vp.Number}, nil
			},
		}
		// Send to Vendor lives on the vendor-facing AP documents (bill, payment,
		// credit) and the vendor profile itself, not on the internal purchase
		// order -- Export PDF stays available for it via docLoaders above.
		docSendDisabled := map[string]bool{"purchase_order": true}
		docOps := controllers.NewDocumentOps(docLoaders, docSendDisabled, r2Client).WithPayLinker(stripeService).WithSquarePayLinker(squareService)
		if cp != nil && tenantRouter != nil {
			docOps.WithPublicDownload(cp, tenantRouter.PoolFor)
			// Customer PDF link from the email card: no login, signed + expiring.
			// Per-IP limited: every hit renders a PDF, and the route needs no login,
			// so an unthrottled link (forwarded, or replayed) burns CPU for free.
			docLinkRateLimiter := middleware.NewRateLimiter(shutdownCtx, 0.5, 10)
			mux.Handle("GET "+controllers.DocLinkPathPrefix+"{token}", docLinkRateLimiter.PerIPFunc(docOps.DownloadByLink))
		}
		if config.AppConfig.PDFDefaultClientLogo {
			// Same client logo the app header shows, for tenants that have not
			// uploaded their own (PDF_DEFAULT_CLIENT_LOGO=false turns it off).
			docOps.WithDefaultLogo(controllers.ClientLogoPNG())
		}
		mux.Handle("GET /api/tenant/records/{id}/document/pdf", tenantChain(docOps.GetPDF))
		mux.Handle("POST /api/tenant/records/{id}/document/send", tenantChain(docOps.Send))
		mux.Handle("GET /api/tenant/records/{id}/document/sends", tenantChain(docOps.Sends))

		// Communication tab: a record's email conversation. Mail sent about a
		// Sales Order, Quote, Estimate, Invoice or Purchase Order carries its own
		// Reply-To (r-<token>@REPLY_EMAIL_DOMAIN), so the reply from Gmail/Outlook is
		// received by Resend, fetched by stonesuite-notify and forwarded to the
		// internal route below, which files it under the record. A Requisition keeps
		// team notes only (controllers.threadKinds). This backend never contacts
		// Resend. Switched off (mail goes out unchanged) while REPLY_EMAIL_DOMAIN is empty.
		var replyAddrs *recordemail.AddressStore
		if cp != nil {
			replyAddrs = recordemail.NewAddressStore(cp.Pool())
		}
		// Files on the thread (a customer's attachments, copied here by notify, and
		// the ones staff attach when replying) live in each tenant's own R2 bucket;
		// without R2 the thread still works and lists them as unavailable.
		recordEmailOps := controllers.NewRecordEmailOps(replyAddrs, config.AppConfig.ReplyEmailDomain).
			WithStorage(controllers.R2TenantStorage(r2Client))
		docOps.WithRecordEmail(recordEmailOps)
		mux.Handle("GET /api/tenant/records/{id}/emails", tenantChain(recordEmailOps.List))
		mux.Handle("POST /api/tenant/records/{id}/emails", tenantChain(recordEmailOps.Reply))
		mux.Handle("GET /api/tenant/records/{id}/emails/attachments/{attachmentId}/download", tenantChain(recordEmailOps.DownloadAttachment))
		if cp != nil && tenantRouter != nil {
			recordEmailOps.WithInbound(config.AppConfig.NotifyAPIKey, cp, tenantRouter.PoolFor)
			// Machine-only: authenticated by notify's HMAC signature (NOTIFY_API_KEY),
			// not a login. Its own per-IP limiter so it never shares a bucket with
			// login traffic.
			inboundEmailRateLimiter := middleware.NewRateLimiter(shutdownCtx, 1, 10)
			mux.Handle("POST /api/internal/email/inbound", inboundEmailRateLimiter.PerIPFunc(recordEmailOps.Inbound))
			// One request per received file, so a mail with several files needs a
			// bigger burst than the mail route; still its own bucket.
			inboundAttachmentRateLimiter := middleware.NewRateLimiter(shutdownCtx, 2, 30)
			mux.Handle("PUT /api/internal/email/inbound/{ref}/attachments/{attachmentId}", inboundAttachmentRateLimiter.PerIPFunc(recordEmailOps.InboundAttachment))
		}

		// Global search: fans a term out to every module the caller can read
		// (customer/lead/prospect + every business module's own search) and
		// returns results grouped by entity type. See globalsearch/ for the
		// registry of participating modules.
		gsOps := controllers.NewGlobalSearchOps()
		mux.Handle("GET /api/tenant/search", searchChain(gsOps.Search))

		// Unified CRM: lead, prospect, customer all backed by workflow_records.
		// Portal access is granted separately and explicitly by staff (Portal
		// Access tab / portalAccessOps below) — approving a CRM record no
		// longer auto-grants it.
		crm := controllers.NewCRMOps().
			WithCustomerChangeHook(qboAutoSync.Trigger).
			// Both CRM integrations watch the same lead/prospect/customer changes,
			// so they share this one hook slot.
			WithRecordChangeHook(func(pool *pgxpool.Pool) {
				hsAutoSync.Trigger(pool)
				sfAutoSync.Trigger(pool)
			})
		// Reference data for the unified CRM core-field selects (design-agnostic).
		crmLookups := controllers.NewCRMLookups()
		mux.Handle("GET /api/tenant/crm/lookups", middleware.ETag(tenantChain(crmLookups.GetLookups)))
		// Status / dropdown endpoints.
		mux.Handle("GET /api/tenant/crm/statuses", middleware.ETag(tenantChain(crm.AllStatuses)))
		mux.Handle("GET /api/tenant/crm/{workflowKey}/statuses", middleware.ETag(tenantChain(crm.WorkflowStatuses)))
		// Per-workflow list + create.
		mux.Handle("GET /api/tenant/crm/{workflowKey}/records", tenantChain(crm.ListRecords))
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records/search", tenantChain(crm.SearchRecords))
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records", tenantChain(crm.CreateRecord))
		// Single-record CRUD and state machine. workflowKey is accepted but ignored
		// by the handlers — they load the record by id and derive the workflow.
		// Using /{workflowKey}/records/{id} avoids ambiguity with /{workflowKey}/statuses.
		mux.Handle("GET /api/tenant/crm/{workflowKey}/records/{id}", tenantChain(crm.GetRecord))
		mux.Handle("PATCH /api/tenant/crm/{workflowKey}/records/{id}", tenantChain(crm.UpdateRecord))
		mux.Handle("DELETE /api/tenant/crm/{workflowKey}/records/{id}", tenantChain(crm.DeleteRecord))
		mux.Handle("GET /api/tenant/crm/{workflowKey}/records/{id}/transitions", tenantChain(crm.AvailableTransitions))
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records/{id}/transition", tenantChain(crm.TransitionRecord))
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records/{id}/convert", tenantChain(crm.ConvertRecord))
		// Approval: sign off (or reject) a record pending approval (v2 design).
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records/{id}/approve", tenantChain(crm.ApproveRecord))
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records/{id}/reject", tenantChain(crm.RejectRecord))
		mux.Handle("GET /api/tenant/crm/{workflowKey}/approvals/pending", tenantChain(crm.PendingApprovals))
		// Per-record audit trail.
		mux.Handle("GET /api/tenant/crm/{workflowKey}/records/{id}/audit", tenantChain(crm.RecordAudit))

		// Per-record activity log (calls/emails/meetings/notes/tasks).
		crmActivity := controllers.NewCRMActivityOps()
		mux.Handle("GET /api/tenant/crm/{workflowKey}/records/{id}/activities", tenantChain(crmActivity.List))
		mux.Handle("POST /api/tenant/crm/{workflowKey}/records/{id}/activities", tenantChain(crmActivity.Create))
		mux.Handle("PATCH /api/tenant/crm/{workflowKey}/records/{id}/activities/{activityId}", tenantChain(crmActivity.Update))
		mux.Handle("DELETE /api/tenant/crm/{workflowKey}/records/{id}/activities/{activityId}", tenantChain(crmActivity.Delete))

		// Customer-submitted notes (staff-facing view) and the invite
		// endpoint staff use to onboard a customer to the self-serve portal
		// that creates them. "customer" is a literal path segment here (not
		// {workflowKey}) since notes only ever attach to customer records.
		customerPortalAdmin := controllers.NewCustomerPortalAdminOps()
		mux.Handle("POST /api/tenant/crm/customer/records/{id}/portal-invite", tenantChain(customerPortalAdmin.PortalInvite))
		var custTxTZ *time.Location
		if tz := config.AppConfig.AutomationDefaultTimezone; tz != "" {
			custTxTZ, _ = time.LoadLocation(tz)
		}
		custTxOps := controllers.NewCustomerTransactionsOps(custTxTZ)
		mux.Handle("GET /api/tenant/crm/customer/records/{id}/transactions", tenantChain(custTxOps.List))
		mux.Handle("GET /api/tenant/crm/customer/records/{id}/transactions/summary", tenantChain(custTxOps.Summary))
		customerNoteStaff := controllers.NewCustomerNoteOps()
		mux.Handle("GET /api/tenant/crm/customer/records/{id}/notes", tenantChain(customerNoteStaff.List))
		mux.Handle("PATCH /api/tenant/crm/customer/records/{id}/notes/{noteId}", tenantChain(customerNoteStaff.UpdateStatus))
		mux.Handle("DELETE /api/tenant/crm/customer/records/{id}/notes/{noteId}", tenantChain(customerNoteStaff.Delete))

		// CRM admin: switch the tenant's database design, and configure approvers.
		mux.Handle("GET /api/tenant/admin/design-version", tenantChain(crmAdminOps.GetDesignVersion))
		mux.Handle("POST /api/tenant/admin/design-version", tenantChain(crmAdminOps.SetDesignVersion))
		mux.Handle("GET /api/tenant/config/approvers", tenantChain(crmAdminOps.ListApprovers))
		mux.Handle("POST /api/tenant/config/approvers", tenantChain(crmAdminOps.CreateApprover))
		mux.Handle("DELETE /api/tenant/config/approvers/{id}", tenantChain(crmAdminOps.DeleteApprover))

		// Inventory: shared item catalog (Sales Order line items reference it).
		inv := controllers.NewInventoryOps().WithItemChangeHook(qboAutoSync.Trigger)
		mux.Handle("GET /api/tenant/inventory/items", tenantChain(inv.List))
		mux.Handle("POST /api/tenant/inventory/items/search", tenantChain(inv.Search))
		mux.Handle("POST /api/tenant/inventory/items", tenantChain(inv.Create))
		mux.Handle("GET /api/tenant/inventory/items/{uuid}", tenantChain(inv.Get))
		mux.Handle("PATCH /api/tenant/inventory/items/{uuid}", tenantChain(inv.Update))
		mux.Handle("DELETE /api/tenant/inventory/items/{uuid}", tenantChain(inv.Delete))
		mux.Handle("GET /api/tenant/inventory/items/{uuid}/history", tenantChain(inv.History))
		mux.Handle("GET /api/tenant/inventory/items/{uuid}/stock", tenantChain(inv.StockForItem))
		mux.Handle("POST /api/tenant/inventory/stock/totals", tenantChain(inv.StockTotals))
		mux.Handle("PATCH /api/tenant/inventory/stock/reorder-point", tenantChain(inv.SetReorderPoint))

		// Kits: named groups of catalog items sold together ("Kitchen"). Same
		// inventory_item grant as the items they hold.
		mux.Handle("GET /api/tenant/inventory/kits", tenantChain(inv.ListKits))
		mux.Handle("POST /api/tenant/inventory/kits/search", tenantChain(inv.SearchKits))
		mux.Handle("POST /api/tenant/inventory/kits", tenantChain(inv.CreateKit))
		mux.Handle("GET /api/tenant/inventory/kits/{uuid}", tenantChain(inv.GetKit))
		mux.Handle("PATCH /api/tenant/inventory/kits/{uuid}", tenantChain(inv.UpdateKit))
		mux.Handle("DELETE /api/tenant/inventory/kits/{uuid}", tenantChain(inv.DeleteKit))

		// Inventory vocabularies. Registered BEFORE the {uuid} routes above
		// would matter only if they shared a prefix — they do not, but the
		// lookups routes are what unblock every inventory form, since nothing
		// in the app previously returned lkp_unit or lkp_warehouse and
		// inventory_item_unit_id is NOT NULL.
		invLookup := controllers.NewInventoryLookupOps()
		mux.Handle("GET /api/tenant/inventory/lookups", middleware.ETag(tenantChain(invLookup.All)))
		mux.Handle("GET /api/tenant/inventory/lookups/{kind}", middleware.ETag(tenantChain(invLookup.List)))
		mux.Handle("POST /api/tenant/inventory/lookups/{kind}", tenantChain(invLookup.Create))
		mux.Handle("PATCH /api/tenant/inventory/lookups/{kind}/{id}", tenantChain(invLookup.Update))
		mux.Handle("DELETE /api/tenant/inventory/lookups/{kind}/{id}", tenantChain(invLookup.Delete))

		// Locations inventory can hold stock in (read-only): a warehouse IS a
		// company_location, managed only from Configuration -> Company Info.
		invWh := controllers.NewInventoryWarehouseOps()
		mux.Handle("GET /api/tenant/inventory/warehouses", tenantChain(invWh.List))
		mux.Handle("GET /api/tenant/inventory/warehouses/{uuid}", tenantChain(invWh.Get))

		// Bins: yards, racks, A-frames, aisles and shelves inside a warehouse.
		invBin := controllers.NewInventoryBinOps()
		mux.Handle("GET /api/tenant/inventory/bins", tenantChain(invBin.List))
		mux.Handle("GET /api/tenant/inventory/bins/tree", tenantChain(invBin.Tree))
		mux.Handle("POST /api/tenant/inventory/bins", tenantChain(invBin.Create))
		mux.Handle("GET /api/tenant/inventory/bins/{uuid}", tenantChain(invBin.Get))
		mux.Handle("GET /api/tenant/inventory/bins/{uuid}/history", tenantChain(invBin.History))
		mux.Handle("PATCH /api/tenant/inventory/bins/{uuid}", tenantChain(invBin.Update))
		mux.Handle("DELETE /api/tenant/inventory/bins/{uuid}", tenantChain(invBin.Delete))

		// Bundles: banded pallets of slabs that are handled as a set. Stock lives
		// on the member units, never on the bundle, so none of these routes
		// touches the ledger.
		invBundle := controllers.NewInventoryBundleOps()
		mux.Handle("GET /api/tenant/inventory/bundles", tenantChain(invBundle.List))
		mux.Handle("POST /api/tenant/inventory/bundles", tenantChain(invBundle.Create))
		mux.Handle("GET /api/tenant/inventory/bundles/{uuid}", tenantChain(invBundle.Get))
		mux.Handle("PATCH /api/tenant/inventory/bundles/{uuid}", tenantChain(invBundle.Update))
		mux.Handle("DELETE /api/tenant/inventory/bundles/{uuid}", tenantChain(invBundle.Delete))
		mux.Handle("GET /api/tenant/inventory/bundles/{uuid}/members", tenantChain(invBundle.Members))
		mux.Handle("POST /api/tenant/inventory/bundles/{uuid}/members", tenantChain(invBundle.AddMembers))
		mux.Handle("DELETE /api/tenant/inventory/bundles/{uuid}/members", tenantChain(invBundle.RemoveMembers))
		mux.Handle("POST /api/tenant/inventory/bundles/{uuid}/seal", tenantChain(invBundle.Seal))
		mux.Handle("POST /api/tenant/inventory/bundles/{uuid}/break", tenantChain(invBundle.Break))
		mux.Handle("PATCH /api/tenant/inventory/bundles/{uuid}/bin", tenantChain(invBundle.MoveBin))

		// Phase 3 stock documents. Each is a status document: draft, approval,
		// then a post that is the only move touching stock.
		invAdj := controllers.NewInventoryAdjustmentOps()
		mux.Handle("GET /api/tenant/inventory/adjustments", tenantChain(invAdj.List))
		mux.Handle("POST /api/tenant/inventory/adjustments/search", tenantChain(invAdj.Search))
		mux.Handle("POST /api/tenant/inventory/adjustments", tenantChain(invAdj.Create))
		mux.Handle("GET /api/tenant/inventory/adjustments/{uuid}", tenantChain(invAdj.Get))
		mux.Handle("PATCH /api/tenant/inventory/adjustments/{uuid}", tenantChain(invAdj.Update))
		mux.Handle("DELETE /api/tenant/inventory/adjustments/{uuid}", tenantChain(invAdj.Delete))
		mux.Handle("POST /api/tenant/inventory/adjustments/{uuid}/transition", tenantChain(invAdj.Transition))
		mux.Handle("POST /api/tenant/inventory/adjustments/{uuid}/post", tenantChain(invAdj.Post))
		mux.Handle("GET /api/tenant/inventory/adjustments/{uuid}/history", tenantChain(invAdj.History))

		invTrf := controllers.NewInventoryTransferOps()
		mux.Handle("GET /api/tenant/inventory/transfers", tenantChain(invTrf.List))
		mux.Handle("POST /api/tenant/inventory/transfers/search", tenantChain(invTrf.Search))
		mux.Handle("GET /api/tenant/inventory/transfers/in-transit", tenantChain(invTrf.InTransit))
		mux.Handle("POST /api/tenant/inventory/transfers", tenantChain(invTrf.Create))
		mux.Handle("GET /api/tenant/inventory/transfers/{uuid}", tenantChain(invTrf.Get))
		mux.Handle("PATCH /api/tenant/inventory/transfers/{uuid}", tenantChain(invTrf.Update))
		mux.Handle("DELETE /api/tenant/inventory/transfers/{uuid}", tenantChain(invTrf.Delete))
		mux.Handle("POST /api/tenant/inventory/transfers/{uuid}/transition", tenantChain(invTrf.Transition))
		mux.Handle("POST /api/tenant/inventory/transfers/{uuid}/ship", tenantChain(invTrf.Ship))
		mux.Handle("POST /api/tenant/inventory/transfers/{uuid}/receive", tenantChain(invTrf.Receive))
		mux.Handle("GET /api/tenant/inventory/transfers/{uuid}/history", tenantChain(invTrf.History))

		// Bin transfers: the document that moves slabs between bins inside one
		// location. Approved through the approvalchain engine like the Sales and
		// Purchases records; Complete is the only call that moves a slab.
		invBinTrf := controllers.NewBinTransferOps()
		mux.Handle("GET /api/tenant/inventory/bin-transfers", tenantChain(invBinTrf.List))
		mux.Handle("POST /api/tenant/inventory/bin-transfers/search", tenantChain(invBinTrf.Search))
		mux.Handle("POST /api/tenant/inventory/bin-transfers", tenantChain(invBinTrf.Create))
		mux.Handle("GET /api/tenant/inventory/bin-transfers/{uuid}", tenantChain(invBinTrf.Get))
		mux.Handle("PATCH /api/tenant/inventory/bin-transfers/{uuid}", tenantChain(invBinTrf.Update))
		mux.Handle("DELETE /api/tenant/inventory/bin-transfers/{uuid}", tenantChain(invBinTrf.Delete))
		mux.Handle("POST /api/tenant/inventory/bin-transfers/{uuid}/transition", tenantChain(invBinTrf.Transition))
		mux.Handle("POST /api/tenant/inventory/bin-transfers/{uuid}/approve", tenantChain(invBinTrf.Approve))
		mux.Handle("POST /api/tenant/inventory/bin-transfers/{uuid}/reject", tenantChain(invBinTrf.Reject))
		mux.Handle("POST /api/tenant/inventory/bin-transfers/{uuid}/complete", tenantChain(invBinTrf.Complete))
		mux.Handle("GET /api/tenant/inventory/bin-transfers/{uuid}/history", tenantChain(invBinTrf.History))

		// Employees (Configuration > Employee): the staff directory. A new employee
		// goes through the approval chain configured under Configure > Workflows >
		// Employee, and an Active one gets a vendor record of type "Employee".
		cfgEmp := controllers.NewEmployeeOps()
		mux.Handle("GET /api/tenant/employees", tenantChain(cfgEmp.List))
		mux.Handle("POST /api/tenant/employees/search", tenantChain(cfgEmp.Search))
		mux.Handle("POST /api/tenant/employees", tenantChain(cfgEmp.Create))
		mux.Handle("GET /api/tenant/employees/{uuid}", tenantChain(cfgEmp.Get))
		mux.Handle("PATCH /api/tenant/employees/{uuid}", tenantChain(cfgEmp.Update))
		mux.Handle("POST /api/tenant/employees/{uuid}/transition", tenantChain(cfgEmp.Transition))
		mux.Handle("POST /api/tenant/employees/{uuid}/approve", tenantChain(cfgEmp.Approve))
		mux.Handle("POST /api/tenant/employees/{uuid}/reject", tenantChain(cfgEmp.Reject))
		mux.Handle("GET /api/tenant/employees/{uuid}/history", tenantChain(cfgEmp.History))

		invCnt := controllers.NewInventoryCountOps()
		mux.Handle("GET /api/tenant/inventory/counts", tenantChain(invCnt.List))
		mux.Handle("POST /api/tenant/inventory/counts/search", tenantChain(invCnt.Search))
		mux.Handle("POST /api/tenant/inventory/counts", tenantChain(invCnt.Create))
		mux.Handle("GET /api/tenant/inventory/counts/{uuid}", tenantChain(invCnt.Get))
		mux.Handle("PATCH /api/tenant/inventory/counts/{uuid}", tenantChain(invCnt.Update))
		mux.Handle("DELETE /api/tenant/inventory/counts/{uuid}", tenantChain(invCnt.Delete))
		mux.Handle("POST /api/tenant/inventory/counts/{uuid}/freeze", tenantChain(invCnt.Freeze))
		mux.Handle("POST /api/tenant/inventory/counts/{uuid}/counts", tenantChain(invCnt.RecordCounts))
		mux.Handle("POST /api/tenant/inventory/counts/{uuid}/unexpected", tenantChain(invCnt.AddUnexpected))
		mux.Handle("POST /api/tenant/inventory/counts/{uuid}/transition", tenantChain(invCnt.Transition))
		mux.Handle("POST /api/tenant/inventory/counts/{uuid}/post", tenantChain(invCnt.Post))
		mux.Handle("GET /api/tenant/inventory/counts/{uuid}/history", tenantChain(invCnt.History))

		// Chart of Accounts — Finance section master data.
		{
			coa := controllers.NewChartOfAccountsOps(cipher)
			mux.Handle("GET /api/tenant/finance/accounts", tenantChain(coa.List))
			mux.Handle("POST /api/tenant/finance/accounts/search", tenantChain(coa.Search))
			mux.Handle("GET /api/tenant/finance/accounts/tree", tenantChain(coa.Tree))
			mux.Handle("GET /api/tenant/finance/accounts/categories", tenantChain(coa.Categories))
			mux.Handle("POST /api/tenant/finance/accounts/categories", tenantChain(coa.CreateCategory))
			mux.Handle("PATCH /api/tenant/finance/accounts/categories/{id}", tenantChain(coa.RenameCategory))
			mux.Handle("POST /api/tenant/finance/accounts/subcategories", tenantChain(coa.CreateSubCategory))
			mux.Handle("PATCH /api/tenant/finance/accounts/subcategories/{id}", tenantChain(coa.RenameSubCategory))
			mux.Handle("PATCH /api/tenant/finance/accounts/bulk", tenantChain(coa.BulkUpdate))
			mux.Handle("POST /api/tenant/finance/accounts", tenantChain(coa.Create))
			mux.Handle("GET /api/tenant/finance/accounts/{uuid}", tenantChain(coa.Get))
			mux.Handle("PATCH /api/tenant/finance/accounts/{uuid}", tenantChain(coa.Update))
			mux.Handle("DELETE /api/tenant/finance/accounts/{uuid}", tenantChain(coa.Delete))
			mux.Handle("GET /api/tenant/finance/accounts/{uuid}/history", tenantChain(coa.History))
			mux.Handle("GET /api/tenant/finance/account-defaults", tenantChain(coa.Defaults))
			mux.Handle("PATCH /api/tenant/finance/account-defaults/{slotKey}", tenantChain(coa.RepointDefault))
		}

		// Cash Transfer: second module of the Finance section — moves funds
		// between two Cash/Bank GL accounts. /post creates a balanced journal
		// entry (debit destination, credit source) and updates both accounts'
		// running balances; /reverse creates the reversing entry. Neither can
		// run twice (spec docs/superpowers/specs/2026-07-28-cash-transfer-design.md).
		ctOps := controllers.NewCashTransferOps()
		mux.Handle("GET /api/tenant/finance/cash-transfers", tenantChain(ctOps.List))
		mux.Handle("POST /api/tenant/finance/cash-transfers/search", tenantChain(ctOps.Search))
		mux.Handle("POST /api/tenant/finance/cash-transfers", tenantChain(ctOps.Create))
		mux.Handle("GET /api/tenant/finance/cash-transfers/{uuid}", tenantChain(ctOps.Get))
		mux.Handle("PATCH /api/tenant/finance/cash-transfers/{uuid}", tenantChain(ctOps.Update))
		mux.Handle("DELETE /api/tenant/finance/cash-transfers/{uuid}", tenantChain(ctOps.Delete))
		mux.Handle("POST /api/tenant/finance/cash-transfers/{uuid}/transition", tenantChain(ctOps.Transition))
		mux.Handle("POST /api/tenant/finance/cash-transfers/{uuid}/post", tenantChain(ctOps.Post))
		mux.Handle("POST /api/tenant/finance/cash-transfers/{uuid}/reverse", tenantChain(ctOps.Reverse))
		mux.Handle("GET /api/tenant/finance/cash-transfers/{uuid}/audit", tenantChain(ctOps.Audit))

		// Accounting Periods: the fiscal calendar that gates every GL write.
		// The enforcement itself lives in journal.CreateEntry, not here — these
		// routes only open and close the periods it consults. Close/reopen take
		// a list, so the single-period case is the one-element call
		// (spec docs/superpowers/specs/2026-07-31-accounting-period-management-design.md).
		apOps := controllers.NewAccountingPeriodOps()
		mux.Handle("GET /api/tenant/finance/accounting-calendar", tenantChain(apOps.Calendar))
		mux.Handle("POST /api/tenant/finance/accounting-calendar/setup", tenantChain(apOps.Setup))
		mux.Handle("GET /api/tenant/finance/fiscal-years", tenantChain(apOps.FiscalYears))
		mux.Handle("POST /api/tenant/finance/fiscal-years", tenantChain(apOps.GenerateYear))
		mux.Handle("GET /api/tenant/finance/accounting-periods", tenantChain(apOps.List))
		mux.Handle("GET /api/tenant/finance/accounting-periods/current", tenantChain(apOps.Current))
		mux.Handle("POST /api/tenant/finance/accounting-periods/close", tenantChain(apOps.Close))
		mux.Handle("POST /api/tenant/finance/accounting-periods/reopen", tenantChain(apOps.Reopen))
		mux.Handle("POST /api/tenant/finance/accounting-periods/lock-ap", tenantChain(apOps.LockAP))
		mux.Handle("POST /api/tenant/finance/accounting-periods/unlock-ap", tenantChain(apOps.UnlockAP))
		mux.Handle("POST /api/tenant/finance/accounting-periods/lock-ar", tenantChain(apOps.LockAR))
		mux.Handle("POST /api/tenant/finance/accounting-periods/unlock-ar", tenantChain(apOps.UnlockAR))
		mux.Handle("POST /api/tenant/finance/accounting-periods/lock-gl", tenantChain(apOps.LockGL))
		mux.Handle("POST /api/tenant/finance/accounting-periods/unlock-gl", tenantChain(apOps.UnlockGL))
		mux.Handle("GET /api/tenant/finance/accounting-periods/{uuid}", tenantChain(apOps.Get))
		mux.Handle("GET /api/tenant/finance/accounting-periods/{uuid}/history", tenantChain(apOps.History))

		// Sales Order: dedicated relational module (header + line items), a
		// sibling of the CRM customer table — not served through the generic
		// /api/tenant/crm/{workflowKey} JSONB router.
		so := controllers.NewSalesOrderOps(cp)
		mux.Handle("GET /api/tenant/sales-orders", tenantChain(so.List))
		mux.Handle("POST /api/tenant/sales-orders/search", tenantChain(so.Search))
		mux.Handle("POST /api/tenant/sales-orders", tenantChain(so.Create))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}", tenantChain(so.Get))
		mux.Handle("PATCH /api/tenant/sales-orders/{uuid}", tenantChain(so.Update))
		mux.Handle("DELETE /api/tenant/sales-orders/{uuid}", tenantChain(so.Delete))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/transition", tenantChain(so.Transition))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/approve", tenantChain(so.Approve))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/reject", tenantChain(so.Reject))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/convert", tenantChain(so.Convert))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/inventory", tenantChain(so.Inventory))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/audit", tenantChain(so.Audit))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/customer-order-form", tenantChain(so.CustomerOrderForm))
		mux.Handle("PUT /api/tenant/sales-orders/{uuid}/customer-order-form", tenantChain(so.UpdateCustomerOrderForm))
		mux.Handle("GET /api/tenant/sales-orders/schedule", tenantChain(so.ScheduleFeed))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/schedule", tenantChain(so.Schedule))
		mux.Handle("PATCH /api/tenant/sales-orders/{uuid}/schedule/{code}", tenantChain(so.UpdateScheduleActivity))

		// Countertop drawing editor: saved document, version history, and restore
		// (build spec §5 Task 5 / §6). Follows the sales order itself for RBAC
		// and scope, same as customer-order-form above.
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/drawing", tenantChain(so.GetDrawing))
		mux.Handle("PUT /api/tenant/sales-orders/{uuid}/drawing", tenantChain(so.PutDrawing))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/drawing/versions", tenantChain(so.ListDrawingVersions))
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/drawing/versions/{version}", tenantChain(so.GetDrawingVersion))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/drawing/versions/{version}/restore", tenantChain(so.RestoreDrawingVersion))
		// The slabs the Material drawing lays pieces on: adding one reserves it for the order.
		soDrawingSlabs := controllers.NewSalesOrderDrawingSlabOps(so, r2Client)
		mux.Handle("GET /api/tenant/sales-orders/{uuid}/drawing/slab-options", tenantChain(soDrawingSlabs.Options))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/drawing/slabs", tenantChain(soDrawingSlabs.Hold))
		mux.Handle("DELETE /api/tenant/sales-orders/{uuid}/drawing/slabs/{slabId}", tenantChain(soDrawingSlabs.Release))
		mux.Handle("GET /api/tenant/settings/edge-codes", tenantChain(controllers.GetEdgeCodes))
		// The shop's own edge types for the Edges tool (name, price, alias, colour, finish).
		// Reading is open to any tenant user; writing needs sales_order:update.
		mux.Handle("GET /api/tenant/settings/edge-types", tenantChain(controllers.GetEdgeTypes))
		mux.Handle("POST /api/tenant/settings/edge-types", tenantChain(controllers.CreateEdgeType))
		mux.Handle("PUT /api/tenant/settings/edge-types/{id}", tenantChain(controllers.UpdateEdgeType))
		// The shop's own attached-profile types for the Profiles tool (name, price, alias,
		// colour, measurement presets, angle, finish). Reading is open to any tenant user;
		// writing needs sales_order:update.
		mux.Handle("GET /api/tenant/settings/attached-profile-types", tenantChain(controllers.GetAttachedProfileTypes))
		mux.Handle("POST /api/tenant/settings/attached-profile-types", tenantChain(controllers.CreateAttachedProfileType))
		mux.Handle("PUT /api/tenant/settings/attached-profile-types/{id}", tenantChain(controllers.UpdateAttachedProfileType))
		mux.Handle("GET /api/tenant/settings/cutout-types", tenantChain(controllers.GetCutoutTypes))

		// Fabrication & Installation: a production job spawned from a sales order,
		// tracking a stone order through 16 shop-floor statuses with serialized
		// slab allocation, a 16-step checklist, and dual approval gates. Guarded
		// by installation:*; slab routes additionally require inventory_item:*.
		fj := controllers.NewFabricationOps(cp)
		mux.Handle("GET /api/tenant/fabrication-jobs", tenantChain(fj.List))
		mux.Handle("POST /api/tenant/fabrication-jobs/search", tenantChain(fj.Search))
		mux.Handle("POST /api/tenant/fabrication-jobs", tenantChain(fj.Create))
		mux.Handle("POST /api/tenant/sales-orders/{uuid}/fabricate", tenantChain(fj.Fabricate))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}", tenantChain(fj.Get))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/templates", tenantChain(fj.Templates))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/templates", tenantChain(fj.SubmitTemplate))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/wip-transfers", tenantChain(fj.TransferMaterialToWIP))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/material-allocations", tenantChain(fj.AllocateMaterial))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/shortage-purchase-orders", tenantChain(fj.CreateShortagePurchase))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/shortage-purchase-orders", tenantChain(fj.ProcurementOrders))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/procurement-action", tenantChain(fj.ProcurementAction))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/material-releases", tenantChain(fj.ReleaseMaterial))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/wip-options", tenantChain(fj.WIPOptions))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/templates/{revision}/decision", tenantChain(fj.DecideTemplate))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/templates/{revision}/customer-approval", tenantChain(fj.RecordTemplateCustomerApproval))
		mux.Handle("PATCH /api/tenant/fabrication-jobs/{uuid}", tenantChain(fj.Update))
		mux.Handle("DELETE /api/tenant/fabrication-jobs/{uuid}", tenantChain(fj.Delete))
		mux.Handle("PUT /api/tenant/fabrication-jobs/{uuid}/fabrication/status", tenantChain(fj.Transition))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/hold", tenantChain(fj.Hold))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/resume", tenantChain(fj.Resume))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/approve", tenantChain(fj.Approve))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/steps", tenantChain(fj.Steps))
		mux.Handle("PATCH /api/tenant/fabrication-jobs/{uuid}/steps/{stepCode}", tenantChain(fj.UpdateStep))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/slabs", tenantChain(fj.JobSlabs))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/materials", tenantChain(fj.JobMaterials))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/slabs", tenantChain(fj.AllocateSlab))
		mux.Handle("DELETE /api/tenant/fabrication-jobs/{uuid}/slabs/{slabUuid}", tenantChain(fj.DeallocateSlab))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/slabs/{slabUuid}/disposition", tenantChain(fj.Disposition))
		mux.Handle("POST /api/tenant/fabrication-jobs/{uuid}/pieces", tenantChain(fj.AddPiece))
		mux.Handle("PATCH /api/tenant/fabrication-jobs/{uuid}/pieces/{pieceUuid}", tenantChain(fj.UpdatePiece))
		mux.Handle("DELETE /api/tenant/fabrication-jobs/{uuid}/pieces/{pieceUuid}", tenantChain(fj.RemovePiece))

		// Install schedule: template/install/service visits booked against fabrication
		// jobs. Guarded by install_appointment:*; booking also needs installation:read
		// on the job. crew-options is a literal segment, so it wins over {uuid}.
		installSched := controllers.NewInstallScheduleOps(custTxTZ)
		mux.Handle("GET /api/tenant/install-appointments", tenantChain(installSched.Feed))
		mux.Handle("GET /api/tenant/install-appointments/crew-options", tenantChain(installSched.CrewOptions))
		mux.Handle("POST /api/tenant/install-appointments", tenantChain(installSched.Create))
		mux.Handle("GET /api/tenant/install-appointments/{uuid}", tenantChain(installSched.Get))
		mux.Handle("PATCH /api/tenant/install-appointments/{uuid}", tenantChain(installSched.Update))
		mux.Handle("POST /api/tenant/install-appointments/{uuid}/cancel", tenantChain(installSched.Cancel))
		mux.Handle("POST /api/tenant/install-appointments/{uuid}/complete", tenantChain(installSched.Complete))
		mux.Handle("GET /api/tenant/install-appointments/{uuid}/history", tenantChain(installSched.History))
		mux.Handle("GET /api/tenant/fabrication-jobs/{uuid}/install-appointments", tenantChain(installSched.ListForJob))

		// Serialized physical stock — individual slabs and the remnants cut from
		// them. Guarded by inventory_unit:*, which tenant/schema.sql backfills
		// from inventory_item:* so no existing role loses access.
		invUnit := controllers.NewInventoryUnitOps()
		mux.Handle("GET /api/tenant/inventory/units", tenantChain(invUnit.List))
		mux.Handle("POST /api/tenant/inventory/units/search", tenantChain(invUnit.Search))
		mux.Handle("POST /api/tenant/inventory/units/summary", tenantChain(invUnit.Summary))
		mux.Handle("GET /api/tenant/inventory/units/remnants", tenantChain(invUnit.Remnants))
		mux.Handle("GET /api/tenant/inventory/units/{uuid}", tenantChain(invUnit.Get))
		mux.Handle("PATCH /api/tenant/inventory/units/{uuid}/bin", tenantChain(invUnit.MoveBin))
		mux.Handle("POST /api/tenant/inventory/units/{uuid}/scrap", tenantChain(invUnit.Scrap))
		mux.Handle("POST /api/tenant/inventory/units/{uuid}/cut", tenantChain(invUnit.Cut))
		mux.Handle("POST /api/tenant/inventory/units/{uuid}/reserve", tenantChain(invUnit.Reserve))
		mux.Handle("POST /api/tenant/inventory/units/{uuid}/release", tenantChain(invUnit.ReleaseReservation))
		mux.Handle("POST /api/tenant/inventory/units/{uuid}/inspection", tenantChain(invUnit.Inspect))
		mux.Handle("GET /api/tenant/inventory/units/{uuid}/history", tenantChain(invUnit.History))
		// The picture of one slab (R2-backed; 503 when storage is not configured).
		invUnitPhoto := controllers.NewInventoryUnitPhotoOps(r2Client)
		mux.Handle("GET /api/tenant/inventory/units/{uuid}/photo", tenantChain(invUnitPhoto.Get))
		mux.Handle("PUT /api/tenant/inventory/units/{uuid}/photo", tenantChain(invUnitPhoto.Upload))
		mux.Handle("DELETE /api/tenant/inventory/units/{uuid}/photo", tenantChain(invUnitPhoto.Delete))

		// The original /inventory/slabs/* paths, served by the same handlers so
		// the frontend can migrate to /units without a flag day. Remove once it
		// has.
		mux.Handle("GET /api/tenant/inventory/slabs/{uuid}", tenantChain(invUnit.Get))
		mux.Handle("POST /api/tenant/inventory/slabs/{uuid}/scrap", tenantChain(invUnit.Scrap))

		// Estimate: dedicated v2 relational module (header + line items + approval),
		// a sibling of Sales Order/Invoice — not served through the generic
		// /api/tenant/crm/{workflowKey} JSONB router.
		est := controllers.NewEstimateOps()
		mux.Handle("GET /api/tenant/estimates", tenantChain(est.List))
		mux.Handle("POST /api/tenant/estimates/search", tenantChain(est.Search))
		mux.Handle("POST /api/tenant/estimates", tenantChain(est.Create))
		mux.Handle("GET /api/tenant/estimates/{uuid}", tenantChain(est.Get))
		mux.Handle("PATCH /api/tenant/estimates/{uuid}", tenantChain(est.Update))
		mux.Handle("DELETE /api/tenant/estimates/{uuid}", tenantChain(est.Delete))
		mux.Handle("POST /api/tenant/estimates/{uuid}/transition", tenantChain(est.Transition))
		mux.Handle("POST /api/tenant/estimates/{uuid}/approve", tenantChain(est.Approve))
		mux.Handle("POST /api/tenant/estimates/{uuid}/reject", tenantChain(est.Reject))
		mux.Handle("POST /api/tenant/estimates/{uuid}/convert", tenantChain(est.Convert))
		mux.Handle("GET /api/tenant/estimates/{uuid}/audit", tenantChain(est.Audit))

		// Quote: dedicated v2 relational module (header + line items + approval),
		// a sibling of Estimate — not served through the generic JSONB router.
		quo := controllers.NewQuoteOps(cp)
		mux.Handle("GET /api/tenant/quotes", tenantChain(quo.List))
		mux.Handle("POST /api/tenant/quotes/search", tenantChain(quo.Search))
		mux.Handle("POST /api/tenant/quotes", tenantChain(quo.Create))
		mux.Handle("GET /api/tenant/quotes/{uuid}", tenantChain(quo.Get))
		mux.Handle("PATCH /api/tenant/quotes/{uuid}", tenantChain(quo.Update))
		mux.Handle("DELETE /api/tenant/quotes/{uuid}", tenantChain(quo.Delete))
		mux.Handle("POST /api/tenant/quotes/{uuid}/transition", tenantChain(quo.Transition))
		mux.Handle("POST /api/tenant/quotes/{uuid}/approve", tenantChain(quo.Approve))
		mux.Handle("POST /api/tenant/quotes/{uuid}/reject", tenantChain(quo.Reject))
		mux.Handle("POST /api/tenant/quotes/{uuid}/convert", tenantChain(quo.Convert))
		mux.Handle("GET /api/tenant/quotes/{uuid}/audit", tenantChain(quo.Audit))

		// Vendor: dedicated relational module (supplier/contractor directory,
		// modeled on schema.org Person ∩ Organization) — a sibling of the CRM
		// customer table and Sales Order, not the generic
		// /api/tenant/crm/{workflowKey} JSONB router.
		vnd := controllers.NewVendorOps()
		mux.Handle("GET /api/tenant/vendors", tenantChain(vnd.List))
		mux.Handle("POST /api/tenant/vendors/search", tenantChain(vnd.Search))
		mux.Handle("POST /api/tenant/vendors", tenantChain(vnd.Create))
		mux.Handle("GET /api/tenant/vendors/{uuid}", tenantChain(vnd.Get))
		mux.Handle("PATCH /api/tenant/vendors/{uuid}", tenantChain(vnd.Update))
		mux.Handle("DELETE /api/tenant/vendors/{uuid}", tenantChain(vnd.Delete))
		mux.Handle("POST /api/tenant/vendors/{uuid}/transition", tenantChain(vnd.Transition))
		mux.Handle("GET /api/tenant/vendors/{uuid}/audit", tenantChain(vnd.Audit))
		var vndTxTZ *time.Location
		if tz := config.AppConfig.AutomationDefaultTimezone; tz != "" {
			vndTxTZ, _ = time.LoadLocation(tz)
		}
		vndTx := controllers.NewVendorTransactionsOps(vndTxTZ, middleware.NewUserRateLimiter(
			float64(time.Second)/float64(controllers.VendorTxExportRefill), controllers.VendorTxExportBurst))
		mux.Handle("GET /api/tenant/vendors/{uuid}/transactions", tenantChain(vndTx.List))
		mux.Handle("GET /api/tenant/vendors/{uuid}/transactions/summary", tenantChain(vndTx.Summary))
		mux.Handle("GET /api/tenant/vendors/{uuid}/transactions/aging", tenantChain(vndTx.Aging))
		mux.Handle("GET /api/tenant/vendors/{uuid}/transactions/scheduled", tenantChain(vndTx.Scheduled))
		mux.Handle("GET /api/tenant/vendors/{uuid}/transactions/chain", tenantChain(vndTx.Chain))
		mux.Handle("GET /api/tenant/vendors/{uuid}/transactions/export.csv", tenantChain(vndTx.Export))

		// Requisition: dedicated v2 relational module (header + line items +
		// approval), the internal request-to-buy raised before a vendor or
		// price is finalized — one step upstream of Purchase Order in the
		// procurement chain. Not served through the generic JSONB router.
		reqnOps := controllers.NewRequisitionOps()
		mux.Handle("GET /api/tenant/requisitions", tenantChain(reqnOps.List))
		mux.Handle("POST /api/tenant/requisitions/search", tenantChain(reqnOps.Search))
		mux.Handle("POST /api/tenant/requisitions", tenantChain(reqnOps.Create))
		mux.Handle("GET /api/tenant/requisitions/{uuid}", tenantChain(reqnOps.Get))
		mux.Handle("PATCH /api/tenant/requisitions/{uuid}", tenantChain(reqnOps.Update))
		mux.Handle("DELETE /api/tenant/requisitions/{uuid}", tenantChain(reqnOps.Delete))
		mux.Handle("POST /api/tenant/requisitions/{uuid}/transition", tenantChain(reqnOps.Transition))
		mux.Handle("POST /api/tenant/requisitions/{uuid}/approve", tenantChain(reqnOps.Approve))
		mux.Handle("POST /api/tenant/requisitions/{uuid}/reject", tenantChain(reqnOps.Reject))
		mux.Handle("POST /api/tenant/requisitions/{uuid}/convert", tenantChain(reqnOps.Convert))
		mux.Handle("GET /api/tenant/requisitions/{uuid}/audit", tenantChain(reqnOps.Audit))

		// Purchase Order: dedicated v2 relational module (header + line items +
		// receiving progress + approval), the first Purchases document module —
		// a sibling of Estimate/Quote/Invoice, addressed to a Vendor. Not served
		// through the generic JSONB router.
		poOps := controllers.NewPurchaseOrderOps().WithVendorSender(docOps)
		mux.Handle("GET /api/tenant/purchase-orders", tenantChain(poOps.List))
		mux.Handle("POST /api/tenant/purchase-orders/search", tenantChain(poOps.Search))
		mux.Handle("POST /api/tenant/purchase-orders", tenantChain(poOps.Create))
		mux.Handle("GET /api/tenant/purchase-orders/{uuid}", tenantChain(poOps.Get))
		mux.Handle("PATCH /api/tenant/purchase-orders/{uuid}", tenantChain(poOps.Update))
		mux.Handle("DELETE /api/tenant/purchase-orders/{uuid}", tenantChain(poOps.Delete))
		mux.Handle("POST /api/tenant/purchase-orders/{uuid}/transition", tenantChain(poOps.Transition))
		mux.Handle("POST /api/tenant/purchase-orders/{uuid}/resend", tenantChain(poOps.ResendToVendor))
		mux.Handle("POST /api/tenant/purchase-orders/{uuid}/approve", tenantChain(poOps.Approve))
		mux.Handle("POST /api/tenant/purchase-orders/{uuid}/reject", tenantChain(poOps.Reject))
		mux.Handle("POST /api/tenant/purchase-orders/{uuid}/convert-to-bill", tenantChain(poOps.ConvertToBill))
		mux.Handle("GET /api/tenant/purchase-orders/{uuid}/audit", tenantChain(poOps.Audit))

		// Item Receipt: the second Purchases document module — goods arriving
		// against a purchase order. The only writer of
		// purchase_order_item.qty_received, and the trigger for the order's
		// SENT → PART → RCVD rollup. /post moves stock through the inventory
		// ledger; /void reverses it.
		irOps := controllers.NewItemReceiptOps()
		mux.Handle("GET /api/tenant/item-receipts", tenantChain(irOps.List))
		mux.Handle("POST /api/tenant/item-receipts/search", tenantChain(irOps.Search))
		mux.Handle("POST /api/tenant/item-receipts", tenantChain(irOps.Create))
		mux.Handle("GET /api/tenant/item-receipts/{uuid}", tenantChain(irOps.Get))
		mux.Handle("PATCH /api/tenant/item-receipts/{uuid}", tenantChain(irOps.Update))
		mux.Handle("DELETE /api/tenant/item-receipts/{uuid}", tenantChain(irOps.Delete))
		mux.Handle("POST /api/tenant/item-receipts/{uuid}/post", tenantChain(irOps.Post))
		mux.Handle("POST /api/tenant/item-receipts/{uuid}/void", tenantChain(irOps.Void))
		mux.Handle("POST /api/tenant/item-receipts/{uuid}/transition", tenantChain(irOps.Transition))
		mux.Handle("GET /api/tenant/item-receipts/{uuid}/audit", tenantChain(irOps.Audit))
		// Receipts for one order — gated by the purchase order's own permission.
		mux.Handle("GET /api/tenant/purchase-orders/{uuid}/receipts", tenantChain(irOps.ForPurchaseOrder))
		// Preview of the serials the next received slabs will get -- same gate.
		mux.Handle("GET /api/tenant/purchase-orders/{uuid}/next-slab-serial", tenantChain(irOps.NextSlabSequence))
		// Slabs the order put on order when it was sent, still to arrive -- same gate.
		mux.Handle("GET /api/tenant/purchase-orders/{uuid}/on-order-slabs", tenantChain(irOps.OnOrderSlabs))

		// Vendor Bill: dedicated v2 relational module (header + line items +
		// AD-6 approval + AD-7 settlement ledger), the accounts-payable mirror
		// of Invoice — the third Purchases document module, a sibling of
		// Purchase Order/Item Receipt. Not served through the generic JSONB
		// router. ConvertToBill (PO -> Vendor Bill) is registered on the
		// Purchase Order block above, not here — the route lives on the
		// source, mirroring Requisition -> Purchase Order.
		vbOps := controllers.NewVendorBillOps().WithBillChangeHook(rampAutoSync.Trigger)
		mux.Handle("GET /api/tenant/vendor-bills", tenantChain(vbOps.List))
		mux.Handle("POST /api/tenant/vendor-bills/search", tenantChain(vbOps.Search))
		mux.Handle("POST /api/tenant/vendor-bills", tenantChain(vbOps.Create))
		mux.Handle("GET /api/tenant/vendor-bills/{uuid}", tenantChain(vbOps.Get))
		mux.Handle("PATCH /api/tenant/vendor-bills/{uuid}", tenantChain(vbOps.Update))
		mux.Handle("DELETE /api/tenant/vendor-bills/{uuid}", tenantChain(vbOps.Delete))
		mux.Handle("POST /api/tenant/vendor-bills/{uuid}/transition", tenantChain(vbOps.Transition))
		mux.Handle("POST /api/tenant/vendor-bills/{uuid}/approve", tenantChain(vbOps.Approve))
		mux.Handle("POST /api/tenant/vendor-bills/{uuid}/reject", tenantChain(vbOps.Reject))
		mux.Handle("POST /api/tenant/vendor-bills/{uuid}/payment", tenantChain(vbOps.RecordPayment))
		mux.Handle("GET /api/tenant/vendor-bills/{uuid}/payments", tenantChain(vbOps.Payments))
		mux.Handle("DELETE /api/tenant/vendor-bills/{uuid}/payments/{paymentId}", tenantChain(vbOps.RemovePayment))
		mux.Handle("GET /api/tenant/vendor-bills/{uuid}/audit", tenantChain(vbOps.Audit))

		// Vendor Payment: dedicated relational module, the accounts-payable
		// mirror of Payment. Its vendor_payment_application ledger is a
		// second, fuller path to settle a bill alongside the bill-owned
		// RecordPayment ledger above. vendorpayment.RecordRefund/RemoveRefund
		// have no HTTP handler yet, so no /refund route is mounted here.
		vpOps := controllers.NewVendorPaymentOps()
		mux.Handle("GET /api/tenant/vendor-payments", tenantChain(vpOps.List))
		mux.Handle("POST /api/tenant/vendor-payments/search", tenantChain(vpOps.Search))
		mux.Handle("POST /api/tenant/vendor-payments", tenantChain(vpOps.Create))
		mux.Handle("GET /api/tenant/vendor-payments/{uuid}", tenantChain(vpOps.Get))
		mux.Handle("PATCH /api/tenant/vendor-payments/{uuid}", tenantChain(vpOps.Update))
		mux.Handle("DELETE /api/tenant/vendor-payments/{uuid}", tenantChain(vpOps.Delete))
		mux.Handle("POST /api/tenant/vendor-payments/{uuid}/transition", tenantChain(vpOps.Transition))
		mux.Handle("POST /api/tenant/vendor-payments/{uuid}/approve", tenantChain(vpOps.Approve))
		mux.Handle("POST /api/tenant/vendor-payments/{uuid}/reject", tenantChain(vpOps.Reject))
		mux.Handle("POST /api/tenant/vendor-payments/{uuid}/apply", tenantChain(vpOps.Apply))
		mux.Handle("POST /api/tenant/vendor-payments/{uuid}/unapply", tenantChain(vpOps.Unapply))
		mux.Handle("GET /api/tenant/vendor-payments/{uuid}/audit", tenantChain(vpOps.Audit))

		// Vendor Credit: dedicated relational module, the accounts-payable
		// mirror of Credit Memo — header-only (no line items), applied
		// against a Vendor Bill via its own vendor_credit_application
		// ledger, alongside the bill-owned RecordPayment and Vendor
		// Payment ledgers above.
		vcOps := controllers.NewVendorCreditOps()
		mux.Handle("GET /api/tenant/vendor-credits", tenantChain(vcOps.List))
		mux.Handle("POST /api/tenant/vendor-credits/search", tenantChain(vcOps.Search))
		mux.Handle("POST /api/tenant/vendor-credits", tenantChain(vcOps.Create))
		mux.Handle("GET /api/tenant/vendor-credits/{uuid}", tenantChain(vcOps.Get))
		mux.Handle("PATCH /api/tenant/vendor-credits/{uuid}", tenantChain(vcOps.Update))
		mux.Handle("DELETE /api/tenant/vendor-credits/{uuid}", tenantChain(vcOps.Delete))
		mux.Handle("POST /api/tenant/vendor-credits/{uuid}/transition", tenantChain(vcOps.Transition))
		mux.Handle("POST /api/tenant/vendor-credits/{uuid}/approve", tenantChain(vcOps.Approve))
		mux.Handle("POST /api/tenant/vendor-credits/{uuid}/reject", tenantChain(vcOps.Reject))
		mux.Handle("POST /api/tenant/vendor-credits/{uuid}/apply", tenantChain(vcOps.Apply))
		mux.Handle("POST /api/tenant/vendor-credits/{uuid}/reverse", tenantChain(vcOps.Reverse))
		mux.Handle("GET /api/tenant/vendor-credits/{uuid}/audit", tenantChain(vcOps.Audit))

		// Expense: dedicated v2 relational module (header + line items +
		// configuration-driven approval + dedicated reject), employee
		// self-service reimbursement claims. Receipts have no routes here —
		// they reuse the generic /api/tenant/records/{uuid}/attachments/*
		// mechanism (see workflow.ResolveRecordAccess's "expense" branch).
		expOps := controllers.NewExpenseOps()
		mux.Handle("GET /api/tenant/expenses", tenantChain(expOps.List))
		mux.Handle("POST /api/tenant/expenses/search", tenantChain(expOps.Search))
		mux.Handle("POST /api/tenant/expenses", tenantChain(expOps.Create))
		mux.Handle("GET /api/tenant/expenses/categories", tenantChain(expOps.Categories))
		mux.Handle("GET /api/tenant/expenses/claimants", tenantChain(expOps.Claimants))
		mux.Handle("GET /api/tenant/expenses/billable", tenantChain(expOps.Billable))
		mux.Handle("GET /api/tenant/expenses/{uuid}", tenantChain(expOps.Get))
		mux.Handle("PATCH /api/tenant/expenses/{uuid}", tenantChain(expOps.Update))
		mux.Handle("DELETE /api/tenant/expenses/{uuid}", tenantChain(expOps.Delete))
		mux.Handle("POST /api/tenant/expenses/{uuid}/transition", tenantChain(expOps.Transition))
		mux.Handle("POST /api/tenant/expenses/{uuid}/approve", tenantChain(expOps.Approve))
		mux.Handle("POST /api/tenant/expenses/{uuid}/reject", tenantChain(expOps.Reject))
		mux.Handle("POST /api/tenant/expenses/{uuid}/create-bill", tenantChain(expOps.CreateBill))
		mux.Handle("GET /api/tenant/expenses/{uuid}/audit", tenantChain(expOps.Audit))

		// Invoice: dedicated v2 relational module, sibling of sales order.
		invOps := controllers.NewInvoiceOps(cp).WithInvoiceChangeHook(moneyChanged).WithPayLinker(stripeService).WithSquarePayLinker(squareService)
		mux.Handle("GET /api/tenant/invoices/{uuid}/pay-link", tenantChain(invOps.PayLink))
		mux.Handle("POST /api/tenant/invoices/{uuid}/pay-link", tenantChain(invOps.CreatePayLink))
		mux.Handle("GET /api/tenant/invoices", tenantChain(invOps.List))
		mux.Handle("POST /api/tenant/invoices/search", tenantChain(invOps.Search))
		mux.Handle("POST /api/tenant/invoices", tenantChain(invOps.Create))
		mux.Handle("GET /api/tenant/invoices/{uuid}", tenantChain(invOps.Get))
		mux.Handle("PATCH /api/tenant/invoices/{uuid}", tenantChain(invOps.Update))
		mux.Handle("DELETE /api/tenant/invoices/{uuid}", tenantChain(invOps.Delete))
		mux.Handle("POST /api/tenant/invoices/{uuid}/transition", tenantChain(invOps.Transition))
		mux.Handle("POST /api/tenant/invoices/{uuid}/approve", tenantChain(invOps.Approve))
		mux.Handle("POST /api/tenant/invoices/{uuid}/reject", tenantChain(invOps.Reject))
		mux.Handle("POST /api/tenant/invoices/{uuid}/payment", tenantChain(invOps.RecordPayment))
		mux.Handle("GET /api/tenant/invoices/{uuid}/audit", tenantChain(invOps.Audit))

		// Payment: dedicated v2 relational module, sibling of invoice. Its
		// payment_application ledger is now the source of truth for invoice AR
		// balances (spec docs/superpowers/specs/2026-07-13-payments-module-design.md).
		payOps := controllers.NewPaymentOps(cp).WithPaymentChangeHook(moneyChanged)
		mux.Handle("GET /api/tenant/payments", tenantChain(payOps.List))
		mux.Handle("POST /api/tenant/payments/search", tenantChain(payOps.Search))
		mux.Handle("POST /api/tenant/payments", tenantChain(payOps.Create))
		mux.Handle("GET /api/tenant/payments/{uuid}", tenantChain(payOps.Get))
		mux.Handle("PATCH /api/tenant/payments/{uuid}", tenantChain(payOps.Update))
		mux.Handle("DELETE /api/tenant/payments/{uuid}", tenantChain(payOps.Delete))
		mux.Handle("POST /api/tenant/payments/{uuid}/transition", tenantChain(payOps.Transition))
		mux.Handle("POST /api/tenant/payments/{uuid}/approve", tenantChain(payOps.Approve))
		mux.Handle("POST /api/tenant/payments/{uuid}/reject", tenantChain(payOps.Reject))
		mux.Handle("POST /api/tenant/payments/{uuid}/apply", tenantChain(payOps.Apply))
		mux.Handle("POST /api/tenant/payments/{uuid}/unapply", tenantChain(payOps.Unapply))
		mux.Handle("GET /api/tenant/payments/{uuid}/audit", tenantChain(payOps.Audit))
		mux.Handle("GET /api/tenant/invoices/{uuid}/payments", tenantChain(invOps.Payments))
		mux.Handle("GET /api/tenant/payments/{uuid}/refunds", tenantChain(payOps.Refunds))

		// Credit Memo: dedicated v2 relational module, sibling of invoice and
		// payment. Its credit_memo_application ledger feeds invoice_credit_total,
		// the non-cash half of an invoice's balance_due — payment_application
		// remains the cash half (spec
		// docs/superpowers/specs/2026-07-15-credit-memo-module-design.md).
		cmOps := controllers.NewCreditMemoOps(cp).WithCreditMemoChangeHook(moneyChanged)
		mux.Handle("GET /api/tenant/credit-memos", tenantChain(cmOps.List))
		mux.Handle("POST /api/tenant/credit-memos/search", tenantChain(cmOps.Search))
		mux.Handle("POST /api/tenant/credit-memos", tenantChain(cmOps.Create))
		mux.Handle("GET /api/tenant/credit-memos/{uuid}", tenantChain(cmOps.Get))
		mux.Handle("PATCH /api/tenant/credit-memos/{uuid}", tenantChain(cmOps.Update))
		mux.Handle("DELETE /api/tenant/credit-memos/{uuid}", tenantChain(cmOps.Delete))
		mux.Handle("POST /api/tenant/credit-memos/{uuid}/transition", tenantChain(cmOps.Transition))
		mux.Handle("POST /api/tenant/credit-memos/{uuid}/approve", tenantChain(cmOps.Approve))
		mux.Handle("POST /api/tenant/credit-memos/{uuid}/reject", tenantChain(cmOps.Reject))
		mux.Handle("POST /api/tenant/credit-memos/{uuid}/apply", tenantChain(cmOps.Apply))
		mux.Handle("POST /api/tenant/credit-memos/{uuid}/unapply", tenantChain(cmOps.Unapply))
		mux.Handle("GET /api/tenant/credit-memos/{uuid}/audit", tenantChain(cmOps.Audit))
		mux.Handle("GET /api/tenant/invoices/{uuid}/credit-memos", tenantChain(invOps.CreditMemos))
		mux.Handle("GET /api/tenant/credit-memos/{uuid}/refunds", tenantChain(cmOps.Refunds))

		// Refund: dedicated v2 relational module, sibling of payment and credit
		// memo. Record-only (no payment gateway or webhooks exist in this
		// codebase) — draws down a payment's overpayment or a credit memo's
		// unapplied balance via the refund_application ledger, which feeds the
		// refund-owned payment_refunded_total / credit_memo_refunded_total
		// rollups (spec docs/superpowers/specs/2026-07-16-refund-module-design.md).
		rfndOps := controllers.NewRefundOps(cp).WithRefundChangeHook(qboAutoSync.Trigger)
		mux.Handle("GET /api/tenant/refunds", tenantChain(rfndOps.List))
		mux.Handle("POST /api/tenant/refunds/search", tenantChain(rfndOps.Search))
		mux.Handle("POST /api/tenant/refunds", tenantChain(rfndOps.Create))
		mux.Handle("GET /api/tenant/refunds/{uuid}", tenantChain(rfndOps.Get))
		mux.Handle("PATCH /api/tenant/refunds/{uuid}", tenantChain(rfndOps.Update))
		mux.Handle("DELETE /api/tenant/refunds/{uuid}", tenantChain(rfndOps.Delete))
		mux.Handle("POST /api/tenant/refunds/{uuid}/transition", tenantChain(rfndOps.Transition))
		mux.Handle("POST /api/tenant/refunds/{uuid}/approve", tenantChain(rfndOps.Approve))
		mux.Handle("POST /api/tenant/refunds/{uuid}/reject", tenantChain(rfndOps.Reject))
		mux.Handle("POST /api/tenant/refunds/{uuid}/apply", tenantChain(rfndOps.Apply))
		mux.Handle("POST /api/tenant/refunds/{uuid}/unapply", tenantChain(rfndOps.Unapply))
		mux.Handle("GET /api/tenant/refunds/{uuid}/audit", tenantChain(rfndOps.Audit))

		// AI assistant: RBAC-scoped RAG chat over CRM records + app help.
		// Both embeddings and chat are self-hosted on the same Ollama box
		// (ADR-001) — no third-party LLM account, API key, or quota.
		aiOps := controllers.NewAIOps(
			cpPool,
			usage.NewMeteredEmbedder(
				ollama.NewQueryEmbedder(config.AppConfig.OllamaBaseURL, config.AppConfig.AIEmbedModel, config.AppConfig.AIEmbedDim),
				config.AppConfig.AIEmbedModel, usageRecorder),
			newMeteredChatClient(usageRecorder),
			cp,
			ollama.NewDocEmbedder(config.AppConfig.OllamaBaseURL, config.AppConfig.AIEmbedModel, config.AppConfig.AIEmbedDim),
		)
		// aiToggler is only built when tenant provisioning is configured (PROVISION_ADMIN_DB_URL);
		// without it the assistant runs with no Ollama lifecycle, waker or platform-toggle listener.
		if aiToggler != nil {
			if aiToggler.waker != nil {
				// Reuse aiToggler's own waker instance (not a second one) so
				// SetEnabled toggled by the platform-toggle listener and the
				// waker Ask/AskStream/Warm consult are the same object.
				aiOps = aiOps.WithOllamaWaker(aiToggler.waker)
			}
			aiOps = aiOps.WithPlatformToggleListener(aiToggler)
			if aiToggler.lifecycle != nil {
				// Only wire when configured — assigning a nil *OllamaLifecycle
				// into the ollamaStater interface would make it a non-nil,
				// typed-nil interface, defeating AIOps's own nil check.
				aiOps = aiOps.WithOllamaStatus(aiToggler.lifecycle, aiToggler.lease)
			}
		}
		// Share the one process-wide AI-toggle cache with the RAG index
		// maintenance loops (see aiSettingsCache doc above) — a toggle PUT
		// must invalidate the same cache both read from, or the nudged loop
		// would read a stale value for up to cacheTTL.
		aiOps = aiOps.WithSettingsCache(aiSettingsCache)
		// Router propose templates create proposals through the same registry the Actions routes confirm from.
		aiOps = aiOps.WithProposedActions(proposedActionRegistry, proposedActionTTL)
		if routerLLM := newMeteredRouterClient(usageRecorder); routerLLM != nil {
			aiOps = aiOps.WithRouterLLM(routerLLM)
		}
		aiOps = aiOps.WithDocExtractEnabled(config.AppConfig.DocExtractEnabled)
		// Tenant AI toggle -> immediate RAG index catch-up (revive + reconcile)
		// instead of waiting out ragMaintenanceInterval. A tenant not yet
		// registered with indexCoordinator (RAG indexing not started, e.g.
		// PROVISION_ADMIN_DB_URL unset) is simply a no-op nudge — see
		// IndexCoordinator.CatchUp.
		aiOps = aiOps.WithCatchUpNotifier(indexCoordinator)
		// Reranking is off unless a TEI deployment is actually configured —
		// see config.AppConfig.AIRerankBaseURL.
		if config.AppConfig.AIRerankBaseURL != "" {
			aiOps = aiOps.WithReranker(tei.NewReranker(config.AppConfig.AIRerankBaseURL), config.AppConfig.AIRerankCandidates)
		}
		mux.Handle("POST /api/tenant/ai/ask", aiChain(aiOps.Ask))
		mux.Handle("POST /api/tenant/ai/ask/stream", aiChain(aiOps.AskStream))
		// Custom Reports plain-English box: same Ollama, same switches and rate
		// limits as the assistant; returns a report definition for the builder, never data.
		mux.Handle("POST /api/tenant/reports/custom/interpret", aiChain(aiOps.InterpretCustomReport))
		mux.Handle("POST /api/tenant/ai/reindex", tenantChain(aiOps.Reindex))
		mux.Handle("POST /api/tenant/ai/warm", warmChain(aiOps.Warm))
		mux.Handle("POST /api/platform/ai/reindex-help", middleware.RequireAuth(http.HandlerFunc(aiOps.ReindexHelp)))

		// AI assistant on/off switches: a platform-admin master switch (per
		// environment, control plane) AND a per-tenant switch (tenant DB) —
		// the assistant is available only when both are on (aisettings.Available).
		// Both default TRUE, so deploying this changes nothing until someone
		// flips one off. The platform pair is gated exactly like
		// reindex-help (RequireAuth only, no tenant chain — one row per
		// environment, not per tenant).
		mux.Handle("GET /api/tenant/ai/status", tenantChain(aiOps.Status))
		mux.Handle("PUT /api/tenant/ai/settings", tenantChain(aiOps.UpdateSettings))
		mux.Handle("GET /api/platform/ai/settings", middleware.RequireAuth(http.HandlerFunc(aiOps.GetPlatformSettings)))
		mux.Handle("PUT /api/platform/ai/settings", middleware.RequireAuth(http.HandlerFunc(aiOps.UpdatePlatformSettings)))

		// AI assistant conversation history — personal chat threads, owner-only
		// (see ConversationOps), not RBAC-scoped CRM data. Cheap CRUD, so the
		// generic tenantChain is enough; no need for aiChain's tighter AI budget.
		convOps := controllers.NewConversationOps()
		mux.Handle("POST /api/tenant/ai/conversations", tenantChain(convOps.Create))
		mux.Handle("GET /api/tenant/ai/conversations", tenantChain(convOps.List))
		mux.Handle("GET /api/tenant/ai/conversations/{id}", tenantChain(convOps.Get))
		mux.Handle("DELETE /api/tenant/ai/conversations/{id}", tenantChain(convOps.Delete))
	}

	// Build the CORS allowlist once from the comma-separated CORS_ORIGIN value.
	allowedOrigins := make(map[string]bool)
	for _, o := range strings.Split(config.AppConfig.CorsOrigin, ",") {
		if trimmed := strings.TrimSpace(o); trimmed != "" {
			allowedOrigins[trimmed] = true
		}
	}

	// 4. Global Middleware: CORS Policy Wrapper (request logging + panic recovery
	// are applied as an outer chain below, so they observe every response).
	corsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Inject CORS Headers — echo the request origin only if it is in the allowlist.
		if origin := r.Header.Get("Origin"); allowedOrigins[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)

		// Handle Preflight OPTIONS requests immediately
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		// Check for unknown routes under Mux
		// http.ServeMux in standard library redirects unmatched paths to most specific match.
		// Unmatched routes under ServeMux will fall through. Let's make sure we handle a standard 404 response
		// if the path doesn't start with registered prefixes.
		path := r.URL.Path
		// NOTE: this is an allowlist. A route registered on the mux under a
		// prefix that is missing here is unreachable — it 404s before the mux
		// ever sees it. Add new top-level prefixes here as well as on the mux.
		if path != "/api" && path != "/api/healthz" && path != "/api/readyz" && path != "/api/metrics" && path != services.EmailLogoPath && !strings.HasPrefix(path, services.EmailIconPathPrefix) && !strings.HasPrefix(path, controllers.DocLinkPathPrefix) && !strings.HasPrefix(path, "/api/auth/") && !strings.HasPrefix(path, "/api/onboarding") && !strings.HasPrefix(path, "/api/tenant") && !strings.HasPrefix(path, "/api/platform") && !strings.HasPrefix(path, "/api/portal") && !strings.HasPrefix(path, "/api/customer") && !strings.HasPrefix(path, "/api/internal/") && !strings.HasPrefix(path, "/api/webhooks/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(models.APIResponse{
				Success: false,
				Message: "API route not found.",
			})
			return
		}

		mux.ServeHTTP(w, r)
	})

	// Outer middleware chain (outermost first): RequestLogger assigns the
	// correlation id and logs every response; Recover turns any handler panic
	// into a clean 500 (logged with stack) instead of crashing the VM. Recover
	// is inside RequestLogger so panics are still logged as a 500 request line.
	// Deadline cancels the request context after REQUEST_TIMEOUT so abandoned
	// work stops and releases its DB connection. Exempt: routes that bound
	// their own duration -- the AI answer stream (rolling write deadline plus
	// streamMaxDuration) and the automation tick (per-tenant timeouts).
	// MaxBody sits inside Recover so an oversized request is still logged.
	deadlineExemptPrefixes := []string{"/api/internal/automation/", "/api/internal/usage/"}
	deadlineExemptSuffixes := []string{"/ask/stream"}
	// Pass a nil interface (not a typed-nil pointer) when there is no meter.
	var requestObserver middleware.RequestObserver
	if cpPool != nil {
		requestMeter = usage.NewRequestMeter(usage.NewFleetStore(cpPool), usage.DefaultMeterFlushInterval)
		requestMeter.Start()
		requestObserver = requestMeter
	}
	globalHandler := middleware.NewRequestLogger(requestObserver)(middleware.Recover(
		middleware.MaxBody(config.AppConfig.MaxRequestBodyBytes, ownBodyCapRoute,
			middleware.Deadline(config.AppConfig.RequestTimeout, deadlineExemptPrefixes, deadlineExemptSuffixes, corsHandler))))

	// 5. Start Server
	port := config.AppConfig.Port
	fmt.Println("===============================================")
	fmt.Println("  StoneSuite Go Login Backend is Running!      ")
	fmt.Printf("  Local Endpoint: http://localhost:%s\n", port)
	fmt.Printf("  Allowed CORS Origin: %s\n", config.AppConfig.CorsOrigin)
	fmt.Println("===============================================")

	server := &http.Server{
		Addr:    ":" + port,
		Handler: globalHandler,
		// WriteTimeout must exceed the slowest legitimate handler, not just the
		// common case: POST /api/tenant/ai/ask runs a synchronous self-hosted
		// LLM completion on top of embedding + retrieval. A too-short
		// WriteTimeout forcibly closes the TCP connection once it elapses —
		// even when the handler is about to finish with a correct answer —
		// which looks identical to a proxy timeout from the client (silent
		// "Network Error", no JSON body) but is actually us, not Fly's edge,
		// hanging up on our own slow success.
		//
		// Must stay ABOVE the go-rag Ollama chat client's own timeout (100s,
		// provider/ollama/ollama_llm.go) so that one fires first and the caller
		// gets a clean JSON error instead of a dropped connection. It was 90s —
		// i.e. below the client timeout — which inverted exactly the ordering
		// this comment describes. Bump both together, never one alone.
		//
		// Streaming handlers (SSE) override this per-request with a rolling
		// deadline via http.ResponseController; this value is the ceiling for
		// ordinary buffered responses, so it stays finite to keep slowloris
		// protection on every other route.
		WriteTimeout: 120 * time.Second,
		ReadTimeout:  15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Run the server in a goroutine so we can block on the shutdown signal below.
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("CRITICAL SERVER FAILURE: %v", err)
		}
	}()

	// Migrate stale tenants in the background now that the listener is up.
	var bootMigrate *bootMigrations
	if cp != nil && tenantRouter != nil && len(bootStale) > 0 {
		bootMigrate = runBootMigrations(shutdownCtx, cp, tenantRouter, migrationGate, bootStale, func(string) { signalRescan(ragRescan) })
	}

	// Block until SIGTERM or Ctrl-C is received.
	<-shutdownCtx.Done()
	stopSignal() // release signal resources

	// Order: stop accepting and drain HTTP first, so a slow worker Stop (the
	// provisioner can take minutes) can't eat the kill_timeout budget before
	// the listener closes; then workers in parallel; then lease, logs, pools.
	log.Printf("Shutting down: draining in-flight requests (up to %s)...", shutdownDrainTimeout)
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownDrainTimeout)
	defer cancel()
	if err := server.Shutdown(shutCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	var workers []namedStopper
	if provisioner != nil {
		workers = append(workers, namedStopper{"provisioner", provisioner})
	}
	if bootMigrate != nil {
		workers = append(workers, namedStopper{"boot-migrate", bootMigrate})
	}
	if importWorker != nil {
		workers = append(workers, namedStopper{"import", importWorker})
	}
	if docExtractWorker != nil {
		workers = append(workers, namedStopper{"docextract", docExtractWorker})
	}
	if qboAutoSync != nil {
		workers = append(workers, namedStopper{"quickbooks-autosync", qboAutoSync})
	}
	if tenantOps != nil {
		workers = append(workers, namedStopper{"reset-emails", &tenantOps.Emails})
	}
	if portalAuthOps != nil {
		workers = append(workers, namedStopper{"portal-reset-emails", &portalAuthOps.Emails})
	}
	if hsAutoSync != nil {
		workers = append(workers, namedStopper{"hubspot-autosync", hsAutoSync})
	}
	if sfAutoSync != nil {
		workers = append(workers, namedStopper{"salesforce-autosync", sfAutoSync})
	}
	if rampAutoSync != nil {
		workers = append(workers, namedStopper{"ramp-autosync", rampAutoSync})
	}
	if stripeAutoSync != nil {
		workers = append(workers, namedStopper{"stripe-autosync", stripeAutoSync})
	}
	stopWorkersConcurrently(workers, workerStopTimeout)

	// Flush metered LLM tokens and request counters queued by the requests and
	// workers just stopped. Both share one cleanup budget so the meter adds no
	// time to the shutdown sequence (it must stay under fly.toml's kill_timeout).
	flushCtx, flushCancel := context.WithTimeout(context.Background(), shutdownCleanupTimeout)
	if usageRecorder != nil {
		if err := usageRecorder.Close(flushCtx); err != nil {
			log.Printf("usage: token recorder flush incomplete: %v", err)
		}
	}
	if requestMeter != nil {
		if err := requestMeter.Close(flushCtx); err != nil {
			log.Printf("usage: request meter flush incomplete: %v", err)
		}
	}
	flushCancel()

	// Release this holder's Ollama lease and stop the shared embedder box
	// alongside this process — but only if no other holder (the other
	// environment sharing the Fly app) still holds an unexpired lease; see
	// the matching OnPlatformToggle(true) call above for why the backend,
	// not Fly Proxy, owns this. Falls back to a plain StopAll if the lease
	// system itself is degraded or unconfigured.
	if ollamaLifecycle != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), shutdownCleanupTimeout)
		if err := aiToggler.lease.ReleaseAndMaybeStop(cleanupCtx); err != nil {
			log.Printf("ollama-lifecycle: release/stop failed: %v", err)
		}
		cleanupCancel()
	}
	// Flush any buffered logs to Axiom before exit (worker already draining on
	// shutdownCtx cancellation; Stop waits for its final batch).
	if shipper != nil {
		shipper.Stop()
	}
	if tenantRouter != nil {
		tenantRouter.Close()
	}
	if cp != nil {
		cp.Close()
	}
	log.Println("Server stopped.")
}

// seedPlatformOwner creates the platform-owner tenant and admin identity on
// first boot, then prints a one-time setup token to stdout. The token must be
// used with POST /api/platform/activate to set the admin password.
//
// Security model: the raw token is never stored or returned over HTTP.
// Only its SHA-256 hash is persisted. Reading the token requires access to
// server logs (Fly.io `fly logs`), which is the infra-level access gate.
//
// Idempotent: if an owner already exists, this is a silent no-op.
func seedPlatformOwner(ctx context.Context, cp *tenancy.ControlPlane) {
	email := config.AppConfig.PlatformAdminEmail
	if email == "" {
		return
	}

	// Already fully activated — nothing to do.
	if owner, err := cp.PlatformOwnerTenant(ctx); err == nil && owner != nil {
		if owner.Status == "active" {
			return
		}
		// Owner exists but isn't activated yet (token expired or server restarted).
		// Re-generate the setup token and print it again.
		identity, iErr := cp.AnyIdentityForTenant(ctx, owner.ID)
		if iErr != nil {
			log.Printf("WARN: seedPlatformOwner: re-seed: no identity: %v", iErr)
			return
		}
		printSetupToken(ctx, cp, identity.ID, identity.Email)
		return
	}

	slug := config.AppConfig.PlatformAdminSlug
	company := config.AppConfig.PlatformAdminCompany
	if slug == "" {
		slug = strings.ToLower(strings.ReplaceAll(company, " ", "-"))
	}
	if company == "" {
		company = slug
	}
	if slug == "" {
		log.Println("WARN: seedPlatformOwner: PLATFORM_ADMIN_SLUG or PLATFORM_ADMIN_COMPANY required")
		return
	}

	tenant, err := cp.CreateTenant(ctx, slug, company, true)
	if err != nil {
		log.Printf("WARN: seedPlatformOwner: create tenant: %v", err)
		return
	}

	identity, err := cp.CreateIdentity(ctx, tenant.ID, email, "", email, false)
	if err != nil {
		log.Printf("WARN: seedPlatformOwner: create identity: %v", err)
		return
	}

	printSetupToken(ctx, cp, identity.ID, email)
}

// Single-session legacy-token cutoff (see tenancy.SessionGuard.WithLegacyCutoff).
const (
	legacyTokenCutoffMargin   = 2 * time.Hour
	legacyCutoffLookupTimeout = 10 * time.Second
)

const (
	// setupTokenPrintEnv opts a production boot in to printing the first-time
	// platform setup token to the (shipped) logs.
	setupTokenPrintEnv = "PLATFORM_SETUP_PRINT_TOKEN"
	// setupTokenTTL is how long a platform setup token stays valid.
	setupTokenTTL = 15 * time.Minute
)

// printSetupToken generates a fresh one-time setup token, stores its SHA-256
// hash in the DB, and prints the raw token to stdout. Called on first boot and
// on restart when the owner exists but hasn't been activated yet.
func printSetupToken(ctx context.Context, cp *tenancy.ControlPlane, identityID, email string) {
	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		log.Printf("WARN: printSetupToken: generate token: %v", err)
		return
	}
	rawToken := hex.EncodeToString(rawBytes)

	sum := sha256.Sum256([]byte(rawToken))
	tokenHash := hex.EncodeToString(sum[:])
	expiry := time.Now().Add(setupTokenTTL)
	if err := cp.SetIdentitySetupTokenHash(ctx, identityID, tokenHash, expiry); err != nil {
		log.Printf("WARN: printSetupToken: store token hash: %v", err)
		return
	}

	// Logs are shipped off-box in production, so a full live credential is
	// never printed there unless the operator opts in for this boot.
	if config.AppConfig.IsProduction() && os.Getenv(setupTokenPrintEnv) != "true" {
		log.Printf("Platform setup pending for %s: a one-time token was issued but NOT printed (production). "+
			"Set %s=true and restart to print a fresh token (valid %s); unset it afterwards.",
			email, setupTokenPrintEnv, setupTokenTTL)
		return
	}

	log.Println()
	log.Println("╔══════════════════════════════════════════════════════════════════╗")
	log.Println("║          STONESUITE — FIRST-TIME PLATFORM SETUP                 ║")
	log.Println("║                                                                  ║")
	log.Printf("║  Admin email  : %-48s  ║\n", email)
	log.Printf("║  Token expiry : %-48s  ║\n", expiry.UTC().Format("2006-01-02 15:04:05 UTC"))
	log.Println("║                                                                  ║")
	log.Println("║  curl -s -X POST http://localhost:8080/api/platform/activate \\  ║")
	log.Println("║    -H 'Content-Type: application/json' \\                        ║")
	log.Println("║    -d '{                                                         ║")
	log.Printf("║       \"token\":\"%s...\",  ║\n", rawToken[:32])
	log.Println("║       \"password\":\"<YOUR_PASSWORD>\"                              ║")
	log.Println("║    }'                                                            ║")
	log.Println("║                                                                  ║")
	log.Println("║  FULL TOKEN:                                                     ║")
	log.Printf("║  %s  ║\n", rawToken)
	log.Println("║                                                                  ║")
	log.Println("║  Restart the server if the token expires to get a new one.      ║")
	log.Println("╚══════════════════════════════════════════════════════════════════╝")
	log.Println()
}

// ensureOwnerWorkspace provisions the platform-owner tenant's database if it was
// never set up. The owner is a first-class tenant, so its members need a real
// workspace (seeded workflows/roles). Idempotent and non-fatal: any failure is
// logged and the server continues. Provisioning is asynchronous.
func ensureOwnerWorkspace(ctx context.Context, cp *tenancy.ControlPlane, p *provisioning.Provisioner) {
	if p == nil {
		return
	}
	owner, err := cp.PlatformOwnerTenant(ctx)
	if err != nil {
		log.Printf("owner-workspace bootstrap skipped: no platform-owner tenant (%v)", err)
		return
	}
	if owner.DBName != "" {
		return // already provisioned
	}
	// Do not provision a platform-owner tenant that hasn't been activated yet.
	// seedPlatformOwner creates the tenant in 'invited' status with no password;
	// the admin must call POST /api/platform/activate first, which sets status=active
	// and enqueues provisioning via the normal path.
	if owner.Status != "active" {
		log.Printf("owner-workspace bootstrap skipped: platform owner %q not yet activated (status=%s)", owner.Slug, owner.Status)
		return
	}
	identity, err := cp.AnyIdentityForTenant(ctx, owner.ID)
	if err != nil {
		log.Printf("owner-workspace bootstrap skipped: no identity for owner tenant %s (%v)", owner.Slug, err)
		return
	}
	log.Printf("Provisioning platform-owner workspace %q...", owner.Slug)
	p.Enqueue(provisioning.Job{
		TenantID:   owner.ID,
		Slug:       owner.Slug,
		IdentityID: identity.ID,
		Email:      identity.Email,
		FullName:   identity.FullName,
	})
}

// dbSessionTimeouts maps the DB_* timeout settings onto every pool's connections.
func dbSessionTimeouts() tenancy.SessionTimeouts {
	return tenancy.SessionTimeouts{
		Statement: config.AppConfig.DBStatementTimeout,
		Lock:      config.AppConfig.DBLockTimeout,
		IdleInTx:  config.AppConfig.DBIdleInTxTimeout,
	}
}

// ownBodyCapRoute reports the upload routes that take bodies over the global
// cap and enforce their own limit in the handler (see middleware.MaxBody).
func ownBodyCapRoute(r *http.Request) bool {
	p := r.URL.Path
	switch r.Method {
	case http.MethodPut:
		return p == "/api/tenant/company-profile/logo" ||
			(strings.HasPrefix(p, "/api/internal/email/inbound/") && strings.Contains(p, "/attachments/"))
	case http.MethodPost:
		return strings.HasPrefix(p, "/api/tenant/records/") && strings.HasSuffix(p, "/emails")
	}
	return false
}
