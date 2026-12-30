package main

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	ListenAddr        string
	StaticDir         string
	DataDir           string
	PublicURL         string
	ConsoleURL        string
	OIDCIssuer        string
	OIDCClientID      string
	OIDCClientSecret  string
	SessionSecret     string
	Sub2APIURL        string
	Sub2APIAdminKey   string
	Sub2APIJWTSecret  string
	Sub2APIPGHost     string
	Sub2APIPGPort     string
	Sub2APIPGUser     string
	Sub2APIPGPassword string
	Sub2APIPGDB       string
	CatalogEmail      string
	DefaultGroupID    int64
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func loadConfig() Config {
	groupID := int64(9)
	if raw := strings.TrimSpace(os.Getenv("DEFAULT_GROUP_ID")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			groupID = n
		}
	}
	staticDir := envOr("STATIC_DIR", "/srv/www")
	if _, err := os.Stat(staticDir); err != nil {
		if _, err2 := os.Stat("./dist"); err2 == nil {
			staticDir = "./dist"
		}
	}
	return Config{
		ListenAddr:        envOr("LISTEN_ADDR", ":8080"),
		StaticDir:         staticDir,
		DataDir:           envOr("DATA_DIR", "/data"),
		PublicURL:         strings.TrimRight(envOr("PUBLIC_URL", "https://chat.yuai.dev"), "/"),
		ConsoleURL:        strings.TrimRight(envOr("CONSOLE_URL", "https://api.yuai.dev"), "/"),
		OIDCIssuer:        strings.TrimRight(envOr("OIDC_ISSUER", "https://auth.yuai.dev/oidc"), "/"),
		OIDCClientID:      strings.TrimSpace(os.Getenv("OIDC_CLIENT_ID")),
		OIDCClientSecret:  strings.TrimSpace(os.Getenv("OIDC_CLIENT_SECRET")),
		SessionSecret:     strings.TrimSpace(os.Getenv("SESSION_SECRET")),
		Sub2APIURL:        strings.TrimRight(envOr("SUB2API_URL", "https://api.yuai.dev"), "/"),
		Sub2APIAdminKey:   strings.TrimSpace(os.Getenv("SUB2API_ADMIN_KEY")),
		Sub2APIJWTSecret:  strings.TrimSpace(os.Getenv("SUB2API_JWT_SECRET")),
		Sub2APIPGHost:     strings.TrimSpace(os.Getenv("SUB2API_PG_HOST")),
		Sub2APIPGPort:     envOr("SUB2API_PG_PORT", "5432"),
		Sub2APIPGUser:     envOr("SUB2API_PG_USER", "sub2api"),
		Sub2APIPGPassword: strings.TrimSpace(os.Getenv("SUB2API_PG_PASSWORD")),
		Sub2APIPGDB:       envOr("SUB2API_PG_DB", "sub2api"),
		CatalogEmail:      strings.ToLower(envOr("CATALOG_EMAIL", "fyibmsd@gmail.com")),
		DefaultGroupID:    groupID,
	}
}

func (c Config) cookieSecure() bool {
	return strings.HasPrefix(strings.ToLower(c.PublicURL), "https://")
}

func (c Config) oidcEnabled() bool {
	return c.OIDCClientID != "" && c.OIDCClientSecret != "" && c.OIDCIssuer != ""
}
