package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
)

var thinkTagRE = regexp.MustCompile(`(?s)^\s*<think>(.*?)</think>\s*(.*)$`)

func normalizeMillis(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	if ts < 1e11 {
		return ts * 1000
	}
	if ts > 1e14 {
		return ts / 1e6
	}
	return ts
}

func decodeOWUIContent(raw sql.NullString) string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return ""
	}
	s := raw.String
	var asStr string
	if err := json.Unmarshal([]byte(s), &asStr); err == nil {
		return asStr
	}
	var asBlocks []map[string]any
	if err := json.Unmarshal([]byte(s), &asBlocks); err == nil {
		var parts []string
		for _, b := range asBlocks {
			if t, ok := b["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return s
}

func assistantBlocksFromText(text string) []map[string]any {
	blocks := make([]map[string]any, 0, 2)
	if m := thinkTagRE.FindStringSubmatch(text); m != nil {
		if think := strings.TrimSpace(m[1]); think != "" {
			blocks = append(blocks, map[string]any{
				"type":     "thinking",
				"thinking": think,
			})
		}
		if rest := strings.TrimSpace(m[2]); rest != "" {
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": rest,
			})
		}
		return blocks
	}
	if text != "" {
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": text,
		})
	}
	return blocks
}

type owuiMsg struct {
	ID        string
	Role      string
	ParentID  string
	Content   string
	ModelID   string
	CreatedAt int64
}

func importOpenWebUI(webuiDBPath, dataDir string) (imported int, skipped int, err error) {
	src, err := sql.Open("sqlite", "file:"+webuiDBPath+"?mode=ro")
	if err != nil {
		return 0, 0, fmt.Errorf("open webui.db: %w", err)
	}
	defer src.Close()

	store, err := openChatStore(dataDir)
	if err != nil {
		return 0, 0, fmt.Errorf("open target store: %w", err)
	}
	defer store.Close()

	users := make(map[string]string)
	uRows, err := src.Query(`SELECT id, email FROM user`)
	if err != nil {
		return 0, 0, fmt.Errorf("query users: %w", err)
	}
	for uRows.Next() {
		var id, email string
		if err := uRows.Scan(&id, &email); err != nil {
			uRows.Close()
			return 0, 0, err
		}
		users[id] = strings.ToLower(strings.TrimSpace(email))
	}
	uRows.Close()

	hasChatMessageTable := false
	var tblName string
	if err := src.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='chat_message'`).Scan(&tblName); err == nil {
		hasChatMessageTable = true
	}

	cRows, err := src.Query(`SELECT id, user_id, title, created_at, updated_at, chat FROM chat`)
	if err != nil {
		return 0, 0, fmt.Errorf("query chats: %w", err)
	}
	type chatRow struct {
		id, userID, title, chatJSON string
		createdAt, updatedAt        int64
	}
	var chats []chatRow
	for cRows.Next() {
		var r chatRow
		var title, chatJSON sql.NullString
		if err := cRows.Scan(&r.id, &r.userID, &title, &r.createdAt, &r.updatedAt, &chatJSON); err != nil {
			cRows.Close()
			return 0, 0, err
		}
		r.title = title.String
		r.chatJSON = chatJSON.String
		chats = append(chats, r)
	}
	cRows.Close()

	ctx := context.Background()
	for _, ch := range chats {
		email := users[ch.userID]
		if email == "" {
			skipped++
			continue
		}
		existing, err := store.GetSession(ctx, email, ch.id)
		if err != nil {
			return imported, skipped, err
		}
		if existing != nil {
			skipped++
			continue
		}

		var msgs []owuiMsg
		if hasChatMessageTable {
			mRows, err := src.Query(
				`SELECT id, role, parent_id, content, model_id, created_at FROM chat_message WHERE chat_id = ? ORDER BY created_at ASC`,
				ch.id,
			)
			if err != nil {
				return imported, skipped, err
			}
			for mRows.Next() {
				var m owuiMsg
				var parentID, content, modelID sql.NullString
				var createdAt sql.NullInt64
				if err := mRows.Scan(&m.ID, &m.Role, &parentID, &content, &modelID, &createdAt); err != nil {
					mRows.Close()
					return imported, skipped, err
				}
				m.ParentID = parentID.String
				m.Content = decodeOWUIContent(content)
				m.ModelID = modelID.String
				m.CreatedAt = normalizeMillis(createdAt.Int64)
				msgs = append(msgs, m)
			}
			mRows.Close()
		}
		// Fallback to embedded history.messages inside chat JSON for older Open WebUI versions.
		if len(msgs) == 0 && ch.chatJSON != "" {
			var doc struct {
				History struct {
					Messages map[string]struct {
						ID        string `json:"id"`
						Role      string `json:"role"`
						ParentID  string `json:"parentId"`
						Content   string `json:"content"`
						Model     string `json:"model"`
						Timestamp int64  `json:"timestamp"`
					} `json:"messages"`
				} `json:"history"`
			}
			if json.Unmarshal([]byte(ch.chatJSON), &doc) == nil {
				for id, item := range doc.History.Messages {
					if item.ID == "" {
						item.ID = id
					}
					msgs = append(msgs, owuiMsg{
						ID:        item.ID,
						Role:      item.Role,
						ParentID:  item.ParentID,
						Content:   item.Content,
						ModelID:   item.Model,
						CreatedAt: normalizeMillis(item.Timestamp),
					})
				}
				sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].CreatedAt < msgs[j].CreatedAt })
			}
		}
		if len(msgs) == 0 {
			skipped++
			continue
		}

		// Filter to user/assistant and resolve valid parent pointers & selectedChildId along latest branch.
		valid := make(map[string]owuiMsg, len(msgs))
		var ordered []owuiMsg
		for _, m := range msgs {
			if m.Role != "user" && m.Role != "assistant" {
				continue
			}
			valid[m.ID] = m
			ordered = append(ordered, m)
		}
		if len(ordered) == 0 {
			skipped++
			continue
		}

		selectedChild := make(map[string]string)
		var rootID *string
		for _, m := range ordered {
			if m.ParentID != "" {
				if _, ok := valid[m.ParentID]; ok {
					selectedChild[m.ParentID] = m.ID
					continue
				}
			}
			if rootID == nil || m.Role == "user" {
				idCopy := m.ID
				if rootID == nil {
					rootID = &idCopy
				}
			}
		}

		outMsgs := make([]map[string]any, 0, len(ordered))
		for _, m := range ordered {
			var parentAny any = nil
			if m.ParentID != "" {
				if _, ok := valid[m.ParentID]; ok {
					parentAny = m.ParentID
				}
			}
			ts := m.CreatedAt
			if ts == 0 {
				ts = normalizeMillis(ch.createdAt)
			}
			if m.Role == "user" {
				entry := map[string]any{
					"id":        m.ID,
					"role":      "user",
					"content":   m.Content,
					"files":     []any{},
					"createdAt": ts,
					"parentId":  parentAny,
				}
				if child, ok := selectedChild[m.ID]; ok {
					entry["selectedChildId"] = child
				}
				outMsgs = append(outMsgs, entry)
			} else {
				var modelAny any = nil
				if m.ModelID != "" {
					modelAny = m.ModelID
				}
				blocks := assistantBlocksFromText(m.Content)
				hasThinking := false
				for _, b := range blocks {
					if b["type"] == "thinking" {
						hasThinking = true
					}
				}
				entry := map[string]any{
					"id":        m.ID,
					"role":      "assistant",
					"createdAt": ts,
					"model":     modelAny,
					"thinking":  hasThinking,
					"prefix":    false,
					"status":    "done",
					"blocks":    blocks,
					"parentId":  parentAny,
				}
				if child, ok := selectedChild[m.ID]; ok {
					entry["selectedChildId"] = child
				}
				outMsgs = append(outMsgs, entry)
			}
		}

		session := map[string]any{
			"id":            ch.id,
			"title":         ch.title,
			"createdAt":     normalizeMillis(ch.createdAt),
			"updatedAt":     normalizeMillis(ch.updatedAt),
			"messages":      outMsgs,
			"rootMessageId": rootID,
		}
		raw, err := json.Marshal(session)
		if err != nil {
			return imported, skipped, err
		}
		if err := store.PutSession(ctx, email, ch.id, raw); err != nil {
			return imported, skipped, err
		}
		imported++
	}
	return imported, skipped, nil
}

func runImportOpenWebUICMD(args []string) int {
	fs := flag.NewFlagSet("import-openwebui", flag.ExitOnError)
	webuiDB := fs.String("webui-db", "", "Path to Open WebUI webui.db")
	dataDir := fs.String("data-dir", envOr("DATA_DIR", "/data"), "YuAI Chat data directory")
	_ = fs.Parse(args)
	if *webuiDB == "" {
		log.Printf("usage: yuai-chat-server import-openwebui --webui-db /path/to/webui.db --data-dir /data")
		return 2
	}
	imported, skipped, err := importOpenWebUI(*webuiDB, *dataDir)
	if err != nil {
		log.Printf("import failed: %v", err)
		return 1
	}
	log.Printf("open-webui import complete: imported=%d skipped=%d", imported, skipped)
	return 0
}
