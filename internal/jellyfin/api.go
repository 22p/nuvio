// Package jellyfin implements the subset of the Jellyfin HTTP API that Nuvio
// supports. The web client bundled with the server uses the same endpoints as
// native Jellyfin clients: there is no private side channel for playback,
// browsing or progress reporting.
package jellyfin

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"nuvio/internal/catalog"
	"nuvio/internal/hls"
	"nuvio/internal/model"
	"nuvio/internal/store"
	"nuvio/internal/vectors"
)

// Version is Nuvio's own version. It is injected at build time with
// -ldflags "-X nuvio/internal/jellyfin.Version=<tag>".
var Version = "dev"

// ApiVersion is the Jellyfin server version we advertise. Native clients gate
// features on this string.
const ApiVersion = "12.4.0"

// API holds the shared server dependencies.
type API struct {
	Store    *store.Store
	Catalog  *catalog.Catalog
	HLS      *hls.Manager
	Vectors  *vectors.Store
	DataDir  string
	ImageDir string
	DemoFile string
	Started  time.Time

	toolsMu      sync.RWMutex
	ffmpeg       string
	ffprobe      string
	encoder      string
	vaapiDevice  string
	qsvDevice    string
	vulkanDevice string
	software     map[string]string
	capabilities []HardwareCapability
	imageMu      sync.Mutex
	imageHTTP    *http.Client
	imageSem     chan struct{}
	imageFail    sync.Map

	loginMu      sync.Mutex
	loginAttempt map[string]*loginAttempt
	loginOnce    sync.Once
	loginSem     chan struct{}

	capsMu         sync.Mutex
	deviceProfiles map[string]*deviceProfile
}

// HardwareCapability is one backend's probed encoder and decoder support.
// Codec names are short ("h264", "hevc", "av1", "vp9").
type HardwareCapability struct {
	Backend  string   `json:"backend"`
	Device   string   `json:"device,omitempty"`
	Encoders []string `json:"encoders"`
	Decoders []string `json:"decoders"`
}

// SetTools updates ffmpeg/ffprobe paths at runtime.
func (a *API) SetTools(ffmpeg, ffprobe string) {
	a.toolsMu.Lock()
	a.ffmpeg, a.ffprobe = ffmpeg, ffprobe
	a.toolsMu.Unlock()
}

// SetEncoder records the H.264 encoder used for transcoding.
func (a *API) SetEncoder(name string) {
	a.toolsMu.Lock()
	a.encoder = name
	a.toolsMu.Unlock()
}

// SetHardware records the detected hardware device for each backend. An empty
// string means that backend is unavailable. Vulkan devices are physical-device
// indexes, while VAAPI and QSV use render-node paths.
func (a *API) SetHardware(vaapiDevice, qsvDevice, vulkanDevice string) {
	a.toolsMu.Lock()
	a.vaapiDevice, a.qsvDevice, a.vulkanDevice = vaapiDevice, qsvDevice, vulkanDevice
	a.toolsMu.Unlock()
}

// SetCapabilities records the probed per-backend encoder/decoder support.
func (a *API) SetCapabilities(caps []HardwareCapability) {
	out := make([]HardwareCapability, len(caps))
	for i, cap := range caps {
		out[i] = HardwareCapability{
			Backend:  cap.Backend,
			Device:   cap.Device,
			Encoders: cloneCodecList(cap.Encoders),
			Decoders: cloneCodecList(cap.Decoders),
		}
	}
	a.toolsMu.Lock()
	a.capabilities = out
	a.toolsMu.Unlock()
}

// Capabilities returns a copy of the probed backend support.
func (a *API) Capabilities() []HardwareCapability {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	out := make([]HardwareCapability, len(a.capabilities))
	for i, cap := range a.capabilities {
		out[i] = HardwareCapability{
			Backend:  cap.Backend,
			Device:   cap.Device,
			Encoders: cloneCodecList(cap.Encoders),
			Decoders: cloneCodecList(cap.Decoders),
		}
	}
	return out
}

// cloneCodecList always returns a non-nil slice so the JSON payload contains
// [] rather than null; the web client maps over it directly.
func cloneCodecList(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// SetSoftwareEncoders records the working software encoder for each codec.
func (a *API) SetSoftwareEncoders(encoders map[string]string) {
	out := make(map[string]string, len(encoders))
	for codec, name := range encoders {
		out[codec] = name
	}
	a.toolsMu.Lock()
	a.software = out
	a.toolsMu.Unlock()
}

// SoftwareEncoder returns the software encoder for codec, or "".
func (a *API) SoftwareEncoder(codec string) string {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	return a.software[codec]
}

// SupportsEncode reports whether backend was probed with a working encoder for
// codec. The backend may be "software" or a hardware backend name.
func (a *API) SupportsEncode(backend, codec string) bool {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	for _, cap := range a.capabilities {
		if cap.Backend != backend {
			continue
		}
		for _, name := range cap.Encoders {
			if name == codec {
				return true
			}
		}
	}
	return false
}

// HardwareDevice returns the device selector for the requested backend.
func (a *API) HardwareDevice(mode string) string {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	switch mode {
	case "vaapi":
		return a.vaapiDevice
	case "qsv":
		return a.qsvDevice
	case "vulkan":
		return a.vulkanDevice
	}
	return ""
}

// HardwareMode returns the preferred detected backend: VAAPI, then QSV, then
// Vulkan. Explicit settings still go through HardwareDevice and capability
// checks, so a backend without a usable encoder falls back to software.
func (a *API) HardwareMode() string {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	if a.vaapiDevice != "" {
		return "vaapi"
	}
	if a.qsvDevice != "" {
		return "qsv"
	}
	if a.vulkanDevice != "" {
		return "vulkan"
	}
	return ""
}

// Encoder returns the selected H.264 encoder.
func (a *API) Encoder() string {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	return a.encoder
}

// TranscodeCodec normalises a configured output codec name.
func TranscodeCodec(codec string) string {
	return hls.NormalizeCodec(codec)
}

// FFmpeg returns the configured ffmpeg binary (may be empty).
func (a *API) FFmpeg() string {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	return a.ffmpeg
}

// FFprobe returns the configured ffprobe binary (may be empty).
func (a *API) FFprobe() string {
	a.toolsMu.RLock()
	defer a.toolsMu.RUnlock()
	return a.ffprobe
}

// Register installs all Jellyfin compatible routes on mux.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /System/Info/Public", a.handlePublicInfo)
	mux.HandleFunc("GET /System/Info", a.handleSystemInfo)
	mux.HandleFunc("GET /System/Configuration", a.handleSystemConfiguration)
	mux.HandleFunc("GET /Branding/Configuration", a.handleBranding)
	mux.HandleFunc("POST /Users/AuthenticateByName", a.handleAuthenticate)
	mux.HandleFunc("GET /Users/Public", a.handlePublicUsers)
	mux.HandleFunc("GET /Users/Me", a.handleMe)
	mux.HandleFunc("GET /Users/{userId}", a.handleUser)
	// Legacy 10.x user scoped aliases. New clients use the 12.4 routes below,
	// but older Jellyfin apps still call these paths.
	mux.HandleFunc("GET /Users/{userId}/Views", a.handleViews)
	mux.HandleFunc("GET /Users/{userId}/Items", a.handleItems)
	mux.HandleFunc("GET /Users/{userId}/Items/Resume", a.handleResume)
	mux.HandleFunc("GET /Users/{userId}/Items/Latest", a.handleLatest)
	mux.HandleFunc("GET /Users/{userId}/Items/{itemId}", a.handleItem)
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}", a.handlePlayed(true))
	mux.HandleFunc("DELETE /Users/{userId}/PlayedItems/{itemId}", a.handlePlayed(false))
	mux.HandleFunc("POST /Users/{userId}/FavoriteItems/{itemId}", a.handleFavorite(true))
	mux.HandleFunc("DELETE /Users/{userId}/FavoriteItems/{itemId}", a.handleFavorite(false))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("DELETE /Users/{userId}/PlayingItems/{itemId}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("GET /UserViews", a.handleViews)
	mux.HandleFunc("GET /Items", a.handleItems)
	mux.HandleFunc("GET /Items/Latest", a.handleLatest)
	mux.HandleFunc("GET /Items/{itemId}", a.handleItem)
	mux.HandleFunc("GET /UserItems/Resume", a.handleResume)
	mux.HandleFunc("GET /UserItems/{itemId}/UserData", a.handleUserData)
	mux.HandleFunc("POST /UserItems/{itemId}/UserData", a.handleUserData)
	mux.HandleFunc("GET /Items/Suggestions", a.handleSuggestions)
	mux.HandleFunc("GET /Items/{itemId}/Similar", a.handleSimilar)
	mux.HandleFunc("GET /Shows/{seriesId}/Seasons", a.handleSeasons)
	mux.HandleFunc("GET /Shows/{seriesId}/Episodes", a.handleEpisodes)
	mux.HandleFunc("GET /Shows/NextUp", a.handleNextUp)
	mux.HandleFunc("GET /Search/Hints", a.handleSearchHints)
	mux.HandleFunc("POST /UserPlayedItems/{itemId}", a.handlePlayed(true))
	mux.HandleFunc("DELETE /UserPlayedItems/{itemId}", a.handlePlayed(false))
	mux.HandleFunc("POST /UserFavoriteItems/{itemId}", a.handleFavorite(true))
	mux.HandleFunc("DELETE /UserFavoriteItems/{itemId}", a.handleFavorite(false))
	mux.HandleFunc("POST /Sessions/Playing", a.handlePlaying)
	mux.HandleFunc("POST /Sessions/Playing/Progress", a.handlePlaying)
	mux.HandleFunc("POST /Sessions/Playing/Stopped", a.handleStopped)
	mux.HandleFunc("POST /Sessions/Capabilities/Full", a.handleCapabilities)
	mux.HandleFunc("POST /Sessions/Playing/Ping", a.handlePing)
	mux.HandleFunc("GET /Items/Root", a.handleRoot)
	mux.HandleFunc("GET /Genres", a.handleGenres)
	mux.HandleFunc("GET /Persons", a.handlePersons)
	mux.HandleFunc("GET /DisplayPreferences/{id}", a.handleDisplayPreferences)
	mux.HandleFunc("POST /DisplayPreferences/{id}", a.handleDisplayPreferences)

	a.registerMedia(mux)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// normalizeID accepts both Jellyfin's hyphenated GUIDs and Nuvio's compact
// hex ids. Clients serialize UUIDs with dashes, while storage uses md5 hex.
func normalizeID(id string) string {
	// Trim after removing dashes: an id such as "abc -" would otherwise keep
	// the whitespace that the dash removal exposes.
	return strings.TrimSpace(strings.ReplaceAll(id, "-", ""))
}

func normalizeIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = normalizeID(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// TokenFromRequest extracts the access token the way Jellyfin 12 does: a
// MediaBrowser Authorization header or the ApiKey query parameter. The
// deprecated X-Emby-Token, X-MediaBrowser-Token, X-Emby-Authorization and
// api_key forms are not accepted.
func TokenFromRequest(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 12 && strings.EqualFold(h[:12], "MediaBrowser") && h[12] == ' ' {
		if v := mediaBrowserParam(h, "Token"); v != "" {
			return v
		}
	}
	return queryValues(r).Get("ApiKey")
}

func (a *API) tokenFromRequest(r *http.Request) string {
	return TokenFromRequest(r)
}

func (a *API) userFromRequest(r *http.Request) (*model.User, bool) {
	tok := a.tokenFromRequest(r)
	if tok == "" {
		return nil, false
	}
	return a.Store.UserByToken(tok)
}

func (a *API) requireUser(w http.ResponseWriter, r *http.Request) (*model.User, bool) {
	tok := a.tokenFromRequest(r)
	if tok == "" {
		writeError(w, 401, "Not signed in")
		return nil, false
	}
	u, ok := a.Store.UserByToken(tok)
	if !ok || u == nil {
		writeError(w, 403, "Invalid token.")
		return nil, false
	}
	return u, true
}

// resolveUser returns the user identified by pathID when the caller is an
// administrator, otherwise the token owner.
func (a *API) resolveUser(w http.ResponseWriter, r *http.Request, pathID string) (*model.User, bool) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return nil, false
	}
	pathID = normalizeID(pathID)
	if pathID == "" || pathID == u.ID {
		return u, true
	}
	if !u.IsAdmin {
		writeError(w, 403, "You cannot access this user")
		return nil, false
	}
	target, ok := a.Store.FindUser(pathID)
	if !ok {
		writeError(w, 404, "User not found")
		return nil, false
	}
	return target, true
}

// queryParams is a case-insensitive view over the request query. Jellyfin's
// ASP.NET binder matches query names case-insensitively, and third-party
// clients send ParentId / IncludeItemTypes with different casing.
type queryParams url.Values

func (q queryParams) Get(name string) string {
	for k, vs := range q {
		if len(vs) > 0 && strings.EqualFold(k, name) {
			return vs[0]
		}
	}
	return ""
}

func queryValues(r *http.Request) queryParams {
	return queryParams(r.URL.Query())
}

// requestUserID resolves the target user for both the 12.x routes (userId
// query) and the legacy user scoped routes (/Users/{userId}/...).
func requestUserID(r *http.Request, pathID string) string {
	if id := normalizeID(pathID); id != "" {
		return id
	}
	return queryValues(r).Get("userId")
}

// canSeeLibrary reports whether the user may browse a library. Admins and
// users without an explicit restriction see everything.
func canSeeLibrary(u *model.User, libraryID string) bool {
	if u == nil || u.IsAdmin || len(u.AllowedLibraries) == 0 {
		return true
	}
	for _, id := range u.AllowedLibraries {
		if id == libraryID {
			return true
		}
	}
	return false
}

func canSeeItem(u *model.User, it *model.Item) bool {
	return it != nil && canSeeLibrary(u, it.LibraryID)
}

// Public endpoints --------------------------------------------------------

// rootItemID is a stable, UUID-shaped id for the virtual root item.
const rootItemID = "00000000000000000000000000000001"

func (a *API) rootDTO() itemDTO {
	it := rootViewItem(a.Store.Settings().ServerName)
	return itemDTO{
		Name: it.Name, ServerId: a.Store.ServerID(), Id: rootItemID, SortName: it.SortName,
		Type: "CollectionFolder", IsFolder: true,
		ImageTags:         map[string]string{"Primary": imageTag(it, "Primary")},
		BackdropImageTags: []string{}, ParentBackdropImageTags: []string{},
		PlayAccess: "Full", LocationType: "Virtual",
		UserData: &userItemData{ItemId: rootItemID, Key: rootItemID},
	}
}

func (a *API) handleRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.rootDTO())
}

func (a *API) handlePublicInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"LocalAddress":           "",
		"ServerName":             a.Store.Settings().ServerName,
		"Version":                ApiVersion,
		"ProductName":            "Jellyfin Server",
		"OperatingSystem":        systemOS(),
		"Id":                     a.Store.ServerID(),
		"StartupWizardCompleted": a.Store.SetupComplete(),
	})
}

func (a *API) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireUser(w, r); !ok {
		return
	}
	s := a.Store.Settings()
	writeJSON(w, 200, map[string]any{
		"ServerName":                 s.ServerName,
		"Version":                    ApiVersion,
		"ProductName":                "Jellyfin Server",
		"Id":                         a.Store.ServerID(),
		"LocalAddress":               "",
		"OperatingSystem":            systemOS(),
		"OperatingSystemDisplayName": systemOS(),
		"SystemArchitecture":         systemArchitecture(),
		"EncoderLocation":            "System",
		"PackageName":                "",
		"HasUpdateAvailable":         false,
		"StartupWizardCompleted":     a.Store.SetupComplete(),
		"HasPendingRestart":          false,
		"IsShuttingDown":             false,
		"SupportsLibraryMonitor":     false,
		"WebSocketPortNumber":        0,
		"CanSelfRestart":             false,
		"CanLaunchWebBrowser":        false,
		"ProgramDataPath":            a.DataDir,
		"WebPath":                    "/",
		"ItemsByNamePath":            "",
		"CachePath":                  a.DataDir,
		"LogPath":                    a.DataDir,
		"InternalMetadataPath":       a.DataDir,
		"TranscodingTempPath":        a.DataDir,
		"CompletedInstallations":     []any{},
		"CastReceiverApplications":   []any{},
	})
}

func systemOS() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux"
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return runtime.GOOS
	}
}

func systemArchitecture() string {
	switch runtime.GOARCH {
	case "amd64":
		return "X64"
	case "arm64":
		return "Arm64"
	case "386":
		return "X86"
	case "arm":
		return "Arm"
	default:
		return runtime.GOARCH
	}
}

func (a *API) handleBranding(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"LoginDisclaimer":     "",
		"CustomCss":           "",
		"SplashscreenEnabled": false,
	})
}

func (a *API) handlePublicUsers(w http.ResponseWriter, r *http.Request) {
	// The route exists for Jellyfin client compatibility, but account names are
	// not public. Jellyfin also returns an empty list by default (new users are
	// hidden), and a populated list only makes password guessing easier.
	writeJSON(w, 200, []userDTO{})
}

// indexFoldASCII finds sub in s, ignoring ASCII case. Unlike
// strings.Index(strings.ToLower(s), ...) it never rewrites the haystack:
// ToLower expands invalid UTF-8 bytes into U+FFFD, which shifts every offset
// after them and made values such as Version="1.0.0" parse as ".0.0" whenever
// an earlier value contained a non-ASCII character.
func indexFoldASCII(s, sub string) int {
	if sub == "" {
		return 0
	}
	n := len(sub)
	for i := 0; i+n <= len(s); i++ {
		match := true
		for j := 0; j < n; j++ {
			c, d := s[i+j], sub[j]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if 'A' <= d && d <= 'Z' {
				d += 'a' - 'A'
			}
			if c != d {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func mediaBrowserParam(header, name string) string {
	idx := indexFoldASCII(header, name+"=")
	if idx < 0 {
		return ""
	}
	s := strings.TrimSpace(header[idx+len(name)+1:])
	s = strings.TrimPrefix(s, `"`)
	if j := strings.IndexAny(s, `",`); j >= 0 {
		s = s[:j]
	}
	return strings.TrimSpace(strings.Trim(s, `"`))
}

// ClientAddress returns the caller's IP. Forwarded headers are trusted only
// when the immediate peer is loopback or private, which covers a local reverse
// proxy but not a client connecting directly to a public interface.
func ClientAddress(r *http.Request) string {
	remote := remoteHost(r.RemoteAddr)
	if isPrivatePeer(remote) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if i := strings.IndexByte(xff, ','); i >= 0 {
				xff = xff[:i]
			}
			if v := strings.TrimSpace(xff); v != "" {
				return v
			}
		}
		if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
			return v
		}
	}
	return remote
}

func remoteHost(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func isPrivatePeer(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

// repairClientText makes a header value safe to store and emit. Browsers send
// header values as bytes (Chrome encodes "·" as 0xB7, not UTF-8), so a raw
// device name can arrive as invalid UTF-8 and later render as U+FFFD. Treat
// such bytes as Latin-1, which is how they were produced.
func repairClientText(s string) string {
	if s == "" || utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

// DecodeClientText reverses the percent-encoding some clients apply to
// user-visible strings such as their device name ("真我GT6" arrives encoded)
// and repairs Latin-1 header bytes. Invalid escapes are left untouched.
func DecodeClientText(s string) string {
	s = repairClientText(s)
	if !strings.Contains(s, "%") {
		return s
	}
	v, err := url.PathUnescape(s)
	if err != nil || v == "" {
		return s
	}
	return repairClientText(v)
}

// SessionMetaFromRequest reads the device metadata Jellyfin clients send in
// their X-Emby-* headers or MediaBrowser authorization header. Values are left
// empty when the client does not provide them, so callers can decide whether
// to fall back or keep previously stored data.
func SessionMetaFromRequest(r *http.Request) store.SessionMeta {
	auth := r.Header.Get("X-Emby-Authorization")
	if auth == "" {
		auth = r.Header.Get("Authorization")
	}
	pick := func(header, param string) string {
		if v := r.Header.Get(header); v != "" {
			return v
		}
		return mediaBrowserParam(auth, param)
	}
	return store.SessionMeta{
		DeviceID:   DecodeClientText(pick("X-Emby-Device-Id", "DeviceId")),
		DeviceName: DecodeClientText(pick("X-Emby-Device-Name", "Device")),
		Client:     DecodeClientText(pick("X-Emby-Client", "Client")),
		Version:    DecodeClientText(pick("X-Emby-Client-Version", "Version")),
		Address:    ClientAddress(r),
	}
}

// DeviceLabel derives a readable device name from the user agent, for clients
// that do not send X-Emby-Device-Name. The format matches the web UI's
// "Linux · Chrome" style.
func DeviceLabel(r *http.Request) string {
	ua := r.UserAgent()
	osName := ""
	switch {
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"), strings.Contains(ua, "iPod"):
		osName = "iOS"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "CrOS"):
		osName = "ChromeOS"
	case strings.Contains(ua, "Mac OS X"), strings.Contains(ua, "Macintosh"):
		osName = "macOS"
	case strings.Contains(ua, "Linux"):
		osName = "Linux"
	}
	browser := ""
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/"):
		browser = "Opera"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	switch {
	case osName != "" && browser != "":
		return osName + " · " + browser
	case browser != "":
		return browser
	case osName != "":
		return osName
	}
	return "Browser"
}

func (a *API) handleAuthenticate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"Username"`
		Pw       string `json:"Pw"`
		Password string `json:"Password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, 400, "Invalid request format")
		return
	}
	pass := body.Pw
	if pass == "" {
		pass = body.Password
	}
	username := strings.TrimSpace(body.Username)
	key := a.loginKey(r, username)
	if wait, allowed := a.loginBlocked(key); !allowed {
		seconds := int(wait.Seconds())
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeError(w, 429, "Too many login attempts; try again later")
		return
	}
	if !a.acquireLogin(r.Context()) {
		w.Header().Set("Retry-After", "2")
		writeError(w, 429, "Too many login attempts; try again later")
		return
	}
	defer a.releaseLogin()
	u, ok := a.Store.Authenticate(username, pass)
	if !ok {
		a.loginFailed(key)
		writeError(w, 401, "Invalid username or password")
		return
	}
	a.loginSucceeded(key)
	now := time.Now().UTC()
	meta := SessionMetaFromRequest(r)
	client, deviceName, clientVersion := meta.Client, meta.DeviceName, meta.Version
	if deviceName == "" {
		deviceName = DeviceLabel(r)
		meta.DeviceName = deviceName
	}
	token, err := a.Store.IssueToken(u.ID, store.SessionMeta{
		DeviceID:   meta.DeviceID,
		DeviceName: deviceName,
		Client:     client,
		Version:    clientVersion,
		Address:    meta.Address,
	})
	if err != nil {
		writeError(w, 500, "Could not create a session")
		return
	}
	log.Printf("Login: user=%q client=%q device=%q version=%q",
		u.Name, client, deviceName, clientVersion,
	)
	writeJSON(w, 200, map[string]any{
		"User":        buildUserDTO(u, a.Store.ServerID(), a.Store.Settings().ServerName),
		"AccessToken": token,
		"ServerId":    a.Store.ServerID(),
		"SessionInfo": map[string]any{
			"Id":                    randomHex(12),
			"UserId":                u.ID,
			"UserName":              u.Name,
			"DeviceId":              meta.DeviceID,
			"DeviceName":            deviceName,
			"DeviceType":            "",
			"Client":                client,
			"ApplicationVersion":    clientVersion,
			"ServerId":              a.Store.ServerID(),
			"RemoteEndPoint":        r.RemoteAddr,
			"LastActivityDate":      now.Format("2006-01-02T15:04:05.0000000Z"),
			"LastPlaybackCheckIn":   now.Format("2006-01-02T15:04:05.0000000Z"),
			"IsActive":              true,
			"SupportsMediaControl":  true,
			"SupportsRemoteControl": false,
			"HasCustomDeviceName":   false,
			"PlayableMediaTypes":    []string{"Video"},
			"SupportedCommands":     []string{},
			"PlayState": map[string]any{
				"PositionTicks":       0,
				"CanSeek":             true,
				"IsPaused":            false,
				"IsMuted":             false,
				"VolumeLevel":         100,
				"AudioStreamIndex":    1,
				"SubtitleStreamIndex": -1,
				"MediaSourceId":       "",
				"PlayMethod":          "DirectPlay",
				"RepeatMode":          "RepeatNone",
				"PlaybackOrder":       "Default",
			},
			"Capabilities": map[string]any{
				"PlayableMediaTypes":           []string{"Video"},
				"SupportedCommands":            []string{},
				"SupportsMediaControl":         true,
				"SupportsPersistentIdentifier": true,
			},
		},
	})
}

func (a *API) handleMe(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, buildUserDTO(u, a.Store.ServerID(), a.Store.Settings().ServerName))
}

func (a *API) handleUser(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, r.PathValue("userId"))
	if !ok {
		return
	}
	writeJSON(w, 200, buildUserDTO(u, a.Store.ServerID(), a.Store.Settings().ServerName))
}

// Views -------------------------------------------------------------------

func (a *API) handleViews(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	views := a.Catalog.Views()
	items := make([]itemDTO, 0, len(views))
	for _, v := range views {
		if !canSeeLibrary(u, v.Library.ID) {
			continue
		}
		items = append(items, buildViewDTO(v.Library, v.ItemCount, a.Store.ServerID(), u.ID))
	}
	writeJSON(w, 200, queryResult{Items: items, TotalRecordCount: len(items), StartIndex: 0})
}

// Items -------------------------------------------------------------------

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func intList(s string) []int {
	out := []int{}
	for _, p := range splitList(s) {
		if v, err := strconv.Atoi(p); err == nil {
			out = append(out, v)
		}
	}
	return out
}

func boolValue(v queryParams, name string) (bool, bool) {
	raw := v.Get(name)
	if raw == "" {
		return false, false
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return b, true
}

func boolParam(r *http.Request, name string) (bool, bool) {
	return boolValue(queryValues(r), name)
}

type itemQueryOptions struct {
	filters    []string
	isFavorite *bool
	isPlayed   *bool
	mediaTypes []string
	excludeIDs map[string]bool
	genreIDs   []string
	personIDs  []string
	person     string
	userData   bool
	images     bool
	totalCount bool
}

func (a *API) parseItemsQuery(r *http.Request) (catalog.Query, itemQueryOptions) {
	v := queryValues(r)
	q := catalog.Query{
		ParentID: normalizeID(v.Get("parentId")),
		Search:   v.Get("searchTerm"),
		Start:    hls.ParseInt(v.Get("startIndex"), 0),
		Limit:    hls.ParseInt(v.Get("limit"), 0),
		IDs:      normalizeIDs(splitList(v.Get("ids"))),
	}
	if sortBy := splitList(v.Get("sortBy")); len(sortBy) > 0 {
		q.SortBy = sortBy[0]
	}
	if sortOrder := splitList(v.Get("sortOrder")); len(sortOrder) > 0 {
		q.Desc = strings.EqualFold(sortOrder[0], "Descending")
	}
	q.Types = splitList(v.Get("includeItemTypes"))
	q.ExcludeTypes = splitList(v.Get("excludeItemTypes"))
	q.Genres = splitList(v.Get("genres"))
	if len(q.Genres) == 0 {
		q.Genres = splitList(v.Get("genre"))
	}
	q.Years = intList(v.Get("years"))
	if len(q.Years) == 0 {
		q.Years = intList(v.Get("year"))
	}
	q.Recursive, _ = boolValue(v, "recursive")
	if f, ok := boolValue(v, "isFolder"); ok {
		q.IsFolder = &f
	}
	if q.Search != "" {
		q.Recursive = true
		if len(q.Types) == 0 {
			q.Types = []string{model.TypeMovie, model.TypeSeries, model.TypeEpisode}
		}
	}
	opts := itemQueryOptions{
		filters:    splitList(v.Get("filters")),
		mediaTypes: splitList(v.Get("mediaTypes")),
		genreIDs:   normalizeIDs(splitList(v.Get("genreIds"))),
		personIDs:  normalizeIDs(splitList(v.Get("personIds"))),
		person:     v.Get("person"),
		userData:   true,
		images:     true,
		totalCount: true,
	}
	if b, ok := boolValue(v, "isFavorite"); ok {
		opts.isFavorite = &b
	}
	if b, ok := boolValue(v, "isPlayed"); ok {
		opts.isPlayed = &b
	}
	if b, ok := boolValue(v, "enableUserData"); ok {
		opts.userData = b
	}
	if b, ok := boolValue(v, "enableImages"); ok {
		opts.images = b
	}
	if b, ok := boolValue(v, "enableTotalRecordCount"); ok {
		opts.totalCount = b
	}
	if ids := normalizeIDs(splitList(v.Get("excludeItemIds"))); len(ids) > 0 {
		opts.excludeIDs = make(map[string]bool, len(ids))
		for _, id := range ids {
			opts.excludeIDs[id] = true
		}
	}
	return q, opts
}

// genreNamesFor resolves genre ids to display names once per request so the
// per-item filter does not hash every genre of every candidate.
func (a *API) genreNamesFor(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if name, ok := a.Catalog.Genre(strings.ToLower(id)); ok {
			out = append(out, name)
		}
	}
	return out
}

// personNamesFor resolves person ids to display names once per request.
func (a *API) personNamesFor(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if p, ok := a.Catalog.Person(strings.ToLower(id)); ok {
			out = append(out, p.Name)
		}
	}
	return out
}

func lowerList(list []string) []string {
	if len(list) == 0 {
		return list
	}
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = strings.ToLower(v)
	}
	return out
}

func matchesGenreNames(it *model.Item, names []string) bool {
	for _, g := range it.Genres {
		g = strings.TrimSpace(g)
		for _, want := range names {
			if strings.EqualFold(g, want) {
				return true
			}
		}
	}
	return false
}

func matchesPersonNames(it *model.Item, names []string) bool {
	for _, p := range it.People {
		name := strings.TrimSpace(p.Name)
		for _, want := range names {
			if strings.EqualFold(name, want) {
				return true
			}
		}
	}
	return false
}

func matchesPersonName(it *model.Item, name string) bool {
	for _, p := range it.People {
		if strings.Contains(strings.ToLower(p.Name), name) {
			return true
		}
	}
	return false
}

// mediaTypeMatches expects lowered media types.
func mediaTypeMatches(it *model.Item, mediaTypes []string) bool {
	for _, mt := range mediaTypes {
		switch mt {
		case "video":
			if it.Type == model.TypeMovie || it.Type == model.TypeEpisode {
				return true
			}
		case "":
			return true
		}
	}
	return false
}

func (a *API) handleItems(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	q, opts := a.parseItemsQuery(r)
	if len(q.Types) == 0 && q.ParentID == "" {
		q.Types = []string{model.TypeMovie, model.TypeSeries, model.TypeSeason, model.TypeEpisode}
	}
	// Trailers and other extras hang off their movie or series and are read
	// through SpecialFeatures. A recursive browse without an explicit type
	// filter must not list them as separate titles.
	if len(q.Types) == 0 {
		q.ExcludeTypes = append(q.ExcludeTypes, model.TypeVideo)
	}
	// Only state-dependent filters need the whole history. Plain browsing
	// loads state for the returned page after the catalog query.
	needsState := opts.isFavorite != nil || opts.isPlayed != nil || hasUserStateFilter(opts.filters)
	var uv *userState
	var playedIDs, favIDs, resume map[string]bool
	if needsState {
		uv = a.userState(u, true)
		userData := uv.loadAll()
		playedIDs = make(map[string]bool, len(userData))
		favIDs = make(map[string]bool, len(userData))
		resume = make(map[string]bool, len(userData))
		for id, ud := range userData {
			if ud.Played {
				playedIDs[id] = true
			} else if ud.PositionTicks > 0 {
				resume[id] = true
			}
			if ud.Favorite {
				favIDs[id] = true
			}
		}
	}
	// Resolve the filters once: keep runs for every candidate, so building
	// maps or hashing ids inside it would allocate per item.
	mediaTypes := lowerList(opts.mediaTypes)
	genreNames := a.genreNamesFor(opts.genreIDs)
	personNames := a.personNamesFor(opts.personIDs)
	personNeedle := strings.ToLower(strings.TrimSpace(opts.person))
	// Most accounts can see every library. Hoist that decision out of the
	// per-item loop so a plain browse does not call canSeeLibrary for every
	// candidate.
	restrictLibraries := u != nil && !u.IsAdmin && len(u.AllowedLibraries) > 0
	needsKeep := restrictLibraries || len(opts.excludeIDs) > 0 ||
		opts.isFavorite != nil || opts.isPlayed != nil ||
		len(mediaTypes) > 0 || len(opts.genreIDs) > 0 ||
		len(opts.personIDs) > 0 || personNeedle != "" || len(opts.filters) > 0
	var keep func(*model.Item) bool
	if needsKeep {
		keep = func(it *model.Item) bool {
			if restrictLibraries && !canSeeLibrary(u, it.LibraryID) {
				return false
			}
			if len(opts.excludeIDs) > 0 && opts.excludeIDs[it.ID] {
				return false
			}
			if opts.isFavorite != nil && favIDs[it.ID] != *opts.isFavorite {
				return false
			}
			if opts.isPlayed != nil && playedIDs[it.ID] != *opts.isPlayed {
				return false
			}
			if len(mediaTypes) > 0 && !mediaTypeMatches(it, mediaTypes) {
				return false
			}
			if len(opts.genreIDs) > 0 && !matchesGenreNames(it, genreNames) {
				return false
			}
			if len(opts.personIDs) > 0 && !matchesPersonNames(it, personNames) {
				return false
			}
			if personNeedle != "" && !matchesPersonName(it, personNeedle) {
				return false
			}
			for _, f := range opts.filters {
				switch strings.ToLower(f) {
				case "isplayed":
					if !playedIDs[it.ID] {
						return false
					}
				case "isunplayed":
					if playedIDs[it.ID] {
						return false
					}
				case "isfavorite":
					if !favIDs[it.ID] {
						return false
					}
				case "isresumable":
					if _, ok := resume[it.ID]; !ok {
						return false
					}
				}
			}
			return true
		}
	}
	items, total := a.Catalog.Query(q, keep)
	if uv == nil {
		if opts.userData {
			uv = a.userStateWithData(u, a.Store.UserItemDataFor(u.ID, pageStateIDs(a.Catalog, items)))
		} else {
			uv = a.userState(nil, false)
		}
	}
	out := make([]itemDTO, 0, len(items))
	for _, it := range items {
		dto := a.buildItem(it, uv, false, "")
		if !opts.userData {
			dto.UserData = nil
		}
		if !opts.images {
			dto.ImageTags = map[string]string{}
			dto.BackdropImageTags = []string{}
			dto.ParentBackdropImageTags = []string{}
		}
		out = append(out, dto)
	}
	if !opts.totalCount {
		total = 0
	}
	writeJSON(w, 200, queryResult{Items: out, TotalRecordCount: total, StartIndex: q.Start})
}

// pageStateIDs expands series and season rows to their episodes, because
// UserData for a folder reports how many of its episodes were watched.
func pageStateIDs(cat *catalog.Catalog, items []*model.Item) []string {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
		switch it.Type {
		case model.TypeSeries:
			for _, ep := range cat.SeriesEpisodes(it.ID) {
				ids = append(ids, ep.ID)
			}
		case model.TypeSeason:
			for _, ep := range cat.Children(it.ID) {
				if ep.Type == model.TypeEpisode {
					ids = append(ids, ep.ID)
				}
			}
		}
	}
	return ids
}

func hasUserStateFilter(filters []string) bool {
	for _, f := range filters {
		switch strings.ToLower(f) {
		case "isplayed", "isunplayed", "isfavorite", "isresumable":
			return true
		}
	}
	return false
}

func (a *API) handleSuggestions(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	if mediaTypes := splitList(queryValues(r).Get("mediaType")); len(mediaTypes) > 0 && !containsFold(mediaTypes, "Video") {
		writeJSON(w, 200, queryResult{Items: []itemDTO{}, TotalRecordCount: 0, StartIndex: 0})
		return
	}
	start := hls.ParseInt(queryValues(r).Get("startIndex"), 0)
	limit := hls.ParseInt(queryValues(r).Get("limit"), 6)
	if limit <= 0 {
		limit = 6
	}
	if limit > 50 {
		limit = 50
	}
	types := splitList(queryValues(r).Get("type"))
	if len(types) == 0 {
		types = splitList(queryValues(r).Get("includeItemTypes"))
	}
	if len(types) == 0 {
		types = []string{model.TypeMovie, model.TypeSeries}
	}
	q := catalog.Query{
		Types:     types,
		Recursive: true,
		Start:     start,
		Limit:     limit,
		SortBy:    "CommunityRating",
		Desc:      true,
	}
	items, total := a.Catalog.Query(q, func(it *model.Item) bool {
		return canSeeItem(u, it)
	})
	uv := a.userStateWithData(u, a.Store.UserItemDataFor(u.ID, pageStateIDs(a.Catalog, items)))
	out := make([]itemDTO, 0, len(items))
	for _, it := range items {
		out = append(out, a.buildItem(it, uv, false, ""))
	}
	if b, ok := boolParam(r, "enableTotalRecordCount"); !ok || !b {
		total = 0
	}
	writeJSON(w, 200, queryResult{Items: out, TotalRecordCount: total, StartIndex: start})
}

func containsFold(list []string, want string) bool {
	for _, v := range list {
		if strings.EqualFold(v, want) {
			return true
		}
	}
	return false
}

func (a *API) handleResume(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	v := queryValues(r)
	parent := normalizeID(v.Get("parentId"))
	types := splitList(v.Get("includeItemTypes"))
	excludeTypes := splitList(v.Get("excludeItemTypes"))
	mediaTypes := lowerList(splitList(v.Get("mediaTypes")))
	search := strings.ToLower(v.Get("searchTerm"))
	resume := a.Store.ResumableIDs(u.ID)
	list := make([]*model.Item, 0, len(resume))
	for _, id := range resume {
		it, ok := a.Catalog.Get(normalizeID(id))
		if !ok || !canSeeItem(u, it) {
			continue
		}
		if it.Type != model.TypeMovie && it.Type != model.TypeEpisode {
			continue
		}
		if len(types) > 0 && !containsFold(types, it.Type) {
			continue
		}
		if containsFold(excludeTypes, it.Type) {
			continue
		}
		if len(mediaTypes) > 0 && !mediaTypeMatches(it, mediaTypes) {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(it.Name), search) {
			continue
		}
		if parent != "" && it.LibraryID != parent && it.ParentID != parent && it.SeriesID != parent && it.SeasonID != parent {
			continue
		}
		list = append(list, it)
	}
	start := hls.ParseInt(v.Get("startIndex"), 0)
	limit := hls.ParseInt(v.Get("limit"), 20)
	total := len(list)
	start, end := catalog.PageBounds(start, limit, total)
	uv := a.userStateWithData(u, a.Store.UserItemDataFor(u.ID, pageStateIDs(a.Catalog, list[start:end])))
	out := make([]itemDTO, 0, end-start)
	for _, it := range list[start:end] {
		out = append(out, a.buildItem(it, uv, false, ""))
	}
	if b, ok := boolParam(r, "enableTotalRecordCount"); ok && !b {
		total = 0
	}
	writeJSON(w, 200, queryResult{Items: out, TotalRecordCount: total, StartIndex: start})
}

func (a *API) handleLatest(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	v := queryValues(r)
	parent := normalizeID(v.Get("parentId"))
	limit := hls.ParseInt(v.Get("limit"), 20)
	types := splitList(v.Get("includeItemTypes"))
	group := true
	if b, ok := boolParam(r, "groupItems"); ok {
		group = b
	}
	var played *bool
	if b, ok := boolParam(r, "isPlayed"); ok {
		played = &b
	}
	var candidates []*model.Item
	if parent != "" {
		if p, ok := a.Catalog.Get(parent); ok {
			if !canSeeItem(u, p) {
				writeJSON(w, 200, []itemDTO{})
				return
			}
		} else if !canSeeLibrary(u, parent) {
			writeJSON(w, 200, []itemDTO{})
			return
		}
		candidates, _ = a.Catalog.Query(catalog.Query{ParentID: parent, Recursive: true}, nil)
	} else {
		candidates = a.Catalog.All()
	}
	if len(types) == 0 {
		types = []string{model.TypeMovie, model.TypeSeries, model.TypeEpisode}
	}
	groupEpisodes := group && (len(v.Get("includeItemTypes")) == 0 || containsFold(types, model.TypeSeries))
	playedIDs := a.Store.PlayedIDs(u.ID)
	seen := map[string]bool{}
	items := make([]*model.Item, 0, len(candidates))
	for _, it := range candidates {
		if !canSeeItem(u, it) || !containsFold(types, it.Type) {
			continue
		}
		if played != nil && playedIDs[it.ID] != *played {
			continue
		}
		if groupEpisodes && it.Type == model.TypeEpisode && it.SeriesID != "" {
			series, ok := a.Catalog.Get(it.SeriesID)
			if !ok || !canSeeItem(u, series) {
				continue
			}
			it = series
		}
		if seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].AddedAt.Equal(items[j].AddedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].AddedAt.After(items[j].AddedAt)
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	uv := a.userState(u, true)
	out := make([]itemDTO, 0, len(items))
	for _, it := range items {
		out = append(out, a.buildItem(it, uv, false, ""))
	}
	writeJSON(w, 200, out)
}

func (a *API) handleItem(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	id := normalizeID(r.PathValue("itemId"))
	if it, ok := a.Catalog.Get(id); ok {
		if !canSeeItem(u, it) {
			writeError(w, 404, "Item does not exist")
			return
		}
		writeJSON(w, 200, a.buildItem(it, a.userState(u, false), true, a.tokenFromRequest(r)))
		return
	}
	// Native clients address library views and the virtual root as items, both
	// for details and for artwork. Resolve them instead of returning 404.
	if id == rootItemID {
		writeJSON(w, 200, a.rootDTO())
		return
	}
	for _, v := range a.Catalog.Views() {
		if v.Library.ID != id {
			continue
		}
		if !canSeeLibrary(u, v.Library.ID) {
			writeError(w, 404, "Item does not exist")
			return
		}
		writeJSON(w, 200, buildViewDTO(v.Library, v.ItemCount, a.Store.ServerID(), u.ID))
		return
	}
	if it, ok := a.virtualItem(id); ok {
		writeJSON(w, 200, a.buildItem(it, a.userState(u, false), false, a.tokenFromRequest(r)))
		return
	}
	writeError(w, 404, "Item does not exist")
}

// handleSpecialFeatures lists the trailers and extras that were scanned from
// the trailers/extras folders of a movie or series.
func (a *API) handleSpecialFeatures(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok || !canSeeItem(u, it) {
		writeError(w, 404, "Item does not exist")
		return
	}
	uv := a.userState(u, true)
	out := []itemDTO{}
	for _, child := range a.Catalog.Children(it.ID) {
		if child.Type != model.TypeVideo {
			continue
		}
		out = append(out, a.buildItem(child, uv, false, a.tokenFromRequest(r)))
	}
	writeJSON(w, 200, out)
}

func (a *API) handleSimilar(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok || !canSeeItem(u, it) {
		writeError(w, 404, "Item does not exist")
		return
	}
	limit := hls.ParseInt(queryValues(r).Get("limit"), 12)
	if limit <= 0 {
		limit = 12
	}
	if limit > 50 {
		limit = 50
	}

	// Genre overlap is a cheap fallback for items that have no embedding yet.
	genre := map[string]bool{}
	for _, g := range it.Genres {
		genre[g] = true
	}
	scores := map[string]float64{}
	all, _ := a.Catalog.Query(catalog.Query{ParentID: it.LibraryID, Recursive: true, Limit: 500}, nil)
	for _, cand := range all {
		if !similarCandidate(it, cand) {
			continue
		}
		overlap := 0
		for _, g := range cand.Genres {
			if genre[g] {
				overlap++
			}
		}
		if overlap == 0 {
			continue
		}
		basis := len(it.Genres)
		if len(cand.Genres) > basis {
			basis = len(cand.Genres)
		}
		if basis == 0 {
			basis = 1
		}
		scores[cand.ID] = 0.35 * float64(overlap) / float64(basis)
	}

	// Semantic neighbours dominate when embeddings are available. Episodes
	// borrow their series vector because episode embeddings describe an
	// individual episode, not the show as a whole.
	st := a.Store.Settings()
	if st.AISearchEnabled && a.Vectors != nil && a.Vectors.Count() > 0 && a.Vectors.Model() == st.AIEmbeddingModel {
		vec, ok := a.Vectors.Vector(it.ID)
		if !ok && it.SeriesID != "" {
			vec, ok = a.Vectors.Vector(it.SeriesID)
		}
		if ok {
			hits := a.Vectors.Search(vec, limit*8, func(id string) bool {
				if id == it.ID || id == it.SeriesID || id == it.SeasonID {
					return false
				}
				cand, ok := a.Catalog.Get(id)
				return ok && similarCandidate(it, cand) && canSeeItem(u, cand)
			})
			for _, hit := range hits {
				if hit.Score <= 0.15 {
					continue
				}
				scores[hit.ID] += 0.65 * float64(hit.Score)
			}
		}
	}

	ids := make([]string, 0, len(scores))
	for id := range scores {
		ids = append(ids, id)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		if scores[ids[i]] != scores[ids[j]] {
			return scores[ids[i]] > scores[ids[j]]
		}
		return ids[i] < ids[j]
	})
	if len(ids) > limit {
		ids = ids[:limit]
	}
	uv := a.userState(u, true)
	out := make([]itemDTO, 0, len(ids))
	for _, id := range ids {
		cand, ok := a.Catalog.Get(id)
		if !ok || !canSeeItem(u, cand) {
			continue
		}
		out = append(out, a.buildItem(cand, uv, false, ""))
	}
	writeJSON(w, 200, queryResult{Items: out, TotalRecordCount: len(out), StartIndex: 0})
}

// similarCandidate reports whether cand is a meaningful recommendation for
// src: a different movie or series that the user is allowed to see.
func similarCandidate(src, cand *model.Item) bool {
	if src == nil || cand == nil || cand.ID == src.ID {
		return false
	}
	if cand.LibraryID != src.LibraryID {
		return false
	}
	return cand.Type == model.TypeMovie || cand.Type == model.TypeSeries
}

// Shows -------------------------------------------------------------------

func (a *API) handleSeasons(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	seriesID := normalizeID(r.PathValue("seriesId"))
	series, ok := a.Catalog.Get(seriesID)
	if !ok || !canSeeItem(u, series) {
		writeError(w, 404, "Series not found")
		return
	}
	children := a.Catalog.Children(seriesID)
	uv := a.userState(u, true)
	out := make([]itemDTO, 0, len(children))
	for _, it := range children {
		if it.Type == model.TypeSeason {
			out = append(out, a.buildItem(it, uv, false, ""))
		}
	}
	writeJSON(w, 200, queryResult{Items: out, TotalRecordCount: len(out), StartIndex: 0})
}

func (a *API) handleEpisodes(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	seriesID := normalizeID(r.PathValue("seriesId"))
	series, ok := a.Catalog.Get(seriesID)
	if !ok || !canSeeItem(u, series) {
		writeError(w, 404, "Series not found")
		return
	}
	v := queryValues(r)
	seasonID := normalizeID(v.Get("seasonId"))
	seasonNumber := hls.ParseInt(v.Get("season"), -1)
	var eps []*model.Item
	if seasonID != "" {
		season, ok := a.Catalog.Get(seasonID)
		// A season id from another series or library must not expose its
		// episodes just because the requested series is visible.
		if !ok || season.Type != model.TypeSeason ||
			(season.SeriesID != series.ID && season.ParentID != series.ID) ||
			!canSeeItem(u, season) {
			writeError(w, 404, "Season not found")
			return
		}
		eps = a.Catalog.Children(seasonID)
	} else {
		eps, _ = a.Catalog.Query(catalog.Query{ParentID: seriesID, Recursive: true, Types: []string{model.TypeEpisode}}, nil)
	}
	sortBy := strings.ToLower(v.Get("sortBy"))
	sortOrder := strings.ToLower(v.Get("sortOrder"))
	sort.SliceStable(eps, func(i, j int) bool {
		var before bool
		switch sortBy {
		case "datecreated", "datelastcontentadded", "premieredate":
			before = eps[i].AddedAt.Before(eps[j].AddedAt)
		case "sortname":
			before = strings.ToLower(eps[i].SortName) < strings.ToLower(eps[j].SortName)
		default:
			if eps[i].SeasonNumber != eps[j].SeasonNumber {
				before = eps[i].SeasonNumber < eps[j].SeasonNumber
			} else {
				before = eps[i].EpisodeNumber < eps[j].EpisodeNumber
			}
		}
		if sortOrder == "descending" {
			return !before
		}
		return before
	})
	uv := a.userState(u, true)
	filtered := make([]itemDTO, 0, len(eps))
	for _, it := range eps {
		if it.Type != model.TypeEpisode || !canSeeItem(u, it) {
			continue
		}
		if seasonNumber >= 0 && it.SeasonNumber != seasonNumber {
			continue
		}
		filtered = append(filtered, a.buildItem(it, uv, false, ""))
	}
	start := hls.ParseInt(v.Get("startIndex"), 0)
	limit := hls.ParseInt(v.Get("limit"), 0)
	total := len(filtered)
	start, end := catalog.PageBounds(start, limit, total)
	writeJSON(w, 200, queryResult{Items: filtered[start:end], TotalRecordCount: total, StartIndex: start})
}

func (a *API) handleNextUp(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	v := queryValues(r)
	seriesID := normalizeID(v.Get("seriesId"))
	limit := hls.ParseInt(v.Get("limit"), 24)
	start := hls.ParseInt(v.Get("startIndex"), 0)
	var seriesList []*model.Item
	if seriesID != "" {
		if it, ok := a.Catalog.Get(seriesID); ok && it.Type == model.TypeSeries && canSeeItem(u, it) {
			seriesList = append(seriesList, it)
		}
	} else {
		for _, lib := range a.Catalog.Views() {
			if !canSeeLibrary(u, lib.Library.ID) {
				continue
			}
			seriesList = append(seriesList, a.Catalog.LibrarySeries(lib.Library.ID)...)
		}
	}
	// Walk the user's history once instead of every episode of every series:
	// map each watched episode to its position in the precomputed series order.
	allowed := make(map[string]bool, len(seriesList))
	for _, series := range seriesList {
		allowed[series.ID] = true
	}
	type seriesState struct {
		lastPlayed, inProgress int
		activity               time.Time
	}
	states := make(map[string]*seriesState, len(seriesList))
	a.Store.WalkUserItemData(u.ID, func(id string, ud store.UserData) bool {
		if !ud.Played && ud.PositionTicks <= 0 {
			return true
		}
		series, idx, ok := a.Catalog.EpisodePosition(id)
		if !ok || !allowed[series] {
			return true
		}
		st := states[series]
		if st == nil {
			st = &seriesState{lastPlayed: -1, inProgress: -1}
			states[series] = st
		}
		if ud.Played {
			if idx > st.lastPlayed {
				st.lastPlayed = idx
			}
		} else if idx > st.inProgress {
			st.inProgress = idx
		}
		if ud.LastPlayed.After(st.activity) {
			st.activity = ud.LastPlayed
		}
		return true
	})
	// One entry per series: its next unwatched episode plus when the series was
	// last watched. Series that were never started are skipped so this stays a
	// "what's next" rail instead of listing every first episode, and a series
	// that is mid-episode is left to Continue Watching so both rails never show
	// the same card.
	type nextUp struct {
		item *model.Item
		at   time.Time
	}
	var picked []nextUp
	for _, series := range seriesList {
		st := states[series.ID]
		if st == nil || st.inProgress >= 0 || st.lastPlayed < 0 {
			continue
		}
		eps := a.Catalog.SeriesEpisodes(series.ID)
		if idx := st.lastPlayed + 1; idx < len(eps) {
			picked = append(picked, nextUp{item: eps[idx], at: st.activity})
		}
	}
	sort.SliceStable(picked, func(i, j int) bool {
		if !picked[i].at.Equal(picked[j].at) {
			return picked[i].at.After(picked[j].at)
		}
		return picked[i].item.AddedAt.After(picked[j].item.AddedAt)
	})
	out := make([]*model.Item, len(picked))
	for i, p := range picked {
		out[i] = p.item
	}
	total := len(out)
	start, end := catalog.PageBounds(start, limit, total)
	items := make([]itemDTO, 0, end-start)
	if end > start {
		page := out[start:end]
		uv := a.userStateWithData(u, a.Store.UserItemDataFor(u.ID, pageStateIDs(a.Catalog, page)))
		for _, it := range page {
			items = append(items, a.buildItem(it, uv, false, ""))
		}
	}
	writeJSON(w, 200, queryResult{Items: items, TotalRecordCount: total, StartIndex: start})
}

func (a *API) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	v := queryValues(r)
	term := strings.TrimSpace(v.Get("searchTerm"))
	if term == "" {
		writeError(w, 400, "searchTerm is required")
		return
	}
	types := splitList(v.Get("includeItemTypes"))
	if len(types) == 0 {
		types = []string{model.TypeMovie, model.TypeSeries, model.TypeEpisode}
	}
	start := hls.ParseInt(v.Get("startIndex"), 0)
	limit := hls.ParseInt(v.Get("limit"), 30)
	q := catalog.Query{
		Search:    term,
		Recursive: true,
		Types:     types,
		Start:     start,
		Limit:     limit,
		ParentID:  normalizeID(v.Get("parentId")),
	}
	items, total := a.Catalog.Query(q, func(it *model.Item) bool { return canSeeItem(u, it) })
	hints := make([]map[string]any, 0, len(items))
	for _, it := range items {
		h := map[string]any{
			"ItemId":          it.ID,
			"Id":              it.ID,
			"Name":            it.Name,
			"Type":            it.Type,
			"MediaType":       mediaTypeOf(it),
			"ProductionYear":  it.Year,
			"RunTimeTicks":    it.RuntimeTicks,
			"SeriesName":      it.SeriesName,
			"PrimaryImageTag": imageTag(it, "Primary"),
			// Required by SearchHint models even when there are no artists.
			"Artists": []string{},
		}
		if it.Type == model.TypeEpisode {
			h["IndexNumber"] = it.EpisodeNumber
			h["ParentIndexNumber"] = it.SeasonNumber
		}
		hints = append(hints, h)
	}
	writeJSON(w, 200, map[string]any{"SearchHints": hints, "TotalRecordCount": total})
}

func mediaTypeOf(it *model.Item) string {
	if it.Type == model.TypeMovie || it.Type == model.TypeEpisode {
		return "Video"
	}
	return ""
}

// User item flags ---------------------------------------------------------

func (a *API) handlePlayed(played bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
		if !ok {
			return
		}
		it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
		if !ok || !canSeeItem(u, it) {
			writeError(w, 404, "Item does not exist")
			return
		}
		for _, id := range a.itemAndEpisodes(it) {
			a.Store.SetPlayed(u.ID, id, played)
		}
		writeJSON(w, 200, a.buildUserData(it, a.userState(u, false)))
	}
}

func (a *API) itemAndEpisodes(it *model.Item) []string {
	out := []string{it.ID}
	if it.Type == model.TypeSeries || it.Type == model.TypeSeason {
		var eps []*model.Item
		if it.Type == model.TypeSeason {
			eps = a.Catalog.Children(it.ID)
		} else {
			eps, _ = a.Catalog.Query(catalog.Query{ParentID: it.ID, Recursive: true, Types: []string{model.TypeEpisode}, Limit: 1000}, nil)
		}
		for _, e := range eps {
			if e.Type == model.TypeEpisode {
				out = append(out, e.ID)
			}
		}
	}
	return out
}

func (a *API) handleFavorite(fav bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
		if !ok {
			return
		}
		it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
		if !ok || !canSeeItem(u, it) {
			writeError(w, 404, "Item does not exist")
			return
		}
		a.Store.SetFavorite(u.ID, it.ID, fav)
		writeJSON(w, 200, a.buildUserData(it, a.userState(u, false)))
	}
}

func (a *API) handleUserData(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok || !canSeeItem(u, it) {
		writeError(w, 404, "Item does not exist")
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Played                *bool      `json:"Played"`
			IsFavorite            *bool      `json:"IsFavorite"`
			PlaybackPositionTicks *int64     `json:"PlaybackPositionTicks"`
			PlayCount             *int       `json:"PlayCount"`
			LastPlayedDate        *time.Time `json:"LastPlayedDate"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			writeError(w, 400, "Invalid request format")
			return
		}
		if body.IsFavorite != nil {
			a.Store.SetFavorite(u.ID, it.ID, *body.IsFavorite)
		}
		if body.Played != nil {
			a.Store.SetPlayed(u.ID, it.ID, *body.Played)
		}
		if body.PlaybackPositionTicks != nil {
			played := body.Played != nil && *body.Played
			a.Store.SetProgress(u.ID, it.ID, *body.PlaybackPositionTicks, played)
		}
		if body.PlayCount != nil {
			a.Store.SetPlayCount(u.ID, it.ID, *body.PlayCount)
		}
		if body.LastPlayedDate != nil {
			a.Store.SetLastPlayed(u.ID, it.ID, *body.LastPlayedDate)
		}
	}
	writeJSON(w, 200, a.buildUserData(it, a.userState(u, false)))
}

// Playback progress -------------------------------------------------------

type playbackReport struct {
	ItemId                 string `json:"ItemId"`
	MediaSourceId          string `json:"MediaSourceId"`
	PlaySessionId          string `json:"PlaySessionId"`
	PositionTicks          *int64 `json:"PositionTicks"`
	IsPaused               bool   `json:"IsPaused"`
	IsMuted                bool   `json:"IsMuted"`
	PlayMethod             string `json:"PlayMethod"`
	RepeatMode             string `json:"RepeatMode"`
	VolumeLevel            int    `json:"VolumeLevel"`
	PlaybackStartTimeTicks int64  `json:"PlaybackStartTimeTicks"`
	Failed                 bool   `json:"Failed"`
}

func (a *API) handlePlaying(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	var rep playbackReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&rep); err != nil {
		writeError(w, 400, "Invalid request format")
		return
	}
	a.applyProgress(u.ID, rep)
	// Progress reports keep a paused session alive; without them the idle
	// janitor would stop ffmpeg while the client still owns the session.
	if rep.PlaySessionId != "" {
		a.HLS.Touch(rep.PlaySessionId)
	}
	w.WriteHeader(204)
}

func (a *API) handleStopped(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	var rep playbackReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&rep); err != nil {
		writeError(w, 400, "Invalid request format")
		return
	}
	a.applyProgress(u.ID, rep)
	if rep.PlaySessionId != "" {
		a.HLS.Stop(rep.PlaySessionId)
	} else if rep.ItemId != "" {
		// Some clients omit the session id; stop the user's streams for the
		// item so ffmpeg does not keep encoding in the background.
		a.HLS.StopItemForUser(normalizeID(rep.ItemId), u.ID)
	}
	w.WriteHeader(204)
}

func (a *API) applyProgress(userID string, rep playbackReport) {
	// A failed playback must not overwrite the user's saved position or turn
	// an unwatched item into a watched one.
	if rep.ItemId == "" || rep.Failed {
		return
	}
	// Older clients omit PositionTicks from a stop report. Keep the saved
	// position instead of resetting it to zero.
	if rep.PositionTicks == nil {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(rep.ItemId))
	if !ok {
		return
	}
	pos := *rep.PositionTicks
	dur := int64(0)
	if it.Media != nil {
		dur = it.Media.DurationTicks
	}
	if dur == 0 {
		dur = it.RuntimeTicks
	}
	played := dur > 0 && pos > 0 && pos >= dur*9/10
	a.Store.SetProgress(userID, it.ID, pos, played)
}

func (a *API) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	var body struct {
		DeviceProfile *deviceProfile `json:"DeviceProfile"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, 400, "Invalid request format")
		return
	}
	a.saveDeviceProfile(deviceKey(r, u), body.DeviceProfile)
	w.WriteHeader(204)
}

func (a *API) handlePing(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireUser(w, r); !ok {
		return
	}
	playSessionID := queryValues(r).Get("playSessionId")
	if playSessionID == "" {
		writeError(w, 400, "playSessionId is required")
		return
	}
	// Clients ping while playback is paused to keep the job alive; without
	// this the idle janitor suspends a transcode the client still owns.
	a.HLS.Touch(playSessionID)
	w.WriteHeader(204)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// UserFromRequest resolves an access token from a request. Exposed for the
// bundled web client's admin endpoints.
func (a *API) UserFromRequest(r *http.Request) (*model.User, bool) {
	return a.userFromRequest(r)
}
