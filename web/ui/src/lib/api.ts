import type {
  AdminOverview,
  AdminUser,
  AppConfig,
  AuthResult,
  DeviceSession,
  EmbeddingStatus,
  JFItem,
  PlaybackInfo,
  QueryResult,
  ScanStatus,
  UserData,
} from './types'

const TOKEN_KEY = 'nuvio.token'
const USER_KEY = 'nuvio.user'
const DEVICE_KEY = 'nuvio.device'

export class ApiError extends Error {
  status: number
  constructor(message: string, status: number) {
    super(message)
    this.status = status
  }
}

export function getToken(): string {
  return localStorage.getItem(TOKEN_KEY) || ''
}

export function setToken(token: string | null) {
  if (token) localStorage.setItem(TOKEN_KEY, token)
  else localStorage.removeItem(TOKEN_KEY)
}

export function deviceId(): string {
  let id = localStorage.getItem(DEVICE_KEY)
  if (!id) {
    id = Math.random().toString(16).slice(2) + Math.random().toString(16).slice(2)
    localStorage.setItem(DEVICE_KEY, id)
  }
  return id
}

// deviceLabel describes this browser to the server, e.g. "Linux · Chrome".
// It is what the device manager shows for this sign-in.
export function deviceLabel(): string {
  const ua = navigator.userAgent
  let os = ''
  if (/Android/i.test(ua)) os = 'Android'
  else if (/iPhone|iPad|iPod/i.test(ua)) os = 'iOS'
  else if (/Windows/i.test(ua)) os = 'Windows'
  else if (/CrOS/i.test(ua)) os = 'ChromeOS'
  else if (/Mac OS X|Macintosh/i.test(ua)) os = 'macOS'
  else if (/Linux/i.test(ua)) os = 'Linux'

  let browser = ''
  if (/Edg\//.test(ua)) browser = 'Edge'
  else if (/OPR\//.test(ua)) browser = 'Opera'
  else if (/Firefox\//.test(ua)) browser = 'Firefox'
  else if (/CriOS\//.test(ua)) browser = 'Chrome'
  else if (/Chrome\//.test(ua)) browser = 'Chrome'
  else if (/Safari\//.test(ua)) browser = 'Safari'

  return [os, browser].filter(Boolean).join(' · ') || 'Browser'
}

export function authorizationHeader(token = ''): string {
  const identity = `MediaBrowser Client="Nuvio Web", Device="${deviceLabel()}", DeviceId="${deviceId()}", Version="1.0.0"`
  return token ? `${identity}, Token="${token}"` : identity
}

export async function api<T>(path: string, init: RequestInit = {}, token = getToken()): Promise<T> {
  const headers = new Headers(init.headers)
  if (token) {
    // Jellyfin clients identify themselves on every call; the server uses it
    // to keep the device list up to date.
    if (!headers.has('Authorization')) headers.set('Authorization', authorizationHeader(token))
  }
  if (init.body && !(init.body instanceof FormData)) headers.set('Content-Type', 'application/json')
  const res = await fetch(path, { ...init, headers })
  if (!res.ok) {
    let message = res.statusText
    try {
      const body = await res.json()
      message = body.error || body.Error || body.message || message
    } catch {
      /* not json */
    }
    throw new ApiError(message || 'Request failed', res.status)
  }
  if (res.status === 204) return undefined as T
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}

export const getConfig = () => api<AppConfig>('/api/app/config', {}, '')

export async function login(username: string, password: string): Promise<AuthResult> {
  return api<AuthResult>(
    '/Users/AuthenticateByName',
    {
      method: 'POST',
      headers: { Authorization: authorizationHeader() },
      body: JSON.stringify({ Username: username, Pw: password }),
    },
    '',
  )
}

export interface SetupResult {
  accessToken: string
  userId: string
  userName: string
  serverId: string
  serverName: string
}

export const setupServer = (name: string, password: string) =>
  api<SetupResult>('/api/setup', { method: 'POST', body: JSON.stringify({ name, password }) }, '')

export const logoutServer = () => api<void>('/api/app/logout', { method: 'POST' })

export const getMe = () => api<import('./types').JFUser>('/Users/Me')

export const getViews = (userId: string) =>
  api<QueryResult<JFItem>>(`/UserViews?userId=${encodeURIComponent(userId)}`)

export const getResume = (userId: string, limit = 14) =>
  api<QueryResult<JFItem>>(`/UserItems/Resume?userId=${encodeURIComponent(userId)}&limit=${limit}`)

export const getLatest = (userId: string, parentId: string, limit = 18) =>
  api<JFItem[]>(
    `/Items/Latest?userId=${encodeURIComponent(userId)}&parentId=${parentId}&limit=${limit}`,
  )

export const getNextUp = (userId: string, limit = 14, seriesId?: string) =>
  api<QueryResult<JFItem>>(
    `/Shows/NextUp?userId=${userId}&limit=${limit}${seriesId ? `&seriesId=${seriesId}` : ''}`,
  )

export function getItems(
  userId: string,
  params: Record<string, string | number | boolean | undefined>,
): Promise<QueryResult<JFItem>> {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== '') q.set(k, String(v))
  }
  q.set('userId', userId)
  return api<QueryResult<JFItem>>(`/Items?${q.toString()}`)
}

export const getItem = (userId: string, itemId: string) =>
  api<JFItem>(`/Items/${itemId}?userId=${encodeURIComponent(userId)}`)

export const getSeasons = (userId: string, seriesId: string) =>
  api<QueryResult<JFItem>>(`/Shows/${seriesId}/Seasons?userId=${userId}`)

export const getEpisodes = (userId: string, seriesId: string, seasonId?: string) =>
  api<QueryResult<JFItem>>(
    `/Shows/${seriesId}/Episodes?userId=${userId}${seasonId ? `&seasonId=${seasonId}` : ''}`,
  )

export const getSimilar = (userId: string, itemId: string) =>
  api<QueryResult<JFItem>>(`/Items/${itemId}/Similar?userId=${userId}`)

export const getSpecialFeatures = (userId: string, itemId: string) =>
  api<JFItem[]>(`/Items/${itemId}/SpecialFeatures?userId=${userId}`)

export function searchItems(userId: string, term: string): Promise<QueryResult<JFItem>> {
  const q = new URLSearchParams({
    searchTerm: term,
    recursive: 'true',
    includeItemTypes: 'Movie,Series,Episode',
    limit: '60',
    fields: 'Overview',
  })
  q.set('userId', userId)
  return api<QueryResult<JFItem>>(`/Items?${q.toString()}`)
}

export interface AISearchResult {
  Items: JFItem[]
  TotalRecordCount: number
  StartIndex: number
  Mode: string
}

export const searchAI = (userId: string, query: string, limit = 24) =>
  api<AISearchResult>(`/Items/AI/Search?userId=${encodeURIComponent(userId)}`, {
    method: 'POST',
    body: JSON.stringify({ query, limit }),
  })

export const reindexAISearch = () =>
  api<EmbeddingStatus>('/api/admin/ai/search/reindex', { method: 'POST' })

export const setPlayed = (userId: string, itemId: string, played: boolean) =>
  api<UserData>(`/UserPlayedItems/${itemId}?userId=${encodeURIComponent(userId)}`, {
    method: played ? 'POST' : 'DELETE',
  })

export const setFavorite = (userId: string, itemId: string, fav: boolean) =>
  api<UserData>(`/UserFavoriteItems/${itemId}?userId=${encodeURIComponent(userId)}`, {
    method: fav ? 'POST' : 'DELETE',
  })

export interface PlaybackOptions {
  startTicks?: number
  audioIndex?: number
  subtitleIndex?: number
  maxBitrate?: number
  disableDirectPlay?: boolean
}

// Codecs are probed once, at module load. Declaring only what the browser can
// decode is what lets the server remux instead of transcode; declaring a codec
// it cannot decode would hand the player an unplayable stream.
function canDecode(mime: string): boolean {
  if (typeof MediaSource !== 'undefined' && MediaSource.isTypeSupported(mime)) return true
  if (typeof document === 'undefined') return false
  return document.createElement('video').canPlayType(mime) !== ''
}

// One profile per container: a browser may decode HEVC in MP4 but not in
// Matroska, and Matroska is only usable for direct play (MediaSource has no
// Matroska demuxer), so its codecs have to be probed separately.
const MP4_VIDEO_CODECS = (() => {
  const codecs = ['h264']
  if (canDecode('video/mp4; codecs="hvc1.1.6.L93.B0"')) codecs.push('hevc')
  if (canDecode('video/mp4; codecs="av01.0.05M.08"')) codecs.push('av1')
  if (canDecode('video/mp4; codecs="vp09.00.10.08"')) codecs.push('vp9')
  return codecs.join(',')
})()

const MP4_AUDIO_CODECS = (() => {
  const codecs = ['aac']
  const add = (name: string, mime: string) => {
    if (canDecode(mime)) codecs.push(name)
  }
  add('mp3', 'audio/mp4; codecs="mp3"')
  add('ac3', 'audio/mp4; codecs="ac-3"')
  add('eac3', 'audio/mp4; codecs="ec-3"')
  add('flac', 'audio/mp4; codecs="flac"')
  add('opus', 'audio/mp4; codecs="opus"')
  return codecs.join(',')
})()

const WEBM_VIDEO_CODECS = (() => {
  const codecs: string[] = []
  if (canDecode('video/webm; codecs="vp8"')) codecs.push('vp8')
  if (canDecode('video/webm; codecs="vp09.00.10.08"')) codecs.push('vp9')
  if (canDecode('video/webm; codecs="av01.0.05M.08"')) codecs.push('av1')
  return codecs.join(',')
})()

const WEBM_AUDIO_CODECS = (() => {
  const codecs: string[] = []
  if (canDecode('audio/webm; codecs="opus"')) codecs.push('opus')
  if (canDecode('audio/webm; codecs="vorbis"')) codecs.push('vorbis')
  return codecs.join(',')
})()

// Chrome/Chromium and Firefox 145+ play Matroska through the media element but
// not through MediaSource, so canPlayType is the only useful probe here.
const canPlayMkv = (codecs: string) => canDecode(`video/x-matroska; codecs="${codecs}"`)

const MKV_VIDEO_CODECS = (() => {
  if (!canPlayMkv('avc1.42E01E')) return ''
  const codecs = ['h264']
  if (canPlayMkv('hvc1.1.6.L93.B0')) codecs.push('hevc')
  if (canPlayMkv('av01.0.05M.08')) codecs.push('av1')
  if (canPlayMkv('vp09.00.10.08')) codecs.push('vp9')
  if (canPlayMkv('vp8')) codecs.push('vp8')
  return codecs.join(',')
})()

const MKV_AUDIO_CODECS = (() => {
  if (!MKV_VIDEO_CODECS) return ''
  const codecs: string[] = []
  const add = (name: string, codec: string) => {
    if (canPlayMkv(`avc1.42E01E, ${codec}`)) codecs.push(name)
  }
  add('aac', 'mp4a.40.2')
  add('mp3', 'mp3')
  add('ac3', 'ac-3')
  add('eac3', 'ec-3')
  add('flac', 'flac')
  add('opus', 'opus')
  add('vorbis', 'vorbis')
  return codecs.join(',')
})()

const DIRECT_PLAY_PROFILES = [
  {
    Container: 'mp4,m4v',
    Type: 'Video',
    VideoCodec: MP4_VIDEO_CODECS,
    AudioCodec: MP4_AUDIO_CODECS,
  },
  ...(WEBM_VIDEO_CODECS && WEBM_AUDIO_CODECS
    ? [
        {
          Container: 'webm',
          Type: 'Video',
          VideoCodec: WEBM_VIDEO_CODECS,
          AudioCodec: WEBM_AUDIO_CODECS,
        },
      ]
    : []),
  ...(MKV_VIDEO_CODECS && MKV_AUDIO_CODECS
    ? [
        {
          Container: 'mkv',
          Type: 'Video',
          VideoCodec: MKV_VIDEO_CODECS,
          AudioCodec: MKV_AUDIO_CODECS,
        },
      ]
    : []),
]

export function getPlaybackInfo(itemId: string, userId: string, opts: PlaybackOptions = {}) {
  const maxBitrate = opts.maxBitrate && opts.maxBitrate > 0 ? opts.maxBitrate : 120_000_000
  const body = {
    UserId: userId,
    StartTimeTicks: opts.startTicks || 0,
    AudioStreamIndex: opts.audioIndex && opts.audioIndex > 0 ? opts.audioIndex : undefined,
    SubtitleStreamIndex: opts.subtitleIndex,
    MaxStreamingBitrate: maxBitrate,
    EnableDirectPlay: !opts.disableDirectPlay,
    EnableDirectStream: true,
    EnableTranscoding: true,
    DeviceProfile: {
      MaxStreamingBitrate: maxBitrate,
      DirectPlayProfiles: DIRECT_PLAY_PROFILES,
      TranscodingProfiles: [
        {
          // The server packages every HLS stream as fragmented MP4.
          Container: 'mp4',
          Type: 'Video',
          VideoCodec: 'h264',
          AudioCodec: 'aac',
          Protocol: 'hls',
          Context: 'Streaming',
          MaxAudioChannels: '2',
        },
      ],
      SubtitleProfiles: [{ Format: 'vtt', Method: 'External' }],
    },
  }
  return api<PlaybackInfo>(`/Items/${itemId}/PlaybackInfo`, {
    method: 'POST',
    body: JSON.stringify(body),
  })
}

// MediaSourceInfo has no DirectStreamUrl in Jellyfin 12, so clients build the
// static stream address themselves. The token goes in the query string because
// a <video> element cannot attach the Authorization header.
export function directStreamUrl(itemId: string, mediaSourceId?: string): string {
  const params = new URLSearchParams({ static: 'true' })
  if (mediaSourceId) params.set('mediaSourceId', mediaSourceId)
  const token = getToken()
  if (token) params.set('ApiKey', token)
  return `/Videos/${itemId}/stream?${params.toString()}`
}

export interface PlaybackReport {
  ItemId: string
  MediaSourceId?: string
  PlaySessionId?: string
  PositionTicks: number
  IsPaused: boolean
  IsMuted?: boolean
  PlayMethod?: string
  VolumeLevel?: number
}

export function reportStart(report: PlaybackReport) {
  return api<void>('/Sessions/Playing', { method: 'POST', body: JSON.stringify(report) }, getToken())
}

export function reportProgress(report: PlaybackReport) {
  return api<void>(
    '/Sessions/Playing/Progress',
    { method: 'POST', body: JSON.stringify(report) },
    getToken(),
  )
}

export function reportStopped(report: PlaybackReport) {
  return api<void>(
    '/Sessions/Playing/Stopped',
    { method: 'POST', body: JSON.stringify(report) },
    getToken(),
  )
}

export function imageUrl(
  id: string,
  kind: 'Primary' | 'Backdrop' | 'Thumb' | 'Logo' = 'Primary',
  width = 500,
  tag?: string,
) {
  // Images are readable without a token, so the URL carries only the image
  // version: a cached poster must not survive a metadata refresh.
  const params = new URLSearchParams({ maxWidth: String(width) })
  if (tag) params.set('tag', tag)
  return `/Items/${id}/Images/${kind}?${params.toString()}`
}

export const getScanStatus = () => api<ScanStatus>('/api/app/scan')
export const getSessions = () => api<DeviceSession[]>('/api/app/sessions')
export const revokeSession = (id: string) =>
  api<void>(`/api/app/sessions/${encodeURIComponent(id)}`, { method: 'DELETE' })
export const getAdminOverview = () => api<AdminOverview>('/api/admin/overview')
export const triggerScan = (full = false) =>
  api<{ scanning: boolean; full?: boolean }>(
    `/api/admin/scan${full ? '?full=true' : ''}`,
    { method: 'POST' },
  )

export const addLibrary = (name: string, type: string, paths: string[]) =>
  api<{ id: string }>('/api/admin/libraries', {
    method: 'POST',
    body: JSON.stringify({ name, type, paths }),
  })

export const removeLibrary = (id: string) =>
  api<void>(`/api/admin/libraries/${id}`, { method: 'DELETE' })

export interface UnmatchedItem {
  id: string
  name: string
  type: string
  year?: number
}

export interface MetadataCandidate {
  id: number
  type: string
  title: string
  year: number
  overview: string
  poster?: string
}

export const getAIModels = (baseUrl: string, apiKey: string) =>
  api<{ models: string[] }>(
    `/api/admin/ai/models?baseUrl=${encodeURIComponent(baseUrl)}&apiKey=${encodeURIComponent(apiKey)}`,
  )

export const generateAILists = () =>
  api<{ lists: Array<{ title: string; itemIds: string[] }> }>('/api/admin/ai/lists', {
    method: 'POST',
  })

export const getAILists = (userId: string) =>
  api<Array<{ title: string; items: JFItem[] }>>(`/Items/AI/Lists?userId=${userId}`)

export const translateSubtitle = (itemId: string, index: number, language: string) =>
  api<{ index: number; language: string; title: string; deliveryUrl: string }>(
    `/Items/${itemId}/Subtitles/${index}/Translate?language=${encodeURIComponent(language)}`,
    { method: 'POST' },
  )

export const getUnmatchedMetadata = () =>
  api<{ items: UnmatchedItem[]; total: number }>('/api/admin/metadata/unmatched')

export const searchMetadata = (query: string) =>
  api<{ results: MetadataCandidate[] }>(
    `/api/admin/metadata/search?query=${encodeURIComponent(query)}`,
  )

export const matchMetadata = (itemId: string, tmdbId: number, type: string) =>
  api<{ id: string; name: string; year: number; tmdbId: number }>('/api/admin/metadata/match', {
    method: 'POST',
    body: JSON.stringify({ itemId, tmdbId, type }),
  })

export const saveServerSettings = (settings: Record<string, unknown>) =>
  api<Record<string, unknown>>('/api/admin/settings', {
    method: 'PUT',
    body: JSON.stringify(settings),
  })

export const changePassword = (current: string, next: string) =>
  api<void>('/api/app/password', {
    method: 'POST',
    body: JSON.stringify({ current, new: next }),
  })

export const createUser = (name: string, password: string, admin: boolean) =>
  api<AdminUser>('/api/admin/users', {
    method: 'POST',
    body: JSON.stringify({ name, password, admin }),
  })

export const updateUser = (
  id: string,
  payload: {
    password?: string
    isAdmin?: boolean
    allowedLibraries?: string[]
    allowTranscode?: boolean
    allowRemux?: boolean
  },
) => api<AdminUser>(`/api/admin/users/${id}`, { method: 'PUT', body: JSON.stringify(payload) })

export const deleteUser = (id: string) =>
  api<void>(`/api/admin/users/${id}`, { method: 'DELETE' })
