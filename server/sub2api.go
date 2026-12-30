package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"
)

const (
	keyCacheHitTTL  = 5 * time.Minute
	keyCacheMissTTL = 30 * time.Second
)

type cachedKey struct {
	key       string
	expiresAt time.Time
}

type Sub2APIClient struct {
	cfg        Config
	httpClient *http.Client
	pgPool     *pgxpool.Pool

	mu    sync.RWMutex
	cache map[string]cachedKey
	sf    singleflight.Group
}

func newSub2APIClient(cfg Config, httpClient *http.Client) *Sub2APIClient {
	c := &Sub2APIClient{
		cfg:        cfg,
		httpClient: httpClient,
		cache:      make(map[string]cachedKey),
	}
	if cfg.Sub2APIPGHost != "" && cfg.Sub2APIPGPassword != "" {
		dsn := fmt.Sprintf(
			"postgres://%s:%s@%s:%s/%s?sslmode=disable&default_transaction_read_only=on",
			url.QueryEscape(cfg.Sub2APIPGUser),
			url.QueryEscape(cfg.Sub2APIPGPassword),
			cfg.Sub2APIPGHost,
			cfg.Sub2APIPGPort,
			url.PathEscape(cfg.Sub2APIPGDB),
		)
		poolCfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			log.Printf("[sub2api] invalid pg dsn config: %v", err)
		} else {
			poolCfg.MaxConns = 4
			poolCfg.MinConns = 0
			pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
			if err != nil {
				log.Printf("[sub2api] pg pool init failed: %v", err)
			} else {
				c.pgPool = pool
			}
		}
	}
	return c
}

func (c *Sub2APIClient) Close() {
	if c.pgPool != nil {
		c.pgPool.Close()
	}
}

func (c *Sub2APIClient) InvalidateKey(email string) {
	email = strings.ToLower(strings.TrimSpace(email))
	c.mu.Lock()
	delete(c.cache, email)
	c.mu.Unlock()
}

// computeSub2APITokenVersion matches Wei-Shaw/sub2api's resolvedTokenVersion(user).
func computeSub2APITokenVersion(email, passwordHash string) int64 {
	material := strings.ToLower(strings.TrimSpace(email)) + "\n" + passwordHash
	sum := sha256.Sum256([]byte(material))
	return int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
}

type sub2apiJWTClaims struct {
	UserID       int64  `json:"user_id"`
	Email        string `json:"email"`
	Role         string `json:"role"`
	TokenVersion int64  `json:"token_version"`
	jwt.RegisteredClaims
}

func (c *Sub2APIClient) mintUserJWT(userID int64, email, role, passwordHash string) (string, error) {
	if c.cfg.Sub2APIJWTSecret == "" {
		return "", errors.New("SUB2API_JWT_SECRET is not configured")
	}
	now := time.Now()
	claims := sub2apiJWTClaims{
		UserID:       userID,
		Email:        email,
		Role:         role,
		TokenVersion: computeSub2APITokenVersion(email, passwordHash),
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(60 * time.Second)),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString([]byte(c.cfg.Sub2APIJWTSecret))
}

type sub2apiUser struct {
	ID       int64  `json:"id"`
	Email    string `json:"email"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Status   string `json:"status"`
}

type sub2apiAPIKey struct {
	ID        int64  `json:"id"`
	Key       string `json:"key"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

func (c *Sub2APIClient) adminRequest(ctx context.Context, method, path string, reqBody any, out any) error {
	if c.cfg.Sub2APIAdminKey == "" {
		return errors.New("SUB2API_ADMIN_KEY is not configured")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.Sub2APIURL+"/api/v1/admin"+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", c.cfg.Sub2APIAdminKey)
	req.Header.Set("User-Agent", "yuai-chat")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sub2api admin %s %s failed (%d): %s", method, path, resp.StatusCode, string(raw))
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && len(env.Data) > 0 && string(env.Data) != "null" {
		return json.Unmarshal(env.Data, out)
	}
	return json.Unmarshal(raw, out)
}

func (c *Sub2APIClient) userRequest(ctx context.Context, jwtToken, method, path string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.Sub2APIURL+"/api/v1"+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("User-Agent", "yuai-chat")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sub2api user %s %s failed (%d): %s", method, path, resp.StatusCode, string(raw))
	}
	if out == nil {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && len(env.Data) > 0 && string(env.Data) != "null" {
		return json.Unmarshal(env.Data, out)
	}
	return json.Unmarshal(raw, out)
}

func (c *Sub2APIClient) findUserByEmail(ctx context.Context, email string) (*sub2apiUser, error) {
	var page struct {
		Items []sub2apiUser `json:"items"`
	}
	path := "/users?" + url.Values{"search": {email}, "page_size": {"20"}}.Encode()
	if err := c.adminRequest(ctx, http.MethodGet, path, nil, &page); err != nil {
		return nil, err
	}
	for i := range page.Items {
		if strings.EqualFold(page.Items[i].Email, email) {
			return &page.Items[i], nil
		}
	}
	return nil, nil
}

func (c *Sub2APIClient) ensureSub2APIUser(ctx context.Context, sess *SessionUser) (*sub2apiUser, error) {
	user, err := c.findUserByEmail(ctx, sess.Email)
	if err != nil {
		return nil, err
	}
	if user != nil {
		return user, nil
	}
	// Brand-new Logto user: create their Sub2API user and bind OIDC identity.
	pwBytes := make([]byte, 24)
	if _, err := rand.Read(pwBytes); err != nil {
		return nil, err
	}
	username := strings.TrimSpace(sess.Name)
	if username == "" {
		username = strings.Split(sess.Email, "@")[0]
	}
	var created sub2apiUser
	err = c.adminRequest(ctx, http.MethodPost, "/users", map[string]any{
		"email":       sess.Email,
		"password":    hex.EncodeToString(pwBytes),
		"username":    username,
		"role":        "user",
		"concurrency": 10,
	}, &created)
	if err != nil {
		// Handle concurrent creation race gracefully.
		if retry, err2 := c.findUserByEmail(ctx, sess.Email); err2 == nil && retry != nil {
			return retry, nil
		}
		return nil, err
	}
	if sess.Sub != "" && c.cfg.OIDCIssuer != "" {
		bindErr := c.adminRequest(ctx, http.MethodPost, fmt.Sprintf("/users/%d/auth-identities", created.ID), map[string]any{
			"provider_type":    "oidc",
			"provider_key":     c.cfg.OIDCIssuer,
			"provider_subject": sess.Sub,
		}, nil)
		if bindErr != nil {
			log.Printf("[sub2api] bind oidc identity for user %d (%s) failed: %v", created.ID, sess.Email, bindErr)
		}
	}
	return &created, nil
}

func pickBestKey(keys []sub2apiAPIKey) string {
	var active []sub2apiAPIKey
	for _, k := range keys {
		if k.Status == "active" && k.Key != "" {
			active = append(active, k)
		}
	}
	if len(active) == 0 {
		return ""
	}
	priority := func(name string) int {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "open-webui":
			return 2
		case "yuai-chat":
			return 1
		default:
			return 0
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		pi, pj := priority(active[i].Name), priority(active[j].Name)
		if pi != pj {
			return pi > pj
		}
		return active[i].CreatedAt > active[j].CreatedAt
	})
	return active[0].Key
}

func (c *Sub2APIClient) autoCreateAPIKey(ctx context.Context, user *sub2apiUser) (string, error) {
	if c.pgPool == nil {
		return "", errors.New("sub2api read-only Postgres pool is not configured for automatic key creation")
	}
	var passwordHash, role string
	err := c.pgPool.QueryRow(
		ctx,
		`SELECT password_hash, role FROM users WHERE id = $1 AND deleted_at IS NULL`,
		user.ID,
	).Scan(&passwordHash, &role)
	if err != nil {
		return "", fmt.Errorf("read user password_hash for key minting: %w", err)
	}
	if role == "" {
		role = "user"
	}
	tok, err := c.mintUserJWT(user.ID, user.Email, role, passwordHash)
	if err != nil {
		return "", err
	}
	groupID := c.cfg.DefaultGroupID
	var created sub2apiAPIKey
	err = c.userRequest(ctx, tok, http.MethodPost, "/keys", map[string]any{
		"name":     "open-webui",
		"group_id": groupID,
	}, &created)
	if err != nil {
		// Fallback: query user's available groups and retry with groups[0].id.
		var groups []struct {
			ID int64 `json:"id"`
		}
		if gErr := c.userRequest(ctx, tok, http.MethodGet, "/groups/available", nil, &groups); gErr == nil && len(groups) > 0 {
			err = c.userRequest(ctx, tok, http.MethodPost, "/keys", map[string]any{
				"name":     "open-webui",
				"group_id": groups[0].ID,
			}, &created)
		}
	}
	if err != nil {
		return "", err
	}
	if created.Key == "" {
		return "", errors.New("sub2api returned empty api key")
	}
	log.Printf("[sub2api] auto-created open-webui API key for %s (user_id=%d)", user.Email, user.ID)
	return created.Key, nil
}

func (c *Sub2APIClient) ResolveUserKey(ctx context.Context, sess *SessionUser) (string, error) {
	email := strings.ToLower(strings.TrimSpace(sess.Email))
	if email == "" {
		return "", errors.New("empty user email")
	}
	c.mu.RLock()
	if hit, ok := c.cache[email]; ok && time.Now().Before(hit.expiresAt) {
		c.mu.RUnlock()
		if hit.key == "" {
			return "", fmt.Errorf("no active Yu AI API key for %s", email)
		}
		return hit.key, nil
	}
	c.mu.RUnlock()

	val, err, _ := c.sf.Do(email, func() (any, error) {
		user, err := c.ensureSub2APIUser(ctx, sess)
		if err != nil {
			return "", err
		}
		var page struct {
			Items []sub2apiAPIKey `json:"items"`
		}
		if err := c.adminRequest(ctx, http.MethodGet, fmt.Sprintf("/users/%d/api-keys?page_size=100", user.ID), nil, &page); err != nil {
			return "", err
		}
		key := pickBestKey(page.Items)
		if key == "" {
			key, err = c.autoCreateAPIKey(ctx, user)
			if err != nil {
				c.mu.Lock()
				c.cache[email] = cachedKey{key: "", expiresAt: time.Now().Add(keyCacheMissTTL)}
				c.mu.Unlock()
				return "", err
			}
		}
		c.mu.Lock()
		c.cache[email] = cachedKey{key: key, expiresAt: time.Now().Add(keyCacheHitTTL)}
		c.mu.Unlock()
		return key, nil
	})
	if err != nil {
		return "", err
	}
	return val.(string), nil
}

func (c *Sub2APIClient) ResolveCatalogKey(ctx context.Context, sess *SessionUser) (string, error) {
	if sess != nil && sess.Email != "" {
		if k, err := c.ResolveUserKey(ctx, sess); err == nil && k != "" {
			return k, nil
		}
	}
	if c.cfg.CatalogEmail != "" {
		return c.ResolveUserKey(ctx, &SessionUser{Email: c.cfg.CatalogEmail})
	}
	return "", errors.New("no key available for model catalog")
}
