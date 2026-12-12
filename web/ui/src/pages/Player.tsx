import { t } from '../lib/i18n'
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import { useNavigate, useParams, useSearchParams } from 'react-router'
import Hls from 'hls.js'
import {
  authorizationHeader,
  directStreamUrl,
  getConfig,
  getEpisodes,
  getItem,
  getPlaybackInfo,
  getToken,
  imageUrl,
  setPlayed,
  translateSubtitle,
} from '../lib/api'
import { useAuth } from '../lib/auth'
import { usePrefs } from '../lib/prefs'
import type { JFItem, MediaSource, MediaStream } from '../lib/types'
import {
  episodeCode,
  formatTime,
  secondsToTicks,
} from '../lib/format'
import { Spinner } from '../components/Media'
import {
  IconAudio,
  IconBack,
  IconCheck,
  IconClose,
  IconExitFullscreen,
  IconFullscreen,
  IconMute,
  IconNext,
  IconPause,
  IconPlay,
  IconSettings,
  IconSubtitles,
  IconVolume,
} from '../components/Icons'

type Menu = 'subs' | 'audio' | 'quality' | 'speed' | 'settings' | null
type Mode = 'direct' | 'hls'

interface PlaybackStats {
  width: number
  height: number
  dropped: number
  total: number
  buffer: number
  level: string
  bandwidth: number
  rate: number
}

interface AudioTrackList {
  length: number
  [index: number]: { enabled: boolean }
}

interface Cue {
  start: number
  end: number
  text: string
  line?: number
  lineNumber?: number
  lineAlign?: 'start' | 'center' | 'end'
  position?: number
  size?: number
  align?: 'start' | 'center' | 'end'
}

function parseVTT(input: string): Cue[] {
  const normalized = input.replace(/\r\n/g, '\n').replace(/^\uFEFF/, '')
  const blocks = normalized.split(/\n{2,}/)
  const cues: Cue[] = []
  for (const block of blocks) {
    const lines = block.split('\n')
    const timingIndex = lines.findIndex((l) => l.includes('-->'))
    if (timingIndex < 0) continue
    const [from, toRaw = ''] = lines[timingIndex].split('-->')
    const toParts = toRaw.trim().split(/\s+/)
    const to = toParts[0] || ''
    const settings: Record<string, string> = {}
    for (const part of toParts.slice(1)) {
      const comma = part.indexOf(':')
      if (comma > 0) settings[part.slice(0, comma)] = part.slice(comma + 1)
    }
    const parse = (v: string) => {
      const m = v.trim().match(/(?:(\d+):)?(\d{1,2}):(\d{2})[.,](\d{1,3})/)
      if (!m) return 0
      const h = Number(m[1] || 0)
      const min = Number(m[2])
      const sec = Number(m[3])
      const ms = Number(m[4].padEnd(3, '0'))
      return h * 3600 + min * 60 + sec + ms / 1000
    }
    const text = lines
      .slice(timingIndex + 1)
      .join('\n')
      .replace(/<[^>]+>/g, '')
      .replace(/&amp;/g, '&')
      .replace(/&lt;/g, '<')
      .replace(/&gt;/g, '>')
      .replace(/&nbsp;/g, ' ')
      .trim()
    if (!text) continue
    const cue: Cue = { start: parse(from), end: parse(to), text }
    // WebVTT puts line alignment after a comma (line:10%,start). A bare
    // integer is a line number, not a percentage.
    const [lineValue, lineAlignValue] = (settings.line || '').split(',')
    const lineRaw = lineValue?.trim() ?? ''
    const position = Number.parseFloat(settings.position)
    if (lineRaw.endsWith('%')) {
      const line = Number.parseFloat(lineRaw)
      if (Number.isFinite(line)) cue.line = line
    } else if (/^-?\d+$/.test(lineRaw)) {
      const lineNumber = Number.parseInt(lineRaw, 10)
      if (Number.isFinite(lineNumber)) cue.lineNumber = lineNumber
    }
    if (Number.isFinite(position)) cue.position = position
    const size = Number.parseFloat(settings.size)
    if (Number.isFinite(size)) cue.size = Math.min(100, Math.max(0, size))
    if (settings.align === 'start' || settings.align === 'center' || settings.align === 'end') {
      cue.align = settings.align
    }
    const lineAlign = lineAlignValue?.trim()
    if (lineAlign === 'start' || lineAlign === 'center' || lineAlign === 'end') {
      cue.lineAlign = lineAlign
    }
    cues.push(cue)
  }
  return cues
}

function cueTextStyle(prefs: ReturnType<typeof usePrefs>['prefs']): CSSProperties {
  return {
    color: prefs.cueColor,
    background: `rgba(0,0,0,${prefs.cueBg})`,
    textShadow: prefs.cueOutline
      ? '0 1px 2px #000, 0 2px 12px rgba(0,0,0,.95), 0 0 2px #000'
      : 'none',
    fontSize: `clamp(15px, calc(1.15vw * ${prefs.cueScale} + 9px), 38px)`,
  }
}

// Cue settings come from the ASS converter, which maps \an / \pos and the
// style margins onto line / position / align.
function cuePositionStyle(cue: Cue): CSSProperties {
  const align = cue.align ?? 'center'
  // An omitted position follows the text alignment: start=0%, end=100%.
  const x = cue.position ?? (align === 'start' ? 0 : align === 'end' ? 100 : 50)
  const tx = align === 'start' ? '0' : align === 'end' ? '-100%' : '-50%'
  const textAlign = align === 'start' ? 'left' : align === 'end' ? 'right' : 'center'
  const sizeStyle = cue.size !== undefined ? { width: `${cue.size}%`, maxWidth: `${cue.size}%` } : {}

  if (cue.lineNumber !== undefined) {
    const lines = Math.abs(cue.lineNumber)
    if (cue.lineNumber < 0) {
      // Negative line numbers count up from the bottom; -1 is the last line.
      return {
        left: `${x}%`,
        top: 'auto',
        bottom: `calc(${Math.max(lines - 1, 0)} * 1.45em)`,
        transform: `translateX(${tx})`,
        textAlign,
        ...sizeStyle,
      }
    }
    const lineAlign = cue.lineAlign ?? 'start'
    const ty = lineAlign === 'start' ? '0' : lineAlign === 'end' ? '-100%' : '-50%'
    return {
      left: `${x}%`,
      top: `calc(${lines} * 1.45em)`,
      bottom: 'auto',
      transform: `translate(${tx}, ${ty})`,
      textAlign,
      ...sizeStyle,
    }
  }

  const y = cue.line ?? 88
  const lineAlign = cue.lineAlign ?? 'start'
  const ty = lineAlign === 'start' ? '0' : lineAlign === 'end' ? '-100%' : '-50%'
  return {
    left: `${x}%`,
    top: `${y}%`,
    bottom: 'auto',
    transform: `translate(${tx}, ${ty})`,
    textAlign,
    ...sizeStyle,
  }
}

const QUALITIES = [
  { value: 0, label: 'Auto' },
  { value: 2, label: '2 Mbps' },
  { value: 4, label: '4 Mbps' },
  { value: 8, label: '8 Mbps' },
  { value: 12, label: '12 Mbps' },
  { value: 20, label: '20 Mbps' },
  { value: 40, label: '40 Mbps' },
]

const RATES = [0.5, 0.75, 1, 1.25, 1.5, 2]

function langMatch(code?: string, pref?: string): boolean {
  if (!code || !pref) return false
  const c = code.toLowerCase()
  const p = pref.toLowerCase()
  return c === p || c.startsWith(p + '-') || p.startsWith(c + '-')
}

function pickAudio(streams: MediaStream[], pref: string): number {
  const audio = streams.filter((s) => s.Type === 'Audio')
  if (!audio.length) return 1
  if (pref !== 'auto') {
    const found = audio.find((s) => langMatch(s.Language, pref))
    if (found) return found.Index
  }
  return audio[0].Index
}

function chooseSubtitle(
  subs: MediaStream[],
  audioLang: string | undefined,
  mode: 'off' | 'auto' | 'always',
  lang: string,
): number | null {
  if (mode === 'off' || subs.length === 0) return null
  if (lang !== 'auto') {
    const found = subs.find((s) => langMatch(s.Language, lang))
    if (found) return found.Index
    if (mode === 'always') return subs[0].Index
    return null
  }
  if (mode === 'always') return subs[0].Index
  const forced = subs.find((s) => s.IsForced)
  if (forced) return forced.Index
  const foreign = subs.find(
    (s) => s.Language && s.Language !== 'und' && (!audioLang || !langMatch(s.Language, audioLang)),
  )
  return foreign ? foreign.Index : null
}

function absolutePosition(video: HTMLVideoElement | null, mode: Mode, offset: number): number {
  if (!video) return 0
  return mode === 'hls' ? offset + video.currentTime : video.currentTime
}

// streamStartTicks is the position the server started the stream at. Remux
// sessions always start at the beginning, transcode sessions at the requested
// position, so the player has to know which one it got.
function streamStartTicks(url?: string): number {
  if (!url) return 0
  const query = url.split('?')[1]
  if (!query) return 0
  const value = Number(new URLSearchParams(query).get('StartTimeTicks') || 0)
  return Number.isFinite(value) && value > 0 ? value : 0
}

function formatMbps(bps?: number): string {
  return bps && bps > 0 ? `${(bps / 1_000_000).toFixed(1)} Mbps` : '—'
}

function setNativeAudio(video: HTMLVideoElement | null, index: number): boolean {
  const tracks = (video as (HTMLVideoElement & { audioTracks?: AudioTrackList }) | null)?.audioTracks
  if (!tracks || tracks.length < 2 || !tracks[index - 1]) return false
  for (let i = 0; i < tracks.length; i++) tracks[i].enabled = i === index - 1
  return true
}

export function PlayerPage() {
  const { id = '' } = useParams()
  const [searchParams] = useSearchParams()
  const navigate = useNavigate()
  const { session, isAdmin } = useAuth()
  const { prefs, update } = usePrefs()

  const [item, setItem] = useState<JFItem | null>(null)
  const [source, setSource] = useState<MediaSource | null>(null)
  const [sessionId, setSessionId] = useState('')
  const [mode, setMode] = useState<Mode>('direct')
  const [offset, setOffset] = useState(0)
  const [reload, setReload] = useState(0)
  const [audioIndex, setAudioIndex] = useState(1)
  const [subChoice, setSubChoice] = useState<'auto' | 'off' | number>('auto')
  const [rate, setRate] = useState(() => {
    const stored = Number(localStorage.getItem('nuvio.rate') || 1)
    return RATES.includes(stored) ? stored : 1
  })
  const [menu, setMenu] = useState<Menu>(null)
  const [playing, setPlaying] = useState(false)
  const [current, setCurrent] = useState(0)
  const [duration, setDuration] = useState(0)
  const [buffered, setBuffered] = useState<{ start: number; end: number }[]>([])
  const [cues, setCues] = useState<Cue[]>([])
  const [videoBox, setVideoBox] = useState<{ left: number; top: number; width: number; height: number } | null>(null)
  const [subDelay, setSubDelay] = useState(0)
  const [extraSubs, setExtraSubs] = useState<MediaStream[]>([])
  const [translating, setTranslating] = useState(false)
  const [aiReady, setAIReady] = useState(false)
  const [aiTargetLang, setAITargetLang] = useState('zh-CN')
  const [volume, setVolume] = useState(() => Number(localStorage.getItem('nuvio.volume') || 0.9))
  const [muted, setMuted] = useState(false)
  const [fullscreen, setFullscreen] = useState(false)
  const [loadingMeta, setLoadingMeta] = useState(true)
  const [playbackLoading, setPlaybackLoading] = useState(false)
  const [buffering, setBuffering] = useState(false)
  const [needsGesture, setNeedsGesture] = useState(false)
  const [error, setError] = useState('')
  const [subtitleError, setSubtitleError] = useState('')
  const [ended, setEnded] = useState(false)
  const [nextEpisode, setNextEpisode] = useState<JFItem | null>(null)
  const [countdown, setCountdown] = useState(0)
  const [controls, setControls] = useState(true)
  const [dragging, setDragging] = useState(false)
  const [seekPreview, setSeekPreview] = useState(0)
  // Transient feedback shown after a double-tap seek on touch.
  const [seekFx, setSeekFx] = useState<{ side: 'left' | 'right'; delta: number; n: number } | null>(null)
  const seekFxTimer = useRef(0)
  const seekFxAt = useRef(0)
  const [stats, setStats] = useState<PlaybackStats>({
    width: 0,
    height: 0,
    dropped: 0,
    total: 0,
    buffer: 0,
    level: '',
    bandwidth: 0,
    rate: 1,
  })

  const videoRef = useRef<HTMLVideoElement>(null)
  const containerRef = useRef<HTMLDivElement>(null)

  // Direct playback is attempted even when the browser did not declare the
  // format, because some players decode more than they advertise. When that
  // fails there is often no transcoder to fall back to, so say so instead of
  // leaving a black screen.
  const directErrorText = () =>
    !source || source.SupportsTranscoding
      ? t("This format cannot play in your browser. Lower the bitrate in Settings or install ffmpeg on the server.")
      : t("This file cannot play in your browser directly, and transcoding is unavailable (disabled on the server or not allowed for this account). Enable transcoding to watch it.")
  const hlsRef = useRef<Hls | null>(null)
  const hideTimer = useRef(0)
  // Tap handling: mouse and touch use different single/double semantics, so a
  // tap is held briefly before deciding single vs double and which zone fired.
  const tapStart = useRef<{ x: number; y: number; t: number; touch: boolean } | null>(null)
  const pendingTap = useRef<{ x: number; t: number; touch: boolean } | null>(null)
  const tapTimer = useRef(0)
  const startedRef = useRef(false)
  const stateRef = useRef({
    item: null as JFItem | null,
    source: null as MediaSource | null,
    sessionId: '',
    mode: 'direct' as Mode,
    offset: 0,
    audioIndex: 1,
    duration: 0,
    dragging: false,
  })
  const requestRef = useRef({ start: 0, audio: 1, bitrate: 0, disableDirectPlay: false })
  const directFallbackRef = useRef(false)

  useEffect(() => {
    stateRef.current = { item, source, sessionId, mode, offset, audioIndex, duration, dragging }
  }, [item, source, sessionId, mode, offset, audioIndex, duration, dragging])

  // A browser can advertise a container and still fail on an unusual codec or
  // profile. Retry once through the server instead of leaving a black screen.
  const retryDirectAsHls = (reason: 'error' | 'stall') => {
    const s = stateRef.current
    if (s.mode !== 'direct' || directFallbackRef.current || !s.source?.TranscodingUrl) return false
    // hlsRef / an m3u8 source means the HLS path is already active, even if
    // stateRef has not caught up with the latest render yet.
    if (hlsRef.current || (videoRef.current?.currentSrc || '').includes('.m3u8')) return false
    if (reason === 'error') {
      const code = videoRef.current?.error?.code
      // 3 = MEDIA_ERR_DECODE, 4 = MEDIA_ERR_SRC_NOT_SUPPORTED. Chrome also
      // reports 4 when the request never completed, so only blame the format
      // when the server actually returned the media.
      if (code !== 3 && code !== 4) return false
      const src = videoRef.current?.currentSrc
      const entry = src
        ? (performance.getEntriesByName(src, 'resource').pop() as
            | (PerformanceResourceTiming & { responseStatus?: number })
            | undefined)
        : undefined
      const status = entry?.responseStatus
      if (status === 0 || (status !== undefined && status >= 400)) return false
    }
    directFallbackRef.current = true
    const pos = absolutePosition(videoRef.current, s.mode, s.offset)
    if (startedRef.current) sendReport('/Sessions/Playing/Stopped', s, true)
    startedRef.current = false
    videoRef.current?.pause()
    requestRef.current = {
      start: secondsToTicks(Math.max(0, pos)),
      audio: s.audioIndex,
      bitrate: (prefs.maxBitrateMbps || 0) * 1_000_000,
      disableDirectPlay: true,
    }
    setOffset(pos)
    setCurrent(pos)
    setPlaybackLoading(true)
    setBuffering(false)
    setError('')
    setReload((n) => n + 1)
    return true
  }

  // VTT positions are percentages of the source frame. The video is letterboxed
  // with object-fit: contain, so anchor the subtitle layer to the visible frame
  // instead of the player container; otherwise every positioned cue drifts.
  useEffect(() => {
    const video = videoRef.current
    const container = containerRef.current
    if (!video || !container) return

    const update = () => {
      const vw = video.videoWidth
      const vh = video.videoHeight
      const cw = container.clientWidth
      const ch = container.clientHeight
      if (!vw || !vh || !cw || !ch) {
        setVideoBox(null)
        return
      }
      const scale = Math.min(cw / vw, ch / vh)
      const width = vw * scale
      const height = vh * scale
      setVideoBox({ left: (cw - width) / 2, top: (ch - height) / 2, width, height })
    }

    update()
    video.addEventListener('loadedmetadata', update)
    video.addEventListener('resize', update)
    window.addEventListener('resize', update)
    const observer = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(update)
    observer?.observe(container)
    return () => {
      video.removeEventListener('loadedmetadata', update)
      video.removeEventListener('resize', update)
      window.removeEventListener('resize', update)
      observer?.disconnect()
    }
  }, [loadingMeta, item])

  const streams = useMemo(() => source?.MediaStreams || item?.MediaSources?.[0]?.MediaStreams || [], [source, item])
  const subtitleStreams = useMemo(() => {
    // Bitmap subtitles (PGS/DVD) have no text to render in the custom player.
    const base = streams.filter((s) => s.Type === 'Subtitle' && s.IsTextSubtitleStream !== false)
    if (!extraSubs.length) return base
    return [...base, ...extraSubs.filter((e) => !base.some((b) => b.Index === e.Index))]
  }, [streams, extraSubs])
  const audioStreams = useMemo(() => streams.filter((s) => s.Type === 'Audio'), [streams])
  const videoStream = useMemo(() => streams.find((s) => s.Type === 'Video'), [streams])
  const activeAudio = audioStreams.find((a) => a.Index === audioIndex)
  const autoSubtitle = useMemo(
    () => chooseSubtitle(subtitleStreams, activeAudio?.Language, prefs.subtitleMode, prefs.subtitleLang),
    [subtitleStreams, activeAudio, prefs.subtitleMode, prefs.subtitleLang],
  )
  const activeSubtitle: number | null =
    subChoice === 'auto' ? autoSubtitle : subChoice === 'off' ? null : subChoice
  const activeSubtitleStream = subtitleStreams.find((s) => s.Index === activeSubtitle)
  // AI translations are generated at index 9000+ and need no retranslation.
  const activeSubtitleIsAI = (activeSubtitleStream?.Index ?? -1) >= 9000
  const videoDetails = [
    videoStream?.Codec ? videoStream.Codec.toUpperCase() : '',
    videoStream?.Profile || '',
    videoStream?.RealFrameRate
      ? `${videoStream.RealFrameRate.toFixed(2)} fps`
      : videoStream?.AverageFrameRate
        ? `${videoStream.AverageFrameRate.toFixed(2)} fps`
        : '',
    videoStream?.BitRate ? formatMbps(videoStream.BitRate) : '',
  ]
    .filter(Boolean)
    .join(' · ')

  // The transcode target the server actually encodes to; the source streams
  // above describe the original file, not the HLS output the client plays.
  const transcodeParams = useMemo(() => {
    if (mode !== 'hls' || !source?.TranscodingUrl) return null
    const q = new URLSearchParams(source.TranscodingUrl.split('?')[1] || '')
    const num = (key: string) => {
      const n = Number(q.get(key))
      return Number.isFinite(n) && n > 0 ? n : 0
    }
    return {
      videoCodec: (q.get('VideoCodec') || '').toUpperCase(),
      audioCodec: (q.get('AudioCodec') || '').toUpperCase(),
      width: num('Width'),
      height: num('Height'),
      bitrate: num('MaxStreamingBitrate'),
      remux: q.get('Remux') === '1',
      audioCopy: q.get('AudioCopy') === '1',
    }
  }, [mode, source?.TranscodingUrl])

  // Why the server could not hand the file over untouched. The reasons use
  // Jellyfin's TranscodeReason names; direct play disabled in settings is a
  // client-only decision, so it is added here.
  const transcodeReasons = useMemo(() => {
    if (mode !== 'hls') return []
    const reasons = [...(source?.TranscodeReasons || [])]
    if (!prefs.directPlay && !reasons.includes('DirectPlayDisabled')) reasons.unshift('DirectPlayDisabled')
    return [...new Set(reasons)]
  }, [mode, source?.TranscodeReasons, prefs.directPlay])

  useEffect(() => {
    const url = activeSubtitleStream?.DeliveryUrl
    if (!url) {
      setCues([])
      return
    }
    // The player draws cues itself, so ask the server for WebVTT even when the
    // track is delivered as native ASS for libass based clients.
    const fetchUrl = url.replace(/Stream\.(ass|ssa)(\?|$)/i, 'Stream.vtt$2')
    let alive = true
    const controller = new AbortController()
    fetch(fetchUrl, { signal: controller.signal })
      .then((res) => (res.ok ? res.text() : ''))
      .then((text) => {
        if (alive) setCues(parseVTT(text))
      })
      .catch(() => {
        if (alive) setCues([])
      })
    return () => {
      alive = false
      controller.abort()
    }
  }, [activeSubtitleStream?.DeliveryUrl])

  // Subtitle timing belongs to the track, not to the playback session: a
  // sidecar written for another release runs off by a fixed amount on every
  // episode, so the correction is remembered per item.
  useEffect(() => {
    const saved = Number(localStorage.getItem(`nuvio.subdelay.${item?.Id || ''}`) || 0)
    setSubDelay(Number.isFinite(saved) ? Math.max(-30, Math.min(30, saved)) : 0)
  }, [item?.Id])

  const applySubDelay = (next: number) => {
    const clamped = Math.round(Math.max(-30, Math.min(30, next)) * 10) / 10
    setSubDelay(clamped)
    if (!item?.Id) return
    const key = `nuvio.subdelay.${item.Id}`
    if (clamped === 0) localStorage.removeItem(key)
    else localStorage.setItem(key, String(clamped))
  }
  const adjustSubDelay = (delta: number) => applySubDelay(subDelay + delta)

  useEffect(() => {
    getConfig()
      .then((cfg) => {
        setAIReady(Boolean(cfg.ai))
        if (cfg.aiTargetLang) setAITargetLang(cfg.aiTargetLang)
      })
      .catch(() => {})
  }, [])

  // Fetch item metadata and prepare the first playback request.
  useEffect(() => {
    if (!session) return
    let alive = true
    setLoadingMeta(true)
    getItem(session.user.Id, id)
      .then((it) => {
        if (!alive) return
        setItem(it)
        const srcMeta = it.MediaSources?.[0]
        const resumeTicks = it.UserData?.PlaybackPositionTicks || 0
        const tParam = Number(searchParams.get('t') || 0)
        const total = srcMeta?.RunTimeTicks || it.RunTimeTicks || 0
        let start = tParam > 0 ? tParam * 10_000_000 : resumeTicks
        if (total && start > total * 0.96) start = 0
        const audio = pickAudio(srcMeta?.MediaStreams || [], prefs.audioLang)
        setAudioIndex(audio)
        setSubChoice('auto')
        setSubtitleError('')
        setEnded(false)
        setNextEpisode(null)
        startedRef.current = false
        directFallbackRef.current = false
        requestRef.current = { start, audio, bitrate: (prefs.maxBitrateMbps || 0) * 1_000_000, disableDirectPlay: false }
        startedRef.current = false
        setReload((n) => n + 1)
      })
      .catch((err) => {
        if (alive) setError(err instanceof Error ? err.message : t("Could not load the video"))
      })
      .finally(() => {
        if (alive) setLoadingMeta(false)
      })
    return () => {
      alive = false
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, session, searchParams])

  // Fetch playback info whenever a reload is requested (quality / audio / seek).
  useEffect(() => {
    if (!item || !session || reload === 0) return
    let alive = true
    const req = requestRef.current
    setPlaybackLoading(true)
    setError('')
    getPlaybackInfo(item.Id, session.user.Id, {
      startTicks: req.start,
      audioIndex: req.audio > 1 ? req.audio : undefined,
      maxBitrate: req.bitrate,
      disableDirectPlay: req.disableDirectPlay,
    })
      .then((info) => {
        if (!alive) return
        const src = info.MediaSources?.[0]
        if (!src) {
          setError(t("The server returned no playable media source"))
          return
        }
        startedRef.current = false
        setSource(src)
        setSessionId(info.PlaySessionId)
        const directPlay = !!(prefs.directPlay && src.SupportsDirectPlay)
        const useHls = !!src.TranscodingUrl && !directPlay
        setOffset((useHls ? streamStartTicks(src.TranscodingUrl) : req.start) / 10_000_000)
        setDuration(
          ((src.RunTimeTicks || item.MediaSources?.[0]?.RunTimeTicks || 0) / 10_000_000) || 0,
        )
        setCurrent(req.start / 10_000_000)
        setEnded(false)
      })
      .catch((err) => {
        if (alive) {
          setError(err instanceof Error ? err.message : t("Could not get a playback URL"))
          setPlaybackLoading(false)
        }
      })
    return () => {
      alive = false
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [reload, item?.Id])

  // Attach the selected media source to the <video> element.
  useEffect(() => {
    const video = videoRef.current
    if (!video || !source) return
    let disposed = false
    let stallWatchdog = 0
    setEnded(false)
    setNeedsGesture(false)
    setExtraSubs([])
    setBuffering(true)
    setPlaybackLoading(true)
    setBuffered([])

    if (hlsRef.current) {
      hlsRef.current.destroy()
      hlsRef.current = null
    }
    video.pause()
    video.removeAttribute('src')
    video.load()

    const useHls =
      !!source.TranscodingUrl && !(prefs.directPlay && source.SupportsDirectPlay)
    setMode(useHls ? 'hls' : 'direct')

    const onReady = () => {
      if (disposed) return
      const start = () => {
        if (disposed) return
        setPlaybackLoading(false)
        setBuffering(false)
        const p = video.play()
        if (p) p.catch(() => setNeedsGesture(true))
      }
      // A copy session starts a little before the requested position. Wait for
      // the playlist to cover it instead of playing from the earlier keyframe,
      // which would put the picture and the subtitle clock out of step.
      const target = requestRef.current.start / 10_000_000 - streamStartTicks(source.TranscodingUrl) / 10_000_000
      if (!useHls || target <= 0.5) {
        start()
        return
      }
      const jump = () => {
        if (disposed) return
        if ((video.duration || 0) >= target + 0.5) {
          video.currentTime = target
          start()
          return
        }
        window.setTimeout(jump, 300)
      }
      setBuffering(true)
      if (video.readyState >= 1) jump()
      else video.addEventListener('loadedmetadata', jump, { once: true })
    }

    if (useHls && source.TranscodingUrl && Hls.isSupported()) {
      const hls = new Hls({
        enableWorker: true,
        lowLatencyMode: false,
        maxBufferLength: 24,
        backBufferLength: 30,
      })
      hlsRef.current = hls
      hls.loadSource(source.TranscodingUrl)
      hls.attachMedia(video)
      hls.on(Hls.Events.MANIFEST_PARSED, onReady)
      hls.on(Hls.Events.ERROR, (_evt, data) => {
        if (!data.fatal) return
        setPlaybackLoading(false)
        setBuffering(false)
        if (data.type === Hls.ErrorTypes.NETWORK_ERROR) {
          setError(t("Could not connect to the transcoded stream. ffmpeg may be missing or the video cannot be converted."))
        } else {
          setError(t("Playback of the transcoded stream failed. Retry or change the bitrate."))
        }
      })
    } else if (useHls && source.TranscodingUrl) {
      video.src = source.TranscodingUrl
      video.addEventListener('loadedmetadata', onReady, { once: true })
    } else if (item && source.SupportsDirectPlay) {
      video.src = directStreamUrl(item.Id, source.Id)
      const start = requestRef.current.start / 10_000_000
      const onMeta = () => {
        window.clearTimeout(stallWatchdog)
        if (disposed) return
        if (start > 0 && Number.isFinite(video.duration)) {
          video.currentTime = Math.min(start, Math.max(0, video.duration - 1))
        }
        setPlaybackLoading(false)
        setBuffering(false)
        const p = video.play()
        if (p) p.catch(() => setNeedsGesture(true))
      }
      // Some browsers fail silently on a container they cannot demux: no
      // error event and no metadata, just a black screen. Fall back to HLS
      // first, then report it if that is not possible.
      stallWatchdog = window.setTimeout(() => {
        if (disposed || video.readyState >= 1) return
        if (retryDirectAsHls('stall')) return
        setPlaybackLoading(false)
        setBuffering(false)
        setError(directErrorText())
      }, 15_000)
      video.addEventListener('loadedmetadata', onMeta, { once: true })
    } else {
      setError(t("This item has no media source"))
      setPlaybackLoading(false)
    }

    return () => {
      disposed = true
      window.clearTimeout(stallWatchdog)
      if (hlsRef.current) {
        hlsRef.current.destroy()
        hlsRef.current = null
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [source])

  // Media element events.
  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    let disposed = false

    const updateBuffered = () => {
      const ranges: { start: number; end: number }[] = []
      for (let i = 0; i < video.buffered.length; i++) {
        ranges.push({ start: video.buffered.start(i), end: video.buffered.end(i) })
      }
      setBuffered(ranges)
    }
    const onTime = () => {
      const s = stateRef.current
      if (!s.dragging) {
        setCurrent(absolutePosition(video, s.mode, s.offset))
      }
      if (s.mode === 'direct' && Number.isFinite(video.duration) && video.duration > 0) {
        setDuration(video.duration)
      }
      updateBuffered()
    }
    const onPlay = () => {
      setPlaying(true)
      setEnded(false)
      setNeedsGesture(false)
    }
    const onPause = () => {
      setPlaying(false)
      if (startedRef.current) reportProgress(true)
    }
    const onWaiting = () => setBuffering(true)
    let videoCheck = 0
    const onPlaying = () => {
      setBuffering(false)
      setPlaybackLoading(false)
      window.clearTimeout(videoCheck)
      if (stateRef.current.mode !== 'direct') return
      // A container that demuxes but whose video codec cannot be decoded
      // plays audio over a black frame; report it once playback starts.
      videoCheck = window.setTimeout(() => {
        if (video.videoWidth === 0) setError(directErrorText())
      }, 4000)
    }
    const onVolume = () => {
      setMuted(video.muted)
      setVolume(video.volume)
    }
    const onEnded = () => {
      setEnded(true)
      setPlaying(false)
      setControls(true)
      const s = stateRef.current
      if (s.item && s.sessionId) {
        sendReport('/Sessions/Playing/Progress', s, true)
      }
      if (s.item && session) {
        setPlayed(session.user.Id, s.item.Id, true).catch(() => {})
      }
    }
    const onLoaded = () => {
      updateBuffered()
      if (stateRef.current.mode === 'direct' && Number.isFinite(video.duration)) {
        setDuration(video.duration)
      }
    }
    const onError = () => {
      if (disposed) return
      if (retryDirectAsHls('error')) return
      setPlaybackLoading(false)
      setBuffering(false)
      setError(directErrorText())
    }

    video.addEventListener('timeupdate', onTime)
    video.addEventListener('play', onPlay)
    video.addEventListener('pause', onPause)
    video.addEventListener('waiting', onWaiting)
    video.addEventListener('playing', onPlaying)
    video.addEventListener('volumechange', onVolume)
    video.addEventListener('ended', onEnded)
    video.addEventListener('loadedmetadata', onLoaded)
    video.addEventListener('progress', updateBuffered)
    video.addEventListener('error', onError)
    return () => {
      disposed = true
      window.clearTimeout(videoCheck)
      video.removeEventListener('timeupdate', onTime)
      video.removeEventListener('play', onPlay)
      video.removeEventListener('pause', onPause)
      video.removeEventListener('waiting', onWaiting)
      video.removeEventListener('playing', onPlaying)
      video.removeEventListener('volumechange', onVolume)
      video.removeEventListener('ended', onEnded)
      video.removeEventListener('loadedmetadata', onLoaded)
      video.removeEventListener('progress', updateBuffered)
      video.removeEventListener('error', onError)
    }
    // Re-bind when the <video> element mounts (it is absent while metadata loads)
    // or when a new media source is attached.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [session, item?.Id, source])

  // Volume persistence.
  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    video.volume = volume
    video.muted = muted
    localStorage.setItem('nuvio.volume', String(volume))
  }, [volume, muted, item?.Id])

  // Playback rate persistence and re-application after source switches.
  useEffect(() => {
    const video = videoRef.current
    if (video) video.playbackRate = rate
    localStorage.setItem('nuvio.rate', String(rate))
  }, [rate, source])

  // Live playback statistics for the info panel.
  useEffect(() => {
    if (menu !== 'settings') return
    const update = () => {
      const video = videoRef.current
      const hls = hlsRef.current
      let level = ''
      let bandwidth = 0
      if (hls) {
        const current = hls.currentLevel >= 0 ? hls.levels[hls.currentLevel] : undefined
        if (current?.height) level = `${current.height}p`
        bandwidth = hls.bandwidthEstimate || current?.bitrate || 0
      }
      const quality = video?.getVideoPlaybackQuality?.()
      const bufferedEnd = video?.buffered.length ? video.buffered.end(video.buffered.length - 1) : 0
      setStats({
        width: video?.videoWidth || 0,
        height: video?.videoHeight || 0,
        dropped: quality?.droppedVideoFrames || 0,
        total: quality?.totalVideoFrames || 0,
        buffer: Math.max(0, bufferedEnd - (video?.currentTime || 0)),
        level,
        bandwidth,
        rate: video?.playbackRate || 1,
      })
    }
    update()
    const timer = window.setInterval(update, 1000)
    return () => window.clearInterval(timer)
  }, [menu, source, mode])

  const wake = useCallback(() => {
    setControls(true)
    window.clearTimeout(hideTimer.current)
    if (playing && !menu) {
      hideTimer.current = window.setTimeout(() => setControls(false), 3200)
    }
  }, [playing, menu])

  useEffect(() => {
    wake()
    return () => window.clearTimeout(hideTimer.current)
  }, [wake])

  // Touch taps toggle the controls overlay instead of pausing, so a stray tap
  // on a touchscreen never interrupts playback.
  const toggleControls = () => {
    if (controls) {
      window.clearTimeout(hideTimer.current)
      setControls(false)
    } else {
      wake()
    }
  }

  useEffect(() => () => window.clearTimeout(seekFxTimer.current), [])

  // Progress reporting.
  const sendReport = (path: string, s: typeof stateRef.current, isPaused: boolean) => {
    const video = videoRef.current
    if (!video || !s.item || !s.sessionId) return
    const pos = absolutePosition(video, s.mode, s.offset)
    fetch(path, {
      method: 'POST',
      keepalive: true,
      headers: {
        'Content-Type': 'application/json',
        Authorization: authorizationHeader(getToken()),
      },
      body: JSON.stringify({
        ItemId: s.item.Id,
        MediaSourceId: s.source?.Id,
        PlaySessionId: s.sessionId,
        PositionTicks: secondsToTicks(pos),
        IsPaused: isPaused,
        IsMuted: video.muted,
        VolumeLevel: Math.round(video.volume * 100),
        PlayMethod: s.mode === 'hls' ? 'Transcode' : 'DirectPlay',
        CanSeek: true,
      }),
    }).catch(() => {})
  }

  const reportProgress = (isPaused = false) => sendReport('/Sessions/Playing/Progress', stateRef.current, isPaused)

  useEffect(() => {
    if (!playing) return
    const timer = window.setInterval(() => {
      if (!document.hidden) reportProgress(false)
    }, 10000)
    return () => window.clearInterval(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [playing])

  // Ping keeps a paused or buffering transcode alive. Progress stops while the
  // media is paused and hls.js stops requesting segments once its buffer is
  // full, so without this the server suspends the session after 90 idle
  // seconds and resuming has to restart ffmpeg.
  const pingSession = (sid: string) => {
    fetch(`/Sessions/Playing/Ping?playSessionId=${encodeURIComponent(sid)}`, {
      method: 'POST',
      keepalive: true,
      headers: { Authorization: authorizationHeader(getToken()) },
    }).catch(() => {})
  }

  useEffect(() => {
    if (!sessionId || mode !== 'hls' || playing || ended || error) return
    const timer = window.setInterval(() => pingSession(sessionId), 30000)
    return () => window.clearInterval(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId, mode, playing, ended, error])

  useEffect(() => {
    if (!playing) return
    if (startedRef.current) return
    startedRef.current = true
    sendReport('/Sessions/Playing', stateRef.current, false)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [playing, sessionId])

  useEffect(() => {
    return () => {
      if (startedRef.current) {
        sendReport('/Sessions/Playing/Stopped', stateRef.current, true)
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // Show what is playing in the tab title and the OS media controls instead of
  // leaving the app name in place for the whole session.
  useEffect(() => {
    if (!item) return
    const episode = item.Type === 'Episode'
    const code = episode ? episodeCode(item.ParentIndexNumber, item.IndexNumber) : ''
    const label = episode
      ? [item.SeriesName, code, item.Name].filter(Boolean).join(' - ')
      : item.Name + (item.ProductionYear ? ` (${item.ProductionYear})` : '')

    document.title = label || 'Nuvio'
    if ('mediaSession' in navigator && typeof MediaMetadata !== 'undefined') {
      navigator.mediaSession.metadata = new MediaMetadata({
        title: item.Name,
        artist: episode
          ? [item.SeriesName, code].filter(Boolean).join(' · ')
          : item.ProductionYear
            ? String(item.ProductionYear)
            : undefined,
        artwork: item.ImageTags?.Primary
          ? [{
              src: new URL(imageUrl(item.Id, 'Primary', 600, item.ImageTags.Primary), window.location.origin).href,
              type: 'image/jpeg',
            }]
          : [],
      })
    }

    return () => {
      document.title = 'Nuvio'
      if ('mediaSession' in navigator) navigator.mediaSession.metadata = null
    }
  }, [item])

  // Next episode lookup.
  useEffect(() => {
    if (!item || !session) return
    if (item.Type !== 'Episode' || !item.SeriesId) {
      setNextEpisode(null)
      return
    }
    let alive = true
    getEpisodes(session.user.Id, item.SeriesId)
      .then((res) => {
        if (!alive) return
        const list = res.Items || []
        const idx = list.findIndex((e) => e.Id === item.Id)
        setNextEpisode(idx >= 0 ? list[idx + 1] || null : null)
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [item, session])

  // Auto advance.
  useEffect(() => {
    if (!ended || !nextEpisode || !prefs.autoNext) return
    setCountdown(8)
    let left = 8
    const timer = window.setInterval(() => {
      left -= 1
      setCountdown(Math.max(0, left))
      if (left <= 0) {
        window.clearInterval(timer)
        navigate(`/watch/${nextEpisode.Id}`)
      }
    }, 1000)
    return () => window.clearInterval(timer)
  }, [ended, nextEpisode, prefs.autoNext, navigate])

  // Keyboard shortcuts.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement | null
      const tag = el?.tagName || ''
      if (el?.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(tag)) return
      // Space and Enter belong to the focused control; other shortcuts still work.
      if (/^(BUTTON|A)$/.test(tag) && (e.key === ' ' || e.key === 'Enter')) return
      const video = videoRef.current
      if (!video) return
      switch (e.key.toLowerCase()) {
        case ' ':
        case 'k':
          e.preventDefault()
          video.paused ? video.play().catch(() => {}) : video.pause()
          break
        case 'arrowright':
          e.preventDefault()
          stepSeek(e.shiftKey ? 60 : 10)
          break
        case 'arrowleft':
          e.preventDefault()
          stepSeek(e.shiftKey ? -60 : -10)
          break
        case 'arrowup':
          e.preventDefault()
          setVolume((v) => Math.min(1, v + 0.05))
          break
        case 'arrowdown':
          e.preventDefault()
          setVolume((v) => Math.max(0, v - 0.05))
          break
        case 'm':
          setMuted((m) => !m)
          break
        case 'f':
          toggleFullscreen()
          break
        case 'c':
          cycleSubtitles()
          break
        case '[':
          e.preventDefault()
          adjustSubDelay(-0.1)
          break
        case ']':
          e.preventDefault()
          adjustSubDelay(0.1)
          break
        case 'i':
          e.preventDefault()
          setMenu((m) => (m === 'settings' ? null : 'settings'))
          break
        case 'escape':
          if (document.fullscreenElement) document.exitFullscreen().catch(() => {})
          setMenu(null)
          break
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [subtitleStreams, activeSubtitle, duration, mode, offset, subDelay, item?.Id, cues.length])

  const currentPosition = (): number => absolutePosition(videoRef.current, stateRef.current.mode, stateRef.current.offset)

  const seek = (target: number) => {
    const s = stateRef.current
    if (!s.item) return
    const video = videoRef.current
    if (!video) return
    const total = s.duration || 0
    const clamped = Math.min(Math.max(0, target), Math.max(0, total - 0.5))
    if (s.mode === 'direct') {
      video.currentTime = clamped
      setCurrent(clamped)
      if (startedRef.current) reportProgress(true)
      return
    }
    // A remux session covers the whole file from its start, so any forward
    // seek can reuse the segments already on disk instead of asking the
    // server for a new transcoding job. A transcode only covers what has been
    // encoded so far, and waiting for it is slower than starting a new one.
    const remux = /[?&]Remux=1/.test(s.source?.TranscodingUrl || '')
    if (clamped >= s.offset && (remux || clamped <= s.offset + (video.duration || 0))) {
      video.currentTime = clamped - s.offset
      setCurrent(clamped)
      if (startedRef.current) reportProgress(true)
      return
    }
    reloadAt(clamped)
  }

  // stepSeek jumps by delta seconds and flashes the touch seek hint. Rapid
  // double-taps accumulate so the label reads +20s, +30s, and so on.
  const stepSeek = (delta: number) => {
    const base = currentPosition()
    const total = duration || 0
    const target = Math.min(Math.max(0, base + delta), Math.max(0, total - 0.5))
    seek(target)
    const side: 'left' | 'right' = delta < 0 ? 'left' : 'right'
    const now = Date.now()
    const recent = now - seekFxAt.current < 1000
    seekFxAt.current = now
    setSeekFx((prev) => ({
      side,
      delta: recent && prev?.side === side ? prev.delta + delta : delta,
      n: (prev?.n || 0) + 1,
    }))
    window.clearTimeout(seekFxTimer.current)
    seekFxTimer.current = window.setTimeout(() => setSeekFx(null), 700)
  }

  const reloadAt = (seconds: number, audio = stateRef.current.audioIndex) => {
    videoRef.current?.pause()
    if (startedRef.current) sendReport('/Sessions/Playing/Stopped', stateRef.current, true)
    startedRef.current = false
    directFallbackRef.current = false
    requestRef.current = {
      start: secondsToTicks(Math.max(0, seconds)),
      audio,
      bitrate: (prefs.maxBitrateMbps || 0) * 1_000_000,
      disableDirectPlay: false,
    }
    setOffset(seconds)
    setCurrent(seconds)
    setPlaybackLoading(true)
    setEnded(false)
    setMenu(null)
    setReload((n) => n + 1)
  }

  const changeQuality = (mbps: number) => {
    if (mbps === prefs.maxBitrateMbps) {
      setMenu(null)
      return
    }
    const s = stateRef.current
    // A cap above the source bitrate is treated as non-binding. When both the
    // current and the new cap stay above it, keep the running session and only
    // store the preference.
    const fileBitrate = source?.Bitrate || 0
    const nextTarget = mbps === 0 ? 120_000_000 : mbps * 1_000_000
    const caps = (target: number) => fileBitrate > 0 && target > 0 && fileBitrate * 10 <= target * 11
    const keepDirect = s.mode === 'direct' && (mbps === 0 || caps(nextTarget))
    const keepHls =
      s.mode === 'hls' && transcodeParams != null && caps(transcodeParams.bitrate) && caps(nextTarget)
    if (keepDirect || keepHls) {
      update({ maxBitrateMbps: mbps })
      setMenu(null)
      return
    }
    const pos = currentPosition()
    videoRef.current?.pause()
    if (startedRef.current) sendReport('/Sessions/Playing/Stopped', stateRef.current, true)
    startedRef.current = false
    directFallbackRef.current = false
    requestRef.current = {
      start: secondsToTicks(pos),
      audio: s.audioIndex,
      bitrate: mbps * 1_000_000,
      disableDirectPlay: false,
    }
    update({ maxBitrateMbps: mbps })
    setPlaybackLoading(true)
    setMenu(null)
    setReload((n) => n + 1)
  }

  const changeRate = (value: number) => {
    setRate(value)
    const video = videoRef.current
    if (video) video.playbackRate = value
    setMenu(null)
    wake()
  }

  const changeAudio = (index: number) => {
    if (index === audioIndex) {
      setMenu(null)
      return
    }
    // Safari/WebKit can switch audio tracks inside a direct-playing file.
    if (mode === 'direct' && setNativeAudio(videoRef.current, index)) {
      setAudioIndex(index)
      setMenu(null)
      return
    }
    const pos = currentPosition()
    videoRef.current?.pause()
    setAudioIndex(index)
    requestRef.current = {
      start: secondsToTicks(pos),
      audio: index,
      bitrate: (prefs.maxBitrateMbps || 0) * 1_000_000,
      // Alternate tracks need the HLS remux, but switching back to the
      // default track can direct play again.
      disableDirectPlay: index > 1,
    }
    if (startedRef.current) sendReport('/Sessions/Playing/Stopped', stateRef.current, true)
    startedRef.current = false
    directFallbackRef.current = false
    setOffset(pos)
    setCurrent(pos)
    setPlaybackLoading(true)
    setMenu(null)
    setReload((n) => n + 1)
  }

  const togglePlay = () => {
    const video = videoRef.current
    if (!video) return
    if (video.paused) video.play().catch(() => setNeedsGesture(true))
    else video.pause()
    wake()
  }

  const toggleMute = () => setMuted((m) => !m)

  const toggleFullscreen = () => {
    const el = containerRef.current
    if (!el) return
    if (!document.fullscreenElement) el.requestFullscreen?.().catch(() => {})
    else document.exitFullscreen?.().catch(() => {})
  }

  const onVideoPointerDown = (e: ReactPointerEvent<HTMLVideoElement>) => {
    if (!e.isPrimary) {
      tapStart.current = null
      return
    }
    tapStart.current = { x: e.clientX, y: e.clientY, t: Date.now(), touch: e.pointerType !== 'mouse' }
  }

  const onVideoPointerUp = (e: ReactPointerEvent<HTMLVideoElement>) => {
    const start = tapStart.current
    tapStart.current = null
    if (!start || !e.isPrimary) return
    // Ignore drags and long presses so scrubbing never counts as a tap.
    if (Math.hypot(e.clientX - start.x, e.clientY - start.y) > 10 || Date.now() - start.t > 600) return

    const isTouch = start.touch
    const windowMs = isTouch ? 300 : 250
    const prev = pendingTap.current
    const isDouble =
      prev != null && prev.touch === isTouch && Date.now() - prev.t < windowMs && Math.abs(e.clientX - prev.x) < 80

    window.clearTimeout(tapTimer.current)
    if (isDouble) {
      tapTimer.current = 0
      pendingTap.current = null
      if (!isTouch) {
        toggleFullscreen()
        return
      }
      const w = window.innerWidth
      if (e.clientX < w / 3) stepSeek(-10)
      else if (e.clientX > (w * 2) / 3) stepSeek(10)
      else togglePlay()
      wake()
      return
    }

    // First tap: touch only toggles the overlay. For the mouse, resume
    // synchronously when paused so play() stays inside the user gesture, but
    // keep the pending tap so a second click still counts as a double-click.
    // While playing the pause is deferred, which stops a double-click from
    // pausing before it toggles fullscreen.
    const startPlay = !isTouch && Boolean(videoRef.current?.paused)
    pendingTap.current = { x: e.clientX, t: Date.now(), touch: isTouch }
    tapTimer.current = window.setTimeout(() => {
      tapTimer.current = 0
      pendingTap.current = null
      if (isTouch) toggleControls()
      else if (!startPlay) togglePlay()
    }, windowMs)
    if (startPlay) togglePlay()
  }

  // Phones should switch to landscape when the player goes fullscreen.
  useEffect(() => {
    const onFs = () => {
      const active = Boolean(document.fullscreenElement)
      setFullscreen(active)
      const orientation = screen.orientation as ScreenOrientation & {
        lock?: (mode: string) => Promise<void>
      }
      if (!orientation) return
      if (active) {
        const coarse = window.matchMedia?.('(pointer: coarse)').matches
        if (coarse) orientation.lock?.('landscape').catch(() => {})
      } else {
        try {
          orientation.unlock?.()
        } catch {
          /* not supported */
        }
      }
    }
    document.addEventListener('fullscreenchange', onFs)
    return () => document.removeEventListener('fullscreenchange', onFs)
  }, [])

  const translateActiveSubtitle = async () => {
    const stream = activeSubtitleStream
    if (!stream || !item) return
    setTranslating(true)
    setSubtitleError('')
    try {
      const res = await translateSubtitle(item.Id, stream.Index, aiTargetLang)
      const track: MediaStream = {
        Type: 'Subtitle',
        Index: res.index,
        Codec: 'webvtt',
        Language: res.language,
        DisplayTitle: res.title,
        DeliveryUrl: res.deliveryUrl,
        IsExternal: true,
      }
      setExtraSubs((prev) => [...prev.filter((t) => t.Index !== track.Index), track])
      setSubChoice(res.index)
    } catch (err) {
      setSubtitleError(err instanceof Error ? err.message : t("Subtitle translation failed"))
    } finally {
      setTranslating(false)
    }
  }

  const cycleSubtitles = () => {
    if (!subtitleStreams.length) return
    if (activeSubtitle == null) setSubChoice(subtitleStreams[0].Index)
    else setSubChoice('off')
  }

  // Seek bar interaction.
  const seekRatio = (clientX: number, el: HTMLElement): number => {
    const rect = el.getBoundingClientRect()
    return Math.min(1, Math.max(0, (clientX - rect.left) / rect.width))
  }

  const onTimelineKeyDown = (e: ReactKeyboardEvent<HTMLDivElement>) => {
    const step = e.shiftKey ? 60 : 10
    let target = currentPosition()
    switch (e.key) {
      case 'ArrowRight':
        e.preventDefault()
        e.stopPropagation()
        stepSeek(step)
        wake()
        return
      case 'ArrowLeft':
        e.preventDefault()
        e.stopPropagation()
        stepSeek(-step)
        wake()
        return
      case 'Home':
        target = 0
        break
      case 'End':
        target = duration || 0
        break
      default:
        return
    }
    e.preventDefault()
    e.stopPropagation()
    seek(target)
  }

  const onTimelineDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    const el = e.currentTarget
    el.setPointerCapture(e.pointerId)
    setDragging(true)
    wake()
    const ratio = seekRatio(e.clientX, el)
    setSeekPreview(ratio * duration)
  }

  const onTimelineMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!dragging) return
    wake()
    const ratio = seekRatio(e.clientX, e.currentTarget)
    setSeekPreview(ratio * duration)
  }

  const onTimelineUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!dragging) return
    const ratio = seekRatio(e.clientX, e.currentTarget)
    setDragging(false)
    seek(ratio * duration)
  }

  const displayCurrent = dragging ? seekPreview : current
  const cueTime = displayCurrent - subDelay
  const activeCues =
    !ended && cues.length
      ? cues.filter((c) => cueTime >= c.start - 0.02 && cueTime <= c.end)
      : []
  const positioned = (c: Cue) =>
    c.line !== undefined || c.lineNumber !== undefined || c.position !== undefined || c.size !== undefined
  const plainCues = activeCues.filter((c) => !positioned(c))
  const positionedCues = activeCues.filter(positioned)
  const playedPct = duration > 0 ? Math.min(100, (displayCurrent / duration) * 100) : 0
  // HLS buffered ranges are relative to the stream start; direct play is absolute.
  const bufferBase = mode === 'hls' ? offset : 0
  const bufferedSegments =
    duration > 0
      ? buffered
          .map((r) => {
            const start = Math.min(duration, Math.max(0, r.start + bufferBase))
            const end = Math.min(duration, Math.max(0, r.end + bufferBase))
            return { left: (start / duration) * 100, width: ((end - start) / duration) * 100 }
          })
          .filter((s) => s.width > 0)
      : []

  if (loadingMeta) {
    return (
      <div className="player is-loading">
        <Spinner label={t("Preparing playback…")} />
      </div>
    )
  }

  if (!item) {
    return (
      <div className="player is-loading">
        <div className="player-error">
          <h2>{t("Cannot play")}</h2>
          <p>{error || t("Video not found.")}</p>
          <button className="btn btn-ghost" onClick={() => navigate(-1)}>{t("Back")}</button>
        </div>
      </div>
    )
  }

  // A trailer or extra is a child of its movie or series; going back to the
  // extra's own detail page adds a meaningless stop before the real parent.
  const detailsPath =
    item.Type === 'Video' && item.ParentId ? `/item/${item.ParentId}` : `/item/${item.Id}`
  const title = item.Type === 'Episode' ? item.Name : item.Name
  const subtitle = item.Type === 'Episode'
    ? `${item.SeriesName} · ${episodeCode(item.ParentIndexNumber, item.IndexNumber)}`
    : [item.ProductionYear, item.OfficialRating].filter(Boolean).join(' · ')

  return (
    <div
      ref={containerRef}
      className={`player ${controls ? 'controls-on' : 'controls-off'} ${playing ? 'is-playing' : ''}`}
      onPointerMove={(e) => {
        if (e.pointerType === 'mouse') wake()
      }}
    >

      <video
        ref={videoRef}
        className="player-video"
        playsInline
        disablePictureInPicture
        onPointerDown={onVideoPointerDown}
        onPointerUp={onVideoPointerUp}
        onPointerCancel={() => {
          tapStart.current = null
        }}
      />

      <div
        className="subtitle-viewport"
        style={
          videoBox
            ? { left: videoBox.left, top: videoBox.top, width: videoBox.width, height: videoBox.height }
            : undefined
        }
      >
        {!error && plainCues.length > 0 && (
          <div className="subtitle-layer" style={cueTextStyle(prefs)}>
            {plainCues.map((c) => c.text).join('\n')}
          </div>
        )}
        {!error &&
          positionedCues.map((cue, i) => (
            <div key={i} className="subtitle-layer" style={{ ...cueTextStyle(prefs), ...cuePositionStyle(cue) }}>
              {cue.text}
            </div>
          ))}
      </div>

      <div className="player-shade top" />
      <div className="player-shade bottom" />

      {seekFx && (
        <div key={seekFx.n} className={`seek-fx ${seekFx.side}`} aria-hidden>
          <div className="seek-fx-ring" />
          <div className="seek-fx-chevrons">{seekFx.side === 'left' ? '««' : '»»'}</div>
          <div className="seek-fx-delta">{seekFx.delta > 0 ? `+${seekFx.delta}s` : `${seekFx.delta}s`}</div>
        </div>
      )}

      <header className="player-topbar">
        <button className="glass-button" onClick={() => navigate(detailsPath, { state: { fromPlayer: true } })} aria-label={t("Back")}>
          <IconBack size={20} />
        </button>
        <div className="player-heading">
          <div className="player-title">{title}</div>
          <div className="player-sub">{subtitle}</div>
        </div>
        <div className="player-head-actions">
          <span className="play-method">
            {mode === 'hls' ? (source?.TranscodingUrl?.includes('Remux=1') ? t("Remux HLS") : t("Transcode HLS")) : t("Direct")}
          </span>
        </div>
      </header>

      {(playbackLoading || buffering) && !error && (
        <div className="player-center">
          <Spinner />
        </div>
      )}

      {needsGesture && !playing && !playbackLoading && (
        <button className="big-play" onClick={togglePlay} aria-label={t("Play")}>
          <IconPlay size={34} />
        </button>
      )}

      {!playing && !playbackLoading && !needsGesture && !ended && !error && (
        <button className="big-play soft" onClick={togglePlay} aria-label={t("Play")}>
          <IconPlay size={34} />
        </button>
      )}

      {error && (
        <div className="player-center">
          <div className="player-error">
            <h2>{t("Playback problem")}</h2>
            <p>{t(error)}</p>
            <div className="player-error-actions">
              <button className="btn btn-ghost" onClick={() => navigate(detailsPath, { state: { fromPlayer: true } })}>{t("Back to details")}</button>
              <button
                className="btn btn-primary"
                onClick={() => {
                  setError('')
                  reloadAt(currentPosition())
                }}
              >{t("Retry")}</button>
            </div>
            <p className="player-hint">{t("MKV/HEVC and similar formats need ffmpeg on the server.")}</p>
          </div>
        </div>
      )}

      {ended && !error && (
        <div className="ended-overlay">
          <div className="ended-card">
            <div className="eyebrow">{t("Playback ended")}</div>
            <h2>{nextEpisode ? nextEpisode.Name : item.Name}</h2>
            {nextEpisode && (
              <p>
                {nextEpisode.SeriesName} ·{' '}
                {episodeCode(nextEpisode.ParentIndexNumber, nextEpisode.IndexNumber)}
                {countdown > 0 ? t(" · playing in {0}s", { 0: countdown }) : ''}
              </p>
            )}
            <div className="ended-actions">
              <button
                className="btn btn-ghost"
                onClick={() => {
                  setEnded(false)
                  if (mode === 'hls') reloadAt(0)
                  else {
                    const v = videoRef.current
                    if (v) {
                      v.currentTime = 0
                      v.play().catch(() => {})
                    }
                  }
                }}
              >{t("Play again")}</button>
              {nextEpisode && (
                <button className="btn btn-primary" onClick={() => navigate(`/watch/${nextEpisode.Id}`)}>
                  <IconNext size={17} />{' '}{t("Next episode")}</button>
              )}
            </div>
          </div>
        </div>
      )}

      <div className="player-controls">
        <div className="timeline-wrap">
          <div
            className="timeline"
            role="slider"
            aria-label={t("Seek")}
            aria-orientation="horizontal"
            aria-valuemin={0}
            aria-valuemax={Math.max(0, Math.round(duration))}
            aria-valuenow={Math.max(0, Math.round(displayCurrent))}
            aria-valuetext={`${formatTime(displayCurrent)} / ${duration ? formatTime(duration) : '--:--'}`}
            tabIndex={0}
            onKeyDown={onTimelineKeyDown}
            onPointerDown={onTimelineDown}
            onPointerMove={onTimelineMove}
            onPointerUp={onTimelineUp}
            onPointerCancel={() => setDragging(false)}
          >
            <div className="timeline-track">
              {bufferedSegments.map((s, i) => (
                <div
                  key={i}
                  className="timeline-buffer"
                  style={{ left: `${s.left}%`, width: `${s.width}%` }}
                />
              ))}
              <div className="timeline-played" style={{ width: `${playedPct}%` }} />
              <div className="timeline-thumb" style={{ left: `${playedPct}%` }} />
            </div>
          </div>
          <div className="time-row">
            <span>{formatTime(displayCurrent)}</span>
            <span>{duration ? formatTime(duration) : '--:--'}</span>
          </div>
        </div>

        <div className="controls-row">
          <div className="controls-left">
            <button className="control-button" onClick={togglePlay} aria-label={playing ? t("Pause") : t("Play")}>
              {playing ? <IconPause size={22} /> : <IconPlay size={22} />}
            </button>
            {nextEpisode && (
              <button
                className="control-button hide-sm"
                onClick={() => navigate(`/watch/${nextEpisode.Id}`)}
                aria-label={t("Next episode")}
              >
                <IconNext size={21} />
              </button>
            )}
            <div className="volume-group">
              <button className="control-button" onClick={toggleMute} aria-label={t("Mute")}>
                {muted || volume === 0 ? <IconMute size={21} /> : <IconVolume size={21} />}
              </button>
              <input
                className="volume-range"
                type="range"
                min={0}
                max={1}
                step={0.01}
                value={muted ? 0 : volume}
                onChange={(e) => {
                  const v = Number(e.target.value)
                  setVolume(v)
                  setMuted(v === 0)
                }}
                aria-label={t("Volume")}
              />
            </div>
            <span className="time-inline hide-sm">
              {formatTime(displayCurrent)} / {duration ? formatTime(duration) : '--:--'}
            </span>
          </div>

          <div className="controls-right">
            <button
              className={`control-button ${activeSubtitle != null ? 'is-active' : ''}`}
              onClick={() => {
                setSubtitleError('')
                setMenu(menu === 'subs' ? null : 'subs')
              }}
              aria-label={t("Subtitles")}
            >
              <IconSubtitles size={21} />
            </button>
            {audioStreams.length > 1 && (
              <button
                className={`control-button ${menu === 'audio' ? 'is-active' : ''}`}
                onClick={() => setMenu(menu === 'audio' ? null : 'audio')}
                aria-label={t("Audio track")}
              >
                <IconAudio size={21} />
              </button>
            )}
            <button
              className={`control-button ${menu === 'quality' ? 'is-active' : ''}`}
              onClick={() => setMenu(menu === 'quality' ? null : 'quality')}
              aria-label={t("Quality")}
            >
              <span className="quality-label">{prefs.maxBitrateMbps ? `${prefs.maxBitrateMbps}M` : t("Auto")}</span>
            </button>
            <button
              className={`control-button ${menu === 'speed' ? 'is-active' : ''}`}
              onClick={() => setMenu(menu === 'speed' ? null : 'speed')}
              aria-label={t("Playback rate")}
            >
              <span className="quality-label">{rate}×</span>
            </button>
            <button
              className={`control-button ${menu === 'settings' ? 'is-active' : ''}`}
              onClick={() => setMenu(menu === 'settings' ? null : 'settings')}
              aria-label={t("Playback settings")}
            >
              <IconSettings size={21} />
            </button>
            <button className="control-button" onClick={toggleFullscreen} aria-label={t("Fullscreen")}>
              {fullscreen ? <IconExitFullscreen size={21} /> : <IconFullscreen size={21} />}
            </button>
          </div>
        </div>
      </div>

      {menu === 'subs' && (
        <div className="player-menu subs-menu">
          <div className="menu-head">
            <span>{t("Subtitles")}</span>
            <button className="menu-close" onClick={() => setMenu(null)} aria-label={t("Close")}>
              <IconClose size={16} />
            </button>
          </div>
          <button
            className={`menu-option ${activeSubtitle == null ? 'active' : ''}`}
            onClick={() => {
              setSubChoice('off')
              setMenu(null)
            }}
          >
            <span>{t("Close")}</span>
            {activeSubtitle == null && <IconCheck size={16} />}
          </button>
          {subtitleStreams.map((s) => (
            <button
              key={s.Index}
              className={`menu-option ${activeSubtitle === s.Index ? 'active' : ''}`}
              onClick={() => {
                setSubChoice(s.Index)
                setMenu(null)
              }}
            >
              <span>
                {s.DisplayTitle || s.Language}
                <em>
                  {[
                    s.Language && s.Language.toLowerCase() !== 'und' ? s.Language.toUpperCase() : '',
                    s.IsForced ? t('forced') : '',
                    s.Codec ? s.Codec.toUpperCase() : '',
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </em>
              </span>
              {activeSubtitle === s.Index && <IconCheck size={16} />}
            </button>
          ))}
          {!subtitleStreams.length && <div className="menu-empty">{t("This video has no subtitle track")}</div>}
          {aiReady && isAdmin && activeSubtitleStream && !activeSubtitleIsAI && (
            <div className="sub-delay">
              <button
                className="btn btn-ghost btn-sm"
                onClick={translateActiveSubtitle}
                disabled={translating}
              >
                {translating ? t("Translating…") : t("Translate subtitles with AI")}
              </button>
            </div>
          )}
          {subtitleError && (
            <div className="form-error" style={{ margin: '10px 11px 0' }}>
              {subtitleError}
            </div>
          )}

          {activeSubtitle != null && cues.length > 0 && (
            <div className="sub-delay">
              <span>{t("Subtitle delay")}</span>
              <div className="sub-delay-controls">
                <button onClick={() => adjustSubDelay(-1)} disabled={subDelay <= -30}>
                  −1s
                </button>
                <button onClick={() => adjustSubDelay(-0.1)} disabled={subDelay <= -30}>
                  −0.1
                </button>
                <button
                  className={`sub-delay-value ${subDelay !== 0 ? 'active' : ''}`}
                  onClick={() => applySubDelay(0)}
                  title={t("Reset")}
                >
                  {subDelay > 0 ? '+' : ''}
                  {subDelay.toFixed(1)}s
                </button>
                <button onClick={() => adjustSubDelay(0.1)} disabled={subDelay >= 30}>
                  +0.1
                </button>
                <button onClick={() => adjustSubDelay(1)} disabled={subDelay >= 30}>
                  +1s
                </button>
              </div>
            </div>
          )}
        </div>
      )}

      {menu === 'audio' && (
        <div className="player-menu audio-menu">
          <div className="menu-head">
            <span>{t("Audio track")}</span>
            <button className="menu-close" onClick={() => setMenu(null)} aria-label={t("Close")}>
              <IconClose size={16} />
            </button>
          </div>
          {audioStreams.map((s) => (
            <button
              key={s.Index}
              className={`menu-option ${audioIndex === s.Index ? 'active' : ''}`}
              onClick={() => changeAudio(s.Index)}
            >
              <span>
                {s.DisplayTitle || s.Language}
                <em>
                  {[
                    s.Codec?.toUpperCase(),
                    s.Channels ? `${s.Channels}ch` : '',
                    s.IsDefault ? t("Default") : '',
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </em>
              </span>
              {audioIndex === s.Index && <IconCheck size={16} />}
            </button>
          ))}
        </div>
      )}

      {menu === 'quality' && (
        <div className="player-menu quality-menu">
          <div className="menu-head">
            <span>{t("Quality")}</span>
            <button className="menu-close" onClick={() => setMenu(null)} aria-label={t("Close")}>
              <IconClose size={16} />
            </button>
          </div>
          {QUALITIES.map((q) => (
            <button
              key={q.value}
              className={`menu-option ${prefs.maxBitrateMbps === q.value ? 'active' : ''}`}
              onClick={() => changeQuality(q.value)}
            >
              <span>
                {t(q.label)}
                {q.value === 0 && <em>{t("Direct play at source quality")}</em>}
              </span>
              {prefs.maxBitrateMbps === q.value && <IconCheck size={16} />}
            </button>
          ))}
        </div>
      )}

      {menu === 'speed' && (
        <div className="player-menu speed-menu">
          <div className="menu-head">
            <span>{t("Playback rate")}</span>
            <button className="menu-close" onClick={() => setMenu(null)} aria-label={t("Close")}>
              <IconClose size={16} />
            </button>
          </div>
          {RATES.map((value) => (
            <button
              key={value}
              className={`menu-option ${rate === value ? 'active' : ''}`}
              onClick={() => changeRate(value)}
            >
              <span>{value}×</span>
              {rate === value && <IconCheck size={16} />}
            </button>
          ))}
        </div>
      )}

      {menu === 'settings' && (
        <div className="player-menu info-menu">
          <div className="menu-head">
            <span>{t("Playback info")}</span>
            <button className="menu-close" onClick={() => setMenu(null)} aria-label={t("Close")}>
              <IconClose size={16} />
            </button>
          </div>
          <dl>
            <div>
              <dt>{t("Mode")}</dt>
              <dd>
                {mode === 'hls'
                  ? source?.TranscodingUrl?.includes('Remux=1')
                    ? t("Remux playback (HLS)")
                    : t("Transcode playback (HLS)")
                  : t("Direct play")}
              </dd>
            </div>
            {mode === 'hls' && (
              <div>
                <dt>{t("Transcode reason")}</dt>
                <dd>{transcodeReasons.length ? transcodeReasons.map((reason) => t(reason)).join(' · ') : '—'}</dd>
              </div>
            )}
            {mode === 'hls' && transcodeParams && (
              <>
                <div>
                  <dt>{t("Output container")}</dt>
                  <dd>
                    {`${(source?.TranscodingContainer || 'mp4').toUpperCase()}${
                      source?.TranscodingSubProtocol ? ` · ${source.TranscodingSubProtocol.toUpperCase()}` : ''
                    }`}
                  </dd>
                </div>
                <div>
                  <dt>{t("Output video")}</dt>
                  <dd>
                    {[
                      transcodeParams.videoCodec,
                      transcodeParams.width && transcodeParams.height
                        ? `${transcodeParams.width} × ${transcodeParams.height}`
                        : '',
                      // A remux copies the original video, so the bitrate in
                      // the URL is only a cap and says nothing about the stream.
                      transcodeParams.remux
                        ? t("Copy")
                        : transcodeParams.bitrate
                          ? formatMbps(transcodeParams.bitrate)
                          : '',
                    ]
                      .filter(Boolean)
                      .join(' · ') || '—'}
                  </dd>
                </div>
                <div>
                  <dt>{t("Output audio")}</dt>
                  <dd>
                    {transcodeParams.audioCodec || '—'}
                    {transcodeParams.audioCopy ? ` · ${t("Copy")}` : ''}
                  </dd>
                </div>
              </>
            )}
            <div>
              <dt>{mode === 'hls' ? t("Output resolution") : t("Output")}</dt>
              <dd>{stats.width && stats.height ? `${stats.width} × ${stats.height}` : '—'}</dd>
            </div>
            <div>
              <dt>{mode === 'hls' ? t("Source container") : t("Container")}</dt>
              <dd>{source?.Container?.toUpperCase() || '—'}</dd>
            </div>
            <div>
              <dt>{mode === 'hls' ? t("Source resolution") : t("Resolution")}</dt>
              <dd>{videoStream?.Width && videoStream?.Height ? `${videoStream.Width} × ${videoStream.Height}` : '—'}</dd>
            </div>
            <div>
              <dt>{mode === 'hls' ? t("Source video") : t("Video")}</dt>
              <dd>{videoDetails || '—'}</dd>
            </div>
            <div>
              <dt>{mode === 'hls' ? t("Source audio") : t("Audio")}</dt>
              <dd>
                {activeAudio
                  ? `${activeAudio.DisplayTitle || activeAudio.Language || ''}${
                      activeAudio.Channels ? ` · ${activeAudio.Channels}ch` : ''
                    }`
                  : '—'}
              </dd>
            </div>
            <div>
              <dt>{t("Buffer")}</dt>
              <dd>{stats.buffer > 0 ? `${stats.buffer.toFixed(1)} s` : '—'}</dd>
            </div>
            <div>
              <dt>{t("Dropped frames")}</dt>
              <dd>{stats.total > 0 ? `${stats.dropped} / ${stats.total}` : '—'}</dd>
            </div>
            <div>
              <dt>{t("Bandwidth")}</dt>
              <dd>{formatMbps(stats.bandwidth || transcodeParams?.bitrate || source?.Bitrate)}</dd>
            </div>
            {mode === 'hls' && (
              <div>
                <dt>{t("Level")}</dt>
                <dd>{stats.level || t("Auto")}</dd>
              </div>
            )}
            <div>
              <dt>{t("Session")}</dt>
              <dd>{sessionId ? sessionId.slice(0, 8) : '—'}</dd>
            </div>
          </dl>
          <button className="menu-option" onClick={() => navigate(`/item/${item.Id}`, { state: { fromPlayer: true } })}>
            <span>{t("View details / episodes")}</span>
          </button>
        </div>
      )}
    </div>
  )
}
