package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	maxFileUploadBytes     = 32 << 20
	maxSessionPayloadBytes = 16 << 20
	maxReplacePayloadBytes = 64 << 20
	draftFileGraceWindow   = 15 * time.Minute
)

type ChatStore struct {
	db      *sql.DB
	dataDir string
}

type SessionSummary struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

func openChatStore(dataDir string) (*ChatStore, error) {
	for _, sub := range []string{"", "blobs", "tmp"} {
		dir := filepath.Join(dataDir, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create dir %s: %w", dir, err)
		}
	}
	dbPath := filepath.Join(dataDir, "yuai-chat.db")
	dsn := "file:" + dbPath + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrateSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &ChatStore{db: db, dataDir: dataDir}, nil
}

func (st *ChatStore) Close() error {
	return st.db.Close()
}

func migrateSchema(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS sessions (
  user_id    TEXT NOT NULL,
  id         TEXT NOT NULL,
  title      TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  payload    TEXT NOT NULL,
  PRIMARY KEY (user_id, id)
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_updated ON sessions(user_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS files (
  user_id    TEXT NOT NULL,
  id         TEXT NOT NULL,
  mime_type  TEXT NOT NULL DEFAULT '',
  size_bytes INTEGER NOT NULL,
  sha256     TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (user_id, id)
);

CREATE TABLE IF NOT EXISTS session_files (
  user_id    TEXT NOT NULL,
  session_id TEXT NOT NULL,
  file_id    TEXT NOT NULL,
  PRIMARY KEY (user_id, session_id, file_id),
  FOREIGN KEY (user_id, session_id) REFERENCES sessions(user_id, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_session_files_file ON session_files(user_id, file_id);
`
	_, err := db.Exec(ddl)
	return err
}

func (st *ChatStore) blobPath(sha string) string {
	if len(sha) < 2 {
		return filepath.Join(st.dataDir, "blobs", sha)
	}
	return filepath.Join(st.dataDir, "blobs", sha[:2], sha)
}

func extractSessionMeta(raw []byte) (SessionSummary, []string, error) {
	var parsed struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		CreatedAt int64  `json:"createdAt"`
		UpdatedAt int64  `json:"updatedAt"`
		Messages  []struct {
			Role  string `json:"role"`
			Files []struct {
				ID string `json:"id"`
			} `json:"files"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return SessionSummary{}, nil, err
	}
	if strings.TrimSpace(parsed.ID) == "" {
		return SessionSummary{}, nil, errors.New("session id is required")
	}
	seen := make(map[string]struct{})
	var fileIDs []string
	for _, m := range parsed.Messages {
		if m.Role != "user" {
			continue
		}
		for _, f := range m.Files {
			if f.ID == "" {
				continue
			}
			if _, ok := seen[f.ID]; !ok {
				seen[f.ID] = struct{}{}
				fileIDs = append(fileIDs, f.ID)
			}
		}
	}
	return SessionSummary{
		ID:        parsed.ID,
		Title:     parsed.Title,
		CreatedAt: parsed.CreatedAt,
		UpdatedAt: parsed.UpdatedAt,
	}, fileIDs, nil
}

func (st *ChatStore) ListSessions(ctx context.Context, userID string) ([]SessionSummary, error) {
	rows, err := st.db.QueryContext(ctx,
		`SELECT id, title, created_at, updated_at FROM sessions WHERE user_id = ? ORDER BY updated_at DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SessionSummary, 0)
	for rows.Next() {
		var s SessionSummary
		if err := rows.Scan(&s.ID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (st *ChatStore) GetSession(ctx context.Context, userID, id string) ([]byte, error) {
	var payload string
	err := st.db.QueryRowContext(ctx,
		`SELECT payload FROM sessions WHERE user_id = ? AND id = ?`,
		userID, id,
	).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(payload), nil
}

func (st *ChatStore) PutSession(ctx context.Context, userID, id string, raw []byte) error {
	meta, fileIDs, err := extractSessionMeta(raw)
	if err != nil {
		return err
	}
	if meta.ID != id {
		return errors.New("session id mismatch")
	}
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO sessions(user_id, id, title, created_at, updated_at, payload)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, id) DO UPDATE SET
		   title = excluded.title,
		   created_at = excluded.created_at,
		   updated_at = excluded.updated_at,
		   payload = excluded.payload`,
		userID, id, meta.Title, meta.CreatedAt, meta.UpdatedAt, string(raw),
	)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_files WHERE user_id = ? AND session_id = ?`, userID, id); err != nil {
		return err
	}
	for _, fid := range fileIDs {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_files(user_id, session_id, file_id) VALUES (?, ?, ?)`, userID, id, fid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (st *ChatStore) RenameSession(ctx context.Context, userID, id, title string) (bool, error) {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var payload string
	err = tx.QueryRowContext(ctx, `SELECT payload FROM sessions WHERE user_id = ? AND id = ?`, userID, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(payload), &obj); err != nil {
		return false, err
	}
	obj["title"] = title
	updated, err := json.Marshal(obj)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET title = ?, payload = ? WHERE user_id = ? AND id = ?`, title, string(updated), userID, id)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (st *ChatStore) gcOrphanFilesTx(ctx context.Context, tx *sql.Tx, userID string, includeRecent bool) ([]string, error) {
	cutoff := time.Now().Add(-draftFileGraceWindow).UnixMilli()
	var rows *sql.Rows
	var err error
	if includeRecent {
		rows, err = tx.QueryContext(ctx,
			`SELECT f.id, f.sha256 FROM files f
			 WHERE f.user_id = ?
			   AND NOT EXISTS (SELECT 1 FROM session_files sf WHERE sf.user_id = f.user_id AND sf.file_id = f.id)`,
			userID,
		)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT f.id, f.sha256 FROM files f
			 WHERE f.user_id = ?
			   AND f.created_at < ?
			   AND NOT EXISTS (SELECT 1 FROM session_files sf WHERE sf.user_id = f.user_id AND sf.file_id = f.id)`,
			userID, cutoff,
		)
	}
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id  string
		sha string
	}
	var victims []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.sha); err != nil {
			rows.Close()
			return nil, err
		}
		victims = append(victims, c)
	}
	rows.Close()

	var shasToCheck []string
	seenSha := make(map[string]struct{})
	for _, v := range victims {
		if _, err := tx.ExecContext(ctx, `DELETE FROM files WHERE user_id = ? AND id = ?`, userID, v.id); err != nil {
			return nil, err
		}
		if _, ok := seenSha[v.sha]; !ok {
			seenSha[v.sha] = struct{}{}
			shasToCheck = append(shasToCheck, v.sha)
		}
	}
	var deadBlobs []string
	for _, sha := range shasToCheck {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM files WHERE sha256 = ?`, sha).Scan(&count); err != nil {
			return nil, err
		}
		if count == 0 {
			deadBlobs = append(deadBlobs, sha)
		}
	}
	return deadBlobs, nil
}

func (st *ChatStore) unlinkBlobs(shas []string) {
	for _, sha := range shas {
		if err := os.Remove(st.blobPath(sha)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("[store] remove orphan blob %s: %v", sha, err)
		}
	}
}

func (st *ChatStore) DeleteSession(ctx context.Context, userID, id string) error {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND id = ?`, userID, id); err != nil {
		return err
	}
	deadBlobs, err := st.gcOrphanFilesTx(ctx, tx, userID, false)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	st.unlinkBlobs(deadBlobs)
	return nil
}

func (st *ChatStore) DeleteAllSessions(ctx context.Context, userID string) error {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return err
	}
	deadBlobs, err := st.gcOrphanFilesTx(ctx, tx, userID, true)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	st.unlinkBlobs(deadBlobs)
	return nil
}

func (st *ChatStore) ReplaceSessions(ctx context.Context, userID string, rawSessions []json.RawMessage) ([]SessionSummary, error) {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return nil, err
	}
	summaries := make([]SessionSummary, 0, len(rawSessions))
	for _, raw := range rawSessions {
		meta, fileIDs, err := extractSessionMeta(raw)
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO sessions(user_id, id, title, created_at, updated_at, payload) VALUES (?, ?, ?, ?, ?, ?)`,
			userID, meta.ID, meta.Title, meta.CreatedAt, meta.UpdatedAt, string(raw),
		)
		if err != nil {
			return nil, err
		}
		for _, fid := range fileIDs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_files(user_id, session_id, file_id) VALUES (?, ?, ?)`, userID, meta.ID, fid); err != nil {
				return nil, err
			}
		}
		summaries = append(summaries, meta)
	}
	deadBlobs, err := st.gcOrphanFilesTx(ctx, tx, userID, true)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	st.unlinkBlobs(deadBlobs)
	return summaries, nil
}

func (st *ChatStore) PutFile(ctx context.Context, userID, fileID, mimeType string, r io.Reader) (int64, error) {
	if strings.TrimSpace(fileID) == "" || strings.ContainsAny(fileID, "/\\") {
		return 0, errors.New("invalid file id")
	}
	tmpFile, err := os.CreateTemp(filepath.Join(st.dataDir, "tmp"), "upload-*")
	if err != nil {
		return 0, err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(r, maxFileUploadBytes+1)
	n, err := io.Copy(io.MultiWriter(tmpFile, hasher), limited)
	closeErr := tmpFile.Close()
	if err != nil {
		return 0, err
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if n > maxFileUploadBytes {
		return 0, errors.New("file exceeds 32 MiB limit")
	}
	sha := hex.EncodeToString(hasher.Sum(nil))
	dest := st.blobPath(sha)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, err
	}
	if _, err := os.Stat(dest); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(tmpPath, dest); err != nil {
			return 0, err
		}
		cleanupTmp = false
	}

	_, err = st.db.ExecContext(ctx,
		`INSERT INTO files(user_id, id, mime_type, size_bytes, sha256, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(user_id, id) DO UPDATE SET
		   mime_type = excluded.mime_type,
		   size_bytes = excluded.size_bytes,
		   sha256 = excluded.sha256`,
		userID, fileID, mimeType, n, sha, time.Now().UnixMilli(),
	)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (st *ChatStore) GetFileMeta(ctx context.Context, userID, fileID string) (path string, mimeType string, err error) {
	var sha string
	err = st.db.QueryRowContext(ctx,
		`SELECT sha256, mime_type FROM files WHERE user_id = ? AND id = ?`,
		userID, fileID,
	).Scan(&sha, &mimeType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return st.blobPath(sha), mimeType, nil
}

// HTTP handlers for /api/chat/*

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	sessions, err := s.store.ListSessions(r.Context(), user.Email)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions":   sessions,
		"serverTime": time.Now().UnixMilli(),
	})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	id := r.PathValue("id")
	payload, err := s.store.GetSession(r.Context(), user.Email, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	if payload == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (s *Server) handlePutSession(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	id := r.PathValue("id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSessionPayloadBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if len(raw) > maxSessionPayloadBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "too_large", "session payload too large")
		return
	}
	if err := s.store.PutSession(r.Context(), user.Email, id, raw); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	id := r.PathValue("id")
	var req struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	ok, err := s.store.RenameSession(r.Context(), user.Email, id, req.Title)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	id := r.PathValue("id")
	if err := s.store.DeleteSession(r.Context(), user.Email, id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteAllSessions(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	if err := s.store.DeleteAllSessions(r.Context(), user.Email); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReplaceSessions(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	var req struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxReplacePayloadBytes)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid replace payload")
		return
	}
	summaries, err := s.store.ReplaceSessions(r.Context(), user.Email, req.Sessions)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "replace_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": summaries})
}

func (s *Server) handlePutFile(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	id := r.PathValue("id")
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	n, err := s.store.PutFile(r.Context(), user.Email, id, ct, r.Body)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "exceeds") {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSONError(w, status, "upload_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       id,
		"size":     n,
		"mimeType": ct,
	})
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	id := r.PathValue("id")
	path, mimeType, err := s.store.GetFileMeta(r.Context(), user.Email, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	if path == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "file not found")
		return
	}
	if mimeType != "" {
		w.Header().Set("Content-Type", mimeType)
	}
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeFile(w, r, path)
}
