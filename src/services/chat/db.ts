import { openDB, type DBSchema, type IDBPDatabase } from 'idb'
import { isManagedAuth, useAuth } from '../auth.js'
import { toSessionSummary, type Session, type SessionSummary } from './types.js'

/** IndexedDB 存储结构版本；新增或调整存储、索引时递增。 */
const DB_VERSION = 11

/** 文件原件按附件的本地 id 存储，所有引用同一 id 的消息共用一份；用于缩略图、打开查看，以及发送请求时内联编码。 */
export type StoredFile = {
  id: string
  blob: Blob
}

/** 文件引用留在摘要中，删除会话时通过索引判断原件是否仍被引用。 */
type StoredSessionSummary = SessionSummary & { fileIds: string[] }

interface ChatDB extends DBSchema {
  sessions: { key: string; value: Session }
  sessionSummaries: {
    key: string
    value: StoredSessionSummary
    indexes: { fileIds: string }
  }
  files: { key: string; value: StoredFile }
  sessionsStaging: { key: string; value: Session }
  filesStaging: { key: string; value: StoredFile }
}

let dbPromise: Promise<IDBPDatabase<ChatDB>> | null = null
const uploadedFileIds = new Set<string>()

const cacheKey = (id: string) => {
  const email = useAuth.getState().user?.email
  return isManagedAuth() && email ? `${email}:${id}` : id
}

const storedSummary = (session: Session): StoredSessionSummary => ({
  ...toSessionSummary(session),
  fileIds: [
    ...new Set(
      session.messages.flatMap((message) =>
        message.role === 'user' ? message.files.map((file) => file.id) : []
      )
    ),
  ],
})

const abortTransaction = (tx: { abort(): void }) => {
  try {
    tx.abort()
  } catch {
    // 事务已因请求失败中止。
  }
}

const getDB = () =>
  (dbPromise ??= openDB<ChatDB>('chat-demo', DB_VERSION, {
    upgrade(db, _oldVersion, _newVersion, tx) {
      for (const name of ['sessions', 'files', 'sessionsStaging', 'filesStaging'] as const) {
        if (!db.objectStoreNames.contains(name)) {
          db.createObjectStore(name, { keyPath: 'id' })
        }
      }
      const summaries = db.objectStoreNames.contains('sessionSummaries')
        ? tx.objectStore('sessionSummaries')
        : db.createObjectStore('sessionSummaries', { keyPath: 'id' })
      if (!summaries.indexNames.contains('fileIds')) {
        summaries.createIndex('fileIds', 'fileIds', { multiEntry: true })
      }
    },
  }).catch((error: unknown) => {
    dbPromise = null
    throw error
  }))

const chatApi = async (path: string, init?: RequestInit): Promise<Response> => {
  const response = await fetch(`/api/chat${path}`, {
    credentials: 'same-origin',
    ...init,
  })
  if (response.status === 401) {
    window.location.assign('/auth/login')
    throw new Error('Authentication required')
  }
  return response
}

const uploadFileToServer = async (file: StoredFile): Promise<void> => {
  const key = cacheKey(file.id)
  if (uploadedFileIds.has(key)) {
    return
  }
  const response = await chatApi(`/files/${encodeURIComponent(file.id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': file.blob.type || 'application/octet-stream' },
    body: file.blob,
  })
  if (!response.ok) {
    throw new Error(`Upload file ${file.id} failed (${response.status})`)
  }
  uploadedFileIds.add(key)
}

const cacheFilesLocally = async (files: StoredFile[]) => {
  if (!files.length) {
    return
  }
  try {
    const tx = (await getDB()).transaction('files', 'readwrite')
    await Promise.all([
      ...files.map((file) => tx.store.put({ id: cacheKey(file.id), blob: file.blob })),
      tx.done,
    ])
  } catch {
    // 本地缓存失败不影响服务端持久化
  }
}

const runWithConcurrency = async <T>(items: T[], limit: number, worker: (item: T) => Promise<void>) => {
  let index = 0
  const workers = Array.from({ length: Math.min(limit, items.length) }, async () => {
    while (index < items.length) {
      const current = items[index++]
      await worker(current)
    }
  })
  await Promise.all(workers)
}

export const loadSessionSummaries = async (): Promise<SessionSummary[]> => {
  if (isManagedAuth()) {
    const response = await chatApi('/sessions')
    if (!response.ok) {
      throw new Error(`Load sessions failed (${response.status})`)
    }
    const body = (await response.json()) as { sessions?: SessionSummary[] }
    return (body.sessions ?? []).map(toSessionSummary)
  }
  return (await (await getDB()).getAll('sessionSummaries')).map(toSessionSummary)
}

export const loadSession = async (id: string): Promise<Session | undefined> => {
  if (isManagedAuth()) {
    const response = await chatApi(`/sessions/${encodeURIComponent(id)}`)
    if (response.status === 404) {
      return undefined
    }
    if (!response.ok) {
      throw new Error(`Load session ${id} failed (${response.status})`)
    }
    return (await response.json()) as Session
  }
  return (await getDB()).get('sessions', id)
}

export const saveSession = async (session: Session, files: StoredFile[] = []): Promise<void> => {
  if (isManagedAuth()) {
    if (files.length > 0) {
      await saveFiles(files)
    }
    const payload = JSON.stringify(session)
    const keepalive =
      typeof document !== 'undefined' &&
      document.visibilityState === 'hidden' &&
      payload.length < 60_000
    const response = await chatApi(`/sessions/${encodeURIComponent(session.id)}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: payload,
      keepalive,
    })
    if (!response.ok) {
      throw new Error(`Save session ${session.id} failed (${response.status})`)
    }
    return
  }

  const summary = storedSummary(session)
  const tx = (await getDB()).transaction(['sessions', 'sessionSummaries', 'files'], 'readwrite')
  await Promise.all([
    (async () => {
      try {
        for (const file of files) {
          await tx.objectStore('files').put(file)
        }
        await tx.objectStore('sessions').put(session)
        await tx.objectStore('sessionSummaries').put(summary)
      } catch (error) {
        abortTransaction(tx)
        throw error
      }
    })(),
    tx.done,
  ])
}

export const renameSession = async (id: string, title: string): Promise<void> => {
  if (isManagedAuth()) {
    const response = await chatApi(`/sessions/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ title }),
    })
    if (!response.ok && response.status !== 404) {
      throw new Error(`Rename session ${id} failed (${response.status})`)
    }
    return
  }

  const tx = (await getDB()).transaction(['sessions', 'sessionSummaries'], 'readwrite')
  await Promise.all([
    (async () => {
      try {
        const sessions = tx.objectStore('sessions')
        const session = await sessions.get(id)
        if (session) {
          session.title = title
          await sessions.put(session)
          await tx.objectStore('sessionSummaries').put(storedSummary(session))
        }
      } catch (error) {
        abortTransaction(tx)
        throw error
      }
    })(),
    tx.done,
  ])
}

export const deleteSession = async (sessionId: string): Promise<void> => {
  if (isManagedAuth()) {
    const response = await chatApi(`/sessions/${encodeURIComponent(sessionId)}`, {
      method: 'DELETE',
    })
    if (!response.ok && response.status !== 404) {
      throw new Error(`Delete session ${sessionId} failed (${response.status})`)
    }
    return
  }

  const tx = (await getDB()).transaction(['sessions', 'sessionSummaries', 'files'], 'readwrite')
  await Promise.all([
    (async () => {
      try {
        const summaries = tx.objectStore('sessionSummaries')
        const summary = await summaries.get(sessionId)
        await tx.objectStore('sessions').delete(sessionId)
        await summaries.delete(sessionId)
        for (const id of summary?.fileIds ?? []) {
          if ((await summaries.index('fileIds').count(id)) === 0) {
            await tx.objectStore('files').delete(id)
          }
        }
      } catch (error) {
        abortTransaction(tx)
        throw error
      }
    })(),
    tx.done,
  ])
}

const putFiles = async (store: 'files' | 'filesStaging', files: StoredFile[]) => {
  if (!files.length) {
    return
  }
  const tx = (await getDB()).transaction(store, 'readwrite')
  await Promise.all([...files.map((file) => tx.store.put(file)), tx.done])
}

export const saveFiles = async (files: StoredFile[]): Promise<void> => {
  if (!files.length) {
    return
  }
  if (isManagedAuth()) {
    await runWithConcurrency(files, 4, uploadFileToServer)
    await cacheFilesLocally(files)
    return
  }
  await putFiles('files', files)
}

export const loadFile = async (id: string): Promise<Blob | undefined> => {
  if (isManagedAuth()) {
    const key = cacheKey(id)
    try {
      const cached = (await (await getDB()).get('files', key))?.blob
      if (cached) {
        return cached
      }
    } catch {
      // fall through to server
    }
    const response = await chatApi(`/files/${encodeURIComponent(id)}`)
    if (response.status === 404) {
      return undefined
    }
    if (!response.ok) {
      throw new Error(`Load file ${id} failed (${response.status})`)
    }
    const blob = await response.blob()
    uploadedFileIds.add(key)
    await cacheFilesLocally([{ id, blob }])
    return blob
  }
  return (await (await getDB()).get('files', id))?.blob
}

export const clearStaging = async (): Promise<void> => {
  const tx = (await getDB()).transaction(['sessionsStaging', 'filesStaging'], 'readwrite')
  await Promise.all([
    tx.objectStore('sessionsStaging').clear(),
    tx.objectStore('filesStaging').clear(),
    tx.done,
  ])
}

export const addStagingSessions = async (sessions: Session[]): Promise<void> => {
  if (!sessions.length) {
    return
  }
  const tx = (await getDB()).transaction('sessionsStaging', 'readwrite')
  await Promise.all([...sessions.map((session) => tx.store.add(session)), tx.done])
}

export const saveStagingFiles = async (files: StoredFile[]): Promise<void> => {
  if (!files.length) {
    return
  }
  if (isManagedAuth()) {
    await runWithConcurrency(files, 4, uploadFileToServer)
    await cacheFilesLocally(files)
    return
  }
  await putFiles('filesStaging', files)
}

export const updateStagingFileTypes = async (
  types: ReadonlyMap<string, string>,
  sessionIds: ReadonlySet<string>
): Promise<void> => {
  if (sessionIds.size === 0) {
    return
  }
  const tx = (await getDB()).transaction('sessionsStaging', 'readwrite')
  await Promise.all([
    (async () => {
      try {
        for (const id of sessionIds) {
          const session = await tx.store.get(id)
          if (!session) {
            continue
          }
          let changed = false
          for (const message of session.messages) {
            if (message.role !== 'user') {
              continue
            }
            for (const file of message.files) {
              const type = types.get(file.id) ?? ''
              if (file.mimeType !== type) {
                file.mimeType = type
                changed = true
              }
            }
          }
          if (changed) {
            await tx.store.put(session)
          }
        }
      } catch (error) {
        abortTransaction(tx)
        throw error
      }
    })(),
    tx.done,
  ])
}

export const commitStaging = async (): Promise<SessionSummary[]> => {
  if (isManagedAuth()) {
    const db = await getDB()
    const stagedSessions = await db.getAll('sessionsStaging')
    if (stagedSessions.length === 0) {
      const response = await chatApi('/sessions', { method: 'DELETE' })
      if (!response.ok) {
        throw new Error(`Clear server sessions failed (${response.status})`)
      }
      uploadedFileIds.clear()
      await clearStaging()
      return []
    }
    const response = await chatApi('/sessions/replace', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ sessions: stagedSessions }),
    })
    if (!response.ok) {
      throw new Error(`Replace server sessions failed (${response.status})`)
    }
    const body = (await response.json()) as { sessions?: SessionSummary[] }
    await clearStaging()
    return (body.sessions ?? []).map(toSessionSummary)
  }

  const summaries: SessionSummary[] = []
  const tx = (await getDB()).transaction(
    ['sessions', 'sessionSummaries', 'files', 'sessionsStaging', 'filesStaging'],
    'readwrite'
  )
  const move = async (from: 'sessionsStaging' | 'filesStaging', to: 'sessions' | 'files') => {
    try {
      const target = tx.objectStore(to)
      await target.clear()
      if (to === 'sessions') {
        await tx.objectStore('sessionSummaries').clear()
      }
      for (
        let cursor = await tx.objectStore(from).openCursor();
        cursor;
        cursor = await cursor.continue()
      ) {
        await target.put(cursor.value)
        if (to === 'sessions') {
          const summary = storedSummary(cursor.value as Session)
          await tx.objectStore('sessionSummaries').put(summary)
          summaries.push(toSessionSummary(summary))
        }
      }
      await tx.objectStore(from).clear()
    } catch (error) {
      abortTransaction(tx)
      throw error
    }
  }
  await Promise.all([move('sessionsStaging', 'sessions'), move('filesStaging', 'files'), tx.done])
  return summaries
}

export const reportStorageError = (action: string) => (error: unknown) => {
  // eslint-disable-next-line no-console
  console.error(`[storage] ${action} failed`, error)
}
