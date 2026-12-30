import { create } from 'zustand'

export type AuthStatus = 'loading' | 'managed' | 'standalone'

export type AuthUser = {
  sub: string
  email: string
  name: string
  picture?: string
}

type AuthState = {
  status: AuthStatus
  user: AuthUser | null
  consoleUrl: string
}

export const useAuth = create<AuthState>(() => ({
  status: 'loading',
  user: null,
  consoleUrl: 'https://api.yuai.dev',
}))

let initPromise: Promise<AuthStatus> | null = null

export const initAuth = (): Promise<AuthStatus> => {
  if (initPromise) {
    return initPromise
  }
  if (typeof window === 'undefined' || window.location.protocol === 'file:') {
    useAuth.setState({ status: 'standalone', user: null })
    return Promise.resolve('standalone')
  }
  initPromise = (async () => {
    try {
      const response = await fetch('/api/me', {
        credentials: 'same-origin',
        headers: { Accept: 'application/json' },
      })
      if (response.status === 401) {
        window.location.assign('/auth/login')
        return 'loading' as const
      }
      if (!response.ok) {
        useAuth.setState({ status: 'standalone', user: null })
        return 'standalone' as const
      }
      const data = (await response.json()) as {
        mode?: string
        consoleUrl?: string
        user?: AuthUser
      }
      if (data.mode === 'managed' && data.user?.email) {
        useAuth.setState({
          status: 'managed',
          user: data.user,
          consoleUrl: data.consoleUrl || 'https://api.yuai.dev',
        })
        return 'managed' as const
      }
      useAuth.setState({ status: 'standalone', user: null })
      return 'standalone' as const
    } catch {
      useAuth.setState({ status: 'standalone', user: null })
      return 'standalone' as const
    }
  })()
  return initPromise
}

export const isManagedAuth = () => useAuth.getState().status === 'managed'

export const signOut = () => {
  window.location.assign('/auth/logout')
}
