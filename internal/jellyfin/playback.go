package jellyfin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"nuvio/internal/demo"
	"nuvio/internal/hls"
	"nuvio/internal/media"
	"nuvio/internal/model"
)

type directPlayProfile struct {
	Container  string `json:"Container"`
	VideoCodec string `json:"VideoCodec"`
	AudioCodec string `json:"AudioCodec"`
	Type       string `json:"Type"`
}

type transcodingProfile struct {
	Container        string `json:"Container"`
	Type             string `json:"Type"`
	VideoCodec       string `json:"VideoCodec"`
	AudioCodec       string `json:"AudioCodec"`
	Protocol         string `json:"Protocol"`
	Context          string `json:"Context"`
	MaxAudioChannels string `json:"MaxAudioChannels"`
}

type deviceProfile struct {
	MaxStreamingBitrate int64                `json:"MaxStreamingBitrate"`
	DirectPlayProfiles  []directPlayProfile  `json:"DirectPlayProfiles"`
	TranscodingProfiles []transcodingProfile `json:"TranscodingProfiles"`
	SubtitleProfiles    []struct {
		Format string `json:"Format"`
		Method string `json:"Method"`
	} `json:"SubtitleProfiles"`
}

type playbackRequest struct {
	UserId               string         `json:"UserId"`
	StartTimeTicks       int64          `json:"StartTimeTicks"`
	AudioStreamIndex     *int           `json:"AudioStreamIndex"`
	SubtitleStreamIndex  *int           `json:"SubtitleStreamIndex"`
	MaxStreamingBitrate  int64          `json:"MaxStreamingBitrate"`
	MediaSourceId        string         `json:"MediaSourceId"`
	DeviceProfile        *deviceProfile `json:"DeviceProfile"`
	EnableDirectPlay     *bool          `json:"EnableDirectPlay"`
	EnableDirectStream   *bool          `json:"EnableDirectStream"`
	EnableTranscoding    *bool          `json:"EnableTranscoding"`
	AllowVideoStreamCopy *bool          `json:"AllowVideoStreamCopy"`
	AllowAudioStreamCopy *bool          `json:"AllowAudioStreamCopy"`
	PlaySessionId        string         `json:"PlaySessionId"`
}

type playbackInfoResponse struct {
	MediaSources  []mediaSourceDTO `json:"MediaSources"`
	PlaySessionId string           `json:"PlaySessionId"`
	ErrorCode     string           `json:"ErrorCode,omitempty"`
}

func (a *API) registerMedia(mux *http.ServeMux) {
	mux.HandleFunc("POST /Items/{itemId}/PlaybackInfo", a.handlePlaybackInfo)
	mux.HandleFunc("GET /Items/{itemId}/PlaybackInfo", a.handlePlaybackInfo)

	for _, prefix := range []string{"/Videos", "/videos"} {
		mux.HandleFunc("GET "+prefix+"/{itemId}/stream", a.handleStream)
		mux.HandleFunc("GET "+prefix+"/{itemId}/{file}", a.handleStreamFile)
		mux.HandleFunc("GET "+prefix+"/{itemId}/master.m3u8", a.handleMaster)
		mux.HandleFunc("GET "+prefix+"/{itemId}/hls/{sessionId}/{file}", a.handleHLSFile)
		mux.HandleFunc("GET "+prefix+"/{itemId}/{mediaSourceId}/Subtitles/{index}/{file}", a.handleSubtitle)
		mux.HandleFunc("GET "+prefix+"/{itemId}/{mediaSourceId}/Subtitles/{index}/{start}/{file}", a.handleSubtitle)
	}
	a.registerAI(mux)
	mux.HandleFunc("GET /Items/{itemId}/SpecialFeatures", a.handleSpecialFeatures)
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}", a.handleImage)
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}/{imageIndex}", a.handleImage)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func (a *API) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok || !canSeeItem(u, it) {
		writeError(w, 404, "Item does not exist")
		return
	}
	req := playbackRequest{}
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req)
	}
	qp := queryValues(r)
	if req.StartTimeTicks == 0 {
		req.StartTimeTicks, _ = strconv.ParseInt(qp.Get("startTimeTicks"), 10, 64)
	}
	if req.MaxStreamingBitrate == 0 {
		req.MaxStreamingBitrate, _ = strconv.ParseInt(qp.Get("maxStreamingBitrate"), 10, 64)
	}
	if req.AudioStreamIndex == nil {
		if v := hls.ParseInt(qp.Get("audioStreamIndex"), -1); v >= 0 {
			req.AudioStreamIndex = &v
		}
	}
	if req.SubtitleStreamIndex == nil {
		if v := hls.ParseInt(qp.Get("subtitleStreamIndex"), -1); v >= 0 {
			req.SubtitleStreamIndex = &v
		}
	}
	if req.MediaSourceId == "" {
		req.MediaSourceId = qp.Get("mediaSourceId")
	}
	if req.UserId == "" {
		req.UserId = u.ID
	}
	if req.DeviceProfile == nil {
		req.DeviceProfile = a.storedDeviceProfile(deviceKey(r, u))
	}
	if req.PlaySessionId != "" && !hls.ValidSessionID(req.PlaySessionId) {
		writeError(w, 400, "Invalid PlaySessionId")
		return
	}
	psid := req.PlaySessionId
	if psid == "" {
		psid = randomHex(12)
	}
	if it.Media == nil {
		writeJSON(w, 200, playbackInfoResponse{
			MediaSources: []mediaSourceDTO{}, PlaySessionId: psid, ErrorCode: "NoCompatibleStream",
		})
		return
	}
	if id := normalizeID(req.MediaSourceId); id != "" && id != a.mediaSourceID(it) && id != it.ID {
		writeError(w, 404, "Media source not found")
		return
	}
	src := a.buildMediaSource(it, a.tokenFromRequest(r), &req, psid, u)
	writeJSON(w, 200, playbackInfoResponse{MediaSources: []mediaSourceDTO{src}, PlaySessionId: psid})
}

func commaHas(list, v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return true
	}
	for _, part := range strings.Split(list, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == v {
			return true
		}
	}
	return false
}

// directPlayDecision reports whether the original file can be played as-is and,
// when it cannot, why. Reason names follow Jellyfin's TranscodeReason enum so
// clients can translate them; DirectPlayDisabled is a Nuvio extension.
func directPlayDecision(it *model.Item, req *playbackRequest) (bool, []string) {
	if req == nil {
		req = &playbackRequest{}
	}
	if it.Media == nil || it.Container == "" {
		return false, []string{"ContainerNotSupported"}
	}
	max := req.MaxStreamingBitrate
	if max == 0 && req.DeviceProfile != nil {
		max = req.DeviceProfile.MaxStreamingBitrate
	}
	// Capability limits come first: they explain why the file itself cannot be
	// direct played. The audio track choice and an explicit client disable are
	// request-level decisions, so they are reported only when the file could
	// otherwise be played.
	if max > 0 && it.Media.Bitrate > max*11/10 {
		return false, []string{"ContainerBitrateExceedsLimit"}
	}
	p := req.DeviceProfile
	if p != nil && len(p.DirectPlayProfiles) > 0 {
		containerSupported := false
		videoSupported := false
		supported := false
		for _, dp := range p.DirectPlayProfiles {
			if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
				continue
			}
			if !commaHas(dp.Container, it.Container) {
				continue
			}
			containerSupported = true
			if dp.VideoCodec != "" && !commaHas(dp.VideoCodec, it.Media.VideoCodec) {
				continue
			}
			videoSupported = true
			if dp.AudioCodec != "" && !commaHas(dp.AudioCodec, it.Media.AudioCodec) {
				continue
			}
			supported = true
			break
		}
		if !supported {
			switch {
			case !containerSupported:
				return false, []string{"ContainerNotSupported"}
			case !videoSupported:
				return false, []string{"VideoCodecNotSupported"}
			default:
				return false, []string{"AudioCodecNotSupported"}
			}
		}
	}
	// A non-default audio track needs an HLS remux for this client.
	if req.AudioStreamIndex != nil && *req.AudioStreamIndex > 1 {
		return false, []string{"SecondaryAudioNotSupported"}
	}
	if req.EnableDirectPlay != nil && !*req.EnableDirectPlay {
		return false, []string{"DirectPlayDisabled"}
	}
	return true, nil
}

// deviceKey scopes stored capabilities to the client device that sent them.
// The DeviceId comes from the MediaBrowser authorization header; clients
// without one fall back to the account.
func deviceKey(r *http.Request, u *model.User) string {
	if meta := SessionMetaFromRequest(r); meta.DeviceID != "" {
		return meta.DeviceID
	}
	if u != nil {
		return u.ID
	}
	return ""
}

func (a *API) saveDeviceProfile(key string, p *deviceProfile) {
	if key == "" || p == nil {
		return
	}
	a.capsMu.Lock()
	if a.deviceProfiles == nil {
		a.deviceProfiles = map[string]*deviceProfile{}
	}
	a.deviceProfiles[key] = p
	a.capsMu.Unlock()
}

func (a *API) storedDeviceProfile(key string) *deviceProfile {
	if key == "" {
		return nil
	}
	a.capsMu.Lock()
	defer a.capsMu.Unlock()
	return a.deviceProfiles[key]
}

func (a *API) buildMediaSource(it *model.Item, token string, req *playbackRequest, psid string, u *model.User) mediaSourceDTO {
	if req == nil {
		req = &playbackRequest{}
	}
	settings := a.Store.Settings()
	msid := a.mediaSourceID(it)
	src := mediaSourceDTO{
		Protocol:              "File",
		Id:                    msid,
		Path:                  it.Path,
		Type:                  "Default",
		Container:             it.Container,
		Size:                  it.Size,
		Name:                  fileName(it.Path),
		RunTimeTicks:          it.RuntimeTicks,
		IsRemote:              false,
		ETag:                  it.ID,
		ReadAtNativeFramerate: false,
		SupportsProbing:       true,
		// Required by the Jellyfin SDK models; "http" is the default used by
		// the reference server for direct play.
		TranscodingSubProtocol:     "http",
		DefaultSubtitleStreamIndex: -1,
		Formats:                    []string{},
	}
	if src.Name == "" {
		src.Name = it.Name
	}
	if it.Media != nil {
		src.RunTimeTicks = it.Media.DurationTicks
		src.Bitrate = it.Media.Bitrate
		if src.Container == "" {
			src.Container = it.Media.Container
		}
		src.MediaStreams = a.buildStreams(it, token)
		if len(src.MediaStreams) > 0 {
			for _, s := range src.MediaStreams {
				if s.Type == "Audio" {
					src.DefaultAudioStreamIndex = s.Index
					break
				}
			}
			if req.SubtitleStreamIndex != nil {
				for _, s := range src.MediaStreams {
					if s.Type == "Subtitle" && s.Index == *req.SubtitleStreamIndex {
						src.DefaultSubtitleStreamIndex = s.Index
						break
					}
				}
			}
		}
	}
	direct, directReasons := directPlayDecision(it, req)
	ffmpeg := a.FFmpeg()
	allowTranscode := u == nil || u.AllowTranscode
	allowRemux := u == nil || u.AllowRemux
	canTranscode := ffmpeg != "" && settings.TranscodeEnabled && allowTranscode &&
		(req.EnableTranscoding == nil || *req.EnableTranscoding)
	canRemux := ffmpeg != "" && settings.RemuxEnabled && allowRemux
	remux := false
	var plan remuxPlan
	startTicks := req.StartTimeTicks
	if !direct {
		if canRemux {
			if p, ok := planRemux(it, req); ok {
				remux, plan = true, p
			}
		}
		if !remux && !canTranscode {
			// Without ffmpeg or permission there is no alternative; let the
			// client try direct play unless it explicitly ruled that out.
			if req.EnableDirectPlay == nil || *req.EnableDirectPlay {
				direct = true
			}
		}
	}
	if !direct {
		src.TranscodeReasons = directReasons
	}
	src.SupportsDirectPlay = direct
	src.SupportsDirectStream = direct
	src.SupportsTranscoding = canTranscode || canRemux

	if canTranscode || remux {
		bitrate := req.MaxStreamingBitrate
		if bitrate <= 0 {
			bitrate = int64(settings.MaxBitrateMbps) * 1_000_000
		}
		if bitrate <= 0 {
			bitrate = 8_000_000
		}
		audio := 1
		if req.AudioStreamIndex != nil && *req.AudioStreamIndex > 0 {
			audio = *req.AudioStreamIndex
		}
		height := 1080
		width := 1920
		if it.Media != nil {
			if it.Media.Height > 0 && it.Media.Height < height {
				height = it.Media.Height
			}
			if it.Media.Width > 0 {
				width = it.Media.Width * height / maxInt(it.Media.Height, 1)
			}
		}
		q := url.Values{}
		q.Set("MediaSourceId", msid)
		q.Set("PlaySessionId", psid)
		codec := TranscodeCodec(settings.TranscodeCodec)
		audioCodec := "aac"
		if remux {
			codec = plan.VideoCodec
			audioCodec = plan.AudioCodec
		}
		q.Set("VideoCodec", codec)
		q.Set("AudioCodec", audioCodec)
		q.Set("AudioStreamIndex", strconv.Itoa(audio))
		q.Set("MaxStreamingBitrate", strconv.FormatInt(bitrate, 10))
		q.Set("Height", strconv.Itoa(height))
		q.Set("Width", strconv.Itoa(width))
		// A copy can only begin on a keyframe, so a remux always starts at the
		// beginning of the file and the client seeks to the requested
		// position itself. Reporting a snapped start would make the media
		// clock disagree with the subtitle clock by up to one GOP.
		if startTicks > 0 && !remux {
			q.Set("StartTimeTicks", strconv.FormatInt(startTicks, 10))
		}
		if remux {
			q.Set("Remux", "1")
			if plan.AudioCopy {
				q.Set("AudioCopy", "1")
			}
		}
		if token != "" {
			q.Set("ApiKey", token)
		}
		src.TranscodingUrl = "/Videos/" + it.ID + "/master.m3u8?" + q.Encode()
		src.TranscodingSubProtocol = "hls"
		src.TranscodingContainer = "mp4"
	}
	return src
}

// audioCodecFor returns the codec of the selected audio stream. An index that
// does not match a probed track falls back to the file's first audio codec.
func audioCodecFor(it *model.Item, index int) string {
	if it == nil || it.Media == nil {
		return ""
	}
	if index > 0 {
		for _, track := range it.Media.AudioTracks {
			if track.Index == index && track.Codec != "" {
				return strings.ToLower(strings.TrimSpace(track.Codec))
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(it.Media.AudioCodec))
}

// fmp4VideoCodec maps a probed codec to the name fMP4 can carry. Unlike
// hls.NormalizeCodec it does not fall back to H.264, because a video that is
// not recognised must be transcoded rather than mislabelled.
func fmp4VideoCodec(codec string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "h264", "avc1", "avc", "avc3":
		return "h264", true
	case "hevc", "h265", "hvc1", "hev1":
		return "hevc", true
	case "av1", "av01":
		return "av1", true
	case "vp9", "vp09":
		return "vp9", true
	}
	return "", false
}

// fmp4Audio lists audio codecs that can be copied into fragmented MP4. MP3 and
// Vorbis are absent on purpose: the muxer accepts them, but MSE and Safari do
// not play them back, so those tracks are re-encoded to AAC instead.
var fmp4Audio = map[string]bool{"aac": true, "ac3": true, "eac3": true, "flac": true, "opus": true}

// remuxPlan describes a repackage session: the video is copied, and the audio
// is copied only when the client can decode it.
type remuxPlan struct {
	VideoCodec string
	AudioCodec string
	AudioCopy  bool
}

// planRemux decides whether the video stream can be repackaged as fMP4 for
// this client. Reaching this point means the container could not be played
// directly, so the client profile is consulted for the codecs alone: whatever
// it declares decodable is copied, anything else is left to the encoder.
func planRemux(it *model.Item, req *playbackRequest) (remuxPlan, bool) {
	var plan remuxPlan
	if it == nil || it.Media == nil {
		return plan, false
	}
	if req != nil && req.EnableDirectStream != nil && !*req.EnableDirectStream {
		return plan, false
	}
	if req != nil && req.AllowVideoStreamCopy != nil && !*req.AllowVideoStreamCopy {
		return plan, false
	}
	video, ok := fmp4VideoCodec(it.Media.VideoCodec)
	if !ok {
		return plan, false
	}
	max := int64(0)
	if req != nil {
		max = req.MaxStreamingBitrate
		if max == 0 && req.DeviceProfile != nil {
			max = req.DeviceProfile.MaxStreamingBitrate
		}
	}
	if max > 0 && it.Media.Bitrate > max*11/10 {
		return plan, false
	}
	audioIndex := 0
	if req != nil && req.AudioStreamIndex != nil {
		audioIndex = *req.AudioStreamIndex
	}
	audio := hls.NormalizeAudio(audioCodecFor(it, audioIndex))

	var profile *deviceProfile
	if req != nil {
		profile = req.DeviceProfile
	}
	if !profileHasVideo(profile, video) {
		return plan, false
	}

	plan.VideoCodec = video
	plan.AudioCodec = audio
	// AAC is universally decodable, so it is always worth copying.
	plan.AudioCopy = fmp4Audio[audio] && (audio == "aac" || profileHasAudio(profile, audio))
	if req != nil && req.AllowAudioStreamCopy != nil && !*req.AllowAudioStreamCopy {
		plan.AudioCopy = false
	}
	if !plan.AudioCopy {
		plan.AudioCodec = "aac"
	}
	return plan, true
}

// profileHasVideo reports whether the client declared the codec. Without a
// profile only H.264, the baseline every client decodes, is assumed.
func profileHasVideo(p *deviceProfile, codec string) bool {
	if p == nil || len(p.DirectPlayProfiles) == 0 {
		return codec == "h264"
	}
	for _, dp := range p.DirectPlayProfiles {
		if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
			continue
		}
		if commaHas(dp.VideoCodec, codec) {
			return true
		}
	}
	return false
}

// profileHasAudio reports whether the client declared the audio codec.
func profileHasAudio(p *deviceProfile, codec string) bool {
	if p == nil || len(p.DirectPlayProfiles) == 0 {
		return codec == "aac"
	}
	for _, dp := range p.DirectPlayProfiles {
		if dp.Type != "" && !strings.EqualFold(dp.Type, "Video") {
			continue
		}
		if commaHas(dp.AudioCodec, codec) {
			return true
		}
	}
	return false
}

func (a *API) buildStreams(it *model.Item, token string) []mediaStreamDTO {
	if it.Media == nil {
		return nil
	}
	m := it.Media
	out := make([]mediaStreamDTO, 0, len(m.AudioTracks)+len(m.Subtitles)+1)
	videoTitle := strings.ToUpper(m.VideoCodec)
	if m.Height >= 2160 {
		videoTitle = "4K " + videoTitle
	} else if m.Height >= 1080 {
		videoTitle = "1080p " + videoTitle
	} else if m.Height >= 720 {
		videoTitle = "720p " + videoTitle
	} else if m.Height > 0 {
		videoTitle = fmt.Sprintf("%dp %s", m.Height, videoTitle)
	}
	out = append(out, mediaStreamDTO{
		Type: "Video", Index: 0, Codec: m.VideoCodec, DisplayTitle: strings.TrimSpace(videoTitle),
		IsDefault: true, Width: m.Width, Height: m.Height, BitRate: m.Bitrate,
		Profile: m.VideoProfile, RealFrameRate: m.FrameRate, AverageFrameRate: m.FrameRate,
		VideoRange: "SDR", IsInterlaced: false,
	})
	for _, at := range m.AudioTracks {
		layout := "stereo"
		if at.Channels > 2 {
			layout = fmt.Sprintf("%d.1", at.Channels-1)
		}
		title := fmt.Sprintf("%s - %s - %s", media.LanguageName(at.Language), strings.ToUpper(at.Codec), layout)
		out = append(out, mediaStreamDTO{
			Type: "Audio", Index: at.Index, Codec: at.Codec, Language: at.Language,
			DisplayTitle: title, DisplayLanguage: media.LanguageName(at.Language),
			Channels: at.Channels, ChannelLayout: layout, IsDefault: at.Default,
		})
	}
	for _, s := range m.Subtitles {
		title := s.Title
		if title == "" {
			title = media.LanguageName(s.Language)
		}
		// Report the format the delivery URL actually returns. External ASS
		// files are served untouched so clients with a real ASS renderer keep
		// their typesetting; embedded ASS is extracted as ASS and converted to
		// WebVTT. Bitmap subtitles have no text delivery path.
		codec, format := subtitleDelivery(s)
		text := format != ""
		stream := mediaStreamDTO{
			Type: "Subtitle", Index: s.Index, Codec: codec, Language: s.Language,
			Title: title, DisplayTitle: title, DisplayLanguage: media.LanguageName(s.Language),
			IsExternal: s.Path != "", IsForced: s.Forced, IsDefault: s.Default,
			IsTextSubtitleStream: text,
		}
		if text {
			stream.DeliveryMethod = "External"
			stream.DeliveryUrl = a.subtitleURL(it, s.Index, format, token)
			stream.SupportsExternalStream = true
		}
		out = append(out, stream)
	}
	out = append(out, a.translatedStreams(it, token)...)
	return out
}

// subtitleDelivery returns the Jellyfin codec name and the file extension the
// subtitle endpoint serves for a stream. External ASS/SSA sidecars keep their
// native format so effects and positioning survive; embedded ASS is extracted
// as ASS and then converted to WebVTT, so it is delivered as WebVTT. Bitmap
// subtitles return an empty format because they cannot be delivered as text.
func subtitleDelivery(s model.Subtitle) (codec, format string) {
	switch strings.ToLower(strings.TrimSpace(s.Codec)) {
	case "ass", "ssa":
		if s.Path != "" {
			return "ass", "ass"
		}
		return "webvtt", "vtt"
	case "vtt", "webvtt":
		return "webvtt", "vtt"
	case "hdmv_pgs_subtitle", "pgssub", "pgs":
		return "pgssub", ""
	case "dvd_subtitle", "dvdsub":
		return "dvdsub", ""
	case "dvb_subtitle", "dvbsub":
		return "dvbsub", ""
	case "xsub":
		return "xsub", ""
	}
	return "subrip", "srt"
}

// Media access ------------------------------------------------------------

type sizeReadSeeker struct {
	*bytes.Reader
}

func (sizeReadSeeker) Close() error { return nil }

func (a *API) openMedia(it *model.Item) (io.ReadSeekCloser, int64, time.Time, string, error) {
	if it.Demo {
		b := demo.SampleBytes()
		return sizeReadSeeker{bytes.NewReader(b)}, int64(len(b)), it.AddedAt, "sample.mp4", nil
	}
	f, err := os.Open(it.Path)
	if err != nil {
		return nil, 0, time.Time{}, "", err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, time.Time{}, "", err
	}
	return f, st.Size(), st.ModTime(), filepath.Base(it.Path), nil
}

func contentTypeFor(container string) string {
	switch strings.ToLower(container) {
	case "mp4":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mkv":
		return "video/x-matroska"
	case "ts":
		return "video/mp2t"
	case "avi":
		return "video/x-msvideo"
	case "mov":
		return "video/quicktime"
	}
	return "application/octet-stream"
}

func (a *API) handleStreamFile(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !strings.HasPrefix(file, "stream.") {
		http.NotFound(w, r)
		return
	}
	a.handleStream(w, r)
}

func (a *API) handleStream(w http.ResponseWriter, r *http.Request) {
	// Jellyfin's VideosController has no [Authorize]: direct play is anonymous
	// and the item id is the capability. The HLS routes are authenticated
	// separately, as in Jellyfin's dynamic HLS controller.
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok {
		writeError(w, 404, "Item does not exist")
		return
	}
	rs, _, mod, name, err := a.openMedia(it)
	if err != nil {
		writeError(w, 404, "Could not read the media file")
		return
	}
	defer rs.Close()
	w.Header().Set("Content-Type", contentTypeFor(it.Container))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, mod, rs)
}

// transcodeTarget resolves the hardware backend, render device, output codec
// and software encoder for a session. A hardware backend is only used when it
// can actually encode the selected codec; otherwise the codec's software
// encoder is used, and finally H.264 when no software encoder exists either.
func (a *API) transcodeTarget(mode, codec string) (string, string, string, string) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" || mode == "auto" {
		mode = a.HardwareMode()
	}
	device := a.HardwareDevice(mode)
	if device == "" {
		mode = ""
	}
	codec = TranscodeCodec(codec)
	if mode != "" && !a.SupportsEncode(mode, codec) {
		mode, device = "", ""
	}
	encoder := a.SoftwareEncoder(codec)
	if mode == "" && encoder == "" && codec != "h264" {
		codec = "h264"
		encoder = a.SoftwareEncoder("h264")
		if encoder == "" {
			encoder = a.Encoder()
		}
	}
	if mode == "" && codec == "h264" && encoder == "" {
		encoder = a.Encoder()
	}
	return mode, device, codec, encoder
}

func (a *API) handleMaster(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok || !canSeeItem(u, it) {
		writeError(w, 404, "Item does not exist")
		return
	}
	if it.Media == nil {
		writeError(w, 404, "The item has no media source")
		return
	}
	settings := a.Store.Settings()
	q := queryValues(r)
	remux := q.Get("Remux") == "1"
	if remux {
		if !settings.RemuxEnabled {
			writeError(w, 403, "Remuxing is disabled on this server")
			return
		}
		if !u.AllowRemux {
			writeError(w, 403, "This account may not remux")
			return
		}
	} else {
		if !settings.TranscodeEnabled {
			writeError(w, 403, "Transcoding is disabled on this server")
			return
		}
		if !u.AllowTranscode {
			writeError(w, 403, "This account may not transcode")
			return
		}
	}
	ffmpeg := a.FFmpeg()
	if ffmpeg == "" {
		writeError(w, 503, "ffmpeg is not configured on this server")
		return
	}
	psid := q.Get("PlaySessionId")
	if psid != "" && !hls.ValidSessionID(psid) {
		writeError(w, 400, "Invalid PlaySessionId")
		return
	}
	if psid == "" {
		psid = randomHex(12)
	}
	audioIndex := hls.ParseInt(q.Get("AudioStreamIndex"), 1)
	mode, device, codec, encoder := "", "", "", ""
	audioCopy := false
	audioCodec := "aac"
	if remux {
		codec, ok = fmp4VideoCodec(it.Media.VideoCodec)
		if !ok {
			writeError(w, 400, "This video codec cannot be remuxed")
			return
		}
		source := hls.NormalizeAudio(audioCodecFor(it, audioIndex))
		// Only copy audio the container and client can actually handle; the
		// URL is client supplied, so it cannot be trusted on its own.
		if q.Get("AudioCopy") == "1" && fmp4Audio[source] {
			audioCopy = true
			audioCodec = source
		}
	} else {
		mode, device, codec, encoder = a.transcodeTarget(settings.HardwareAccel, settings.TranscodeCodec)
	}
	opts := hls.Options{
		BitrateKbps:    int(hls.ParseInt(q.Get("MaxStreamingBitrate"), 8_000_000) / 1000),
		AudioIndex:     audioIndex,
		StartTicks:     int64(hls.ParseInt(q.Get("StartTimeTicks"), 0)),
		Height:         hls.ParseInt(q.Get("Height"), 720),
		Width:          hls.ParseInt(q.Get("Width"), 0),
		Preset:         settings.TranscodePreset,
		Hardware:       mode,
		HardwareDevice: device,
		VideoCodec:     it.Media.VideoCodec,
		Encoder:        encoder,
		Codec:          codec,
		AudioCodec:     audioCodec,
		AudioCopy:      audioCopy,
		UserID:         u.ID,
		Copy:           remux,
	}
	if remux && it.Media != nil {
		// Repackaging keeps the original resolution and bitrate.
		if it.Media.Height > 0 {
			opts.Height = it.Media.Height
		}
		if it.Media.Width > 0 {
			opts.Width = it.Media.Width
		}
		if it.Media.Bitrate > 0 {
			opts.BitrateKbps = int(it.Media.Bitrate / 1000)
		}
	}
	mediaPath := it.Path
	if it.Demo {
		mediaPath = a.DemoFile
	}
	if mediaPath == "" {
		writeError(w, 500, "Demo media is not initialized")
		return
	}
	sess, err := a.HLS.Ensure(psid, it.ID, mediaPath, opts)
	if err != nil {
		if errors.Is(err, hls.ErrTooManySessions) {
			w.Header().Set("Retry-After", "30")
			writeError(w, 429, "Too many transcoding sessions; try again shortly")
			return
		}
		writeError(w, 500, "Could not start transcoding: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, sess.Master(TokenFromRequest(r)))
}

func (a *API) handleHLSFile(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireUser(w, r); !ok {
		return
	}
	itemID := normalizeID(r.PathValue("itemId"))
	sid := r.PathValue("sessionId")
	file := r.PathValue("file")
	if !hls.ValidSessionID(sid) {
		http.Error(w, "Transcoding session not found", http.StatusNotFound)
		return
	}
	sess, ok := a.HLS.Get(sid)
	if !ok || sess.ItemID != itemID {
		http.Error(w, "Transcoding session not found", http.StatusNotFound)
		return
	}
	if file == "main.m3u8" {
		// The janitor suspends sessions that stopped receiving requests, so
		// resume before waiting for output.
		if sess, ok = a.HLS.Resume(sid, -1); !ok {
			http.Error(w, "Transcoding session not found", http.StatusNotFound)
			return
		}
		sess.Touch()
		path, ok := sess.WaitForPlaylist(25 * time.Second)
		if !ok {
			if next, retried := a.HLS.FallbackSoftware(sid); retried {
				sess = next
				path, ok = sess.WaitForPlaylist(25 * time.Second)
			}
		}
		if !ok {
			msg := sess.Err()
			if msg == "" {
				msg = "Timed out waiting for transcoding output"
			}
			http.Error(w, msg, http.StatusBadGateway)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			http.Error(w, "Could not read the playlist", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(addPlaylistToken(data, a.tokenFromRequest(r)))
		return
	}
	if index := hls.SegmentIndex(file); index >= 0 {
		// A paused client may resume straight into a segment request without
		// re-reading the playlist first.
		if sess, ok = a.HLS.Resume(sid, index); !ok {
			http.Error(w, "Transcoding session not found", http.StatusNotFound)
			return
		}
		sess.TouchSegment(index)
		path, ok := sess.WaitForSegment(file, 20*time.Second)
		if !ok {
			http.Error(w, "Segment not found", http.StatusNotFound)
			return
		}
		serveSessionFile(w, r, file, path)
		return
	}
	sess.Touch()
	path, ok := sess.SegmentPath(file)
	if !ok {
		http.Error(w, "Segment not found", http.StatusNotFound)
		return
	}
	serveSessionFile(w, r, file, path)
}

func serveSessionFile(w http.ResponseWriter, r *http.Request, name, path string) {
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "Segment not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, max-age=600")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

// addPlaylistToken appends the access token to every relative media URI. ffmpeg
// writes bare segment names and a bare init URI, so the token has to be added
// when the playlist is served; players then request the media playlist, the
// init file and every segment with the same ApiKey, matching Jellyfin's
// authenticated HLS routes.
func addPlaylistToken(data []byte, token string) []byte {
	if token == "" {
		return data
	}
	query := "?ApiKey=" + url.QueryEscape(token)
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#EXTINF") || strings.HasPrefix(trimmed, "#EXT-X-ENDLIST") {
			continue
		}
		if strings.HasPrefix(trimmed, `#EXT-X-MAP:URI="`) {
			rest := strings.TrimPrefix(trimmed, `#EXT-X-MAP:URI="`)
			if end := strings.IndexByte(rest, '"'); end >= 0 {
				lines[i] = `#EXT-X-MAP:URI="` + rest[:end] + query + rest[end:]
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		lines[i] = line + query
	}
	return []byte(strings.Join(lines, "\n"))
}

func (a *API) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	it, ok := a.Catalog.Get(normalizeID(r.PathValue("itemId")))
	if !ok || it.Media == nil || !canSeeItem(u, it) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	idx := hls.ParseInt(r.PathValue("index"), -1)
	var sub *model.Subtitle
	for i := range it.Media.Subtitles {
		if it.Media.Subtitles[i].Index == idx {
			sub = &it.Media.Subtitles[i]
			break
		}
	}
	if sub == nil {
		http.Error(w, "subtitle not found", http.StatusNotFound)
		return
	}
	format := strings.ToLower(r.PathValue("file"))
	format = strings.TrimPrefix(format, "stream.")

	// Serve external ASS/SSA files untouched so capable players (MPV, libass)
	// keep the original typesetting instead of a flattened SubRip conversion.
	if format == "ass" || format == "ssa" {
		if sub.Path == "" || sub.Embedded {
			http.Error(w, "unsupported subtitle format", http.StatusNotFound)
			return
		}
		data, err := os.ReadFile(sub.Path)
		if err != nil {
			http.Error(w, "subtitle unavailable", http.StatusNotFound)
			return
		}
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
		contentType := "text/x-ssa"
		if utf8.Valid(data) {
			contentType += "; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "public, max-age=600")
		_, _ = w.Write(data)
		return
	}

	data, err := a.loadSubtitle(r, it, sub)
	if err != nil {
		http.Error(w, "subtitle unavailable", http.StatusNotFound)
		return
	}
	contentType := "text/vtt; charset=utf-8"
	switch format {
	case "vtt", "webvtt", "":
	case "srt", "subrip":
		data = vttToSRT(data)
		contentType = "application/x-subrip; charset=utf-8"
	default:
		http.Error(w, "unsupported subtitle format", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=600")
	_, _ = w.Write(data)
}

// vttToSRT converts the WebVTT produced by the subtitle pipeline into SubRip.
func vttToSRT(data []byte) []byte {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if strings.HasPrefix(text, "WEBVTT") {
		if i := strings.Index(text, "\n\n"); i >= 0 {
			text = text[i+2:]
		} else {
			text = ""
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var b strings.Builder
	n := 0
	for _, block := range strings.Split(text, "\n\n") {
		lines := strings.Split(block, "\n")
		idx := -1
		for i, line := range lines {
			if strings.Contains(line, "-->") {
				idx = i
				break
			}
		}
		if idx < 0 {
			continue
		}
		// SRT has no cue settings. Keep only the two timestamps and drop
		// line/position/align instead of turning "9.3%" into "9,3%".
		parts := strings.SplitN(lines[idx], "-->", 2)
		start := strings.TrimSpace(parts[0])
		end := ""
		if len(parts) == 2 {
			if fields := strings.Fields(parts[1]); len(fields) > 0 {
				end = fields[0]
			}
		}
		n++
		fmt.Fprintf(&b, "%d\n%s --> %s\n", n,
			strings.ReplaceAll(start, ".", ","),
			strings.ReplaceAll(end, ".", ","))
		for _, line := range lines[idx+1:] {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// loadSubtitle returns a subtitle stream as WebVTT, whether it is a sidecar,
// an embedded track or the demo clip.
func (a *API) loadSubtitle(r *http.Request, it *model.Item, sub *model.Subtitle) ([]byte, error) {
	switch {
	case strings.HasPrefix(sub.Path, "demo://"):
		data, _ := demo.SubtitleBytes(sub.Path)
		if data == nil {
			return nil, fmt.Errorf("demo subtitle missing")
		}
		return data, nil
	case sub.Path != "":
		return media.SubtitleToVTT(sub.Path)
	case sub.Embedded:
		return a.extractSubtitle(r, it, *sub)
	}
	return nil, fmt.Errorf("subtitle has no source")
}

func (a *API) extractSubtitle(r *http.Request, it *model.Item, sub model.Subtitle) ([]byte, error) {
	if a.FFmpeg() == "" {
		return nil, fmt.Errorf("ffmpeg unavailable")
	}
	dir := filepath.Join(a.DataDir, "subtitles")
	_ = os.MkdirAll(dir, 0o755)
	// ASS/SSA has its own cache name: the previous extraction flattened it to
	// plain WebVTT, and that stale file must not be reused after the upgrade.
	name := fmt.Sprintf("%s-%d.vtt", it.ID, sub.Index)
	if media.IsASSSubtitleCodec(sub.Codec) {
		name = fmt.Sprintf("%s-%d-ass.vtt", it.ID, sub.Index)
	}
	cache := filepath.Join(dir, name)
	if b, err := os.ReadFile(cache); err == nil && len(b) > 0 {
		return b, nil
	}
	path := it.Path
	if it.Demo {
		path = a.DemoFile
	}
	data, err := media.EmbeddedSubtitleToVTT(r.Context(), a.FFmpeg(), path, sub.StreamIndex, sub.Codec)
	if err != nil {
		return nil, err
	}
	_ = os.WriteFile(cache, data, 0o644)
	return data, nil
}
