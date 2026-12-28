package config

import (
	"errors"
	"flag"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strings"

	configutil "github.com/NYCU-SDC/summer/pkg/config"
	"github.com/joho/godotenv"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

const DefaultSecret = "default-secret"

var (
	ErrInsecureProductionSecret     = errors.New("production secret must be configured")
	ErrLocalhostRequiresDev         = errors.New("localhost origins require dev environment")
	ErrPreviewRedirectRequiresDev   = errors.New("preview redirect domain requires dev environment")
	ErrInvalidPreviewRedirectDomain = errors.New("preview redirect domain must be a valid DNS domain")
	ErrInvalidBootstrapAdminEmail   = errors.New("bootstrap admin email must be a valid email address")
	ErrInvalidAuthCookieDomain      = errors.New("auth cookie domain must be a valid DNS domain")
)

type Config struct {
	LLMServiceToken            string `yaml:"llm_service_token" envconfig:"LLM_SERVICE_TOKEN"`
	Debug                      bool   `yaml:"debug"              envconfig:"DEBUG"`
	Host                       string `yaml:"host"               envconfig:"HOST"`
	Port                       string `yaml:"port"               envconfig:"PORT"`
	Secret                     string `yaml:"secret"             envconfig:"SECRET"`
	Environment                string `yaml:"environment"        envconfig:"ENVIRONMENT"`
	DatabaseURL                string `yaml:"database_url"       envconfig:"DATABASE_URL"`
	MigrationSource            string `yaml:"migration_source"   envconfig:"MIGRATION_SOURCE"`
	LLMURL                     string `yaml:"llm_url"            envconfig:"LLM_URL"`
	AllowOrigins               string `yaml:"allow_origins"      envconfig:"ALLOW_ORIGINS"`
	GoogleOAuthClientID        string `yaml:"google_oauth_client_id"     envconfig:"GOOGLE_OAUTH_CLIENT_ID"`
	GoogleOAuthClientSecret    string `yaml:"google_oauth_client_secret" envconfig:"GOOGLE_OAUTH_CLIENT_SECRET"`
	GoogleOAuthRedirectURL     string `yaml:"google_oauth_redirect_url"  envconfig:"GOOGLE_OAUTH_REDIRECT_URL"`
	GoogleOAuthCredentialsFile string `yaml:"google_oauth_credentials_file" envconfig:"GOOGLE_OAUTH_CREDENTIALS_FILE"`
	AuthRedirectAllowlist      string `yaml:"auth_redirect_allowlist"      envconfig:"AUTH_REDIRECT_ALLOWLIST"`
	AuthRedirectPreviewDomain  string `yaml:"auth_redirect_preview_domain" envconfig:"AUTH_REDIRECT_PREVIEW_DOMAIN"`
	AuthBootstrapAdminEmail    string `yaml:"auth_bootstrap_admin_email"   envconfig:"AUTH_BOOTSTRAP_ADMIN_EMAIL"`
	AuthCookieDomain           string `yaml:"auth_cookie_domain"           envconfig:"AUTH_COOKIE_DOMAIN"`
}

type LogBuffer struct {
	buffer []logEntry
}

type logEntry struct {
	msg  string
	err  error
	meta map[string]string
}

func NewConfigLogger() *LogBuffer {
	return &LogBuffer{}
}

func (cl *LogBuffer) Warn(msg string, err error, meta map[string]string) {
	cl.buffer = append(cl.buffer, logEntry{msg: msg, err: err, meta: meta})
}

func (cl *LogBuffer) FlushToZap(logger *zap.Logger) {
	for _, e := range cl.buffer {
		var fields []zap.Field
		if e.err != nil {
			fields = append(fields, zap.Error(e.err))
		}
		for k, v := range e.meta {
			fields = append(fields, zap.String(k, v))
		}
		logger.Warn(e.msg, fields...)
	}
	cl.buffer = nil
}

func Load() (Config, *LogBuffer) {
	logger := NewConfigLogger()

	config := &Config{
		Debug:                      false,
		Host:                       "localhost",
		Port:                       "8080",
		Secret:                     DefaultSecret,
		Environment:                "prod",
		DatabaseURL:                "",
		MigrationSource:            "file://internal/database/migrations",
		LLMURL:                     "https://llm-backend-sciedu.sdc.nycu.club",
		AllowOrigins:               "*.sciedu.sdc.nycu.club",
		GoogleOAuthClientID:        "",
		GoogleOAuthClientSecret:    "",
		GoogleOAuthRedirectURL:     "",
		GoogleOAuthCredentialsFile: "",
		AuthRedirectAllowlist:      "",
		AuthRedirectPreviewDomain:  "",
		AuthBootstrapAdminEmail:    "",
		AuthCookieDomain:           "",
	}

	var err error
	config, err = FromFile("config.yaml", config, logger)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Failed to load config from file", err, map[string]string{"path": "config.yaml"})
		}
	}

	config, err = FromEnv(config, logger)
	if err != nil {
		logger.Warn("Failed to load config from env", err, map[string]string{"path": ".env"})
	}

	config, err = FromFlags(config)
	if err != nil {
		logger.Warn("Failed to load config from flags", err, map[string]string{"path": "flags"})
	}

	config.Environment = normalizeEnvironment(config.Environment)

	return *config, logger
}

func FromFile(filePath string, config *Config, logger *LogBuffer) (*Config, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return config, err
	}
	defer func(file *os.File) {
		err := file.Close()
		if err != nil {
			logger.Warn("Failed to close config file", err, map[string]string{"path": filePath})
		}
	}(file)

	fileConfig := Config{}
	if err := yaml.NewDecoder(file).Decode(&fileConfig); err != nil {
		return config, err
	}

	return configutil.Merge[Config](config, &fileConfig)
}

func FromEnv(config *Config, logger *LogBuffer) (*Config, error) {
	if err := godotenv.Overload(); err != nil {
		if os.IsNotExist(err) {
			logger.Warn("No .env file found", err, map[string]string{"path": ".env"})
		} else {
			return nil, err
		}
	}

	envConfig := &Config{
		LLMServiceToken:            os.Getenv("LLM_SERVICE_TOKEN"),
		Debug:                      os.Getenv("DEBUG") == "true",
		Host:                       os.Getenv("HOST"),
		Port:                       os.Getenv("PORT"),
		Secret:                     os.Getenv("SECRET"),
		Environment:                firstNonEmpty(os.Getenv("ENVIRONMENT"), os.Getenv("ENV")),
		DatabaseURL:                os.Getenv("DATABASE_URL"),
		MigrationSource:            os.Getenv("MIGRATION_SOURCE"),
		LLMURL:                     os.Getenv("LLM_URL"),
		AllowOrigins:               os.Getenv("ALLOW_ORIGINS"),
		GoogleOAuthClientID:        os.Getenv("GOOGLE_OAUTH_CLIENT_ID"),
		GoogleOAuthClientSecret:    os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET"),
		GoogleOAuthRedirectURL:     os.Getenv("GOOGLE_OAUTH_REDIRECT_URL"),
		GoogleOAuthCredentialsFile: os.Getenv("GOOGLE_OAUTH_CREDENTIALS_FILE"),
		AuthRedirectAllowlist:      os.Getenv("AUTH_REDIRECT_ALLOWLIST"),
		AuthRedirectPreviewDomain:  os.Getenv("AUTH_REDIRECT_PREVIEW_DOMAIN"),
		AuthBootstrapAdminEmail:    os.Getenv("AUTH_BOOTSTRAP_ADMIN_EMAIL"),
		AuthCookieDomain:           os.Getenv("AUTH_COOKIE_DOMAIN"),
	}

	merged, err := configutil.Merge[Config](config, envConfig)
	if err != nil {
		return nil, err
	}

	merged.Environment = normalizeEnvironment(merged.Environment)
	return merged, nil
}

func FromFlags(config *Config) (*Config, error) {
	flagConfig := &Config{}

	flag.BoolVar(&flagConfig.Debug, "debug", false, "debug mode")
	flag.StringVar(&flagConfig.Host, "host", "", "host")
	flag.StringVar(&flagConfig.Port, "port", "", "port")
	flag.StringVar(&flagConfig.Secret, "secret", "", "secret")
	flag.StringVar(&flagConfig.Environment, "environment", "", "environment")
	flag.StringVar(&flagConfig.DatabaseURL, "database_url", "", "database url")
	flag.StringVar(&flagConfig.MigrationSource, "migration_source", "", "migration source")
	flag.StringVar(&flagConfig.LLMURL, "llm_url", "", "LLM url")
	flag.StringVar(&flagConfig.AllowOrigins, "allow_origins", "", "allowed CORS origins (comma-separated)")
	flag.StringVar(&flagConfig.GoogleOAuthClientID, "google_oauth_client_id", "", "Google OAuth client ID")
	flag.StringVar(&flagConfig.GoogleOAuthClientSecret, "google_oauth_client_secret", "", "Google OAuth client secret")
	flag.StringVar(&flagConfig.GoogleOAuthRedirectURL, "google_oauth_redirect_url", "", "Google OAuth redirect URL")
	flag.StringVar(&flagConfig.GoogleOAuthCredentialsFile, "google_oauth_credentials_file", "", "Google OAuth client secret JSON path")
	flag.StringVar(&flagConfig.AuthRedirectAllowlist, "auth_redirect_allowlist", "", "allowed post-login redirect URL prefixes (comma-separated)")
	flag.StringVar(&flagConfig.AuthRedirectPreviewDomain, "auth_redirect_preview_domain", "", "DNS domain for dev PR preview redirects")
	flag.StringVar(&flagConfig.AuthBootstrapAdminEmail, "auth_bootstrap_admin_email", "", "verified OAuth email granted ADMIN on login (remove after bootstrap)")
	flag.StringVar(&flagConfig.AuthCookieDomain, "auth_cookie_domain", "", "session cookie DNS domain (defaults to sciedu.sdc.nycu.club outside dev)")

	flag.Parse()

	return configutil.Merge[Config](config, flagConfig)
}

func (c Config) Validate() error {
	environment := normalizeEnvironment(c.Environment)
	if c.AuthCookieDomain != "" && !isValidDNSDomain(c.AuthCookieDomain) {
		return ErrInvalidAuthCookieDomain
	}
	if environment != "dev" && strings.TrimSpace(c.Secret) == DefaultSecret {
		return ErrInsecureProductionSecret
	}
	if environment != "dev" && containsLocalhostEntry(c.AllowOrigins, c.AuthRedirectAllowlist) {
		return ErrLocalhostRequiresDev
	}
	if c.AuthRedirectPreviewDomain != "" {
		if !isValidDNSDomain(c.AuthRedirectPreviewDomain) {
			return ErrInvalidPreviewRedirectDomain
		}
		if environment != "dev" {
			return ErrPreviewRedirectRequiresDev
		}
	}
	if trimmed := strings.TrimSpace(c.AuthBootstrapAdminEmail); trimmed != "" {
		if addr, err := mail.ParseAddress(trimmed); err != nil || addr.Address != trimmed {
			return ErrInvalidBootstrapAdminEmail
		}
	}
	return nil
}

func isValidDNSDomain(domain string) bool {
	if domain == "" || domain != strings.TrimSpace(domain) || len(domain) > 253 || net.ParseIP(domain) != nil {
		return false
	}

	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || !isASCIIAlphaNumeric(label[0]) || !isASCIIAlphaNumeric(label[len(label)-1]) {
			return false
		}
		for index := 1; index < len(label)-1; index++ {
			character := label[index]
			if !isASCIIAlphaNumeric(character) && character != '-' {
				return false
			}
		}
	}
	return true
}

func isASCIIAlphaNumeric(character byte) bool {
	return character >= 'a' && character <= 'z' ||
		character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9'
}

func normalizeEnvironment(environment string) string {
	environment = strings.ToLower(strings.TrimSpace(environment))
	if environment == "local" {
		return "dev"
	}
	return environment
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func containsLocalhostEntry(values ...string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if isLocalhostEntry(part) {
				return true
			}
		}
	}
	return false
}

func isLocalhostEntry(value string) bool {
	value = strings.TrimRight(strings.TrimSpace(value), "/")
	if value == "" || strings.HasPrefix(value, "*.") {
		return false
	}

	host := value
	if parsed, err := url.Parse(value); err == nil && parsed.Host != "" {
		host = parsed.Host
	} else if idx := strings.Index(host, "/"); idx != -1 {
		host = host[:idx]
	}

	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	} else if idx := strings.LastIndex(host, ":"); idx != -1 {
		host = host[:idx]
	}
	host = strings.Trim(host, "[]")

	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
}
