package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Server struct {
	cfg          Config
	store        *ChatStore
	sub2api      *Sub2APIClient
	httpClient   *http.Client
	streamClient *http.Client
	mux          *http.ServeMux
}

func newServer(cfg Config, store *ChatStore) *Server {
	httpClient := &http.Client{Timeout: 30 * time.Second}
	streamClient := &http.Client{Timeout: 10 * time.Minute}
	s := &Server{
		cfg:          cfg,
		store:        store,
		sub2api:      newSub2APIClient(cfg, httpClient),
		httpClient:   httpClient,
		streamClient: streamClient,
		mux:          http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) Close() {
	s.sub2api.Close()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	health := func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
	s.mux.HandleFunc("GET /healthz", health)
	s.mux.HandleFunc("GET /health", health)

	// Auth routes
	s.mux.HandleFunc("GET /auth", s.handleAuthPage)
	s.mux.HandleFunc("GET /auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("GET /oauth/oidc/callback", s.handleOIDCCallback)
	s.mux.HandleFunc("GET /auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("POST /auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("GET /api/me", s.requireAuth(s.handleMe))

	// LLM proxy routes
	s.mux.HandleFunc("GET /api/llm/v1/models", s.requireAuth(s.handleLLMModels))
	s.mux.HandleFunc("POST /api/llm/v1/messages", s.requireAuth(s.handleLLMProxy("/v1/messages", true)))
	s.mux.HandleFunc("POST /api/llm/v1/chat/completions", s.requireAuth(s.handleLLMProxy("/v1/chat/completions", false)))

	// Server-side chat history & attachment persistence
	s.mux.HandleFunc("GET /api/chat/sessions", s.requireAuth(s.handleListSessions))
	s.mux.HandleFunc("DELETE /api/chat/sessions", s.requireAuth(s.handleDeleteAllSessions))
	s.mux.HandleFunc("POST /api/chat/sessions/replace", s.requireAuth(s.handleReplaceSessions))
	s.mux.HandleFunc("GET /api/chat/sessions/{id}", s.requireAuth(s.handleGetSession))
	s.mux.HandleFunc("PUT /api/chat/sessions/{id}", s.requireAuth(s.handlePutSession))
	s.mux.HandleFunc("PATCH /api/chat/sessions/{id}", s.requireAuth(s.handlePatchSession))
	s.mux.HandleFunc("DELETE /api/chat/sessions/{id}", s.requireAuth(s.handleDeleteSession))
	s.mux.HandleFunc("PUT /api/chat/files/{id}", s.requireAuth(s.handlePutFile))
	s.mux.HandleFunc("GET /api/chat/files/{id}", s.requireAuth(s.handleGetFile))

	// Static assets and SPA fallback
	s.mux.HandleFunc("/", s.handleStatic)
}

func isPublicStaticPath(p string) bool {
	if strings.HasPrefix(p, "/static/") || strings.HasPrefix(p, "/model-icons/") {
		return true
	}
	switch p {
	case "/favicon.svg", "/favicon.ico", "/favicon.png", "/favicon-96x96.png",
		"/apple-touch-icon.png", "/logo.png", "/site.webmanifest",
		"/web-app-manifest-192x192.png", "/web-app-manifest-512x512.png", "/LICENSE":
		return true
	}
	return false
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSONError(w, http.StatusNotFound, "not_found", "API route not found")
		return
	}
	clean := filepath.Clean(r.URL.Path)
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}

	if isPublicStaticPath(clean) {
		target := filepath.Join(s.cfg.StaticDir, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			if strings.HasPrefix(clean, "/static/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			http.ServeFile(w, r, target)
			return
		}
		http.NotFound(w, r)
		return
	}

	// Gate HTML entrypoints behind Logto SSO when OIDC is enabled.
	if s.cfg.oidcEnabled() {
		if _, ok := s.readSession(r); !ok {
			http.Redirect(w, r, "/auth/login", http.StatusFound)
			return
		}
	}

	indexPath := filepath.Join(s.cfg.StaticDir, "index.html")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, indexPath)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "import-openwebui" {
		os.Exit(runImportOpenWebUICMD(os.Args[2:]))
	}

	cfg := loadConfig()
	if cfg.oidcEnabled() && cfg.SessionSecret == "" {
		log.Fatal("SESSION_SECRET must be set when OIDC is enabled")
	}
	store, err := openChatStore(cfg.DataDir)
	if err != nil {
		log.Fatalf("open chat store: %v", err)
	}
	defer store.Close()

	srv := newServer(cfg, store)
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("YuAI Chat server listening on %s (static=%s data=%s oidc=%v)", cfg.ListenAddr, cfg.StaticDir, cfg.DataDir, cfg.oidcEnabled())
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}
