package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
)

func isChatModel(id string) bool {
	return !strings.HasPrefix(strings.ToLower(id), "jev-")
}

func (s *Server) handleLLMModels(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	key, err := s.sub2api.ResolveCatalogKey(r.Context(), user)
	if err != nil {
		log.Printf("[llm] resolve catalog key for %s: %v", user.Email, err)
		writeJSONError(w, http.StatusBadGateway, "key_lookup_failed", "Failed to resolve Yu AI API key: "+err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.cfg.Sub2APIURL+"/v1/models", nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "yuai-chat")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", "Failed to fetch model list: "+err.Error())
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}
	var listing struct {
		Object string            `json:"object"`
		Data   []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	filtered := make([]json.RawMessage, 0, len(listing.Data))
	for _, item := range listing.Data {
		var meta struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(item, &meta) == nil && meta.ID != "" && !isChatModel(meta.ID) {
			continue
		}
		filtered = append(filtered, item)
	}
	listing.Data = filtered
	if listing.Object == "" {
		listing.Object = "list"
	}
	writeJSON(w, http.StatusOK, listing)
}

func (s *Server) handleLLMProxy(upstreamPath string, isAnthropic bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := userFromContext(r.Context())
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
			return
		}

		for attempt := 0; attempt < 2; attempt++ {
			key, err := s.sub2api.ResolveUserKey(r.Context(), user)
			if err != nil {
				log.Printf("[llm] resolve key for %s failed: %v", user.Email, err)
				writeJSONError(w, http.StatusBadGateway, "key_lookup_failed", "Failed to resolve Yu AI API key: "+err.Error())
				return
			}
			upReq, err := http.NewRequestWithContext(
				r.Context(),
				http.MethodPost,
				s.cfg.Sub2APIURL+upstreamPath,
				bytes.NewReader(bodyBytes),
			)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
				return
			}
			upReq.Header.Set("Authorization", "Bearer "+key)
			upReq.Header.Set("User-Agent", "yuai-chat")
			if isAnthropic {
				upReq.Header.Set("x-api-key", key)
				if v := r.Header.Get("anthropic-version"); v != "" {
					upReq.Header.Set("anthropic-version", v)
				} else {
					upReq.Header.Set("anthropic-version", "2023-06-01")
				}
				if b := r.Header.Get("anthropic-beta"); b != "" {
					upReq.Header.Set("anthropic-beta", b)
				}
			}
			if ct := r.Header.Get("Content-Type"); ct != "" {
				upReq.Header.Set("Content-Type", ct)
			} else {
				upReq.Header.Set("Content-Type", "application/json")
			}
			if acc := r.Header.Get("Accept"); acc != "" {
				upReq.Header.Set("Accept", acc)
			}

			resp, err := s.streamClient.Do(upReq)
			if err != nil {
				if r.Context().Err() != nil {
					return
				}
				writeJSONError(w, http.StatusBadGateway, "upstream_error", err.Error())
				return
			}
			// If cached key was revoked/deleted in Sub2API, invalidate and re-resolve once transparently.
			if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				s.sub2api.InvalidateKey(user.Email)
				continue
			}

			if ct := resp.Header.Get("Content-Type"); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(resp.StatusCode)

			flusher, hasFlusher := w.(http.Flusher)
			buf := make([]byte, 32*1024)
			for {
				n, readErr := resp.Body.Read(buf)
				if n > 0 {
					if _, writeErr := w.Write(buf[:n]); writeErr != nil {
						resp.Body.Close()
						return
					}
					if hasFlusher {
						flusher.Flush()
					}
				}
				if readErr != nil {
					break
				}
			}
			resp.Body.Close()
			return
		}
	}
}
