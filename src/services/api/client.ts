import { translate, type TranslationMessage } from '../../i18n/index.js'
import { resizeUploadImage } from '../../utils/resizeUploadImage.js'
import { isManagedAuth } from '../auth.js'
import { loadFile } from '../chat/db.js'
import { readMessageEvent } from './parseEvent.js'
import { readServerSentEvents } from './sse.js'
import type {
  ApiErrorBody,
  AssistantBlockParam,
  CreateMessageRequest,
  FileBlockParam,
  FileObject,
  FilePurpose,
  MessageStreamEvent,
  MessageUsage,
  StopReason,
} from './types.js'

/** 构建期 API 地址，默认空串（同源代理）；本地独立模式可配置为公开网关地址 */
export const API_ORIGIN = __API_ORIGIN__

export type ApiErrorKind =
  | 'http'
  | 'stream'
  | 'network'
  | 'interrupted'
  | 'protocol'

export class ApiError extends Error {
  readonly localMessage?: TranslationMessage

  constructor(
    readonly kind: ApiErrorKind,
    message: string | TranslationMessage,
    readonly status?: number
  ) {
    super(typeof message === 'string' ? message : translate(message.key, message.params))
    this.name = 'ApiError'
    this.localMessage = typeof message === 'string' ? undefined : message
  }
}

const isErrorBody = (value: unknown): value is ApiErrorBody =>
  typeof value === 'object' &&
  value !== null &&
  'error' in value &&
  typeof (value as ApiErrorBody).error?.message === 'string'

const readErrorResponse = async (
  response: Response,
  kind: 'http' | 'protocol' = 'http',
  fallback = response.statusText
): Promise<ApiError> => {
  const text = await response.text().catch(() => '')
  let message = text || fallback
  try {
    const body: unknown = JSON.parse(text)
    if (isErrorBody(body)) {
      message = body.error.message
    }
  } catch {
    // 非 JSON 响应体直接展示原文
  }
  return new ApiError(kind, message, response.status)
}

export const request = async (url: string, init: RequestInit): Promise<Response> => {
  let response: Response
  try {
    response = await fetch(url, init)
  } catch (error) {
    if (init.signal?.aborted) {
      throw error
    }
    throw new ApiError('network', error instanceof Error ? error.message : String(error))
  }
  if (!response.ok) {
    throw await readErrorResponse(response)
  }
  return response
}

const llmBaseUrl = () => (isManagedAuth() ? '/api/llm/v1' : `${API_ORIGIN}/v1`)

const authHeaders = (apiKey: string, extra?: Record<string, string>): Record<string, string> => ({
  ...(isManagedAuth() || !apiKey ? {} : { Authorization: `Bearer ${apiKey}` }),
  ...extra,
})

/** 用 GET /models 校验 API Key（独立静态模式使用） */
export const verifyApiKey = async (apiKey: string, signal?: AbortSignal): Promise<void> => {
  await request(`${llmBaseUrl()}/models`, {
    method: 'GET',
    credentials: isManagedAuth() ? 'same-origin' : 'omit',
    headers: authHeaders(apiKey),
    signal,
  })
}

/** 兼容导出，保留签名供 standalone 路径或引用使用 */
export const uploadFile = async (
  _apiKey: string,
  file: File,
  purpose: FilePurpose | null,
  signal?: AbortSignal
): Promise<FileObject> => {
  const processed = purpose === null ? await resizeUploadImage(file, signal) : file
  return {
    id: crypto.randomUUID(),
    type: 'file',
    size_bytes: processed.size,
    created_at: new Date().toISOString(),
    filename: processed.name,
    mime_type: processed.type || 'application/octet-stream',
  }
}

const isClaudeModel = (model: string) => model.trim().toLowerCase().startsWith('claude-')

const isAdaptiveClaude = (model: string) =>
  /^claude-(?:opus|sonnet|haiku|fable|mythos)-(?:5|4-[6-9])/i.test(model.trim())

const blobToBase64 = async (blob: Blob): Promise<string> => {
  const bytes = new Uint8Array(await blob.arrayBuffer())
  let binary = ''
  const chunkSize = 0x8000
  for (let i = 0; i < bytes.length; i += chunkSize) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunkSize))
  }
  return btoa(binary)
}

const isLikelyTextFile = (name: string, mimeType: string): boolean => {
  if (
    mimeType.startsWith('text/') ||
    mimeType === 'application/json' ||
    mimeType === 'application/xml' ||
    mimeType === 'application/javascript' ||
    mimeType === 'application/x-yaml'
  ) {
    return true
  }
  const ext = name.split('.').pop()?.toLowerCase() ?? ''
  return !['pdf', 'doc', 'docx', 'ppt', 'pptx', 'xls', 'xlsx', 'zip', 'epub', 'mobi'].includes(ext)
}

const MAX_INLINE_TEXT_CHARS = 120_000

const formatInlineTextBlock = async (blob: Blob, name: string): Promise<string> => {
  const raw = await blob.text()
  const content =
    raw.length > MAX_INLINE_TEXT_CHARS
      ? `${raw.slice(0, MAX_INLINE_TEXT_CHARS)}\n... [truncated]`
      : raw
  return `<file name="${name}">\n${content}\n</file>`
}

const isSupportedAnthropicImageMime = (mime: string) =>
  ['image/jpeg', 'image/png', 'image/gif', 'image/webp'].includes(mime)

const resolveAnthropicFileBlock = async (
  block: FileBlockParam,
  signal: AbortSignal
): Promise<Record<string, unknown> | null> => {
  const blob = await loadFile(block.source.file_id)
  if (!blob) {
    return null
  }
  const name = block.name || block.source.file_id
  const mime = block.mimeType || blob.type || 'application/octet-stream'
  if (block.type === 'image') {
    const resized = await resizeUploadImage(new File([blob], name, { type: mime }), signal)
    const finalMime = isSupportedAnthropicImageMime(resized.type) ? resized.type : 'image/jpeg'
    return {
      type: 'image',
      source: {
        type: 'base64',
        media_type: finalMime,
        data: await blobToBase64(resized),
      },
    }
  }
  if (mime === 'application/pdf' || name.toLowerCase().endsWith('.pdf')) {
    return {
      type: 'document',
      source: {
        type: 'base64',
        media_type: 'application/pdf',
        data: await blobToBase64(blob),
      },
    }
  }
  if (isLikelyTextFile(name, mime)) {
    return { type: 'text', text: await formatInlineTextBlock(blob, name) }
  }
  return {
    type: 'text',
    text: `[Attached file: ${name} (${mime}, ${blob.size} bytes)]`,
  }
}

const resolveOpenAIFilePart = async (
  block: FileBlockParam,
  signal: AbortSignal
): Promise<Record<string, unknown> | null> => {
  const blob = await loadFile(block.source.file_id)
  if (!blob) {
    return null
  }
  const name = block.name || block.source.file_id
  const mime = block.mimeType || blob.type || 'application/octet-stream'
  if (block.type === 'image') {
    const resized = await resizeUploadImage(new File([blob], name, { type: mime }), signal)
    const finalMime = resized.type || mime || 'image/jpeg'
    return {
      type: 'image_url',
      image_url: { url: `data:${finalMime};base64,${await blobToBase64(resized)}` },
    }
  }
  if (isLikelyTextFile(name, mime)) {
    return { type: 'text', text: await formatInlineTextBlock(blob, name) }
  }
  return {
    type: 'text',
    text: `[Attached binary file: ${name} (${mime}, ${blob.size} bytes) — binary extraction is supported on Claude models for PDFs]`,
  }
}

const flattenAssistantText = (content: AssistantBlockParam[]): string =>
  content
    .filter((block): block is Extract<AssistantBlockParam, { type: 'text' }> => block.type === 'text')
    .map((block) => block.text)
    .join('\n\n')

const buildAnthropicPayload = async (
  body: CreateMessageRequest,
  includeThinking: boolean,
  signal: AbortSignal
): Promise<Record<string, unknown>> => {
  const messages: Record<string, unknown>[] = []
  for (const msg of body.messages) {
    if (msg.role === 'latest_reminder') {
      continue
    }
    if (msg.role === 'user') {
      if (typeof msg.content === 'string') {
        messages.push({ role: 'user', content: msg.content })
      } else {
        const blocks: Record<string, unknown>[] = []
        for (const item of msg.content) {
          if (item.type === 'text') {
            blocks.push({ type: 'text', text: item.text })
          } else {
            const resolved = await resolveAnthropicFileBlock(item, signal)
            if (resolved) {
              blocks.push(resolved)
            }
          }
        }
        if (blocks.length > 0) {
          messages.push({ role: 'user', content: blocks })
        }
      }
    } else {
      const blocks: Record<string, unknown>[] = []
      for (const item of msg.content) {
        if (item.type === 'text' && item.text) {
          blocks.push({ type: 'text', text: item.text })
        } else if (item.type === 'thinking' && item.thinking && item.signature) {
          blocks.push({ type: 'thinking', thinking: item.thinking, signature: item.signature })
        }
      }
      if (blocks.length > 0) {
        messages.push({ role: 'assistant', content: blocks })
      }
    }
  }

  const thinkingOn = includeThinking && body.thinking.type === 'enabled'
  const payload: Record<string, unknown> = {
    model: body.model,
    max_tokens: thinkingOn ? 32000 : 16384,
    messages,
    stream: true,
  }
  if (body.system?.trim()) {
    payload.system = body.system.trim()
  }
  if (thinkingOn) {
    payload.thinking = isAdaptiveClaude(body.model)
      ? { type: 'adaptive' }
      : { type: 'enabled', budget_tokens: 16000 }
  }
  return payload
}

async function* streamAnthropic(
  apiKey: string,
  body: CreateMessageRequest,
  signal: AbortSignal
): AsyncGenerator<MessageStreamEvent> {
  const send = async (includeThinking: boolean) => {
    const payload = await buildAnthropicPayload(body, includeThinking, signal)
    return request(`${llmBaseUrl()}/messages`, {
      method: 'POST',
      credentials: isManagedAuth() ? 'same-origin' : 'omit',
      headers: authHeaders(apiKey, {
        ...(isManagedAuth() || !apiKey ? {} : { 'x-api-key': apiKey }),
        'anthropic-version': '2023-06-01',
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
      }),
      body: JSON.stringify(payload),
      signal,
    })
  }

  let response: Response
  try {
    response = await send(true)
  } catch (error) {
    if (
      body.thinking.type === 'enabled' &&
      error instanceof ApiError &&
      error.status === 400 &&
      /thinking/i.test(error.message)
    ) {
      response = await send(false)
    } else {
      throw error
    }
  }

  const contentType = response.headers.get('Content-Type') ?? ''
  if (!response.body || !contentType.includes('text/event-stream')) {
    throw await readErrorResponse(response, 'protocol', '')
  }
  for await (const { event: eventName, data } of readServerSentEvents(response.body, signal)) {
    let payload: unknown
    try {
      payload = JSON.parse(data)
    } catch {
      if (eventName !== 'error') {
        continue
      }
    }
    if (isErrorBody(payload)) {
      throw new ApiError('stream', payload.error.message)
    }
    if (eventName === 'error') {
      throw new ApiError('stream', data)
    }
    const event = readMessageEvent(payload)
    if (!event) {
      continue
    }
    yield event
    if (event.type === 'message_stop') {
      return
    }
  }
  throw new ApiError('interrupted', '')
}

const buildOpenAIPayload = async (
  body: CreateMessageRequest,
  includeReasoningEffort: boolean,
  signal: AbortSignal
): Promise<Record<string, unknown>> => {
  const messages: Record<string, unknown>[] = []
  if (body.system?.trim()) {
    messages.push({ role: 'system', content: body.system.trim() })
  }
  for (const msg of body.messages) {
    if (msg.role === 'latest_reminder') {
      continue
    }
    if (msg.role === 'user') {
      if (typeof msg.content === 'string') {
        messages.push({ role: 'user', content: msg.content })
      } else {
        const parts: Record<string, unknown>[] = []
        for (const item of msg.content) {
          if (item.type === 'text') {
            parts.push({ type: 'text', text: item.text })
          } else {
            const part = await resolveOpenAIFilePart(item, signal)
            if (part) {
              parts.push(part)
            }
          }
        }
        if (parts.length > 0) {
          messages.push({ role: 'user', content: parts })
        }
      }
    } else {
      const text = flattenAssistantText(msg.content)
      if (text) {
        messages.push({ role: 'assistant', content: text })
      }
    }
  }

  const payload: Record<string, unknown> = {
    model: body.model,
    messages,
    stream: true,
    stream_options: { include_usage: true },
  }
  if (includeReasoningEffort && body.thinking.type === 'enabled') {
    payload.reasoning_effort = 'high'
  }
  return payload
}

type OpenAIChunk = {
  id?: string
  model?: string
  error?: { message?: string }
  choices?: {
    delta?: {
      content?: string | null
      reasoning_content?: string | null
      reasoning?: string | null
    }
    finish_reason?: string | null
  }[]
  usage?: {
    prompt_tokens?: number
    completion_tokens?: number
    prompt_tokens_details?: { cached_tokens?: number }
  }
}

const mapFinishReason = (reason: string | null | undefined): StopReason => {
  switch (reason) {
    case 'length':
      return 'max_tokens'
    case 'content_filter':
      return 'refusal'
    default:
      return 'end_turn'
  }
}

async function* streamOpenAI(
  apiKey: string,
  body: CreateMessageRequest,
  signal: AbortSignal
): AsyncGenerator<MessageStreamEvent> {
  const send = async (includeReasoningEffort: boolean) => {
    const payload = await buildOpenAIPayload(body, includeReasoningEffort, signal)
    return request(`${llmBaseUrl()}/chat/completions`, {
      method: 'POST',
      credentials: isManagedAuth() ? 'same-origin' : 'omit',
      headers: authHeaders(apiKey, {
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
      }),
      body: JSON.stringify(payload),
      signal,
    })
  }

  let response: Response
  try {
    response = await send(true)
  } catch (error) {
    if (
      body.thinking.type === 'enabled' &&
      error instanceof ApiError &&
      error.status === 400
    ) {
      response = await send(false)
    } else {
      throw error
    }
  }

  const contentType = response.headers.get('Content-Type') ?? ''
  if (!response.body || !contentType.includes('text/event-stream')) {
    throw await readErrorResponse(response, 'protocol', '')
  }

  let started = false
  let blockIndex = -1
  let openBlock: 'thinking' | 'text' | null = null
  let stopReason: StopReason | undefined
  let usage: MessageUsage | undefined
  let sawSeparateReasoning = false

  // State machine to parse leading <think>...</think> tags when upstreams embed reasoning in content.
  const tagState: { mode: 'detect' | 'in_think' | 'plain'; buf: string } = {
    mode: 'detect',
    buf: '',
  }

  const openOrEmit = function* (kind: 'thinking' | 'text', text: string): Generator<MessageStreamEvent> {
    if (!text) {
      return
    }
    if (openBlock !== kind) {
      if (openBlock !== null) {
        yield { type: 'content_block_stop', index: blockIndex }
      }
      blockIndex += 1
      openBlock = kind
      yield {
        type: 'content_block_start',
        index: blockIndex,
        content_block:
          kind === 'thinking'
            ? { type: 'thinking', thinking: '', signature: '' }
            : { type: 'text', text: '' },
      }
    }
    yield {
      type: 'content_block_delta',
      index: blockIndex,
      delta: kind === 'thinking' ? { type: 'thinking_delta', thinking: text } : { type: 'text_delta', text },
    }
  }

  const consumeContent = function* (chunk: string): Generator<MessageStreamEvent> {
    if (!chunk) {
      return
    }
    if (sawSeparateReasoning || tagState.mode === 'plain') {
      yield* openOrEmit('text', chunk)
      return
    }
    tagState.buf += chunk
    if (tagState.mode === 'detect') {
      const trimmedStart = tagState.buf.trimStart()
      if (!trimmedStart) {
        return
      }
      if ('<think>'.startsWith(trimmedStart) && trimmedStart.length < '<think>'.length) {
        return
      }
      if (trimmedStart.startsWith('<think>')) {
        tagState.mode = 'in_think'
        tagState.buf = trimmedStart.slice('<think>'.length)
      } else {
        tagState.mode = 'plain'
        const out = tagState.buf
        tagState.buf = ''
        yield* openOrEmit('text', out)
        return
      }
    }
    if (tagState.mode === 'in_think') {
      const endIdx = tagState.buf.indexOf('</think>')
      if (endIdx !== -1) {
        const thinkPart = tagState.buf.slice(0, endIdx)
        const afterPart = tagState.buf.slice(endIdx + '</think>'.length).replace(/^\s+/, '')
        tagState.buf = ''
        tagState.mode = 'plain'
        if (thinkPart) {
          yield* openOrEmit('thinking', thinkPart)
        }
        if (afterPart) {
          yield* openOrEmit('text', afterPart)
        }
        return
      }
      // Keep last 8 chars buffered in case </think> spans chunks.
      if (tagState.buf.length > 8) {
        const safe = tagState.buf.slice(0, tagState.buf.length - 8)
        tagState.buf = tagState.buf.slice(tagState.buf.length - 8)
        yield* openOrEmit('thinking', safe)
      }
    }
  }

  for await (const { event: eventName, data } of readServerSentEvents(response.body, signal)) {
    if (data === '[DONE]') {
      break
    }
    let chunk: OpenAIChunk
    try {
      chunk = JSON.parse(data) as OpenAIChunk
    } catch {
      if (eventName === 'error') {
        throw new ApiError('stream', data)
      }
      continue
    }
    if (chunk.error?.message) {
      throw new ApiError('stream', chunk.error.message)
    }
    if (!started) {
      started = true
      yield {
        type: 'message_start',
        message: { id: chunk.id ?? crypto.randomUUID(), model: chunk.model ?? body.model },
      }
    }
    if (chunk.usage) {
      const cached = chunk.usage.prompt_tokens_details?.cached_tokens ?? 0
      const prompt = chunk.usage.prompt_tokens ?? 0
      usage = {
        input_tokens: Math.max(0, prompt - cached),
        cache_creation_input_tokens: 0,
        cache_read_input_tokens: cached,
        output_tokens: chunk.usage.completion_tokens ?? 0,
      }
    }
    const choice = chunk.choices?.[0]
    if (!choice) {
      continue
    }
    const delta = choice.delta
    const reasoning = delta?.reasoning_content ?? delta?.reasoning
    if (reasoning) {
      sawSeparateReasoning = true
      yield* openOrEmit('thinking', reasoning)
    }
    if (delta?.content) {
      yield* consumeContent(delta.content)
    }
    if (choice.finish_reason) {
      stopReason = mapFinishReason(choice.finish_reason)
    }
  }

  if (tagState.buf) {
    yield* openOrEmit(tagState.mode === 'in_think' ? 'thinking' : 'text', tagState.buf)
    tagState.buf = ''
  }
  if (openBlock !== null) {
    yield { type: 'content_block_stop', index: blockIndex }
  }
  if (!started && !stopReason) {
    throw new ApiError('interrupted', '')
  }
  yield {
    type: 'message_delta',
    delta: { stop_reason: stopReason ?? 'end_turn', stop_sequence: null },
    usage,
  }
  yield { type: 'message_stop' }
}

export async function* streamMessage(
  apiKey: string,
  body: CreateMessageRequest,
  signal: AbortSignal
): AsyncGenerator<MessageStreamEvent> {
  if (isClaudeModel(body.model)) {
    yield* streamAnthropic(apiKey, body, signal)
  } else {
    yield* streamOpenAI(apiKey, body, signal)
  }
}

/** 异步生成简短会话标题（首轮回复完成后调用），失败时由调用方回退到首条提问截取。 */
export const generateSessionTitle = async (
  apiKey: string,
  model: string,
  userPrompt: string,
  assistantReply: string
): Promise<string | null> => {
  const snippetUser = userPrompt.trim().slice(0, 400)
  const snippetAssistant = assistantReply.trim().slice(0, 400)
  if (!snippetUser && !snippetAssistant) {
    return null
  }
  const response = await request(`${llmBaseUrl()}/chat/completions`, {
    method: 'POST',
    credentials: isManagedAuth() ? 'same-origin' : 'omit',
    headers: authHeaders(apiKey, { 'Content-Type': 'application/json' }),
    body: JSON.stringify({
      model,
      stream: false,
      max_tokens: 40,
      messages: [
        {
          role: 'user',
          content: `Generate a concise title (max 18 characters, same language as the user, no quotes or trailing punctuation) summarizing this conversation:\n\nUser: ${snippetUser}\nAssistant: ${snippetAssistant}`,
        },
      ],
    }),
  })
  const data = (await response.json()) as {
    choices?: { message?: { content?: string } }[]
  }
  const raw = data.choices?.[0]?.message?.content ?? ''
  const cleaned = raw
    .replace(/<think>[\s\S]*?<\/think>/gi, '')
    .trim()
    .replace(/^["'“”‘’《》「」]+|["'“”‘’《》「」。.!?！？]+$/g, '')
    .split('\n')[0]
    ?.trim()
  return cleaned ? cleaned.slice(0, 40) : null
}
