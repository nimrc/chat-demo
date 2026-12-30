package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeTestSessionCookie(t *testing.T, secret, email string) *http.Cookie {
	t.Helper()
	tok, err := signPayload([]byte(secret), SessionUser{
		Sub:   "logto-sub-1",
		Email: email,
		Name:  "Alice",
		Iat:   time.Now().Unix(),
		Exp:   time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("sign session: %v", err)
	}
	return &http.Cookie{Name: sessionCookieName, Value: tok}
}

func TestSignedPayloadAndTokenVersion(t *testing.T) {
	secret := []byte("super-secret-key")
	u := SessionUser{Sub: "s1", Email: "alice@example.com", Name: "Alice", Iat: 100, Exp: time.Now().Add(time.Hour).Unix()}
	tok, err := signPayload(secret, u)
	if err != nil {
		t.Fatal(err)
	}
	var decoded SessionUser
	if err := verifyPayload(secret, tok, &decoded); err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	if decoded.Email != u.Email {
		t.Fatalf("got %q want %q", decoded.Email, u.Email)
	}
	if err := verifyPayload([]byte("wrong-secret"), tok, &decoded); err == nil {
		t.Fatal("expected signature failure")
	}

	tv1 := computeSub2APITokenVersion("Alice@Example.com ", "$2a$10$hash")
	tv2 := computeSub2APITokenVersion("alice@example.com", "$2a$10$hash")
	if tv1 != tv2 || tv1 < 0 {
		t.Fatalf("unexpected token version: %d vs %d", tv1, tv2)
	}
}

func TestChatStoreCRUDAndBlobGC(t *testing.T) {
	dir := t.TempDir()
	store, err := openChatStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := Config{
		PublicURL:     "https://chat.yuai.dev",
		ConsoleURL:    "https://api.yuai.dev",
		SessionSecret: "test-secret",
		StaticDir:     dir,
		DataDir:       dir,
	}
	srv := newServer(cfg, store)
	defer srv.Close()

	aliceCookie := makeTestSessionCookie(t, cfg.SessionSecret, "alice@example.com")
	bobCookie := makeTestSessionCookie(t, cfg.SessionSecret, "bob@example.com")

	// Upload file for Alice
	req := httptest.NewRequest(http.MethodPut, "/api/chat/files/f1", strings.NewReader("hello-image-bytes"))
	req.Header.Set("Content-Type", "image/png")
	req.AddCookie(aliceCookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put file status %d: %s", rec.Code, rec.Body.String())
	}

	// Bob cannot read Alice's file
	req = httptest.NewRequest(http.MethodGet, "/api/chat/files/f1", nil)
	req.AddCookie(bobCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-user file read, got %d", rec.Code)
	}

	// Save session referencing f1
	sessBody := `{"id":"s1","title":"First Chat","createdAt":1000,"updatedAt":2000,"messages":[{"id":"m1","role":"user","content":"hi","files":[{"id":"f1","serverId":"f1","name":"a.png","size":17,"isImage":true,"mimeType":"image/png"}],"createdAt":1000}]}`
	req = httptest.NewRequest(http.MethodPut, "/api/chat/sessions/s1", strings.NewReader(sessBody))
	req.AddCookie(aliceCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("put session status %d: %s", rec.Code, rec.Body.String())
	}

	// Rename session
	req = httptest.NewRequest(http.MethodPatch, "/api/chat/sessions/s1", strings.NewReader(`{"title":"Renamed"}`))
	req.AddCookie(aliceCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("patch session status %d", rec.Code)
	}

	// List sessions shows Renamed
	req = httptest.NewRequest(http.MethodGet, "/api/chat/sessions", nil)
	req.AddCookie(aliceCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Renamed"`) {
		t.Fatalf("list sessions unexpected: %d %s", rec.Code, rec.Body.String())
	}

	// Delete all sessions removes both session and blob on disk
	req = httptest.NewRequest(http.MethodDelete, "/api/chat/sessions", nil)
	req.AddCookie(aliceCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete all status %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/chat/files/f1", nil)
	req.AddCookie(aliceCookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected file f1 deleted after delete all, got %d", rec.Code)
	}
}

func TestLLMProxyAndModelFiltering(t *testing.T) {
	mockSub2API := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/admin/users":
			writeJSON(w, 200, map[string]any{"data": map[string]any{"items": []map[string]any{
				{"id": 42, "email": "alice@example.com", "role": "user"},
			}}})
		case r.URL.Path == "/api/v1/admin/users/42/api-keys":
			writeJSON(w, 200, map[string]any{"data": map[string]any{"items": []map[string]any{
				{"id": 1, "key": "sk-old", "name": "other", "status": "active", "created_at": "2026-12-01T00:00:00Z"},
				{"id": 2, "key": "sk-owui", "name": "open-webui", "status": "active", "created_at": "2026-11-01T00:00:00Z"},
			}}})
		case r.URL.Path == "/v1/models":
			if r.Header.Get("Authorization") != "Bearer sk-owui" {
				t.Errorf("expected sk-owui, got %q", r.Header.Get("Authorization"))
			}
			writeJSON(w, 200, map[string]any{"object": "list", "data": []map[string]any{
				{"id": "jev-latest"},
				{"id": "deepseek-v4.1-flash"},
				{"id": "claude-sonnet-5-6"},
			}})
		case r.URL.Path == "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSub2API.Close()

	dir := t.TempDir()
	store, err := openChatStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := Config{
		PublicURL:       "https://chat.yuai.dev",
		SessionSecret:   "secret",
		Sub2APIURL:      mockSub2API.URL,
		Sub2APIAdminKey: "admin-key",
		StaticDir:       dir,
		DataDir:         dir,
	}
	srv := newServer(cfg, store)
	defer srv.Close()

	cookie := makeTestSessionCookie(t, cfg.SessionSecret, "alice@example.com")

	// Models endpoint filters jev-latest
	req := httptest.NewRequest(http.MethodGet, "/api/llm/v1/models", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("models status %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "jev-latest") || !strings.Contains(rec.Body.String(), "claude-sonnet-5-6") {
		t.Fatalf("unexpected models payload: %s", rec.Body.String())
	}

	// Chat completions streams SSE
	req = httptest.NewRequest(http.MethodPost, "/api/llm/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek-v4.1-flash","messages":[]}`))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("unexpected stream response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImportOpenWebUI(t *testing.T) {
	dir := t.TempDir()
	webuiPath := filepath.Join(dir, "webui.db")
	db, err := sql.Open("sqlite", webuiPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE user (id TEXT PRIMARY KEY, email TEXT);
		CREATE TABLE chat (id TEXT PRIMARY KEY, user_id TEXT, title TEXT, created_at INTEGER, updated_at INTEGER, chat TEXT);
		CREATE TABLE chat_message (id TEXT PRIMARY KEY, chat_id TEXT, user_id TEXT, role TEXT, parent_id TEXT, content JSON, model_id TEXT, done BOOLEAN, created_at INTEGER, updated_at INTEGER);
		INSERT INTO user VALUES ('u1', 'Alice@Example.com');
		INSERT INTO chat VALUES ('c1', 'u1', 'Test Chat', 1794377968, 1794377969, '{}');
		INSERT INTO chat_message VALUES ('m1', 'c1', 'u1', 'user', NULL, '"Hello world"', NULL, 1, 1794377968, 1794377968);
		INSERT INTO chat_message VALUES ('m2', 'c1', 'u1', 'assistant', 'm1', '"<think>hmm</think>Hi there!"', 'deepseek-v4.1-flash', 1, 1794377969, 1794377969);
	`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	dataDir := filepath.Join(dir, "data")
	imported, skipped, err := importOpenWebUI(webuiPath, dataDir)
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}
	if imported != 1 || skipped != 0 {
		t.Fatalf("got imported=%d skipped=%d, want 1, 0", imported, skipped)
	}

	// Second run is idempotent.
	imported2, skipped2, err := importOpenWebUI(webuiPath, dataDir)
	if err != nil || imported2 != 0 || skipped2 != 1 {
		t.Fatalf("idempotency failed: imported=%d skipped=%d err=%v", imported2, skipped2, err)
	}

	store, err := openChatStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	raw, err := store.GetSession(context.Background(), "alice@example.com", "c1")
	if err != nil || raw == nil {
		t.Fatalf("expected imported session, got err=%v", err)
	}
	var sess map[string]any
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatal(err)
	}
	if sess["title"] != "Test Chat" || sess["rootMessageId"] != "m1" {
		t.Fatalf("unexpected imported session: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"type":"thinking"`) || !strings.Contains(string(raw), `"Hi there!"`) {
		t.Fatalf("expected parsed thinking & text blocks: %s", string(raw))
	}

	// Verify /auth title renders YuAI Chat
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html></html>"), 0o644)
	srv := newServer(Config{PublicURL: "https://chat.yuai.dev", SessionSecret: "s", StaticDir: dir, DataDir: dataDir}, store)
	defer srv.Close()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>YuAI Chat</title>") {
		t.Fatalf("unexpected /auth page: %d", rec.Code)
	}
}
