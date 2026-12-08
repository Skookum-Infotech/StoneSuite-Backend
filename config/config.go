package config

import (
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	// Environment is "development" (default) or "production". Controls fail-fast
	// validation of security-critical secrets (see Validate).
	Environment            string
	Port                   string
	JWTSecret              string
	JWTExpiresIn           string
	JWTRememberMeExpiresIn string // refresh-token lifetime of a "remember me" login; access tokens always use JWTExpiresIn
	RefreshTokenExpiresIn  string
	DBHost                 string
	DBPort                 string
	DBUser                 string
	DBPassword             string
	DBName                 string
	CorsOrigin             string
	FrontendURL            string
	// CookieSameSite controls the SameSite attribute on auth cookies (auth_token,
	// refresh_token, csrf_token). "lax" (default) is for deployments where the
	// frontend is same-origin with the API (via a reverse proxy). "none" is for
	// deployments where the frontend calls this backend cross-origin directly —
	// it requires the double-submit CSRF check in middleware.RequireAuth, which
	// activates automatically when this is "none".
	CookieSameSite string
	// InviteExpiryHours is the default lifetime of an onboarding invite link.
	InviteExpiryHours int
	// Multi-tenant control plane
	ControlPlaneDBURL string // full DSN to the shared control-plane database
	// Neon provisioning (used when creating per-tenant databases)
	NeonAPIKey    string
	NeonProjectID string
	// Admin DSN with rights to CREATE/DROP tenant databases (e.g. .../postgres)
	ProvisionAdminDBURL string
	// Secret encryption: key (base64) used to encrypt tenant DB DSNs / SSO secrets at rest
	SecretEncryptionKey string
	// QuickBooks Online (Intuit) app credentials; the integration is off while ID/secret are empty.
	QBOClientID     string
	QBOClientSecret string
	QBOEnvironment  string // sandbox | production
	// QBORedirectURI must be registered on the Intuit app; defaults to
	// FRONTEND_URL + /config/integrations/quickbooks/callback.
	QBORedirectURI string
	// QBOWebhookVerifierToken is the Intuit app's webhook verifier token, which signs
	// every notification. While it is empty /api/webhooks/quickbooks answers 503 and
	// QuickBooks changes are only noticed by the daily sync.
	QBOWebhookVerifierToken string
	// HubSpot app credentials; the integration is off while ID/secret are empty.
	HubSpotClientID     string
	HubSpotClientSecret string
	// HubSpotRedirectURI must be registered in the HubSpot app (integrations/hubspot);
	// defaults to FRONTEND_URL + /config/integrations/hubspot/callback.
	HubSpotRedirectURI string
	// Salesforce app credentials; the integration is off while ID/secret are empty.
	SalesforceClientID     string
	SalesforceClientSecret string
	// SalesforceRedirectURI must match the Callback URL on the External Client App
	// (Setup > External Client App Manager); defaults to FRONTEND_URL +
	// /config/integrations/salesforce/callback.
	SalesforceRedirectURI string
	// SalesforceLoginURL is where the OAuth handshake starts and tokens are
	// requested; defaults to https://login.salesforce.com. A sandbox org instead
	// uses https://test.salesforce.com.
	SalesforceLoginURL string
	// Ramp app credentials; the integration is off while ID/secret are empty.
	RampClientID     string
	RampClientSecret string
	// RampRedirectURI must match a redirect URI on the Ramp app; defaults to
	// FRONTEND_URL + /config/integrations/ramp/callback.
	RampRedirectURI string
	// RampEnvironment is "sandbox" (default) or "production"; keys work in one only.
	RampEnvironment string
	// RampWebhookBaseURL is the public HTTPS address Ramp posts events to (a tunnel in
	// local dev); defaults to APIBaseURL. A localhost address sets up no webhook.
	RampWebhookBaseURL string
	// SAML configuration (optional; used for SP metadata generation and IdP metadata refresh)
	SAMLSPEntityID              string        // e.g., https://app.stonesuite.io/saml
	SAMLRequestTimeout          time.Duration // assertion expiry tolerance (default: 10m)
	SAMLMetadataRefreshInterval time.Duration // IdP metadata cache duration (default: 24h)
	SAMLRequestStateTTL         time.Duration // SAML request state validity (default: 15m)
	// APIBaseURL is this backend's own public base URL, e.g.
	// https://stonesuite-backend.fly.dev -- used to build SAML ACS/metadata
	// URLs, which must be reachable at this backend, not the frontend.
	APIBaseURL string
	// Notify Service
	NotifyURL    string
	NotifyAPIKey string
	// Record email threads (the Communication tab). ReplyEmailDomain is the
	// inbound domain Resend receives mail on; every email about a record gets a
	// Reply-To of r-<token>@<domain> so the customer's reply comes back to that
	// record. Empty disables the feature (mail goes out unchanged, replies are
	// not captured). Resend itself is never contacted from here: stonesuite-notify
	// receives the email.received webhook, fetches the mail and forwards it to
	// POST /api/internal/email/inbound, signed with NotifyAPIKey. notify needs the
	// same REPLY_EMAIL_DOMAIN to know which mail to forward.
	ReplyEmailDomain string
	// Platform owner seeding: when set and no owner exists on startup, the backend
	// auto-creates the owner tenant and prints a one-time setup token to stdout.
	// Read the token from `fly logs`, then POST to /api/platform/activate.
	// These vars are only consumed once — remove from secrets after first boot.
	PlatformAdminEmail   string
	PlatformAdminSlug    string
	PlatformAdminCompany string
	// PlatformAdminEmailDomain restricts who may hold platform-admin, and who
	// may hold super_admin within the platform-owner tenant specifically, to
	// identities whose email ends in "@" + this domain. Every other tenant's
	// super_admin is unaffected. Empty denies everyone (fail-closed).
	PlatformAdminEmailDomain string

	// Cloudflare R2 object storage (for record attachments).
	// Every tenant has its own isolated R2 bucket (ss-{slug}) provisioned at
	// onboarding. There is no shared/fallback bucket.
	//
	// CloudflareAccountID is the single account-ID used for both the S3-compatible
	// R2 endpoint ({id}.r2.cloudflarestorage.com) and the Cloudflare management
	// API (bucket creation, CORS). Set once via CLOUDFLARE_ACCOUNT_ID.
	//
	// CloudflareAPIToken requires "Account:R2:Edit" permission and is needed only
	// for bucket provisioning — omit to disable automatic bucket creation.
	CloudflareAccountID string
	CloudflareAPIToken  string
	R2AccessKeyID       string
	R2SecretAccessKey   string
	// R2Endpoint overrides the R2 S3 endpoint (e.g. http://localhost:9900) for
	// local development against an S3-compatible server. Honoured only when
	// APP_ENV=development; ignored everywhere else.
	R2Endpoint string
	// ClamAVAddr (CLAMAV_ADDR, "host:port") is the clamd that scans record
	// attachments. Empty turns scanning off. ClamAVTimeout (CLAMAV_TIMEOUT,
	// default 30s) bounds one file's scan.
	ClamAVAddr    string
	ClamAVTimeout time.Duration
	// R2HTTPTimeout (R2_HTTP_TIMEOUT, default 30s) bounds every R2 and
	// Cloudflare API call, including reading the body, so a stalled R2 can't
	// hang PDF renders, attachment handling or tenant purge indefinitely.
	R2HTTPTimeout time.Duration

	// DBStatementTimeout / DBLockTimeout / DBIdleInTxTimeout (DB_STATEMENT_TIMEOUT
	// 30s, DB_LOCK_TIMEOUT 5s, DB_IDLE_IN_TX_TIMEOUT 60s) are set on every
	// tenant and control-plane connection, so one slow or blocked query can't
	// pin a pool connection forever. Schema migrations lift the first two for
	// their own transaction.
	DBStatementTimeout time.Duration
	DBLockTimeout      time.Duration
	DBIdleInTxTimeout  time.Duration

	// RequestTimeout (REQUEST_TIMEOUT, default 110s) is the context deadline on
	// every request. It must sit between the Ollama chat client's own 100s
	// timeout (so POST /ai/ask still gets that clean error first) and the
	// server's 120s WriteTimeout (so a handler can still answer). Streaming
	// responses and the internal automation tick are exempt and bound themselves.
	RequestTimeout time.Duration

	// SessionIdleTimeout (SESSION_IDLE_TIMEOUT, default 60m): a staff session
	// whose user has not touched the app for this long cannot be renewed --
	// the browser reports its last real user activity on each refresh, and
	// background polling never counts.
	SessionIdleTimeout time.Duration
	// SessionMaxAge (SESSION_MAX_AGE, default 12h): the longest a staff
	// session may last from sign-in, active or not; then the user signs in
	// again. Access tokens are cut short so none outlives it.
	SessionMaxAge time.Duration

	// PDFDefaultClientLogo (PDF_DEFAULT_CLIENT_LOGO, default true) makes document
	// PDFs show the client's logo -- the one the app header already shows -- as
	// the tenant's logo for any tenant that has not uploaded its own. Set it to
	// false once tenants other than that client are served, so their documents
	// carry only the logo they upload.
	PDFDefaultClientLogo bool

	// Document extraction (PDF/DOCX -> draft document via the LLM). Off by default.
	DocExtractEnabled         bool          // DOC_EXTRACT_ENABLED
	DocExtractProposeEntities bool          // DOC_EXTRACT_PROPOSE_ENTITIES_ENABLED: propose missing customer/vendor/items from an extraction
	DocExtractMaxBytes        int64         // DOC_EXTRACT_MAX_BYTES: max upload size
	DocExtractMaxPages        int           // DOC_EXTRACT_MAX_PAGES
	DocExtractMaxLines        int           // DOC_EXTRACT_MAX_LINES: max extracted line items
	DocExtractMaxQty          float64       // DOC_EXTRACT_MAX_QTY: max accepted line quantity
	DocExtractDailyCap        int           // DOC_EXTRACT_DAILY_CAP: extractions per tenant per day
	DocExtractStagingTTL      time.Duration // DOC_EXTRACT_STAGING_TTL
	DocExtractStagingMaxBytes int64         // DOC_EXTRACT_STAGING_MAX_BYTES: per-tenant staging quota
	MaxRequestBodyBytes       int64         // MAX_REQUEST_BODY_BYTES: global request body cap (upload routes set their own)
	DocExtractPresignTTL      time.Duration // DOC_EXTRACT_PRESIGN_TTL
	DocExtractLLMTokenBudget  int           // DOC_EXTRACT_LLM_TOKEN_BUDGET
	DocExtractLLMTimeout      time.Duration // DOC_EXTRACT_LLM_TIMEOUT

	// Observability (all optional; each feature degrades gracefully when unset).
	// SentryDSN enables error/panic reporting to Sentry (free tier).
	SentryDSN string
	// MetricsToken, when set, requires `Authorization: Bearer <token>` on the
	// /api/metrics endpoint. Leave empty to expose metrics without auth (dev).
	MetricsToken string
	// Axiom log shipping (U4): when both are set, structured logs are forwarded
	// to Axiom (free tier) in addition to stdout. No shipper VM required.
	AxiomToken   string
	AxiomDataset string

	// Date-triggered automation (POST /api/internal/automation/tick, driven by
	// a Cloudflare Cron Trigger). AutomationTickSecret is the HMAC key the
	// caller signs with; empty disables the route (404). The default timezone
	// applies to tenants whose company profile has none set.
	AutomationTickSecret      string
	AutomationDefaultTimezone string
	// AutomationKVNamespaceID / AutomationKVAPIToken let the platform-admin
	// switch (PUT /api/platform/automation) mirror its state into the Cloudflare
	// KV namespace the automation-cron Worker reads, so a disabled platform
	// never wakes the scale-to-zero backend. The token should be scoped to
	// "Workers KV Storage: Edit" on that one namespace's account and is used with
	// CLOUDFLARE_ACCOUNT_ID. All three unset = DB switch only (e.g. local dev).
	AutomationKVNamespaceID string
	AutomationKVAPIToken    string

	// Domain events and AI proposed actions (tenant outbox + confirm-before-write).
	DomainEventRetentionDays    int // DOMAIN_EVENT_RETENTION_DAYS: prune domain_event rows older than this
	ProposedActionTTLMinutes    int // PROPOSED_ACTION_TTL_MINUTES: lifetime of a pending proposal
	ProposedActionRetentionDays int // PROPOSED_ACTION_RETENTION_DAYS: prune resolved proposals older than this

	// AI / RAG assistant (ADR-001). Both embedding and chat are self-hosted on
	// the same Ollama box — no third-party LLM account, API key, or quota.
	// All optional; the assistant no-ops when unconfigured.
	OllamaBaseURL string // e.g. http://embedder:11434
	AIChatModel   string // Ollama model tag, e.g. llama3.2:3b
	// AIKeepAlive is Ollama's keep_alive for chat requests (e.g. "30m"): how
	// long the model stays loaded after a request. Empty uses Ollama's own
	// default (5m); on the scale-to-zero box a longer value only matters while
	// the Machine is up anyway.
	AIKeepAlive string
	// AIThink is Ollama's "think" flag for chat requests. nil (AI_THINK unset or
	// invalid) omits it, which is right for non-thinking models like llama3.2.
	// Thinking models (qwen3, gemma4) need false: their hidden reasoning
	// otherwise uses up the token cap and answers come back empty or cut off.
	AIThink *bool
	// AIRouterEnabled turns on the template router (AI_ROUTER_ENABLED, default
	// false): one structured LLM call that maps a question to a template.
	AIRouterEnabled bool
	// AIRouterModel is the Ollama model the template router uses (AI_ROUTER_MODEL).
	// Empty means the router shares AIChatModel. A separate model lets a stronger
	// one pick templates while a faster one answers everything else.
	AIRouterModel string
	// AIConversationRetentionDays deletes assistant conversations idle for
	// longer than this (0 disables). Chat history can quote record data the
	// user has since lost access to, so it is not kept forever.
	AIConversationRetentionDays int
	// AIEmbedModel must name a model the Ollama box actually pulled (see
	// ollama/entrypoint.sh) AND have an entry in ai.modelPrefixes — an
	// unregistered model silently loses its task prefixes and degrades recall.
	// Changing it invalidates every stored vector: different models produce
	// incompatible vector spaces even at identical dimensions, so a swap
	// requires a full reindex.
	AIEmbedModel string
	// AIEmbedDim MUST match the vector(N) column in schema.sql. Pinned at 768.
	// Enforced at embed time by OllamaEmbedder so a mismatch surfaces with the
	// model name rather than as an opaque pgvector insert failure.
	AIEmbedDim int
	// Ollama lifecycle control: the embedder box has no reliable autostart of
	// its own (Fly Proxy's flycast autostart was verified unreliable for this
	// deployment), so the backend explicitly starts it on boot and stops it on
	// shutdown via Fly's Machines API. All optional — skipped entirely if
	// FlyOllamaAPIToken is unset (e.g. local dev, or an always-on embedder box).
	FlyOllamaAPIToken string
	FlyOllamaAppName  string
	// AppName identifies this backend process as an Ollama-lease holder (see
	// services/ollama_lease.go) — Fly sets FLY_APP_NAME automatically on every
	// deployed Machine; "local" outside Fly (dev, tests).
	AppName string

	// AIRerankBaseURL points at a self-hosted TEI reranking deployment (see
	// go-rag's provider/tei). Empty (default) disables reranking entirely:
	// retrieval stays exactly RRF-fused order, byte-for-byte the pre-Phase-2
	// behavior. Only set this once a TEI deployment actually exists and its
	// cost is a deliberate choice, never as a speculative default.
	AIRerankBaseURL string
	// AIRerankCandidates is how many candidates to retrieve and fuse per
	// corpus before reranking narrows back down to that corpus's normal K.
	// Only takes effect when AIRerankBaseURL is set.
	AIRerankCandidates int

	// Email branding/contact placeholders consumed by the shared email template (services/templates/email.html)
	// (support line, "manage preferences" footer link, social-follow row, and
	// the wordmark shown in transactional email headers/footers). Every one of
	// these is a placeholder until a real support inbox, preferences page, and
	// social accounts exist — see CLAUDE.md discussion; swap the env var, not
	// the template code, once real values are available.
	EmailBrandName          string
	SupportEmail            string
	EmailPreferencesURL     string
	EmailSocialXURL         string
	EmailSocialLinkedInURL  string
	EmailSocialFacebookURL  string
	EmailSocialPinterestURL string
	EmailSocialInstagramURL string
	// EmailFooterAddress is the optional sender/origin line at the very bottom of every email.
	EmailFooterAddress string
	// EmailUnsubscribeURL is the footer "Unsubscribe" link; empty falls back
	// to EmailPreferencesURL (where email notifications are switched off).
	EmailUnsubscribeURL string
	// EmailViewInBrowserURL is the destination of the "View in browser" link in
	// every email header. There is no hosted copy of a sent email yet, so it
	// defaults to the frontend origin; point it at a real web-view route once
	// one exists (never at a page that would expose a tokenized email).
	EmailViewInBrowserURL string
}

var AppConfig Config

// Load loads all configuration variables from the .env file and/or environmental variables.
func Load() {
	// Try to find and load .env file
	// Find the current working directory to resolve paths
	cwd, err := os.Getwd()
	if err == nil {
		envPath := filepath.Join(cwd, ".env")
		if err := godotenv.Load(envPath); err != nil {
			log.Println("Note: .env file not found, using system environment variables")
		}
	}

	AppConfig = Config{
		Environment: getEnv("APP_ENV", "development"),
		Port:        getEnv("PORT", "8080"),
		// No default: an empty JWT secret is rejected by Validate(). A baked-in
		// default would let anyone forge tokens if the env var were ever unset.
		JWTSecret:              getEnv("JWT_SECRET", ""),
		JWTExpiresIn:           getEnv("JWT_EXPIRES_IN", "1h"),
		JWTRememberMeExpiresIn: getEnv("JWT_REMEMBER_ME_EXPIRES_IN", "720h"),
		RefreshTokenExpiresIn:  getEnv("REFRESH_TOKEN_EXPIRES_IN", "24h"),
		CorsOrigin:             getEnv("CORS_ORIGIN", "http://localhost:5173,http://localhost:5174,http://localhost:5175,http://localhost:5176"),
		FrontendURL:            getEnv("FRONTEND_URL", "http://localhost:5173"),
		CookieSameSite:         getEnv("COOKIE_SAME_SITE_MODE", "lax"),
		InviteExpiryHours:      getEnvInt("INVITE_EXPIRY_HOURS", 24),
		// Multi-tenant control plane + provisioning
		ControlPlaneDBURL:       getEnv("CONTROL_PLANE_DB_URL", ""),
		NeonAPIKey:              getEnv("NEON_API_KEY", ""),
		NeonProjectID:           getEnv("NEON_PROJECT_ID", ""),
		ProvisionAdminDBURL:     getEnv("PROVISION_ADMIN_DB_URL", ""),
		SecretEncryptionKey:     getEnv("SECRET_ENCRYPTION_KEY", ""),
		QBOClientID:             getEnv("QBO_CLIENT_ID", ""),
		QBOClientSecret:         getEnv("QBO_CLIENT_SECRET", ""),
		QBOEnvironment:          getEnv("QBO_ENVIRONMENT", "sandbox"),
		QBOWebhookVerifierToken: getEnv("QBO_WEBHOOK_VERIFIER_TOKEN", ""),
		QBORedirectURI: getEnv("QBO_REDIRECT_URI",
			strings.TrimRight(getEnv("FRONTEND_URL", "http://localhost:5173"), "/")+"/config/integrations/quickbooks/callback"),
		HubSpotClientID:     getEnv("HUBSPOT_CLIENT_ID", ""),
		HubSpotClientSecret: getEnv("HUBSPOT_CLIENT_SECRET", ""),
		HubSpotRedirectURI: getEnv("HUBSPOT_REDIRECT_URI",
			strings.TrimRight(getEnv("FRONTEND_URL", "http://localhost:5173"), "/")+"/config/integrations/hubspot/callback"),
		SalesforceClientID:     getEnv("SALESFORCE_CLIENT_ID", ""),
		SalesforceClientSecret: getEnv("SALESFORCE_CLIENT_SECRET", ""),
		SalesforceRedirectURI: getEnv("SALESFORCE_REDIRECT_URI",
			strings.TrimRight(getEnv("FRONTEND_URL", "http://localhost:5173"), "/")+"/config/integrations/salesforce/callback"),
		SalesforceLoginURL: getEnv("SALESFORCE_LOGIN_URL", ""),
		RampClientID:       getEnv("RAMP_CLIENT_ID", ""),
		RampClientSecret:   getEnv("RAMP_CLIENT_SECRET", ""),
		RampRedirectURI: getEnv("RAMP_REDIRECT_URI",
			strings.TrimRight(getEnv("FRONTEND_URL", "http://localhost:5173"), "/")+"/config/integrations/ramp/callback"),
		RampEnvironment:    getEnv("RAMP_ENVIRONMENT", "sandbox"),
		RampWebhookBaseURL: rampWebhookBaseURL(),
		// SAML
		SAMLSPEntityID:              getEnv("SAML_SP_ENTITY_ID", "https://app.stonesuite.io/saml"),
		SAMLRequestTimeout:          parseDuration(getEnv("SAML_REQUEST_TIMEOUT", "10m")),
		SAMLMetadataRefreshInterval: parseDuration(getEnv("SAML_METADATA_REFRESH_INTERVAL", "24h")),
		SAMLRequestStateTTL:         parseDuration(getEnv("SAML_REQUEST_STATE_TTL", "15m")),
		APIBaseURL:                  defaultAPIBaseURL(),
		// Notify Service
		NotifyURL:    getEnv("NOTIFY_URL", "http://localhost:8081"),
		NotifyAPIKey: getEnv("NOTIFY_API_KEY", ""),
		// Record email threads
		ReplyEmailDomain: strings.ToLower(strings.TrimSpace(getEnv("REPLY_EMAIL_DOMAIN", ""))),
		// Platform owner seeding
		PlatformAdminEmail:       getEnv("PLATFORM_ADMIN_EMAIL", ""),
		PlatformAdminSlug:        getEnv("PLATFORM_ADMIN_SLUG", ""),
		PlatformAdminCompany:     getEnv("PLATFORM_ADMIN_COMPANY", ""),
		PlatformAdminEmailDomain: getEnv("PLATFORM_ADMIN_EMAIL_DOMAIN", "skookuminfotech.com"),
		// Cloudflare R2 — single account ID for both S3 API and management API
		CloudflareAccountID: getEnv("CLOUDFLARE_ACCOUNT_ID", ""),
		CloudflareAPIToken:  getEnv("CLOUDFLARE_API_TOKEN", ""),
		R2AccessKeyID:       getEnv("R2_ACCESS_KEY_ID", ""),
		R2SecretAccessKey:   getEnv("R2_SECRET_ACCESS_KEY", ""),
		R2Endpoint:          getEnv("R2_ENDPOINT", ""),
		ClamAVAddr:          getEnv("CLAMAV_ADDR", ""),
		ClamAVTimeout:       getEnvDuration("CLAMAV_TIMEOUT", defaultClamAVTimeout),
		R2HTTPTimeout:       getEnvDuration("R2_HTTP_TIMEOUT", defaultR2HTTPTimeout),
		DBStatementTimeout:  getEnvDuration("DB_STATEMENT_TIMEOUT", defaultDBStatementTimeout),
		DBLockTimeout:       getEnvDuration("DB_LOCK_TIMEOUT", defaultDBLockTimeout),
		DBIdleInTxTimeout:   getEnvDuration("DB_IDLE_IN_TX_TIMEOUT", defaultDBIdleInTxTimeout),
		RequestTimeout:      getEnvDuration("REQUEST_TIMEOUT", defaultRequestTimeout),
		SessionIdleTimeout:  getEnvDuration("SESSION_IDLE_TIMEOUT", defaultSessionIdleTimeout),
		SessionMaxAge:       getEnvDuration("SESSION_MAX_AGE", defaultSessionMaxAge),
		// Document PDFs
		PDFDefaultClientLogo: getEnvBool("PDF_DEFAULT_CLIENT_LOGO", true),
		// Observability
		SentryDSN:    getEnv("SENTRY_DSN", ""),
		MetricsToken: getEnv("METRICS_TOKEN", ""),
		AxiomToken:   getEnv("AXIOM_TOKEN", ""),
		AxiomDataset: getEnv("AXIOM_DATASET", ""),
		// Date-triggered automation
		AutomationTickSecret:      getEnv("AUTOMATION_TICK_SECRET", ""),
		AutomationDefaultTimezone: getEnv("AUTOMATION_DEFAULT_TIMEZONE", "America/Chicago"),
		AutomationKVNamespaceID:   getEnv("AUTOMATION_KV_NAMESPACE_ID", ""),
		AutomationKVAPIToken:      getEnv("AUTOMATION_KV_API_TOKEN", ""),
		// Domain events / proposed actions
		DomainEventRetentionDays:    getEnvInt("DOMAIN_EVENT_RETENTION_DAYS", defaultDomainEventRetentionDays),
		ProposedActionTTLMinutes:    getEnvInt("PROPOSED_ACTION_TTL_MINUTES", defaultProposedActionTTLMinutes),
		ProposedActionRetentionDays: getEnvInt("PROPOSED_ACTION_RETENTION_DAYS", defaultProposedActionRetentionDays),
		// AI / RAG assistant (ADR-001)
		OllamaBaseURL:               getEnv("OLLAMA_BASE_URL", "http://localhost:11434"),
		AIChatModel:                 getEnv("AI_CHAT_MODEL", "llama3.2:3b"),
		AIKeepAlive:                 getEnv("AI_KEEP_ALIVE", ""),
		AIThink:                     getEnvOptionalBool("AI_THINK"),
		AIRouterEnabled:             getEnvBool("AI_ROUTER_ENABLED", false),
		AIRouterModel:               getEnv("AI_ROUTER_MODEL", ""),
		AIConversationRetentionDays: getEnvInt("AI_CONVERSATION_RETENTION_DAYS", 90),
		// Must match ollama/entrypoint.sh's default pull and ollama/fly.toml —
		// a default that names a model the box never pulled fails every embed.
		AIEmbedModel: getEnv("AI_EMBED_MODEL", "snowflake-arctic-embed:m"),
		AIEmbedDim:   getEnvInt("AI_EMBED_DIM", 768),
		// Ollama lifecycle control (see Config.FlyOllamaAPIToken doc)
		FlyOllamaAPIToken: getEnv("FLY_OLLAMA_API_TOKEN", ""),
		FlyOllamaAppName:  getEnv("FLY_OLLAMA_APP_NAME", "stonesuite-ollama"),
		AppName:           getEnv("FLY_APP_NAME", "local"),
		// Reranking (see Config.AIRerankBaseURL doc) — off by default.
		AIRerankBaseURL:    getEnv("AI_RERANK_BASE_URL", ""),
		AIRerankCandidates: getEnvInt("AI_RERANK_CANDIDATES", 15),
		// Document extraction (see Config.DocExtractEnabled doc)
		DocExtractEnabled:         getEnvBool("DOC_EXTRACT_ENABLED", false),
		DocExtractProposeEntities: getEnvBool("DOC_EXTRACT_PROPOSE_ENTITIES_ENABLED", false),
		DocExtractMaxBytes:        getEnvInt64("DOC_EXTRACT_MAX_BYTES", defaultDocExtractMaxBytes),
		DocExtractMaxPages:        getEnvInt("DOC_EXTRACT_MAX_PAGES", defaultDocExtractMaxPages),
		DocExtractMaxLines:        getEnvInt("DOC_EXTRACT_MAX_LINES", defaultDocExtractMaxLines),
		DocExtractMaxQty:          getEnvFloat("DOC_EXTRACT_MAX_QTY", defaultDocExtractMaxQty),
		DocExtractDailyCap:        getEnvInt("DOC_EXTRACT_DAILY_CAP", defaultDocExtractDailyCap),
		DocExtractStagingTTL:      getEnvDuration("DOC_EXTRACT_STAGING_TTL", defaultDocExtractStagingTTL),
		DocExtractStagingMaxBytes: getEnvInt64("DOC_EXTRACT_STAGING_MAX_BYTES", defaultDocExtractStagingMaxBytes),
		MaxRequestBodyBytes:       getEnvInt64("MAX_REQUEST_BODY_BYTES", defaultMaxRequestBodyBytes),
		DocExtractPresignTTL:      getEnvDuration("DOC_EXTRACT_PRESIGN_TTL", defaultDocExtractPresignTTL),
		DocExtractLLMTokenBudget:  getEnvInt("DOC_EXTRACT_LLM_TOKEN_BUDGET", defaultDocExtractLLMTokenBudget),
		DocExtractLLMTimeout:      getEnvDuration("DOC_EXTRACT_LLM_TIMEOUT", defaultDocExtractLLMTimeout),
		// Email branding/contact placeholders (see Config field doc comment)
		EmailBrandName:          getEnv("EMAIL_BRAND_NAME", "StoneSuite"),
		SupportEmail:            getEnv("SUPPORT_EMAIL", "hello@stonesuite.app"),
		EmailPreferencesURL:     getEnv("EMAIL_PREFERENCES_URL", "https://app.stonesuite.io/settings/notifications"),
		EmailSocialXURL:         getEnv("EMAIL_SOCIAL_X_URL", "https://x.com/stonesuite"),
		EmailSocialLinkedInURL:  getEnv("EMAIL_SOCIAL_LINKEDIN_URL", "https://www.linkedin.com/company/stonesuite"),
		EmailSocialFacebookURL:  getEnv("EMAIL_SOCIAL_FACEBOOK_URL", "https://www.facebook.com/stonesuite"),
		EmailSocialPinterestURL: getEnv("EMAIL_SOCIAL_PINTEREST_URL", "https://www.pinterest.com/stonesuite"),
		EmailSocialInstagramURL: getEnv("EMAIL_SOCIAL_INSTAGRAM_URL", "https://www.instagram.com/stonesuite"),
		EmailFooterAddress:      getEnv("EMAIL_FOOTER_ADDRESS", ""),
		EmailUnsubscribeURL:     getEnv("EMAIL_UNSUBSCRIBE_URL", ""),
		EmailViewInBrowserURL:   getEnv("EMAIL_VIEW_IN_BROWSER_URL", getEnv("FRONTEND_URL", "http://localhost:5173")),
	}
}

// IsProduction reports whether the app is running in production mode (APP_ENV=production).
func (c Config) IsProduction() bool {
	return strings.EqualFold(c.Environment, "production")
}

// EmailMatchesAdminDomain reports whether email belongs to the configured
// platform-admin domain (PlatformAdminEmailDomain / PLATFORM_ADMIN_EMAIL_DOMAIN).
// Used to gate who may hold platform-admin or the platform-owner tenant's
// super_admin role. An empty PlatformAdminEmailDomain matches nothing --
// fail-closed, so blanking the env var locks the gate down rather than
// opening it.
func (c Config) EmailMatchesAdminDomain(email string) bool {
	domain := strings.ToLower(strings.TrimSpace(c.PlatformAdminEmailDomain))
	if domain == "" {
		return false
	}
	email = strings.ToLower(strings.TrimSpace(email))
	return strings.HasSuffix(email, "@"+domain)
}

// minAutomationTickSecretLen is the shortest AUTOMATION_TICK_SECRET accepted.
const minAutomationTickSecretLen = 32

// Validate checks security-critical configuration and returns an error describing
// every problem found. Call it immediately after Load and fail fast on error.
func (c Config) Validate() error {
	var problems []string

	// JWT secret is mandatory everywhere — without it tokens are unsigned/forgeable.
	if c.JWTSecret == "" {
		problems = append(problems, "JWT_SECRET is required (generate with: openssl rand -base64 48)")
	}

	// Secret encryption key: optional in dev (DSNs stored plaintext), mandatory in
	// production. When set, it must base64-decode to exactly 16/24/32 bytes.
	if c.SecretEncryptionKey == "" {
		if c.IsProduction() {
			problems = append(problems, "SECRET_ENCRYPTION_KEY is required in production (base64 of 32 random bytes: openssl rand -base64 32)")
		}
	} else {
		key, err := base64.StdEncoding.DecodeString(c.SecretEncryptionKey)
		if err != nil {
			problems = append(problems, "SECRET_ENCRYPTION_KEY is not valid base64")
		} else if n := len(key); n != 16 && n != 24 && n != 32 {
			problems = append(problems, fmt.Sprintf("SECRET_ENCRYPTION_KEY decodes to %d bytes, expected 16/24/32 (use: openssl rand -base64 32)", n))
		}
	}

	// QuickBooks: optional, but an unknown environment would silently hit the wrong Intuit host.
	if e := c.QBOEnvironment; e != "" && e != "sandbox" && e != "production" {
		problems = append(problems, "QBO_ENVIRONMENT must be sandbox or production")
	}

	// Automation tick secret: optional, but a short one is guessable/brute-forceable.
	if s := c.AutomationTickSecret; s != "" && len(s) < minAutomationTickSecretLen {
		problems = append(problems, fmt.Sprintf("AUTOMATION_TICK_SECRET must be at least %d characters (use: openssl rand -hex 32)", minAutomationTickSecretLen))
	}
	// The KV mirror needs all three values; a partial setup would silently leave
	// the Worker's view of the switch stale, so reject it at boot.
	if kvSet := c.AutomationKVNamespaceID != "" || c.AutomationKVAPIToken != ""; kvSet &&
		(c.AutomationKVNamespaceID == "" || c.AutomationKVAPIToken == "" || c.CloudflareAccountID == "") {
		problems = append(problems, "AUTOMATION_KV_NAMESPACE_ID, AUTOMATION_KV_API_TOKEN and CLOUDFLARE_ACCOUNT_ID must all be set together")
	}
	if tz := c.AutomationDefaultTimezone; tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			problems = append(problems, fmt.Sprintf("AUTOMATION_DEFAULT_TIMEZONE %q is not a valid IANA timezone", tz))
		}
	}
	if c.DomainEventRetentionDays < 0 {
		problems = append(problems, "DOMAIN_EVENT_RETENTION_DAYS must not be negative")
	}
	if c.ProposedActionTTLMinutes < 0 {
		problems = append(problems, "PROPOSED_ACTION_TTL_MINUTES must not be negative")
	}
	if c.ProposedActionRetentionDays < 0 {
		problems = append(problems, "PROPOSED_ACTION_RETENTION_DAYS must not be negative")
	}

	if len(problems) > 0 {
		return fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return nil
}

func getEnv(key, defaultValue string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return defaultValue
}

// getEnvInt reads an integer env var, falling back to defaultValue when unset or invalid.
func getEnvInt(key string, defaultValue int) int {
	if value, exists := os.LookupEnv(key); exists {
		if n, err := strconv.Atoi(value); err == nil {
			return n
		}
	}
	return defaultValue
}

// Timeout defaults (see Config.R2HTTPTimeout, Config.DBStatementTimeout,
// Config.RequestTimeout).
const (
	defaultR2HTTPTimeout      = 30 * time.Second
	defaultDBStatementTimeout = 30 * time.Second
	defaultDBLockTimeout      = 5 * time.Second
	defaultDBIdleInTxTimeout  = 60 * time.Second
	defaultRequestTimeout     = 110 * time.Second
	defaultSessionIdleTimeout = 60 * time.Minute
	defaultSessionMaxAge      = 12 * time.Hour
	defaultClamAVTimeout      = 30 * time.Second
)

// Document-extraction defaults (see Config.DocExtractEnabled).
const (
	defaultDocExtractMaxBytes        int64         = 10 << 20
	defaultDocExtractMaxPages        int           = 20
	defaultDocExtractMaxLines        int           = 200
	defaultDocExtractMaxQty          float64       = 1e6
	defaultDocExtractDailyCap        int           = 100
	defaultDocExtractStagingTTL      time.Duration = 24 * time.Hour
	defaultDocExtractStagingMaxBytes int64         = 500 << 20
	defaultMaxRequestBodyBytes       int64         = 1 << 20
	defaultDocExtractPresignTTL      time.Duration = 15 * time.Minute
	defaultDocExtractLLMTokenBudget  int           = 2500
	defaultDocExtractLLMTimeout      time.Duration = 60 * time.Second
)

// getEnvInt64 reads an int64 env var, falling back to defaultValue when unset or invalid.
func getEnvInt64(key string, defaultValue int64) int64 {
	if value, exists := os.LookupEnv(key); exists {
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			return n
		}
	}
	return defaultValue
}

// getEnvFloat reads a float64 env var, falling back to defaultValue when unset or invalid.
func getEnvFloat(key string, defaultValue float64) float64 {
	if value, exists := os.LookupEnv(key); exists {
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			return f
		}
	}
	return defaultValue
}

// getEnvDuration reads a positive duration env var, falling back to defaultValue when unset or invalid.
func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	if value, exists := os.LookupEnv(key); exists {
		if d, err := time.ParseDuration(value); err == nil && d > 0 {
			return d
		}
	}
	return defaultValue
}

// getEnvBool reads a boolean env var (strconv.ParseBool syntax: true/false, 1/0,
// t/f, ...), falling back to defaultValue when unset or invalid.
func getEnvBool(key string, defaultValue bool) bool {
	if value, exists := os.LookupEnv(key); exists {
		if b, err := strconv.ParseBool(value); err == nil {
			return b
		}
	}
	return defaultValue
}

// getEnvOptionalBool reads a boolean env var (strconv.ParseBool syntax),
// returning nil when it is unset, empty or invalid so callers can tell "not
// configured" apart from an explicit false.
func getEnvOptionalBool(key string) *bool {
	value, exists := os.LookupEnv(key)
	if !exists {
		return nil
	}
	b, err := strconv.ParseBool(value)
	if err != nil {
		return nil
	}
	return &b
}

// parseDuration parses a duration string, falling back to a 10-minute default when unset or invalid.
func parseDuration(s string) time.Duration {
	d, _ := time.ParseDuration(s)
	if d <= 0 {
		d = 10 * time.Minute // default
	}
	return d
}

// defaultAPIBaseURL is API_BASE_URL, else the Fly app's public address
// (FLY_APP_NAME is set on every Fly Machine), else localhost. Emailed logo and
// PDF-download links must be publicly reachable, so localhost is a last resort.
func defaultAPIBaseURL() string {
	if v := os.Getenv("API_BASE_URL"); v != "" {
		return v
	}
	if app := os.Getenv("FLY_APP_NAME"); app != "" {
		return "https://" + app + ".fly.dev"
	}
	return "http://localhost:8080"
}

// rampWebhookBaseURL is RAMP_WEBHOOK_BASE_URL, else this backend's public address.
// An empty value counts as unset, so a blank line in .env changes nothing.
func rampWebhookBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("RAMP_WEBHOOK_BASE_URL")); v != "" {
		return v
	}
	return defaultAPIBaseURL()
}

// Domain-event and proposed-action defaults (see Config.DomainEventRetentionDays).
const (
	defaultDomainEventRetentionDays    int = 30
	defaultProposedActionTTLMinutes    int = 15
	defaultProposedActionRetentionDays int = 7
)
