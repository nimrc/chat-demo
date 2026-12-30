package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	sessionCookieName   = "yuai_chat_session"
	oidcStateCookieName = "yuai_oidc_state"
	sessionMaxAge       = 30 * 24 * time.Hour
	oidcStateMaxAge     = 10 * time.Minute
)

type SessionUser struct {
	Sub     string `json:"sub"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture,omitempty"`
	Iat     int64  `json:"iat"`
	Exp     int64  `json:"exp"`
}

type oidcStatePayload struct {
	State        string `json:"state"`
	CodeVerifier string `json:"verifier"`
	ReturnTo     string `json:"return_to,omitempty"`
	Exp          int64  `json:"exp"`
}

type ctxKeyUser struct{}

func userFromContext(ctx context.Context) *SessionUser {
	u, _ := ctx.Value(ctxKeyUser{}).(*SessionUser)
	return u
}

func randomURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func signPayload(secret []byte, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return body + "." + sig, nil
}

func verifyPayload(secret []byte, token string, out any) error {
	body, sig, ok := strings.Cut(token, ".")
	if !ok || body == "" || sig == "" {
		return errors.New("malformed token")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body))
	want := mac.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(want, got) {
		return errors.New("invalid signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (s *Server) sessionSecret() []byte {
	return []byte(s.cfg.SessionSecret)
}

func (s *Server) readSession(r *http.Request) (*SessionUser, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, false
	}
	var user SessionUser
	if err := verifyPayload(s.sessionSecret(), cookie.Value, &user); err != nil {
		return nil, false
	}
	if user.Email == "" || user.Exp < time.Now().Unix() {
		return nil, false
	}
	user.Email = strings.ToLower(strings.TrimSpace(user.Email))
	return &user, true
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := s.readSession(r)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyUser{}, user)
		next(w, r.WithContext(ctx))
	}
}

func safeReturnTo(raw string) string {
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return raw
	}
	return "/"
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.oidcEnabled() {
		writeJSONError(w, http.StatusServiceUnavailable, "oidc_unconfigured", "OIDC is not configured")
		return
	}
	state, err := randomURLSafe(24)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to generate state")
		return
	}
	verifier, err := randomURLSafe(32)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to generate PKCE verifier")
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	stateToken, err := signPayload(s.sessionSecret(), oidcStatePayload{
		State:        state,
		CodeVerifier: verifier,
		ReturnTo:     safeReturnTo(r.URL.Query().Get("rd")),
		Exp:          time.Now().Add(oidcStateMaxAge).Unix(),
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to sign state")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookieName,
		Value:    stateToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oidcStateMaxAge.Seconds()),
	})

	q := url.Values{}
	q.Set("client_id", s.cfg.OIDCClientID)
	q.Set("redirect_uri", s.cfg.PublicURL+"/oauth/oidc/callback")
	q.Set("response_type", "code")
	q.Set("scope", "openid email profile")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	http.Redirect(w, r, s.cfg.OIDCIssuer+"/auth?"+q.Encode(), http.StatusFound)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.oidcEnabled() {
		writeJSONError(w, http.StatusServiceUnavailable, "oidc_unconfigured", "OIDC is not configured")
		return
	}
	if errMsg := r.URL.Query().Get("error"); errMsg != "" {
		desc := r.URL.Query().Get("error_description")
		log.Printf("[auth] oidc callback error: %s (%s)", errMsg, desc)
		http.Redirect(w, r, "/auth?error="+url.QueryEscape(errMsg), http.StatusFound)
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		http.Redirect(w, r, "/auth?error=missing_code", http.StatusFound)
		return
	}
	stateCookie, err := r.Cookie(oidcStateCookieName)
	if err != nil {
		http.Redirect(w, r, "/auth?error=missing_state", http.StatusFound)
		return
	}
	var st oidcStatePayload
	if err := verifyPayload(s.sessionSecret(), stateCookie.Value, &st); err != nil ||
		st.Exp < time.Now().Unix() ||
		!hmac.Equal([]byte(st.State), []byte(state)) {
		http.Redirect(w, r, "/auth?error=invalid_state", http.StatusFound)
		return
	}
	// Clear state cookie immediately.
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	accessToken, err := s.exchangeOIDCCode(r.Context(), code, st.CodeVerifier)
	if err != nil {
		log.Printf("[auth] oidc token exchange failed: %v", err)
		http.Redirect(w, r, "/auth?error=token_exchange_failed", http.StatusFound)
		return
	}
	profile, err := s.fetchOIDCUserInfo(r.Context(), accessToken)
	if err != nil {
		log.Printf("[auth] oidc userinfo failed: %v", err)
		http.Redirect(w, r, "/auth?error=userinfo_failed", http.StatusFound)
		return
	}
	if profile.Email == "" {
		log.Printf("[auth] oidc userinfo missing email for sub=%s", profile.Sub)
		http.Redirect(w, r, "/auth?error=missing_email", http.StatusFound)
		return
	}

	now := time.Now()
	sess := SessionUser{
		Sub:     profile.Sub,
		Email:   strings.ToLower(strings.TrimSpace(profile.Email)),
		Name:    strings.TrimSpace(profile.Name),
		Picture: strings.TrimSpace(profile.Picture),
		Iat:     now.Unix(),
		Exp:     now.Add(sessionMaxAge).Unix(),
	}
	if sess.Name == "" {
		sess.Name = strings.Split(sess.Email, "@")[0]
	}
	tok, err := signPayload(s.sessionSecret(), sess)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "failed to sign session")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionMaxAge.Seconds()),
	})
	// Warm user's Sub2API key in background so first chat turn has zero provisioning delay.
	go func(u SessionUser) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := s.sub2api.ResolveUserKey(ctx, &u); err != nil {
			log.Printf("[sub2api] warmup key for %s failed: %v", u.Email, err)
		}
	}(sess)

	http.Redirect(w, r, safeReturnTo(st.ReturnTo), http.StatusFound)
}

func (s *Server) exchangeOIDCCode(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", s.cfg.PublicURL+"/oauth/oidc/callback")
	form.Set("client_id", s.cfg.OIDCClientID)
	form.Set("client_secret", s.cfg.OIDCClientSecret)
	form.Set("code_verifier", verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.OIDCIssuer+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint status %d: %s", resp.StatusCode, string(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("invalid token response: %s", string(body))
	}
	return out.AccessToken, nil
}

type oidcUserInfo struct {
	Sub      string `json:"sub"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Picture  string `json:"picture"`
}

func (s *Server) fetchOIDCUserInfo(ctx context.Context, accessToken string) (*oidcUserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.OIDCIssuer+"/me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo status %d: %s", resp.StatusCode, string(body))
	}
	var info oidcUserInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, err
	}
	if info.Name == "" {
		info.Name = info.Username
	}
	return &info, nil
}

func (s *Server) handleAuthPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.readSession(r); ok {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	errCode := r.URL.Query().Get("error")
	errBanner := ""
	if errCode != "" {
		errBanner = `<p class="err">登录未完成，请重试（` + htmlEscape(errCode) + `）。</p>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <link rel="icon" type="image/svg+xml" href="/favicon.svg" />
  <link rel="icon" href="/favicon.ico" />
  <title>YuAI Chat</title>
  <style>
    :root { color-scheme: light dark; }
    * { box-sizing: border-box; }
    body {
      margin: 0; min-height: 100dvh; display: grid; place-items: center;
      font: 15px/1.6 -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", sans-serif;
      background: #f6f8fb; color: #0f172a;
    }
    @media (prefers-color-scheme: dark) {
      body { background: #0c1119; color: #f1f5f9; }
      .card { background: #141c28; border-color: #263244; }
      .sub { color: #94a3b8; }
    }
    .card {
      width: min(380px, calc(100vw - 32px)); padding: 36px 28px; border-radius: 20px;
      background: #ffffff; border: 1px solid #e2e8f0; text-align: center;
      box-shadow: 0 12px 36px rgba(15, 23, 42, .08);
    }
    .logo { width: 56px; height: 56px; margin: 0 auto 16px; display: block; }
    h1 { margin: 0 0 8px; font-size: 22px; font-weight: 600; }
    .sub { margin: 0 0 24px; font-size: 14px; color: #64748b; }
    .err { margin: 0 0 16px; padding: 10px 12px; border-radius: 10px; background: rgba(239,68,68,.12); color: #ef4444; font-size: 13px; }
    .btn {
      display: inline-flex; align-items: center; justify-content: center; width: 100%;
      padding: 12px 18px; border-radius: 12px; background: #1e293b; color: #ffffff;
      text-decoration: none; font-weight: 500; transition: opacity .15s ease;
    }
    @media (prefers-color-scheme: dark) {
      .btn { background: #f8fafc; color: #0f172a; }
    }
    .btn:hover { opacity: .9; }
  </style>
</head>
<body>
  <div class="card">
    <img class="logo" src="/favicon.svg" alt="YuAI Chat" />
    <h1>YuAI Chat</h1>
    <p class="sub">使用 Yu AI 账号登录，自动同步历史对话与 API 配额</p>
    `+errBanner+`
    <a class="btn" href="/auth/login">使用 Yu AI 账号继续</a>
  </div>
</body>
</html>`)
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.cookieSecure(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	if s.cfg.oidcEnabled() {
		q := url.Values{}
		q.Set("client_id", s.cfg.OIDCClientID)
		q.Set("post_logout_redirect_uri", s.cfg.PublicURL+"/auth")
		http.Redirect(w, r, s.cfg.OIDCIssuer+"/session/end?"+q.Encode(), http.StatusFound)
		return
	}
	http.Redirect(w, r, "/auth", http.StatusFound)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	// Warm the user's Sub2API key asynchronously so chat requests are instant.
	go func(u SessionUser) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := s.sub2api.ResolveUserKey(ctx, &u); err != nil {
			log.Printf("[sub2api] key warmup for %s: %v", u.Email, err)
		}
	}(*user)
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":       "managed",
		"consoleUrl": s.cfg.ConsoleURL,
		"user": map[string]any{
			"sub":     user.Sub,
			"email":   user.Email,
			"name":    user.Name,
			"picture": user.Picture,
		},
	})
}
