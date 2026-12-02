package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A valid base64-encoded 32-byte AES key (openssl rand -base64 32 shape).
const valid32ByteKeyB64 = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAEA="

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name:    "dev: jwt set, no encryption key is allowed",
			cfg:     Config{Environment: "development", JWTSecret: "x"},
			wantErr: false,
		},
		{
			name:    "missing jwt secret is rejected",
			cfg:     Config{Environment: "development", JWTSecret: ""},
			wantErr: true,
		},
		{
			name:    "production without encryption key is rejected",
			cfg:     Config{Environment: "production", JWTSecret: "x"},
			wantErr: true,
		},
		{
			name:    "production with valid 32-byte key is allowed",
			cfg:     Config{Environment: "production", JWTSecret: "x", SecretEncryptionKey: valid32ByteKeyB64},
			wantErr: false,
		},
		{
			name:    "non-base64 encryption key is rejected",
			cfg:     Config{Environment: "development", JWTSecret: "x", SecretEncryptionKey: "not base64!!!"},
			wantErr: true,
		},
		{
			name:    "automation kv: all unset is allowed",
			cfg:     Config{Environment: "development", JWTSecret: "x"},
			wantErr: false,
		},
		{
			name:    "automation kv: fully set is allowed",
			cfg:     Config{Environment: "development", JWTSecret: "x", CloudflareAccountID: "a", AutomationKVNamespaceID: "n", AutomationKVAPIToken: "t"},
			wantErr: false,
		},
		{
			name:    "automation kv: namespace without token is rejected",
			cfg:     Config{Environment: "development", JWTSecret: "x", CloudflareAccountID: "a", AutomationKVNamespaceID: "n"},
			wantErr: true,
		},
		{
			name:    "automation kv: token without account id is rejected",
			cfg:     Config{Environment: "development", JWTSecret: "x", AutomationKVNamespaceID: "n", AutomationKVAPIToken: "t"},
			wantErr: true,
		},
		{
			name:    "wrong-length encryption key is rejected",
			cfg:     Config{Environment: "development", JWTSecret: "x", SecretEncryptionKey: "YWJj"}, // "abc" -> 3 bytes
			wantErr: true,
		},
		{
			name:    "unknown QBO environment is rejected",
			cfg:     Config{Environment: "development", JWTSecret: "x", QBOEnvironment: "staging"},
			wantErr: true,
		},
		{
			name: "QBO production environment is accepted",
			cfg:  Config{Environment: "development", JWTSecret: "x", QBOEnvironment: "production"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
		})
	}
}

func TestIsProduction(t *testing.T) {
	if !(Config{Environment: "production"}).IsProduction() {
		t.Error("expected production")
	}
	if !(Config{Environment: "Production"}).IsProduction() {
		t.Error("expected case-insensitive production match")
	}
	if (Config{Environment: "development"}).IsProduction() {
		t.Error("development must not be production")
	}
}

func TestLoadAIConfig(t *testing.T) {
	t.Setenv("AI_CHAT_MODEL", "llama3.2:1b")
	t.Setenv("AI_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("AI_EMBED_DIM", "768")
	t.Setenv("OLLAMA_BASE_URL", "http://embedder:11434")
	// required so Load()'s downstream code paths don't panic on empty secrets
	t.Setenv("JWT_SECRET", "x")

	Load()

	if AppConfig.AIChatModel != "llama3.2:1b" {
		t.Fatalf("AIChatModel = %q, want llama3.2:1b", AppConfig.AIChatModel)
	}
	if AppConfig.OllamaBaseURL != "http://embedder:11434" {
		t.Fatalf("OllamaBaseURL = %q", AppConfig.OllamaBaseURL)
	}
	if AppConfig.AIEmbedDim != 768 {
		t.Fatalf("AIEmbedDim = %d, want 768", AppConfig.AIEmbedDim)
	}
}

func TestLoadAIConfigDefaults(t *testing.T) {
	t.Setenv("JWT_SECRET", "x")
	Load()
	// ADR-001 defaults: both embeddings and chat are self-hosted via Ollama.
	if AppConfig.AIConversationRetentionDays != 90 {
		t.Fatalf("default AIConversationRetentionDays = %d, want 90", AppConfig.AIConversationRetentionDays)
	}
	if AppConfig.AIChatModel != "llama3.2:3b" {
		t.Fatalf("default AIChatModel = %q, want llama3.2:3b", AppConfig.AIChatModel)
	}
	// Must name the model ollama/entrypoint.sh actually pulls. This previously
	// defaulted to nomic-embed-text while the box served
	// snowflake-arctic-embed:m, so a deploy that forgot AI_EMBED_MODEL asked
	// for a model that was never pulled.
	if AppConfig.AIEmbedModel != "snowflake-arctic-embed:m" {
		t.Fatalf("default AIEmbedModel = %q, want snowflake-arctic-embed:m", AppConfig.AIEmbedModel)
	}
	if AppConfig.AIEmbedDim != 768 {
		t.Fatalf("default AIEmbedDim = %d, want 768", AppConfig.AIEmbedDim)
	}
}

func TestEmailMatchesAdminDomain(t *testing.T) {
	tests := []struct {
		name   string
		domain string
		email  string
		want   bool
	}{
		{"matching domain", "skookuminfotech.com", "staff@skookuminfotech.com", true},
		{"matching domain, mixed case", "skookuminfotech.com", "Staff@Skookuminfotech.COM", true},
		{"non-matching domain", "skookuminfotech.com", "outsider@example.com", false},
		{"look-alike domain is not a match", "skookuminfotech.com", "attacker@evil-skookuminfotech.com", false},
		{"subdomain is not a match", "skookuminfotech.com", "staff@sub.skookuminfotech.com", false},
		{"empty configured domain denies everything", "", "staff@skookuminfotech.com", false},
		{"empty email is denied", "skookuminfotech.com", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{PlatformAdminEmailDomain: tt.domain}
			got := cfg.EmailMatchesAdminDomain(tt.email)
			if got != tt.want {
				t.Errorf("EmailMatchesAdminDomain(%q) with domain %q = %v, want %v", tt.email, tt.domain, got, tt.want)
			}
		})
	}
}

func TestLoadPlatformAdminEmailDomain(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		Load()
		if AppConfig.PlatformAdminEmailDomain != "skookuminfotech.com" {
			t.Fatalf("default PlatformAdminEmailDomain = %q, want skookuminfotech.com", AppConfig.PlatformAdminEmailDomain)
		}
	})
	t.Run("override", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		t.Setenv("PLATFORM_ADMIN_EMAIL_DOMAIN", "example.org")
		Load()
		if AppConfig.PlatformAdminEmailDomain != "example.org" {
			t.Fatalf("PlatformAdminEmailDomain = %q, want example.org", AppConfig.PlatformAdminEmailDomain)
		}
	})
}

func TestGetEnvBool(t *testing.T) {
	const key = "TEST_GET_ENV_BOOL"
	tests := []struct {
		name  string
		value string
		set   bool
		def   bool
		want  bool
	}{
		{"unset keeps a true default", "", false, true, true},
		{"unset keeps a false default", "", false, false, false},
		{"false overrides a true default", "false", true, true, false},
		{"0 overrides a true default", "0", true, true, false},
		{"true overrides a false default", "true", true, false, true},
		{"1 overrides a false default", "1", true, false, true},
		{"invalid value keeps the default", "maybe", true, true, true},
		{"empty value keeps the default", "", true, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(key, tt.value)
			}
			if got := getEnvBool(key, tt.def); got != tt.want {
				t.Errorf("getEnvBool(%q=%q, default %v) = %v, want %v", key, tt.value, tt.def, got, tt.want)
			}
		})
	}
}

func TestLoadPDFDefaultClientLogo(t *testing.T) {
	t.Run("on by default", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		Load()
		if !AppConfig.PDFDefaultClientLogo {
			t.Fatal("PDFDefaultClientLogo = false, want true by default")
		}
	})
	t.Run("can be switched off", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		t.Setenv("PDF_DEFAULT_CLIENT_LOGO", "false")
		Load()
		if AppConfig.PDFDefaultClientLogo {
			t.Fatal("PDFDefaultClientLogo = true, want false when PDF_DEFAULT_CLIENT_LOGO=false")
		}
	})
}

func TestLoadDocExtractConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		Load()
		assert.False(t, AppConfig.DocExtractEnabled)
		assert.False(t, AppConfig.DocExtractProposeEntities)
		assert.Equal(t, int64(10<<20), AppConfig.DocExtractMaxBytes)
		assert.Equal(t, 20, AppConfig.DocExtractMaxPages)
		assert.Equal(t, 200, AppConfig.DocExtractMaxLines)
		assert.Equal(t, 1e6, AppConfig.DocExtractMaxQty)
		assert.Equal(t, 100, AppConfig.DocExtractDailyCap)
		assert.Equal(t, 24*time.Hour, AppConfig.DocExtractStagingTTL)
		assert.Equal(t, int64(500<<20), AppConfig.DocExtractStagingMaxBytes)
		assert.Equal(t, 15*time.Minute, AppConfig.DocExtractPresignTTL)
		assert.Equal(t, 2500, AppConfig.DocExtractLLMTokenBudget)
		assert.Equal(t, 60*time.Second, AppConfig.DocExtractLLMTimeout)
	})
	t.Run("overrides and invalid fallbacks", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		t.Setenv("DOC_EXTRACT_ENABLED", "true")
		t.Setenv("DOC_EXTRACT_PROPOSE_ENTITIES_ENABLED", "true")
		t.Setenv("DOC_EXTRACT_MAX_BYTES", "1024")
		t.Setenv("DOC_EXTRACT_MAX_QTY", "5.5")
		t.Setenv("DOC_EXTRACT_LLM_TIMEOUT", "30s")
		t.Setenv("DOC_EXTRACT_STAGING_TTL", "garbage")
		Load()
		assert.True(t, AppConfig.DocExtractEnabled)
		assert.True(t, AppConfig.DocExtractProposeEntities)
		assert.Equal(t, int64(1024), AppConfig.DocExtractMaxBytes)
		assert.Equal(t, 5.5, AppConfig.DocExtractMaxQty)
		assert.Equal(t, 30*time.Second, AppConfig.DocExtractLLMTimeout)
		assert.Equal(t, 24*time.Hour, AppConfig.DocExtractStagingTTL)
	})
}

func TestLoadDomainEventConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		Load()
		assert.Equal(t, 30, AppConfig.DomainEventRetentionDays)
		assert.Equal(t, 15, AppConfig.ProposedActionTTLMinutes)
		assert.Equal(t, 7, AppConfig.ProposedActionRetentionDays)
	})
	t.Run("overrides", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "x")
		t.Setenv("DOMAIN_EVENT_RETENTION_DAYS", "90")
		t.Setenv("PROPOSED_ACTION_TTL_MINUTES", "5")
		t.Setenv("PROPOSED_ACTION_RETENTION_DAYS", "14")
		Load()
		assert.Equal(t, 90, AppConfig.DomainEventRetentionDays)
		assert.Equal(t, 5, AppConfig.ProposedActionTTLMinutes)
		assert.Equal(t, 14, AppConfig.ProposedActionRetentionDays)
	})
}

func TestGetEnvOptionalBool(t *testing.T) {
	const key = "TEST_GET_ENV_OPTIONAL_BOOL"
	yes, no := true, false
	tests := []struct {
		name  string
		value string
		set   bool
		want  *bool
	}{
		{"unset is nil", "", false, nil},
		{"empty is nil", "", true, nil},
		{"invalid is nil", "maybe", true, nil},
		{"false is explicit false", "false", true, &no},
		{"0 is explicit false", "0", true, &no},
		{"true is explicit true", "true", true, &yes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(key, tt.value)
			}
			got := getEnvOptionalBool(key)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("getEnvOptionalBool(%q=%q) = %v, want %v", key, tt.value, got, tt.want)
			}
		})
	}
}

func TestLoadAIRouterEnabled(t *testing.T) {
	tests := []struct {
		name string
		env  string
		set  bool
		want bool
	}{
		{"unset defaults to false", "", false, false},
		{"true", "true", true, true},
		{"one", "1", true, true},
		{"false", "false", true, false},
		{"invalid falls back to false", "maybe", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("JWT_SECRET", "x")
			t.Setenv("AI_ROUTER_ENABLED", "")
			if tt.set {
				t.Setenv("AI_ROUTER_ENABLED", tt.env)
			}
			Load()
			if AppConfig.AIRouterEnabled != tt.want {
				t.Fatalf("AIRouterEnabled = %v, want %v", AppConfig.AIRouterEnabled, tt.want)
			}
		})
	}
}
