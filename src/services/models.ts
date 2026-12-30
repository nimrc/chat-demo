import { create } from 'zustand'
import { API_ORIGIN } from './api/client.js'
import { isManagedAuth } from './auth.js'
import { useSettings } from './settings.js'

export type ModelInfo = {
  id: string
  ownedBy?: string
}

const STORAGE_KEY = 'yuai-chat:model'
const DEFAULT_PREFERRED_MODEL = 'deepseek-v4.1-flash'

const readStoredModel = (): string => {
  try {
    return localStorage.getItem(STORAGE_KEY) || ''
  } catch {
    return ''
  }
}

const writeStoredModel = (model: string) => {
  try {
    localStorage.setItem(STORAGE_KEY, model)
  } catch {
    // ignore storage errors
  }
}

const ICON_RULES: ReadonlyArray<readonly [RegExp, string]> = [
  [/^claude/i, 'claude'],
  [/^(gpt|o\d|chatgpt)/i, 'openai'],
  [/^deepseek/i, 'deepseek'],
  [/^(kimi|moonshot)/i, 'kimi'],
  [/^(glm|chatglm)/i, 'glm'],
  [/^qwen/i, 'qwen'],
  [/^grok/i, 'grok'],
  [/^(hy\d|hunyuan)/i, 'hunyuan'],
  [/^gemini/i, 'gemini'],
]

export const getModelIcon = (modelId: string | null | undefined): string | null => {
  if (!modelId) {
    return null
  }
  for (const [pattern, name] of ICON_RULES) {
    if (pattern.test(modelId)) {
      return `/model-icons/${name}.png`
    }
  }
  return null
}

type ModelsState = {
  models: ModelInfo[]
  selectedModel: string
  loading: boolean
  loaded: boolean
}

export const useModels = create<ModelsState>(() => ({
  models: [],
  selectedModel: readStoredModel() || DEFAULT_PREFERRED_MODEL,
  loading: false,
  loaded: false,
}))

export const setSelectedModel = (model: string) => {
  writeStoredModel(model)
  useModels.setState({ selectedModel: model })
}

export const initModels = async (): Promise<void> => {
  if (useModels.getState().loading) {
    return
  }
  const managed = isManagedAuth()
  const apiKey = useSettings.getState().apiKey ?? ''
  if (!managed && !apiKey) {
    return
  }
  useModels.setState({ loading: true })
  try {
    const url = managed ? '/api/llm/v1/models' : `${API_ORIGIN}/v1/models`
    const headers: Record<string, string> = { Accept: 'application/json' }
    if (!managed) {
      headers.Authorization = `Bearer ${apiKey}`
    }
    const response = await fetch(url, {
      credentials: managed ? 'same-origin' : 'omit',
      headers,
    })
    if (managed && response.status === 401) {
      window.location.assign('/auth/login')
      return
    }
    if (!response.ok) {
      return
    }
    const body = (await response.json()) as {
      data?: { id?: string; owned_by?: string }[]
    }
    const list: ModelInfo[] = (body.data ?? [])
      .filter((item): item is { id: string; owned_by?: string } =>
        Boolean(item.id && !item.id.toLowerCase().startsWith('jev-'))
      )
      .map((item) => ({ id: item.id, ownedBy: item.owned_by }))
    list.sort((a, b) => a.id.localeCompare(b.id))

    const current = useModels.getState().selectedModel
    let nextModel = current
    if (list.length > 0 && !list.some((m) => m.id === current)) {
      nextModel =
        list.find((m) => m.id === DEFAULT_PREFERRED_MODEL)?.id ?? list[0].id
      writeStoredModel(nextModel)
    }
    useModels.setState({ models: list, selectedModel: nextModel, loaded: true })
  } catch {
    // keep fallback selectedModel if catalog temporarily unreachable
  } finally {
    useModels.setState({ loading: false })
  }
}

export const getActiveModel = (): string =>
  useModels.getState().selectedModel || DEFAULT_PREFERRED_MODEL

export const hasModel = (id: string): boolean =>
  useModels.getState().models.some((m) => m.id === id)
