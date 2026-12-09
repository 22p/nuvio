import { t, useI18n } from './lib/i18n'
import { lazy, Suspense, useEffect, useLayoutEffect, useRef } from 'react'
import { Navigate, Route, Routes, useLocation, useNavigationType } from 'react-router'
import { useAuth } from './lib/auth'
import { AppShell, Logo } from './components/Layout'
import { HomePage } from './pages/Home'
import { BrowsePage } from './pages/Browse'
import { FavoritesPage } from './pages/Favorites'
import { LibraryPage } from './pages/Library'
import { DetailPage } from './pages/Detail'
import { SearchPage } from './pages/Search'
import { SettingsPage } from './pages/Settings'
import { UsersPage } from './pages/Users'
import { SetupPage } from './pages/Setup'
import { LoginPage } from './pages/Login'
import { Spinner } from './components/Media'

const PlayerPage = lazy(() =>
  import('./pages/Player').then((m) => ({ default: m.PlayerPage })),
)

export default function App() {
  // Subscribe to the locale so the whole route tree re-renders with the new
  // catalogue; state inside pages is preserved.
  useI18n()
  const { ready, config, configError, session, refreshConfig } = useAuth()

  if (!ready) return <Splash />
  if (configError && !config) return <ConnectionError message={configError} retry={refreshConfig} />
  if (!config?.setupComplete) return <SetupPage />
  if (!session) return <LoginPage />

  return (
    <>
      <ScrollManager />
      <Routes>
        <Route
          path="/watch/:id"
          element={
            <Suspense fallback={<Splash />}>
              <PlayerPage />
            </Suspense>
          }
        />
        <Route element={<AppShell />}>
          <Route path="/" element={<HomePage />} />
          <Route path="/browse" element={<BrowsePage />} />
          <Route path="/favorites" element={<FavoritesPage />} />
          <Route path="/library/:id" element={<LibraryPage />} />
          <Route path="/item/:id" element={<DetailPage />} />
          <Route path="/search" element={<SearchPage />} />
          <Route path="/settings" element={<SettingsPage />} />
          <Route path="/users" element={<UsersPage />} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </>
  )
}

// ScrollManager opens every new page at the top and restores the previous
// position when the browser goes back. Without this an item opened from a
// scrolled row inherits that scroll offset and lands mid-page.
function ScrollManager() {
  const location = useLocation()
  const navigationType = useNavigationType()
  const positions = useRef(new Map<string, number>())
  const currentKey = useRef(location.key)
  const previousPath = useRef(location.pathname)

  useLayoutEffect(() => {
    currentKey.current = location.key
    // Search rewrites ?q= with replace while typing; only a new page should
    // move the viewport, never a query-string update.
    const pathChanged = previousPath.current !== location.pathname
    previousPath.current = location.pathname
    if (!pathChanged) return

    // html has scroll-behavior: smooth, which would animate the jump and
    // flash the old offset, so always scroll instantly.
    if (navigationType !== 'POP') {
      window.scrollTo({ top: 0, left: 0, behavior: 'instant' })
      return
    }

    // A restored page mounts as a short shell and fills in once its data
    // resolves, so the document is often too short to hold the old offset on
    // the first frame. Re-apply it until the content is tall enough, and stop
    // as soon as the reader takes over with a wheel or touch gesture.
    const target = positions.current.get(location.key) ?? 0
    let frames = 0
    let raf = 0
    let cancelled = false
    const stop = () => {
      cancelled = true
      cancelAnimationFrame(raf)
    }
    const attempt = () => {
      if (cancelled) return
      window.scrollTo({ top: target, left: 0, behavior: 'instant' })
      // ~2s of frames: enough for the first render, then give up rather than
      // fight a page that never grows back to its old height.
      if (Math.abs(window.scrollY - target) > 1 && frames++ < 120) {
        raf = requestAnimationFrame(attempt)
      }
    }
    attempt()
    window.addEventListener('wheel', stop, { passive: true, once: true })
    window.addEventListener('touchstart', stop, { passive: true, once: true })
    return () => {
      stop()
      window.removeEventListener('wheel', stop)
      window.removeEventListener('touchstart', stop)
    }
  }, [location.key, location.pathname, navigationType])

  useEffect(() => {
    if ('scrollRestoration' in window.history) {
      window.history.scrollRestoration = 'manual'
    }
    const save = () => positions.current.set(currentKey.current, window.scrollY)
    window.addEventListener('scroll', save, { passive: true })
    return () => window.removeEventListener('scroll', save)
  }, [])

  return null
}

function Splash() {
  return (
    <div className="splash">
      <div className="splash-glow" />
      <Logo size={52} />
      <div className="splash-name">NUVIO</div>
      <Spinner />
    </div>
  )
}

function ConnectionError({ message, retry }: { message: string; retry: () => Promise<unknown> }) {
  return (
    <div className="splash">
      <div className="splash-glow" />
      <Logo size={46} />
      <div className="splash-name">NUVIO</div>
      <div className="connection-error">
        <h2>{t("Cannot reach the server")}</h2>
        <p>{message}</p>
        <button className="btn btn-ghost" onClick={() => retry()}>{t("Retry")}</button>
      </div>
    </div>
  )
}
