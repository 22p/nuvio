package jellyfin

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"nuvio/internal/catalog"
	"nuvio/internal/model"
	"nuvio/internal/store"
)

// userState resolves per-item playback state for one request. In bulk mode the
// first lookup loads every row for the user, so listing 20 items costs one
// query instead of 20 against the single SQLite connection.
type userState struct {
	a      *API
	user   *model.User
	userID string
	bulk   bool
	cache  map[string]store.UserData
}

func (a *API) userState(u *model.User, bulk bool) *userState {
	if u == nil {
		return &userState{a: a}
	}
	return &userState{a: a, user: u, userID: u.ID, bulk: bulk}
}

// userStateWithData preloads the per-item state for one page, so buildItem
// never falls back to a per-item query.
func (a *API) userStateWithData(u *model.User, data map[string]store.UserData) *userState {
	if u == nil {
		return &userState{a: a}
	}
	if data == nil {
		data = map[string]store.UserData{}
	}
	return &userState{a: a, user: u, userID: u.ID, bulk: true, cache: data}
}

func (s *userState) get(itemID string) store.UserData {
	if s == nil || s.userID == "" {
		return store.UserData{}
	}
	if !s.bulk {
		return s.a.Store.GetUserData(s.userID, itemID)
	}
	return s.loadAll()[itemID]
}

// loadAll returns every playback row for the user, loading them on first use.
func (s *userState) loadAll() map[string]store.UserData {
	if s.cache == nil {
		s.cache = s.a.Store.UserItemData(s.userID)
	}
	return s.cache
}

// User DTO ---------------------------------------------------------------

type userPolicy struct {
	IsAdministrator                  bool     `json:"IsAdministrator"`
	IsHidden                         bool     `json:"IsHidden"`
	IsDisabled                       bool     `json:"IsDisabled"`
	EnableCollectionManagement       bool     `json:"EnableCollectionManagement"`
	EnableAllFolders                 bool     `json:"EnableAllFolders"`
	EnabledFolders                   []string `json:"EnabledFolders"`
	EnableContentDownloading         bool     `json:"EnableContentDownloading"`
	EnablePublicSharing              bool     `json:"EnablePublicSharing"`
	EnableRemoteAccess               bool     `json:"EnableRemoteAccess"`
	EnableRemoteControlOfOtherUsers  bool     `json:"EnableRemoteControlOfOtherUsers"`
	EnableSharedDeviceControl        bool     `json:"EnableSharedDeviceControl"`
	EnableLiveTvManagement           bool     `json:"EnableLiveTvManagement"`
	EnableLiveTvAccess               bool     `json:"EnableLiveTvAccess"`
	EnableMediaPlayback              bool     `json:"EnableMediaPlayback"`
	EnableAudioPlaybackTranscoding   bool     `json:"EnableAudioPlaybackTranscoding"`
	EnableVideoPlaybackTranscoding   bool     `json:"EnableVideoPlaybackTranscoding"`
	EnablePlaybackRemuxing           bool     `json:"EnablePlaybackRemuxing"`
	ForceRemoteSourceTranscoding     bool     `json:"ForceRemoteSourceTranscoding"`
	EnableMediaConversion            bool     `json:"EnableMediaConversion"`
	EnableContentDeletion            bool     `json:"EnableContentDeletion"`
	EnableContentDeletionFromFolders []string `json:"EnableContentDeletionFromFolders"`
	EnableSyncTranscoding            bool     `json:"EnableSyncTranscoding"`
	EnableSubtitleManagement         bool     `json:"EnableSubtitleManagement"`
	EnableLyricManagement            bool     `json:"EnableLyricManagement"`
	EnableUserPreferenceAccess       bool     `json:"EnableUserPreferenceAccess"`
	EnableAllDevices                 bool     `json:"EnableAllDevices"`
	EnabledDevices                   []string `json:"EnabledDevices"`
	EnableAllChannels                bool     `json:"EnableAllChannels"`
	EnabledChannels                  []string `json:"EnabledChannels"`
	BlockedChannels                  []string `json:"BlockedChannels"`
	BlockedMediaFolders              []string `json:"BlockedMediaFolders"`
	BlockedTags                      []string `json:"BlockedTags"`
	AllowedTags                      []string `json:"AllowedTags"`
	MaxActiveSessions                int      `json:"MaxActiveSessions"`
	RemoteClientBitrateLimit         int      `json:"RemoteClientBitrateLimit"`
	AuthenticationProviderId         string   `json:"AuthenticationProviderId"`
	PasswordResetProviderId          string   `json:"PasswordResetProviderId"`
	SyncPlayAccess                   string   `json:"SyncPlayAccess"`
	InvalidLoginAttemptCount         int      `json:"InvalidLoginAttemptCount"`
	LoginAttemptsBeforeLockout       int      `json:"LoginAttemptsBeforeLockout"`
}

type userConfiguration struct {
	AudioLanguagePreference    string   `json:"AudioLanguagePreference,omitempty"`
	PlayDefaultAudioTrack      bool     `json:"PlayDefaultAudioTrack"`
	SubtitleLanguagePreference string   `json:"SubtitleLanguagePreference,omitempty"`
	DisplayMissingEpisodes     bool     `json:"DisplayMissingEpisodes"`
	GroupedFolders             []string `json:"GroupedFolders"`
	SubtitleMode               string   `json:"SubtitleMode"`
	DisplayCollectionsView     bool     `json:"DisplayCollectionsView"`
	EnableLocalPassword        bool     `json:"EnableLocalPassword"`
	OrderedViews               []string `json:"OrderedViews"`
	LatestItemsExcludes        []string `json:"LatestItemsExcludes"`
	MyMediaExcludes            []string `json:"MyMediaExcludes"`
	HidePlayedInLatest         bool     `json:"HidePlayedInLatest"`
	RememberAudioSelections    bool     `json:"RememberAudioSelections"`
	RememberSubtitleSelections bool     `json:"RememberSubtitleSelections"`
	EnableNextEpisodeAutoPlay  bool     `json:"EnableNextEpisodeAutoPlay"`
	CastReceiverId             string   `json:"CastReceiverId,omitempty"`
}

type userDTO struct {
	Name                      string            `json:"Name"`
	ServerId                  string            `json:"ServerId"`
	ServerName                string            `json:"ServerName"`
	Id                        string            `json:"Id"`
	HasPassword               bool              `json:"HasPassword"`
	HasConfiguredPassword     bool              `json:"HasConfiguredPassword"`
	HasConfiguredEasyPassword bool              `json:"HasConfiguredEasyPassword"`
	EnableAutoLogin           bool              `json:"EnableAutoLogin"`
	LastLoginDate             *time.Time        `json:"LastLoginDate,omitempty"`
	LastActivityDate          *time.Time        `json:"LastActivityDate,omitempty"`
	Configuration             userConfiguration `json:"Configuration"`
	Policy                    userPolicy        `json:"Policy"`
	PrimaryImageTag           string            `json:"PrimaryImageTag,omitempty"`
}

func buildUserDTO(u *model.User, serverID, serverName string) userDTO {
	folders := u.AllowedLibraries
	if folders == nil {
		folders = []string{}
	}
	p := userPolicy{
		IsAdministrator:            u.IsAdmin,
		IsDisabled:                 false,
		EnableCollectionManagement: u.IsAdmin,
		EnableAllFolders:           len(folders) == 0,
		EnabledFolders:             folders,
		// Downloads and offline sync are not implemented, so clients must not
		// offer them. The subtitle flag stays on: subtitle files are served.
		EnableContentDownloading:         false,
		EnablePublicSharing:              false,
		EnableRemoteAccess:               true,
		EnableRemoteControlOfOtherUsers:  u.IsAdmin,
		EnableSharedDeviceControl:        true,
		EnableMediaPlayback:              true,
		EnableAudioPlaybackTranscoding:   u.AllowTranscode,
		EnableVideoPlaybackTranscoding:   u.AllowTranscode,
		EnablePlaybackRemuxing:           u.AllowRemux,
		EnableMediaConversion:            u.AllowTranscode,
		EnableContentDeletion:            u.IsAdmin,
		EnableContentDeletionFromFolders: []string{},
		EnableSyncTranscoding:            false,
		EnableSubtitleManagement:         true,
		EnableLyricManagement:            false,
		EnableUserPreferenceAccess:       true,
		EnableAllDevices:                 true,
		EnabledDevices:                   []string{},
		EnableAllChannels:                true,
		EnabledChannels:                  []string{},
		BlockedChannels:                  []string{},
		BlockedMediaFolders:              []string{},
		BlockedTags:                      []string{},
		AllowedTags:                      []string{},
		MaxActiveSessions:                0,
		RemoteClientBitrateLimit:         0,
		AuthenticationProviderId:         "Default",
		PasswordResetProviderId:          "Default",
		SyncPlayAccess:                   "None",
		LoginAttemptsBeforeLockout:       -1,
	}
	// Jellyfin 12 keeps the obsolete password fields but no longer exposes
	// password state; these values match the official defaults.
	return userDTO{
		Name:                      u.Name,
		ServerId:                  serverID,
		ServerName:                serverName,
		Id:                        u.ID,
		HasPassword:               true,
		HasConfiguredPassword:     true,
		HasConfiguredEasyPassword: false,
		Configuration: userConfiguration{
			PlayDefaultAudioTrack:      true,
			GroupedFolders:             []string{},
			SubtitleMode:               "Default",
			OrderedViews:               []string{},
			LatestItemsExcludes:        []string{},
			MyMediaExcludes:            []string{},
			HidePlayedInLatest:         true,
			RememberAudioSelections:    true,
			RememberSubtitleSelections: true,
			EnableNextEpisodeAutoPlay:  true,
		},
		Policy: p,
	}
}

// Item DTO ----------------------------------------------------------------

type userItemData struct {
	ItemId                string     `json:"ItemId"`
	PlaybackPositionTicks int64      `json:"PlaybackPositionTicks"`
	PlayCount             int        `json:"PlayCount"`
	IsFavorite            bool       `json:"IsFavorite"`
	Played                bool       `json:"Played"`
	Key                   string     `json:"Key"`
	LastPlayedDate        *time.Time `json:"LastPlayedDate,omitempty"`
	PlayedPercentage      float64    `json:"PlayedPercentage,omitempty"`
	UnplayedItemCount     int        `json:"UnplayedItemCount,omitempty"`
}

type itemDTO struct {
	Name                     string            `json:"Name"`
	ServerId                 string            `json:"ServerId"`
	Id                       string            `json:"Id"`
	DateCreated              string            `json:"DateCreated"`
	Container                string            `json:"Container,omitempty"`
	SortName                 string            `json:"SortName"`
	PremiereDate             string            `json:"PremiereDate,omitempty"`
	ProductionYear           int               `json:"ProductionYear,omitempty"`
	IndexNumber              *int              `json:"IndexNumber"`
	ParentIndexNumber        *int              `json:"ParentIndexNumber"`
	IsFolder                 bool              `json:"IsFolder"`
	ParentId                 string            `json:"ParentId,omitempty"`
	Type                     string            `json:"Type"`
	CollectionType           string            `json:"CollectionType,omitempty"`
	Overview                 string            `json:"Overview,omitempty"`
	OriginalTitle            string            `json:"OriginalTitle,omitempty"`
	Taglines                 []string          `json:"Taglines,omitempty"`
	ProductionLocations      []string          `json:"ProductionLocations,omitempty"`
	Tags                     []string          `json:"Tags,omitempty"`
	Genres                   []string          `json:"Genres,omitempty"`
	CommunityRating          float64           `json:"CommunityRating,omitempty"`
	OfficialRating           string            `json:"OfficialRating,omitempty"`
	Status                   string            `json:"Status,omitempty"`
	Adult                    bool              `json:"Adult,omitempty"`
	RunTimeTicks             int64             `json:"RunTimeTicks,omitempty"`
	Size                     int64             `json:"Size,omitempty"`
	Path                     string            `json:"Path,omitempty"`
	FileName                 string            `json:"FileName,omitempty"`
	MediaType                string            `json:"MediaType,omitempty"`
	VideoType                string            `json:"VideoType,omitempty"`
	PlayAccess               string            `json:"PlayAccess"`
	CanDownload              bool              `json:"CanDownload"`
	CanDelete                bool              `json:"CanDelete"`
	ChildCount               int               `json:"ChildCount,omitempty"`
	RecursiveItemCount       int               `json:"RecursiveItemCount,omitempty"`
	SeriesId                 string            `json:"SeriesId,omitempty"`
	SeriesName               string            `json:"SeriesName,omitempty"`
	SeriesPrimaryImageTag    string            `json:"SeriesPrimaryImageTag,omitempty"`
	ParentPrimaryImageItemId string            `json:"ParentPrimaryImageItemId,omitempty"`
	ParentBackdropItemId     string            `json:"ParentBackdropItemId,omitempty"`
	SeasonId                 string            `json:"SeasonId,omitempty"`
	SeasonName               string            `json:"SeasonName,omitempty"`
	ImageTags                map[string]string `json:"ImageTags"`
	BackdropImageTags        []string          `json:"BackdropImageTags"`
	ParentBackdropImageTags  []string          `json:"ParentBackdropImageTags"`
	PrimaryImageAspectRatio  float64           `json:"PrimaryImageAspectRatio,omitempty"`
	UserData                 *userItemData     `json:"UserData"`
	MediaSources             []mediaSourceDTO  `json:"MediaSources,omitempty"`
	LocationType             string            `json:"LocationType"`
	IsHD                     bool              `json:"IsHD"`
	MediaStreams             []mediaStreamDTO  `json:"MediaStreams,omitempty"`
	Chapters                 []any             `json:"Chapters,omitempty"`
	ProviderIds              map[string]string `json:"ProviderIds,omitempty"`
	ExtraType                string            `json:"ExtraType,omitempty"`
	People                   []personDTO       `json:"People,omitempty"`
	Studios                  []studioDTO       `json:"Studios,omitempty"`
}

// studioDTO mirrors Jellyfin's NameGuidPair used for studios.
type studioDTO struct {
	Name string `json:"Name"`
	Id   string `json:"Id,omitempty"`
}

// personDTO mirrors Jellyfin's BaseItemPerson. Clients load the portrait from
// /Items/{Id}/Images/Primary using PrimaryImageTag; no external URL is exposed.
type personDTO struct {
	Name            string `json:"Name"`
	Id              string `json:"Id"`
	Role            string `json:"Role,omitempty"`
	Type            string `json:"Type"`
	PrimaryImageTag string `json:"PrimaryImageTag,omitempty"`
}

type mediaSourceDTO struct {
	Protocol                   string           `json:"Protocol"`
	Id                         string           `json:"Id"`
	Path                       string           `json:"Path"`
	Type                       string           `json:"Type"`
	Container                  string           `json:"Container"`
	Size                       int64            `json:"Size,omitempty"`
	Name                       string           `json:"Name"`
	IsRemote                   bool             `json:"IsRemote"`
	ETag                       string           `json:"ETag,omitempty"`
	RunTimeTicks               int64            `json:"RunTimeTicks,omitempty"`
	ReadAtNativeFramerate      bool             `json:"ReadAtNativeFramerate"`
	IgnoreDts                  bool             `json:"IgnoreDts"`
	IgnoreIndex                bool             `json:"IgnoreIndex"`
	GenPtsInput                bool             `json:"GenPtsInput"`
	SupportsTranscoding        bool             `json:"SupportsTranscoding"`
	SupportsDirectStream       bool             `json:"SupportsDirectStream"`
	SupportsDirectPlay         bool             `json:"SupportsDirectPlay"`
	IsInfiniteStream           bool             `json:"IsInfiniteStream"`
	RequiresOpening            bool             `json:"RequiresOpening"`
	RequiresClosing            bool             `json:"RequiresClosing"`
	RequiresLooping            bool             `json:"RequiresLooping"`
	SupportsProbing            bool             `json:"SupportsProbing"`
	HasSegments                bool             `json:"HasSegments"`
	MediaStreams               []mediaStreamDTO `json:"MediaStreams"`
	Bitrate                    int64            `json:"Bitrate,omitempty"`
	DefaultAudioStreamIndex    int              `json:"DefaultAudioStreamIndex,omitempty"`
	DefaultSubtitleStreamIndex int              `json:"DefaultSubtitleStreamIndex"`
	TranscodingUrl             string           `json:"TranscodingUrl,omitempty"`
	TranscodingSubProtocol     string           `json:"TranscodingSubProtocol"`
	TranscodingContainer       string           `json:"TranscodingContainer,omitempty"`
	TranscodeReasons           []string         `json:"TranscodeReasons,omitempty"`
	Formats                    []string         `json:"Formats,omitempty"`
}

type mediaStreamDTO struct {
	Type                   string  `json:"Type"`
	Index                  int     `json:"Index"`
	Codec                  string  `json:"Codec,omitempty"`
	Title                  string  `json:"Title,omitempty"`
	Language               string  `json:"Language,omitempty"`
	DisplayTitle           string  `json:"DisplayTitle"`
	DisplayLanguage        string  `json:"DisplayLanguage,omitempty"`
	IsInterlaced           bool    `json:"IsInterlaced"`
	IsDefault              bool    `json:"IsDefault"`
	IsForced               bool    `json:"IsForced"`
	IsHearingImpaired      bool    `json:"IsHearingImpaired"`
	IsOriginal             bool    `json:"IsOriginal"`
	IsExternal             bool    `json:"IsExternal"`
	Height                 int     `json:"Height,omitempty"`
	Width                  int     `json:"Width,omitempty"`
	BitRate                int64   `json:"BitRate,omitempty"`
	Channels               int     `json:"Channels,omitempty"`
	ChannelLayout          string  `json:"ChannelLayout,omitempty"`
	VideoRange             string  `json:"VideoRange,omitempty"`
	DeliveryMethod         string  `json:"DeliveryMethod,omitempty"`
	DeliveryUrl            string  `json:"DeliveryUrl,omitempty"`
	SupportsExternalStream bool    `json:"SupportsExternalStream"`
	IsTextSubtitleStream   bool    `json:"IsTextSubtitleStream"`
	PixelFormat            string  `json:"PixelFormat,omitempty"`
	RealFrameRate          float64 `json:"RealFrameRate,omitempty"`
	Profile                string  `json:"Profile,omitempty"`
	AverageFrameRate       float64 `json:"AverageFrameRate,omitempty"`
}

// QueryResult is the Jellyfin paged envelope.
type queryResult struct {
	Items            []itemDTO `json:"Items"`
	TotalRecordCount int       `json:"TotalRecordCount"`
	StartIndex       int       `json:"StartIndex"`
}

// Builders ----------------------------------------------------------------

func imageTag(it *model.Item, kind string) string {
	seed := it.ArtSeed
	if seed == "" {
		seed = it.ID
	}
	k := strings.ToLower(kind)
	switch k {
	case "primary":
		if it.PosterPath != "" {
			seed += ":poster-file"
		}
		if it.PosterURL != "" {
			seed += ":url:" + it.PosterURL
		}
		// Episodes without local artwork use the TMDb still as their poster.
		if it.Type == model.TypeEpisode && it.PosterPath == "" && it.ThumbURL != "" {
			seed += ":still:" + it.ThumbURL
		}
	case "backdrop":
		if it.BackdropPath == "" {
			seed += ":backdrop"
		}
		if it.BackdropURL != "" {
			seed += ":url:" + it.BackdropURL
		}
	case "logo":
		if it.LogoPath != "" {
			seed += ":logo-file"
		}
		if it.LogoURL != "" {
			seed += ":url:" + it.LogoURL
		}
	case "thumb":
		if it.ThumbPath != "" {
			seed += ":thumb-file"
		}
		if it.ThumbURL != "" {
			seed += ":url:" + it.ThumbURL
		}
		if it.ThumbPath == "" && it.ThumbURL == "" && it.BackdropURL != "" {
			seed += ":url:" + it.BackdropURL
		}
	}
	sum := md5.Sum([]byte("image:" + seed + ":" + k))
	return hex.EncodeToString(sum[:])[:16]
}

func personID(name string) string {
	return catalog.PersonKey(name)
}

func (a *API) buildItem(it *model.Item, us *userState, includeMedia bool, token string) itemDTO {
	isFolder := it.Type == model.TypeSeries || it.Type == model.TypeSeason
	dto := itemDTO{
		Name:                    it.Name,
		ServerId:                a.Store.ServerID(),
		Id:                      it.ID,
		DateCreated:             it.AddedAt.UTC().Format("2006-01-02T15:04:05.0000000Z"),
		Container:               it.Container,
		SortName:                it.SortName,
		PremiereDate:            it.PremiereDate,
		ProductionYear:          it.Year,
		IsFolder:                isFolder,
		ParentId:                it.ParentID,
		Type:                    it.Type,
		Overview:                it.Overview,
		OriginalTitle:           it.OriginalTitle,
		Taglines:                it.Taglines,
		ProductionLocations:     it.Countries,
		Tags:                    it.Tags,
		Genres:                  it.Genres,
		CommunityRating:         it.Rating,
		OfficialRating:          it.OfficialRating,
		Status:                  it.Status,
		Adult:                   it.Adult,
		RunTimeTicks:            it.RuntimeTicks,
		Size:                    it.Size,
		Path:                    it.Path,
		PlayAccess:              "Full",
		CanDownload:             false,
		SeriesId:                it.SeriesID,
		SeriesName:              it.SeriesName,
		SeasonId:                it.SeasonID,
		SeasonName:              it.SeasonName,
		ImageTags:               map[string]string{},
		BackdropImageTags:       []string{},
		ParentBackdropImageTags: []string{},
		LocationType:            "FileSystem",
		UserData:                a.buildUserData(it, us),
		ExtraType:               it.ExtraType,
	}
	if it.TMDBID > 0 || it.IMDBID != "" || it.TVDBID > 0 {
		ids := map[string]string{}
		if it.TMDBID > 0 {
			ids["Tmdb"] = strconv.Itoa(it.TMDBID)
		}
		if it.IMDBID != "" {
			ids["Imdb"] = it.IMDBID
		}
		if it.TVDBID > 0 {
			ids["Tvdb"] = strconv.Itoa(it.TVDBID)
		}
		dto.ProviderIds = ids
	}
	if len(it.Studios) > 0 {
		dto.Studios = make([]studioDTO, 0, len(it.Studios))
		for _, name := range it.Studios {
			if name = strings.TrimSpace(name); name != "" {
				dto.Studios = append(dto.Studios, studioDTO{Name: name})
			}
		}
	}
	if it.Demo {
		dto.LocationType = "Virtual"
	}
	if it.PosterPath != "" || it.PosterURL != "" || it.Type == model.TypeMovie || it.Type == model.TypeSeries ||
		it.Type == model.TypeSeason || it.Type == model.TypeEpisode || it.Type == "Person" || it.Type == "Genre" {
		dto.ImageTags["Primary"] = imageTag(it, "Primary")
		dto.PrimaryImageAspectRatio = 1
		if it.Type == model.TypeMovie || it.Type == model.TypeSeries || it.Type == model.TypeSeason || it.Type == model.TypeEpisode || it.Type == "Genre" {
			dto.PrimaryImageAspectRatio = 0.6667
		}
		if it.Type == model.TypeEpisode && it.PosterPath == "" && it.ThumbURL != "" {
			dto.PrimaryImageAspectRatio = 1.7778
		}
	}
	if it.BackdropPath != "" || it.Type == model.TypeMovie || it.Type == model.TypeSeries {
		dto.BackdropImageTags = append(dto.BackdropImageTags, imageTag(it, "Backdrop"))
	}
	if it.LogoPath != "" || it.LogoURL != "" {
		dto.ImageTags["Logo"] = imageTag(it, "Logo")
	}
	if it.ThumbPath != "" || it.ThumbURL != "" {
		dto.ImageTags["Thumb"] = imageTag(it, "Thumb")
	}
	// Seasons and episodes inherit the series artwork so native clients can
	// fall back to it when the episode has no dedicated image.
	if it.SeriesID != "" && (it.Type == model.TypeSeason || it.Type == model.TypeEpisode) {
		if series, ok := a.Catalog.Get(it.SeriesID); ok {
			dto.SeriesPrimaryImageTag = imageTag(series, "Primary")
			dto.ParentPrimaryImageItemId = series.ID
			dto.ParentBackdropItemId = series.ID
			if series.BackdropPath != "" || series.Type == model.TypeSeries {
				dto.ParentBackdropImageTags = append(dto.ParentBackdropImageTags, imageTag(series, "Backdrop"))
			}
		}
	}
	if includeMedia && len(it.People) > 0 {
		dto.People = make([]personDTO, 0, len(it.People))
		for _, p := range it.People {
			typ := p.Type
			if typ == "" {
				typ = "Actor"
			}
			pi := personItem(p.Name, p.ImageURL)
			person := personDTO{
				Name: p.Name,
				Id:   pi.ID,
				Role: p.Role,
				Type: typ,
			}
			// Only advertise an image the proxy can actually serve; without a
			// TMDb portrait the web UI keeps its initials placeholder.
			if _, ok := remoteImagePath(p.ImageURL); ok {
				person.PrimaryImageTag = imageTag(pi, "Primary")
			}
			dto.People = append(dto.People, person)
		}
	}
	if it.Type == model.TypeMovie || it.Type == model.TypeEpisode {
		dto.MediaType = "Video"
		dto.VideoType = "VideoFile"
		dto.IsHD = it.Media != nil && it.Media.Height >= 720
		if it.Media != nil {
			dto.FileName = fileName(it.Path)
		}
	}
	if it.Type == model.TypeSeries || it.Type == model.TypeSeason {
		// Only folders need the child index; asking for it on every movie
		// costs a catalog lock and an allocation per DTO.
		count := len(a.Catalog.Children(it.ID))
		dto.ChildCount = count
		dto.RecursiveItemCount = count
	}
	if it.SeasonNumber > 0 || it.Type == model.TypeSeason {
		v := it.SeasonNumber
		dto.IndexNumber = &v
	}
	if it.Type == model.TypeEpisode {
		v := it.EpisodeNumber
		dto.IndexNumber = &v
		sv := it.SeasonNumber
		dto.ParentIndexNumber = &sv
	}
	if includeMedia && it.Media != nil {
		var viewer *model.User
		if us != nil {
			viewer = us.user
		}
		src := a.buildMediaSource(it, token, nil, "", viewer)
		dto.MediaSources = []mediaSourceDTO{src}
		dto.MediaStreams = src.MediaStreams
	}
	return dto
}

func (a *API) buildUserData(it *model.Item, us *userState) *userItemData {
	if us == nil || us.userID == "" {
		return &userItemData{ItemId: it.ID, Key: it.ID}
	}
	ud := us.get(it.ID)
	out := &userItemData{
		ItemId:                it.ID,
		PlaybackPositionTicks: ud.PositionTicks,
		PlayCount:             ud.PlayCount,
		IsFavorite:            ud.Favorite,
		Played:                ud.Played,
		Key:                   it.ID,
	}
	if !ud.LastPlayed.IsZero() {
		t := ud.LastPlayed
		out.LastPlayedDate = &t
	}
	duration := it.RuntimeTicks
	if it.Media != nil && it.Media.DurationTicks > 0 {
		duration = it.Media.DurationTicks
	}
	if duration > 0 && ud.PositionTicks > 0 {
		out.PlayedPercentage = float64(ud.PositionTicks) / float64(duration) * 100
	}
	if it.Type == model.TypeSeries || it.Type == model.TypeSeason {
		total, played := 0, 0
		for _, child := range a.Catalog.Children(it.ID) {
			eps := []*model.Item{}
			if child.Type == model.TypeEpisode {
				eps = append(eps, child)
			} else if child.Type == model.TypeSeason {
				for _, e := range a.Catalog.Children(child.ID) {
					if e.Type == model.TypeEpisode {
						eps = append(eps, e)
					}
				}
			}
			for _, ep := range eps {
				total++
				if us.get(ep.ID).Played {
					played++
				}
			}
		}
		out.Played = total > 0 && played == total
		out.UnplayedItemCount = total - played
	}
	return out
}

// viewItem is a synthetic catalog entry for a library view. Jellyfin clients
// treat CollectionFolders as regular items for details and artwork, so both
// endpoints resolve them through this helper.
func viewItem(id, name string) *model.Item {
	return &model.Item{
		ID: id, Type: "CollectionFolder", Name: name, SortName: name,
		ArtSeed: "view:" + id, LibraryID: id,
	}
}

// rootViewItem is the virtual root ("My Media") shown above the libraries.
func rootViewItem(name string) *model.Item {
	return &model.Item{
		ID: rootItemID, Type: "CollectionFolder", Name: name, SortName: name,
		ArtSeed: "view:" + rootItemID,
	}
}

func buildViewDTO(lib *model.Library, count int, serverID, userID string) itemDTO {
	collection := lib.Type
	if collection == model.LibraryMixed {
		// "mixed" is a Nuvio concept, not a Jellyfin CollectionType. Omit it
		// so native clients do not receive an unknown enum value.
		collection = ""
	}
	dto := itemDTO{
		Name:                    lib.Name,
		ServerId:                serverID,
		Id:                      lib.ID,
		DateCreated:             lib.AddedAt.UTC().Format("2006-01-02T15:04:05.0000000Z"),
		SortName:                lib.Name,
		IsFolder:                true,
		Type:                    "CollectionFolder",
		CollectionType:          collection,
		ChildCount:              count,
		RecursiveItemCount:      count,
		ImageTags:               map[string]string{"Primary": imageTag(viewItem(lib.ID, lib.Name), "Primary")},
		BackdropImageTags:       []string{},
		ParentBackdropImageTags: []string{},
		UserData:                &userItemData{ItemId: lib.ID, Key: lib.ID},
		PlayAccess:              "Full",
		CanDownload:             false,
		LocationType:            "FileSystem",
	}
	return dto
}

func fileName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func (a *API) mediaSourceID(it *model.Item) string {
	sum := md5.Sum([]byte("ms:" + it.ID))
	return hex.EncodeToString(sum[:])
}

func (a *API) subtitleURL(it *model.Item, index int, format, token string) string {
	u := fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/Stream.%s", it.ID, a.mediaSourceID(it), index, format)
	if token != "" {
		u += "?ApiKey=" + url.QueryEscape(token)
	}
	return u
}
