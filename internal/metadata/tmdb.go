// Package metadata enriches scanned titles with movie/TV metadata from TMDb.
// It only runs for real library items, never for the built-in demo entries.
package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"nuvio/internal/media"
	"nuvio/internal/model"
)

// metadataVersion marks items enriched with the current field set. Bump it
// when that field set changes so existing libraries refresh once.
const metadataVersion = 7

// minMatchScore is the confidence a candidate needs before it is applied.
// A year match alone (3) is not enough, and a partial name plus a year (5) is.
const minMatchScore = 5

// Enricher resolves TMDb matches sequentially to stay within the public API
// rate limits. A nil or empty APIKey makes it a no-op.
type Enricher struct {
	APIKey    string
	Language  string
	BaseURL   string
	ImageBase string
	HTTP      *http.Client

	// IncludeAdult lets TMDb search return 18+ titles so they can be matched
	// and flagged. It has no effect on details lookups, which always report
	// the adult field.
	IncludeAdult bool

	mu          sync.Mutex
	genres      map[string]map[int]string
	disabled    bool
	disabledWhy string
}

// New creates an enricher. language defaults to zh-CN.
func New(apiKey, language string, includeAdult bool) *Enricher {
	if language == "" {
		language = "zh-CN"
	}
	return &Enricher{
		APIKey:       strings.TrimSpace(apiKey),
		Language:     language,
		IncludeAdult: includeAdult,
		BaseURL:      "https://api.themoviedb.org/3",
		ImageBase:    "https://image.tmdb.org/t/p",
		HTTP:         &http.Client{Timeout: 15 * time.Second},
		genres:       map[string]map[int]string{},
	}
}

type searchResult struct {
	ID            int     `json:"id"`
	Title         string  `json:"title"`
	Name          string  `json:"name"`
	OriginalTitle string  `json:"original_title"`
	OriginalName  string  `json:"original_name"`
	Overview      string  `json:"overview"`
	PosterPath    string  `json:"poster_path"`
	BackdropPath  string  `json:"backdrop_path"`
	ReleaseDate   string  `json:"release_date"`
	FirstAirDate  string  `json:"first_air_date"`
	VoteAverage   float64 `json:"vote_average"`
	Popularity    float64 `json:"popularity"`
	Runtime       int     `json:"runtime"`
	GenreIDs      []int   `json:"genre_ids"`
	Tagline       string  `json:"tagline"`
	Status        string  `json:"status"`
	Studios       []string
	Countries     []string
	Keywords      []string
	IMDBID        string
	TVDBID        int
	Certification string
	Adult         bool `json:"adult"`
}

type searchResponse struct {
	Results []searchResult `json:"results"`
}

// Enrich fills metadata for movies and series, then copies series artwork down
// to seasons and episodes that have no artwork of their own.
func (e *Enricher) Enrich(ctx context.Context, items []*model.Item) error {
	if e == nil || e.APIKey == "" || len(items) == 0 {
		return nil
	}
	var firstErr error
	failures := 0
	for _, it := range items {
		if it == nil || it.Demo {
			continue
		}
		if it.Type != model.TypeMovie && it.Type != model.TypeSeries {
			continue
		}
		if it.TMDBID > 0 && it.MetadataLanguage == e.Language && it.TMDBVersion >= metadataVersion {
			continue
		}
		if e.isDisabled() {
			break
		}
		res, err := e.lookup(ctx, it)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			failures++
			if e.isDisabled() || failures >= 3 {
				e.disable("repeated request failures")
				break
			}
			continue
		}
		failures = 0
		if res == nil {
			continue
		}
		e.apply(ctx, it, *res)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(90 * time.Millisecond):
		}
	}
	e.inheritSeriesArt(items)
	e.enrichEpisodes(ctx, items)
	return firstErr
}

// EnrichOne resolves a single item. It is used when an administrator picks a
// TMDb entry by hand, where the id is already known.
func (e *Enricher) EnrichOne(ctx context.Context, it *model.Item) error {
	return e.Enrich(ctx, []*model.Item{it})
}

// Candidate is a search hit shown in the manual matching UI.
type Candidate struct {
	ID       int    `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Year     int    `json:"year"`
	Overview string `json:"overview"`
	Poster   string `json:"poster,omitempty"`
}

// Search queries both movie and TV entries for the manual match dialog.
func (e *Enricher) Search(ctx context.Context, query string) ([]Candidate, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	var out []Candidate
	for _, kind := range []string{"movie", "tv"} {
		q := url.Values{}
		q.Set("api_key", e.APIKey)
		q.Set("language", e.Language)
		q.Set("query", query)
		q.Set("include_adult", e.adultParam())
		var res searchResponse
		if err := e.getJSON(ctx, "/search/"+kind+"?"+q.Encode(), &res); err != nil {
			return nil, err
		}
		for i, r := range res.Results {
			if i >= 6 {
				break
			}
			title := r.Title
			if kind == "tv" {
				title = r.Name
			}
			if title == "" {
				title = r.OriginalTitle
				if kind == "tv" {
					title = r.OriginalName
				}
			}
			c := Candidate{
				ID:       r.ID,
				Type:     kind,
				Title:    title,
				Year:     yearOf(r.ReleaseDate, r.FirstAirDate),
				Overview: r.Overview,
			}
			if r.PosterPath != "" {
				c.Poster = e.ImageBase + "/w342" + r.PosterPath
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// adultParam returns the include_adult query value for search requests.
func (e *Enricher) adultParam() string {
	if e.IncludeAdult {
		return "true"
	}
	return "false"
}

func (e *Enricher) isDisabled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.disabled
}

func (e *Enricher) disable(reason string) {
	e.mu.Lock()
	e.disabled = true
	e.disabledWhy = reason
	e.mu.Unlock()
	log.Printf("TMDb metadata disabled: %s", reason)
}

func (e *Enricher) lookup(ctx context.Context, it *model.Item) (*searchResult, error) {
	kind := kindOfItem(it)
	// An explicit id wins over any heuristic: it cannot pick the wrong entry.
	if it.TMDBID > 0 {
		if res := e.details(ctx, kind, it.TMDBID); res != nil {
			return res, nil
		}
	}
	if it.IMDBID != "" {
		if res := e.findByIMDB(ctx, it); res != nil {
			return res, nil
		}
	}
	for _, name := range e.candidates(it) {
		res, err := e.search(ctx, name, it.Year, kind, e.Language)
		if err != nil {
			return nil, err
		}
		if res == nil && e.imageLanguage() != "en" {
			// Folder names are often the romaji or English title (common for
			// anime) while TMDb returns the localised name.
			res, err = e.search(ctx, name, it.Year, kind, "en-US")
			if err != nil {
				return nil, err
			}
		}
		if res == nil {
			continue
		}
		// Read the full entry for the runtime and use it to confirm the match:
		// two films can share a name, but rarely a running time. The titles
		// come from the search hit because the localised entry may not keep
		// the name that was matched.
		if full := e.details(ctx, kind, res.ID); full != nil {
			if matchScore(name, it.Year, *res, int64(full.Runtime)*60*10_000_000) >= minMatchScore {
				return full, nil
			}
			continue
		}
		return res, nil
	}
	return nil, nil
}

// candidates returns the names worth querying: the parsed title and, for
// movies, the containing folder, which is often cleaner than the file name.
func (e *Enricher) candidates(it *model.Item) []string {
	out := []string{strings.TrimSpace(it.Name)}
	if it.Path != "" && it.Type == model.TypeMovie {
		folder := filepath.Base(filepath.Dir(it.Path))
		if name, _ := media.CleanTitle(folder); name != "" && !strings.EqualFold(name, it.Name) {
			out = append(out, name)
		}
	}
	return out
}

// findByIMDB resolves an IMDb id to a TMDb entry. The kind stored on the item
// decides which list is preferred, with the other list as a fallback.
func (e *Enricher) findByIMDB(ctx context.Context, it *model.Item) *searchResult {
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("language", e.Language)
	q.Set("external_source", "imdb_id")
	var out struct {
		MovieResults []searchResult `json:"movie_results"`
		TVResults    []searchResult `json:"tv_results"`
	}
	if err := e.getJSON(ctx, "/find/"+url.PathEscape(it.IMDBID)+"?"+q.Encode(), &out); err != nil {
		return nil
	}
	kind, pick := "movie", out.MovieResults
	if kindOfItem(it) == "tv" {
		kind, pick = "tv", out.TVResults
	}
	if len(pick) == 0 {
		if len(out.MovieResults) > 0 {
			kind, pick = "movie", out.MovieResults
		} else if len(out.TVResults) > 0 {
			kind, pick = "tv", out.TVResults
		}
	}
	if len(pick) == 0 || pick[0].ID <= 0 {
		return nil
	}
	if res := e.details(ctx, kind, pick[0].ID); res != nil {
		return res
	}
	return &pick[0]
}

type detailsResponse struct {
	ID            int     `json:"id"`
	Adult         bool    `json:"adult"`
	Title         string  `json:"title"`
	Name          string  `json:"name"`
	OriginalTitle string  `json:"original_title"`
	OriginalName  string  `json:"original_name"`
	Overview      string  `json:"overview"`
	PosterPath    string  `json:"poster_path"`
	BackdropPath  string  `json:"backdrop_path"`
	ReleaseDate   string  `json:"release_date"`
	FirstAirDate  string  `json:"first_air_date"`
	VoteAverage   float64 `json:"vote_average"`
	Runtime       int     `json:"runtime"`
	Tagline       string  `json:"tagline"`
	Status        string  `json:"status"`
	Genres        []struct {
		ID int `json:"id"`
	} `json:"genres"`
	ProductionCompanies []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"production_companies"`
	ProductionCountries []struct {
		Code string `json:"iso_3166_1"`
		Name string `json:"name"`
	} `json:"production_countries"`
	// Movies return keywords.keywords, series return keywords.results.
	Keywords struct {
		Keywords []struct {
			Name string `json:"name"`
		} `json:"keywords"`
		Results []struct {
			Name string `json:"name"`
		} `json:"results"`
	} `json:"keywords"`
	ExternalIDs struct {
		IMDBID string `json:"imdb_id"`
		TVDBID int    `json:"tvdb_id"`
	} `json:"external_ids"`
	ContentRatings struct {
		Results []struct {
			Country string `json:"iso_3166_1"`
			Rating  string `json:"rating"`
		} `json:"results"`
	} `json:"content_ratings"`
	ReleaseDates struct {
		Results []struct {
			Country string `json:"iso_3166_1"`
			Dates   []struct {
				Certification string `json:"certification"`
			} `json:"release_dates"`
		} `json:"results"`
	} `json:"release_dates"`
}

// details re-reads a search hit in the configured language and fills the
// fields the search response does not carry, such as the runtime.
func (e *Enricher) details(ctx context.Context, kind string, id int) *searchResult {
	if id <= 0 {
		return nil
	}
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("language", e.Language)
	// Certifications and the IMDb id are not part of the search response.
	if kind == "tv" {
		q.Set("append_to_response", "external_ids,content_ratings,keywords")
	} else {
		q.Set("append_to_response", "external_ids,release_dates,keywords")
	}
	var out detailsResponse
	if err := e.getJSON(ctx, fmt.Sprintf("/%s/%d?%s", kind, id, q.Encode()), &out); err != nil {
		return nil
	}
	res := &searchResult{
		ID:            out.ID,
		Title:         out.Title,
		Name:          out.Name,
		OriginalTitle: out.OriginalTitle,
		OriginalName:  out.OriginalName,
		Overview:      out.Overview,
		PosterPath:    out.PosterPath,
		BackdropPath:  out.BackdropPath,
		ReleaseDate:   out.ReleaseDate,
		FirstAirDate:  out.FirstAirDate,
		VoteAverage:   out.VoteAverage,
		Runtime:       out.Runtime,
		Tagline:       strings.TrimSpace(out.Tagline),
		Status:        strings.TrimSpace(out.Status),
		IMDBID:        out.ExternalIDs.IMDBID,
		TVDBID:        out.ExternalIDs.TVDBID,
		Certification: e.certification(kind, &out),
		Adult:         out.Adult,
	}
	for _, g := range out.Genres {
		res.GenreIDs = append(res.GenreIDs, g.ID)
	}
	for _, c := range out.ProductionCompanies {
		if name := strings.TrimSpace(c.Name); name != "" {
			res.Studios = append(res.Studios, name)
		}
	}
	for _, c := range out.ProductionCountries {
		if name := strings.TrimSpace(c.Name); name != "" {
			res.Countries = append(res.Countries, name)
		}
	}
	addKeyword := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		for _, existing := range res.Keywords {
			if existing == name {
				return
			}
		}
		if len(res.Keywords) < 20 {
			res.Keywords = append(res.Keywords, name)
		}
	}
	for _, k := range out.Keywords.Keywords {
		addKeyword(k.Name)
	}
	for _, k := range out.Keywords.Results {
		addKeyword(k.Name)
	}
	return res
}

// certification picks the age rating for the metadata language's country,
// then the US, then the first rated entry.
func (e *Enricher) certification(kind string, out *detailsResponse) string {
	type entry struct{ country, rating string }
	var entries []entry
	if kind == "tv" {
		for _, r := range out.ContentRatings.Results {
			entries = append(entries, entry{r.Country, strings.TrimSpace(r.Rating)})
		}
	} else {
		for _, r := range out.ReleaseDates.Results {
			for _, d := range r.Dates {
				if c := strings.TrimSpace(d.Certification); c != "" {
					entries = append(entries, entry{r.Country, c})
					break
				}
			}
		}
	}
	pick := func(country string) string {
		for _, en := range entries {
			if country != "" && strings.EqualFold(en.country, country) && en.rating != "" {
				return en.rating
			}
		}
		return ""
	}
	if c := pick(countryCode(e.Language)); c != "" {
		return c
	}
	if c := pick("US"); c != "" {
		return c
	}
	for _, en := range entries {
		if en.rating != "" {
			return en.rating
		}
	}
	return ""
}

// countryCode returns the region of a language tag such as zh-CN.
func countryCode(lang string) string {
	if i := strings.LastIndexAny(lang, "-_"); i > 0 && len(lang[i+1:]) == 2 {
		return strings.ToUpper(lang[i+1:])
	}
	return ""
}

// search queries one candidate and returns the best hit above the confidence
// threshold. A year in the file name can be wrong, so it is retried without.
func (e *Enricher) search(ctx context.Context, name string, year int, kind, language string) (*searchResult, error) {
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("language", language)
	q.Set("query", name)
	q.Set("include_adult", e.adultParam())
	if year > 0 {
		if kind == "movie" {
			q.Set("year", fmt.Sprintf("%d", year))
		} else {
			q.Set("first_air_date_year", fmt.Sprintf("%d", year))
		}
	}
	path := "/search/" + kind
	var out searchResponse
	if err := e.getJSON(ctx, path+"?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	if len(out.Results) == 0 && year > 0 {
		q.Del("year")
		q.Del("first_air_date_year")
		if err := e.getJSON(ctx, path+"?"+q.Encode(), &out); err != nil {
			return nil, err
		}
	}
	best, bestScore := -1, 0
	for i, r := range out.Results {
		if score := matchScore(name, year, r, 0); score > bestScore {
			best, bestScore = i, score
		}
	}
	if best < 0 || bestScore < minMatchScore {
		return nil, nil
	}
	return &out.Results[best], nil
}

// matchScore rates a candidate. Exact names score highest, near names score
// partially, and the year plus the runtime decide between look-alikes.
func matchScore(query string, year int, r searchResult, runtimeTicks int64) int {
	qn := normalizeTitle(query)
	if qn == "" {
		return 0
	}
	best := 0
	for _, candidate := range []string{r.Title, r.Name, r.OriginalTitle, r.OriginalName} {
		cn := normalizeTitle(candidate)
		if cn == "" {
			continue
		}
		switch {
		case cn == qn:
			best = max(best, 6)
		case strings.Contains(cn, qn) || strings.Contains(qn, cn):
			best = max(best, 2)
		case similarity(cn, qn) >= 0.85:
			best = max(best, 3)
		case similarity(cn, qn) >= 0.70:
			best = max(best, 2)
		}
	}
	resultYear := yearOf(r.ReleaseDate, r.FirstAirDate)
	if year > 0 && resultYear > 0 {
		switch {
		case year == resultYear:
			best += 3
		case abs(year-resultYear) == 1:
			best++
		}
	}
	if runtimeTicks > 0 && r.Runtime > 0 {
		minutes := int(runtimeTicks / 10_000_000 / 60)
		switch diff := abs(minutes - r.Runtime); {
		case diff <= 3:
			best += 2
		case diff <= 10:
			best++
		case diff > 20:
			best -= 2
		}
	}
	return best
}

// similarity returns 1 for identical strings and 0 when nothing matches.
func similarity(a, b string) float64 {
	ar, br := []rune(a), []rune(b)
	longest := len(ar)
	if len(br) > longest {
		longest = len(br)
	}
	if longest == 0 {
		return 0
	}
	return 1 - float64(editDistance(ar, br))/float64(longest)
}

func editDistance(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func normalizeTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func yearOf(values ...string) int {
	for _, v := range values {
		if len(v) >= 4 {
			y := 0
			for i := 0; i < 4; i++ {
				if v[i] < '0' || v[i] > '9' {
					y = 0
					break
				}
				y = y*10 + int(v[i]-'0')
			}
			if y > 1800 {
				return y
			}
		}
	}
	return 0
}

// premiereDate returns the first full YYYY-MM-DD value and its year. TMDb
// occasionally omits the day, in which case only the year is used.
func premiereDate(values ...string) (string, int) {
	for _, v := range values {
		v = strings.TrimSpace(v)
		y := yearOf(v)
		if y == 0 {
			continue
		}
		if len(v) >= 10 && v[4] == '-' && v[7] == '-' {
			return v[:10], y
		}
		return "", y
	}
	return "", 0
}

// syntheticPremiere reports whether a stored date is the old Jan 1 placeholder
// written when only the year was known.
func syntheticPremiere(value string) bool {
	return strings.HasSuffix(value, "-01-01T00:00:00.0000000Z") ||
		strings.HasSuffix(value, "-01-01T00:00:00Z")
}

// seriesStatus maps TMDb's free-form status to Jellyfin's series enum.
func seriesStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "returning series", "in production", "pilot":
		return "Continuing"
	case "ended", "canceled", "cancelled":
		return "Ended"
	case "planned":
		return "Unreleased"
	}
	return ""
}

func (e *Enricher) apply(ctx context.Context, it *model.Item, r searchResult) {
	local := it.MetadataSource == "nfo"
	it.TMDBID = r.ID
	it.MetadataLanguage = e.Language
	if !local {
		// Use the TMDb title in the configured language, like Jellyfin does.
		title := strings.TrimSpace(r.Title)
		if it.Type == model.TypeSeries {
			title = strings.TrimSpace(r.Name)
		}
		if title != "" {
			it.Name = title
			it.SortName = model.SortName(title)
		}
	}
	if local {
		// Local .nfo metadata wins; TMDb only fills the gaps.
		if it.Overview == "" {
			it.Overview = r.Overview
		}
		if it.Year == 0 {
			if date, y := premiereDate(r.ReleaseDate, r.FirstAirDate); y > 0 {
				it.Year = y
				if it.PremiereDate == "" && date != "" {
					it.PremiereDate = date + "T00:00:00.0000000Z"
				}
			}
		}
		if it.Rating == 0 {
			it.Rating = r.VoteAverage
		}
		if len(it.Genres) == 0 {
			if names := e.genreNames(ctx, kindOfItem(it), r.GenreIDs); len(names) > 0 {
				it.Genres = names
			}
		}
	} else {
		it.MetadataSource = "tmdb"
		if r.Overview != "" {
			it.Overview = r.Overview
		}
		if date, y := premiereDate(r.ReleaseDate, r.FirstAirDate); y > 0 {
			it.Year = y
			// Old scans wrote a synthetic Jan 1 date; replace it once the
			// real release date is available.
			if date != "" && (it.PremiereDate == "" || syntheticPremiere(it.PremiereDate)) {
				it.PremiereDate = date + "T00:00:00.0000000Z"
			}
		}
		if r.VoteAverage > 0 {
			it.Rating = r.VoteAverage
		}
		if names := e.genreNames(ctx, kindOfItem(it), r.GenreIDs); len(names) > 0 {
			it.Genres = names
		}
	}
	if r.IMDBID != "" && (!local || it.IMDBID == "") {
		it.IMDBID = r.IMDBID
	}
	if r.TVDBID > 0 && (!local || it.TVDBID == 0) {
		it.TVDBID = r.TVDBID
	}
	if r.Tagline != "" && (!local || len(it.Taglines) == 0) {
		it.Taglines = []string{r.Tagline}
	}
	if it.Type == model.TypeSeries && r.Status != "" && (!local || it.Status == "") {
		if status := seriesStatus(r.Status); status != "" {
			it.Status = status
		}
	}
	if len(r.Studios) > 0 && (!local || len(it.Studios) == 0) {
		it.Studios = append([]string(nil), r.Studios...)
	}
	original := strings.TrimSpace(r.OriginalTitle)
	if it.Type == model.TypeSeries {
		if name := strings.TrimSpace(r.OriginalName); name != "" {
			original = name
		}
	}
	if original != "" && (!local || it.OriginalTitle == "") {
		it.OriginalTitle = original
	}
	if len(r.Countries) > 0 && (!local || len(it.Countries) == 0) {
		it.Countries = append([]string(nil), r.Countries...)
	}
	if len(r.Keywords) > 0 && (!local || len(it.Tags) == 0) {
		it.Tags = append([]string(nil), r.Keywords...)
	}
	if r.Certification != "" && it.OfficialRating == "" {
		it.OfficialRating = r.Certification
	}
	// Only ever raise the flag: a lookup that fell back to a bare search hit
	// may not carry adult, and must not clear a previously known adult title.
	it.Adult = it.Adult || r.Adult
	if r.PosterPath != "" {
		it.PosterURL = e.ImageBase + "/w780" + r.PosterPath
	}
	if r.BackdropPath != "" {
		it.BackdropURL = e.ImageBase + "/w1280" + r.BackdropPath
	}
	logoChecked := true
	if it.LogoURL == "" {
		logo, err := e.logoURL(ctx, kindOfItem(it), r.ID)
		if err != nil {
			// Leave the version unset so the next scan retries the lookup.
			logoChecked = false
		} else {
			it.LogoURL = logo
		}
	}
	// Refresh TMDb credits when the item predates the current metadata
	// version; older items may carry a stale cast list. Local .nfo credits are
	// never replaced. This runs before the version is recorded so the
	// comparison still sees the old value.
	if len(it.People) == 0 {
		it.People = e.credits(ctx, kindOfItem(it), r.ID)
	} else if !local && it.TMDBVersion < metadataVersion {
		// Keep the old credits when TMDb returns nothing, e.g. on a timeout.
		if people := e.credits(ctx, kindOfItem(it), r.ID); len(people) > 0 {
			it.People = people
		}
	}
	if logoChecked {
		it.TMDBVersion = metadataVersion
	}
}

// imageLanguage is TMDb's two-letter form of the configured language.
func (e *Enricher) imageLanguage() string {
	lang := strings.ToLower(strings.TrimSpace(e.Language))
	if i := strings.IndexAny(lang, "-_"); i > 0 {
		lang = lang[:i]
	}
	return lang
}

type imagesResponse struct {
	Logos []struct {
		FilePath    string  `json:"file_path"`
		Language    string  `json:"iso_639_1"`
		VoteAverage float64 `json:"vote_average"`
		Width       int     `json:"width"`
	} `json:"logos"`
}

// logoURL picks the best transparent logo for a title. Only PNGs are used:
// TMDb also serves SVG logos, which the image cache cannot label reliably.
func (e *Enricher) logoURL(ctx context.Context, kind string, id int) (string, error) {
	if id <= 0 {
		return "", nil
	}
	lang := e.imageLanguage()
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("include_image_language", lang+",en,null")
	var out imagesResponse
	if err := e.getJSON(ctx, fmt.Sprintf("/%s/%d/images?%s", kind, id, q.Encode()), &out); err != nil {
		return "", err
	}
	best, bestScore := "", -1.0
	for _, logo := range out.Logos {
		if logo.FilePath == "" || !strings.HasSuffix(strings.ToLower(logo.FilePath), ".png") {
			continue
		}
		score := logo.VoteAverage
		switch {
		case lang != "" && strings.EqualFold(logo.Language, lang):
			score += 100
		case strings.EqualFold(logo.Language, "en"):
			score += 50
		case logo.Language == "":
			score += 10
		}
		if logo.Width >= 500 {
			score++
		}
		if score > bestScore {
			best, bestScore = logo.FilePath, score
		}
	}
	if best == "" {
		return "", nil
	}
	return e.ImageBase + "/w500" + best, nil
}

type seasonDetails struct {
	PosterPath string `json:"poster_path"`
	Name       string `json:"name"`
	Overview   string `json:"overview"`
	AirDate    string `json:"air_date"`
	Episodes   []struct {
		EpisodeNumber int     `json:"episode_number"`
		Name          string  `json:"name"`
		Overview      string  `json:"overview"`
		StillPath     string  `json:"still_path"`
		AirDate       string  `json:"air_date"`
		Runtime       int     `json:"runtime"`
		VoteAverage   float64 `json:"vote_average"`
	} `json:"episodes"`
}

// enrichEpisodes fills episode stills, overviews and air dates from TMDb.
// Season details are fetched once per season and only when something is
// missing, so a steady-state rescan makes no extra requests.
func (e *Enricher) enrichEpisodes(ctx context.Context, items []*model.Item) {
	series := map[string]*model.Item{}
	seasons := map[string]map[int]*model.Item{}
	episodes := map[string]map[int][]*model.Item{}
	for _, it := range items {
		if it == nil {
			continue
		}
		switch it.Type {
		case model.TypeSeries:
			series[it.ID] = it
		case model.TypeSeason:
			if it.SeriesID == "" || it.SeasonNumber < 0 {
				continue
			}
			m := seasons[it.SeriesID]
			if m == nil {
				m = map[int]*model.Item{}
				seasons[it.SeriesID] = m
			}
			m[it.SeasonNumber] = it
		case model.TypeEpisode:
			if it.SeriesID == "" {
				continue
			}
			m := episodes[it.SeriesID]
			if m == nil {
				m = map[int][]*model.Item{}
				episodes[it.SeriesID] = m
			}
			m[it.SeasonNumber] = append(m[it.SeasonNumber], it)
		}
	}

	for seriesID, bySeason := range episodes {
		s := series[seriesID]
		if s == nil || s.TMDBID <= 0 {
			continue
		}
		numbers := make([]int, 0, len(bySeason))
		for number := range bySeason {
			numbers = append(numbers, number)
		}
		sort.Ints(numbers)
		for _, number := range numbers {
			group := bySeason[number]
			season := seasons[seriesID][number]
			if !e.needsSeason(ctx, group, season) {
				continue
			}
			details, err := e.fetchSeason(ctx, s.TMDBID, number)
			if err != nil {
				continue
			}
			if season != nil {
				// A dedicated season poster beats the inherited series one.
				if season.PosterPath == "" && details.PosterPath != "" {
					season.PosterURL = e.ImageBase + "/w500" + details.PosterPath
				}
				if season.MetadataSource != "nfo" {
					// Keep the numeric SortName: seasons must stay ordered.
					if name := strings.TrimSpace(details.Name); name != "" {
						season.Name = name
					}
					if details.Overview != "" {
						season.Overview = details.Overview
					}
					if season.PremiereDate == "" && details.AirDate != "" {
						season.PremiereDate = details.AirDate + "T00:00:00.0000000Z"
					}
					season.MetadataSource = "tmdb"
				}
				season.MetadataLanguage = e.Language
				season.TMDBVersion = metadataVersion
			}
			byNumber := make(map[int]int, len(details.Episodes))
			for i, ep := range details.Episodes {
				byNumber[ep.EpisodeNumber] = i
			}
			for _, ep := range group {
				// Mark the season as fetched even when TMDb has no entry for
				// this episode, otherwise it would be requested every scan.
				ep.MetadataLanguage = e.Language
				ep.TMDBVersion = metadataVersion
				i, ok := byNumber[ep.EpisodeNumber]
				if !ok {
					continue
				}
				info := details.Episodes[i]
				if ep.MetadataSource != "nfo" && strings.TrimSpace(info.Name) != "" {
					ep.Name = strings.TrimSpace(info.Name)
					ep.SortName = model.SortName(ep.Name)
					ep.MetadataSource = "tmdb"
				}
				if ep.Overview == "" || ep.MetadataSource != "nfo" {
					if info.Overview != "" {
						ep.Overview = info.Overview
					}
				}
				if info.StillPath != "" {
					ep.ThumbURL = e.ImageBase + "/w300" + info.StillPath
				}
				if ep.PremiereDate == "" && info.AirDate != "" {
					ep.PremiereDate = info.AirDate + "T00:00:00.0000000Z"
				}
				if ep.Rating == 0 && info.VoteAverage > 0 {
					ep.Rating = info.VoteAverage
				}
				// The file probe is authoritative; TMDb only fills a gap.
				if ep.RuntimeTicks == 0 && info.Runtime > 0 {
					ep.RuntimeTicks = int64(info.Runtime) * 60 * 10_000_000
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(90 * time.Millisecond):
			}
		}
	}
}

func (e *Enricher) needsSeason(ctx context.Context, episodes []*model.Item, season *model.Item) bool {
	if ctx.Err() != nil {
		return false
	}
	if season != nil && (season.MetadataLanguage != e.Language || season.TMDBVersion < metadataVersion) {
		return true
	}
	for _, ep := range episodes {
		if ep.MetadataLanguage != e.Language || ep.TMDBVersion < metadataVersion {
			return true
		}
	}
	return false
}

func (e *Enricher) fetchSeason(ctx context.Context, seriesID, season int) (*seasonDetails, error) {
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("language", e.Language)
	var out seasonDetails
	if err := e.getJSON(ctx, fmt.Sprintf("/tv/%d/season/%d?%s", seriesID, season, q.Encode()), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type creditsResponse struct {
	Cast []struct {
		Name        string `json:"name"`
		Character   string `json:"character"`
		ProfilePath string `json:"profile_path"`
	} `json:"cast"`
}

// credits returns the top billed actors for a movie or series. Failures are
// ignored so credit data never blocks the rest of the enrichment.
func (e *Enricher) credits(ctx context.Context, kind string, id int) []model.Person {
	if id <= 0 {
		return nil
	}
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("language", e.Language)
	var out creditsResponse
	if err := e.getJSON(ctx, fmt.Sprintf("/%s/%d/credits?%s", kind, id, q.Encode()), &out); err != nil {
		return nil
	}
	people := make([]model.Person, 0, len(out.Cast))
	for _, c := range out.Cast {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		p := model.Person{Name: name, Role: strings.TrimSpace(c.Character), Type: "Actor"}
		if c.ProfilePath != "" {
			p.ImageURL = e.ImageBase + "/w185" + c.ProfilePath
		}
		people = append(people, p)
		if len(people) == 24 {
			break
		}
	}
	return people
}

func kindOfItem(it *model.Item) string {
	if it.Type == model.TypeSeries {
		return "tv"
	}
	return "movie"
}

func (e *Enricher) genreNames(ctx context.Context, kind string, ids []int) []string {
	if len(ids) == 0 {
		return nil
	}
	names := e.genreMap(ctx, kind)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if name, ok := names[id]; ok && name != "" {
			out = append(out, name)
		}
	}
	return out
}

func (e *Enricher) genreMap(ctx context.Context, kind string) map[int]string {
	e.mu.Lock()
	if m, ok := e.genres[kind]; ok {
		e.mu.Unlock()
		return m
	}
	e.mu.Unlock()
	q := url.Values{}
	q.Set("api_key", e.APIKey)
	q.Set("language", e.Language)
	var out struct {
		Genres []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"genres"`
	}
	if err := e.getJSON(ctx, "/genre/"+kind+"/list?"+q.Encode(), &out); err != nil {
		return nil
	}
	m := make(map[int]string, len(out.Genres))
	for _, g := range out.Genres {
		m[g.ID] = g.Name
	}
	e.mu.Lock()
	e.genres[kind] = m
	e.mu.Unlock()
	return m
}

func (e *Enricher) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(e.BaseURL, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		e.disable("invalid or unauthorized API key")
		return fmt.Errorf("TMDb HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TMDb HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return err
	}
	return nil
}

// MergeCached copies TMDb fields from a previous scan into freshly scanned
// items. Scans rebuild items from disk, so without this every rescan would
// query TMDb for the whole library again, and a temporary outage would erase
// metadata that was already stored.
func MergeCached(items, cached []*model.Item) {
	if len(items) == 0 || len(cached) == 0 {
		return
	}
	previous := make(map[string]*model.Item, len(cached))
	for _, it := range cached {
		if it != nil {
			previous[it.ID] = it
		}
	}
	for _, it := range items {
		if it == nil || it.Demo {
			continue
		}
		if old := previous[it.ID]; old != nil {
			mergeItem(it, old)
		}
	}
}

func mergeItem(it, old *model.Item) {
	// Local .nfo metadata always wins; only fill what it did not provide.
	local := it.MetadataSource == "nfo"
	if !local && old.MetadataSource == "tmdb" && old.Name != "" {
		it.Name, it.SortName = old.Name, old.SortName
		it.MetadataSource = "tmdb"
	}
	if it.TMDBID == 0 {
		it.TMDBID = old.TMDBID
	}
	if it.IMDBID == "" {
		it.IMDBID = old.IMDBID
	}
	if it.TVDBID == 0 {
		it.TVDBID = old.TVDBID
	}
	if it.Status == "" {
		it.Status = old.Status
	}
	if it.TMDBVersion == 0 {
		it.TMDBVersion = old.TMDBVersion
	}
	if !it.Adult {
		it.Adult = old.Adult
	}
	if it.MetadataLanguage == "" {
		it.MetadataLanguage = old.MetadataLanguage
	}
	if it.Overview == "" {
		it.Overview = old.Overview
	}
	if it.PosterURL == "" {
		it.PosterURL = old.PosterURL
	}
	if it.BackdropURL == "" {
		it.BackdropURL = old.BackdropURL
	}
	if it.LogoURL == "" {
		it.LogoURL = old.LogoURL
	}
	if it.ThumbURL == "" {
		it.ThumbURL = old.ThumbURL
	}
	if it.Rating == 0 {
		it.Rating = old.Rating
	}
	if it.Year == 0 {
		it.Year = old.Year
	}
	if it.PremiereDate == "" {
		it.PremiereDate = old.PremiereDate
	}
	if it.OfficialRating == "" {
		it.OfficialRating = old.OfficialRating
	}
	if len(it.Genres) == 0 {
		it.Genres = old.Genres
	}
	if len(it.Studios) == 0 {
		it.Studios = old.Studios
	}
	if it.OriginalTitle == "" {
		it.OriginalTitle = old.OriginalTitle
	}
	if len(it.Countries) == 0 {
		it.Countries = old.Countries
	}
	if len(it.Tags) == 0 {
		it.Tags = old.Tags
	}
	if len(it.People) == 0 {
		it.People = old.People
	}
	if len(it.Taglines) == 0 {
		it.Taglines = old.Taglines
	}
}

func (e *Enricher) inheritSeriesArt(items []*model.Item) {
	series := map[string]*model.Item{}
	for _, it := range items {
		if it != nil && it.Type == model.TypeSeries {
			series[it.ID] = it
		}
	}
	for _, it := range items {
		if it == nil || it.SeriesID == "" {
			continue
		}
		s := series[it.SeriesID]
		if s == nil {
			continue
		}
		if s.Name != "" {
			it.SeriesName = s.Name
		}
		if it.PosterPath == "" && it.PosterURL == "" {
			it.PosterURL = s.PosterURL
		}
		if it.BackdropPath == "" && it.BackdropURL == "" {
			it.BackdropURL = s.BackdropURL
		}
		if len(it.Genres) == 0 {
			it.Genres = s.Genres
		}
		if len(it.People) == 0 {
			it.People = s.People
		}
		// Adult is stored on the series; propagate it down so seasons and
		// episodes can be filtered the same way as the series itself.
		it.Adult = it.Adult || s.Adult
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
