# YuAI Chat Fork Notes (`nimrc/chat-demo`)

Fork of [`deepseek-ai/chat-demo`](https://github.com/deepseek-ai/chat-demo) adapted for **YuAI Chat** (`https://chat.yuai.dev`).

## What This Fork Adds

- **Unified Yu AI Account & Logto OIDC SSO (`server/auth.go`, `src/services/auth.ts`)**:
  - Uses Logto (`https://auth.yuai.dev/oidc`, application `chat`) with PKCE `S256` and signed `HttpOnly` session cookies (`yuai_chat_session`).
  - Unauthenticated `/` requests auto-redirect to `/auth/login`; sign-out ends the Logto session and lands on `/auth`.
- **Automatic Per-User Sub2API Key Resolution & Auto-Provisioning (`server/sub2api.go`, `server/llm.go`)**:
  - Users never need to create or paste an API key.
  - The server resolves each signed-in user's Sub2API account by email (creating the Sub2API user and binding their Logto OIDC identity if brand-new) and looks up their active key (`open-webui` / `yuai-chat` preferred, else newest).
  - If a user has 0 active keys, the server reads `password_hash` via a read-only Postgres connection (`default_transaction_read_only=on`), mints a 60s Sub2API user JWT, and calls `POST /api/v1/keys` to create an `open-webui` key in group `all` (`9`).
- **Dynamic Multi-Model Catalog & Dual-Protocol Streaming (`src/services/models.ts`, `src/services/api/client.ts`)**:
  - Dynamically loads `/api/llm/v1/models` (filtering `jev-*` non-chat models) with provider icons and model selector.
  - `claude-*` models stream over Anthropic Messages (`/api/llm/v1/messages`, with `adaptive` thinking on Claude 4.6+/5.x and inline base64 images/PDFs).
  - All other models (`deepseek-*`, `qwen*`, `grok-*`, `gpt-*`, `glm-*`, `gemini-*`, etc.) stream over OpenAI Chat Completions (`/api/llm/v1/chat/completions`), translating `reasoning_content` / `<think>` blocks into the native thinking UI and auto-generating session titles after round 1.
- **Server-Side History Persistence, Sync, Deletion & Export (`server/store.go`, `src/services/chat/db.ts`)**:
  - Stores conversations and content-addressed attachments on disk (`$DATA_DIR/yuai-chat.db` WAL SQLite + `$DATA_DIR/blobs/`), isolated per user email.
  - Automatically syncs across tabs and devices on window focus / tab visibility, supports deleting single chats or all chats, and supports ZIP export (`yuai_chat_data-YYYY-MM-DD.zip`) & import.
- **Open WebUI History Importer (`yuai-chat-server import-openwebui`)**:
  - Idempotent one-time importer from Open WebUI's `webui.db` (`user`, `chat`, `chat_message`) into `yuai-chat.db`.
- **Branding**:
  - Site title `YuAI Chat`, Yu AI brand icons/manifest, Web Speech API read-aloud & voice input, top-up link pointing to `https://api.yuai.dev`.
