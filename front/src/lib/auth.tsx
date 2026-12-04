import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useState,
  type ReactNode,
} from "react"
import { useQueryClient, type QueryClient } from "@tanstack/react-query"
import { api, getToken, onSessionExpired, setToken } from "./api"
import type { User } from "./types"

interface AuthState {
  user: User | null
  loading: boolean
  login: (email: string, password: string) => Promise<void>
  logout: () => Promise<void>
}

const AuthContext = createContext<AuthState | null>(null)

// Query keys that hold public data and stay valid across sign-in changes.
const SESSION_INDEPENDENT_QUERIES = new Set(["settings"])

// dropSessionData removes every cached query that may hold data visible only to
// a signed-in user (admin lists, the member status overview, ...). It runs on
// login, logout and session expiry so a view never outlives the session that
// was allowed to see it. Queries are cancelled first so an in-flight response
// from the previous session cannot repopulate the cache afterwards.
function dropSessionData(queryClient: QueryClient) {
  void queryClient.cancelQueries()
  queryClient.removeQueries({
    predicate: (query) => !SESSION_INDEPENDENT_QUERIES.has(String(query.queryKey[0])),
  })
}

export function AuthProvider({ children }: { children: ReactNode }) {
  const queryClient = useQueryClient()
  const [user, setUser] = useState<User | null>(null)
  const [loading, setLoading] = useState(true)

  // The server stopped accepting our token (expired or revoked): fall back to
  // the signed-out state and discard anything fetched under the old session.
  useEffect(
    () =>
      onSessionExpired(() => {
        setUser(null)
        dropSessionData(queryClient)
      }),
    [queryClient]
  )

  useEffect(() => {
    let active = true
    const token = getToken()
    if (!token) {
      setLoading(false)
      return
    }
    api
      .me()
      .then((res) => {
        if (active) setUser(res.user)
      })
      .catch(() => {
        setToken(null)
        if (active) setUser(null)
      })
      .finally(() => {
        if (active) setLoading(false)
      })
    return () => {
      active = false
    }
  }, [])

  const login = useCallback(async (email: string, password: string) => {
    const res = await api.login(email, password)
    setToken(res.token)
    // Anything cached so far was fetched as a visitor; refetch as the user.
    dropSessionData(queryClient)
    setUser(res.user)
  }, [queryClient])

  const logout = useCallback(async () => {
    try {
      await api.logout()
    } finally {
      setToken(null)
      // Clear restricted data in the same tick the signed-in state ends.
      dropSessionData(queryClient)
      setUser(null)
    }
  }, [queryClient])

  return (
    <AuthContext.Provider value={{ user, loading, login, logout }}>
      {children}
    </AuthContext.Provider>
  )
}

export function useAuth(): AuthState {
  const ctx = useContext(AuthContext)
  if (!ctx) throw new Error("useAuth must be used within AuthProvider")
  return ctx
}
