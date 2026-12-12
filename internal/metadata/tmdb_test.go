package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nuvio/internal/model"
)

func TestEnrichMovieAndInheritSeriesArt(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "key" {
			t.Errorf("missing api key")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{
				"id": 603, "title": "The Matrix", "original_title": "The Matrix",
				"overview": "A hacker discovers reality.", "poster_path": "/poster.jpg",
				"backdrop_path": "/backdrop.jpg", "release_date": "1999-03-31",
				"vote_average": 8.2, "genre_ids": []int{28, 878},
			}},
		})
	})
	mux.HandleFunc("/search/tv", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{
				"id": 95396, "name": "Severance", "original_name": "Severance",
				"overview": "Office workers sever work memories.", "poster_path": "/severance.jpg",
				"backdrop_path": "/severance-bg.jpg", "first_air_date": "2022-02-18",
				"vote_average": 8.4, "genre_ids": []int{18, 9648},
			}},
		})
	})
	mux.HandleFunc("/movie/603", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 603, "title": "The Matrix", "original_title": "The Matrix",
			"overview": "A hacker discovers reality.", "poster_path": "/poster.jpg",
			"backdrop_path": "/backdrop.jpg", "release_date": "1999-03-31",
			"vote_average": 8.2, "runtime": 136,
			"tagline":              "Welcome to the real world.",
			"status":               "Released",
			"genres":               []map[string]any{{"id": 28}, {"id": 878}},
			"production_companies": []map[string]any{{"id": 1, "name": "Warner Bros."}},
			"production_countries": []map[string]any{{"iso_3166_1": "US", "name": "United States of America"}},
			"keywords":             map[string]any{"keywords": []map[string]any{{"id": 1721, "name": "dystopia"}, {"id": 4565, "name": "cyberpunk"}}},
			"external_ids":         map[string]any{"imdb_id": "tt0133093"},
		})
	})
	mux.HandleFunc("/tv/95396", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 95396, "name": "Severance", "original_name": "Severance",
			"overview": "Office workers sever work memories.", "poster_path": "/severance.jpg",
			"backdrop_path": "/severance-bg.jpg", "first_air_date": "2022-02-18",
			"vote_average":         8.4,
			"tagline":              "Who are you at work?",
			"status":               "Returning Series",
			"genres":               []map[string]any{{"id": 18}, {"id": 9648}},
			"networks":             []map[string]any{{"id": 2552, "name": "Apple TV+"}},
			"production_companies": []map[string]any{{"id": 3, "name": "Red Hour Productions"}},
			"production_countries": []map[string]any{{"iso_3166_1": "US", "name": "United States of America"}},
			"keywords":             map[string]any{"results": []map[string]any{{"id": 1, "name": "workplace"}, {"id": 2, "name": "memory"}}},
			"external_ids":         map[string]any{"tvdb_id": 371566},
		})
	})
	mux.HandleFunc("/movie/603/credits", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cast": []map[string]any{
				{"name": "Keanu Reeves", "character": "Neo", "profile_path": "/keanu.jpg"},
				{"name": "Carrie-Anne Moss", "character": "Trinity", "profile_path": "/trinity.jpg"},
			},
		})
	})
	mux.HandleFunc("/tv/95396/credits", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cast": []map[string]any{
				{"name": "Adam Scott", "character": "Mark Scout", "profile_path": "/mark.jpg"},
			},
		})
	})
	mux.HandleFunc("/movie/603/images", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"logos": []map[string]any{
			{"file_path": "/matrix-en.png", "iso_639_1": "en", "vote_average": 6, "width": 600},
			{"file_path": "/matrix-zh.png", "iso_639_1": "zh", "vote_average": 5, "width": 700},
			{"file_path": "/matrix.svg", "iso_639_1": "zh", "vote_average": 9, "width": 900},
		}})
	})
	mux.HandleFunc("/tv/95396/images", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"logos": []map[string]any{
			{"file_path": "/severance-en.png", "iso_639_1": "en", "vote_average": 4, "width": 500},
		}})
	})
	seasonRequests := 0
	mux.HandleFunc("/tv/95396/season/1", func(w http.ResponseWriter, r *http.Request) {
		seasonRequests++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"poster_path": "/season1.jpg",
			"name":        "第 1 季",
			"overview":    "Mark and his colleagues at Lumon.",
			"air_date":    "2022-02-18",
			"episodes": []map[string]any{{
				"episode_number": 1, "name": "Good News",
				"overview": "Mark returns to work.", "still_path": "/still1.jpg",
				"air_date": "2022-02-18", "runtime": 48, "vote_average": 8.1,
			}},
		})
	})
	mux.HandleFunc("/genre/movie/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"genres": []map[string]any{
			{"id": 28, "name": "Action"}, {"id": 878, "name": "Science Fiction"},
		}})
	})
	mux.HandleFunc("/genre/tv/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"genres": []map[string]any{
			{"id": 18, "name": "Drama"}, {"id": 9648, "name": "Mystery"},
		}})
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("jpeg"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	seriesID := "series1"
	series := &model.Item{ID: seriesID, Type: model.TypeSeries, Name: "Severance", Year: 2022, LibraryID: "lib"}
	episode := &model.Item{ID: "ep1", Type: model.TypeEpisode, Name: "Good News", SeriesID: seriesID, ParentID: "s1", SeasonNumber: 1, EpisodeNumber: 1, LibraryID: "lib"}
	season := &model.Item{ID: "s1", Type: model.TypeSeason, Name: "Season 1", SeriesID: seriesID, SeasonNumber: 1, LibraryID: "lib"}
	// Simulate an item enriched with an older cast list: the current credits
	// must replace it instead of being skipped because People is non-empty.
	movie := &model.Item{
		ID: "matrix", Type: model.TypeMovie, Name: "The Matrix", Year: 1999, LibraryID: "lib",
		TMDBVersion: metadataVersion - 1,
		People:      []model.Person{{Name: "Old Cast", Type: "Actor"}},
	}
	demo := &model.Item{ID: "demo", Type: model.TypeMovie, Name: "Demo", Demo: true, LibraryID: "lib"}

	e := New("key", "zh-CN", false)
	e.BaseURL = server.URL
	e.ImageBase = server.URL + "/img"
	if err := e.Enrich(context.Background(), []*model.Item{movie, series, season, episode, demo}); err != nil {
		t.Fatal(err)
	}
	if movie.TMDBID != 603 || movie.Overview == "" || movie.Rating != 8.2 || movie.TMDBVersion != metadataVersion {
		t.Fatalf("movie metadata: %+v", movie)
	}
	if len(movie.Genres) != 2 || movie.Genres[1] != "Science Fiction" {
		t.Fatalf("movie genres: %v", movie.Genres)
	}
	if len(movie.People) != 2 || movie.People[0].Name != "Keanu Reeves" || movie.People[0].Role != "Neo" {
		t.Fatalf("movie cast: %+v", movie.People)
	}
	if movie.PremiereDate != "1999-03-31T00:00:00.0000000Z" {
		t.Fatalf("movie premiere date: %q", movie.PremiereDate)
	}
	if len(movie.Taglines) != 1 || movie.Taglines[0] != "Welcome to the real world." {
		t.Fatalf("movie tagline: %v", movie.Taglines)
	}
	if len(movie.Studios) != 1 || movie.Studios[0] != "Warner Bros." {
		t.Fatalf("movie studios: %v", movie.Studios)
	}
	if movie.OriginalTitle != "The Matrix" {
		t.Fatalf("movie original title: %q", movie.OriginalTitle)
	}
	if len(movie.Countries) != 1 || movie.Countries[0] != "United States of America" {
		t.Fatalf("movie countries: %v", movie.Countries)
	}
	if len(movie.Tags) != 2 || movie.Tags[0] != "dystopia" || movie.Tags[1] != "cyberpunk" {
		t.Fatalf("movie keywords: %v", movie.Tags)
	}
	if !strings.Contains(movie.People[0].ImageURL, "/w185/keanu.jpg") {
		t.Fatalf("cast image: %q", movie.People[0].ImageURL)
	}
	if len(episode.People) != 1 || episode.People[0].Name != "Adam Scott" {
		t.Fatalf("series cast not inherited: %+v", episode.People)
	}
	if !strings.HasSuffix(movie.PosterURL, "/w780/poster.jpg") || !strings.Contains(movie.BackdropURL, "backdrop.jpg") {
		t.Fatalf("movie art: %q %q", movie.PosterURL, movie.BackdropURL)
	}
	if series.TMDBID != 95396 || episode.PosterURL != series.PosterURL || season.BackdropURL != series.BackdropURL {
		t.Fatalf("series inheritance failed: series=%q ep=%q season=%q", series.PosterURL, episode.PosterURL, season.BackdropURL)
	}
	if !strings.HasSuffix(movie.LogoURL, "/w500/matrix-zh.png") {
		t.Fatalf("movie logo should prefer the configured language: %q", movie.LogoURL)
	}
	if !strings.HasSuffix(series.LogoURL, "/w500/severance-en.png") {
		t.Fatalf("series logo: %q", series.LogoURL)
	}
	if !strings.HasSuffix(season.PosterURL, "/w500/season1.jpg") {
		t.Fatalf("season poster: %q", season.PosterURL)
	}
	if !strings.HasSuffix(episode.ThumbURL, "/w300/still1.jpg") {
		t.Fatalf("episode still: %q", episode.ThumbURL)
	}
	if episode.Overview != "Mark returns to work." {
		t.Fatalf("episode overview: %q", episode.Overview)
	}
	if episode.PremiereDate != "2022-02-18T00:00:00.0000000Z" || episode.Rating != 8.1 {
		t.Fatalf("episode air date/rating: %q %v", episode.PremiereDate, episode.Rating)
	}
	if episode.RuntimeTicks != 48*60*10_000_000 {
		t.Fatalf("episode runtime: %d", episode.RuntimeTicks)
	}
	if series.TVDBID != 371566 || series.Status != "Continuing" {
		t.Fatalf("series tvdb/status: %d %q", series.TVDBID, series.Status)
	}
	if len(series.Taglines) != 1 || series.Taglines[0] != "Who are you at work?" {
		t.Fatalf("series tagline: %v", series.Taglines)
	}
	if len(series.Studios) != 1 || series.Studios[0] != "Red Hour Productions" {
		t.Fatalf("series studios: %v", series.Studios)
	}
	if series.OriginalTitle != "Severance" {
		t.Fatalf("series original title: %q", series.OriginalTitle)
	}
	if len(series.Countries) != 1 || series.Countries[0] != "United States of America" {
		t.Fatalf("series countries: %v", series.Countries)
	}
	if len(series.Tags) != 2 || series.Tags[0] != "workplace" || series.Tags[1] != "memory" {
		t.Fatalf("series keywords: %v", series.Tags)
	}
	if season.Name != "第 1 季" || season.Overview != "Mark and his colleagues at Lumon." {
		t.Fatalf("season metadata: %q %q", season.Name, season.Overview)
	}
	if season.PremiereDate != "2022-02-18T00:00:00.0000000Z" {
		t.Fatalf("season air date: %q", season.PremiereDate)
	}
	if seasonRequests != 1 {
		t.Fatalf("season requests = %d", seasonRequests)
	}
	// A second pass must not refetch an already completed season.
	if err := e.Enrich(context.Background(), []*model.Item{movie, series, season, episode, demo}); err != nil {
		t.Fatal(err)
	}
	if seasonRequests != 1 {
		t.Fatalf("second enrich refetched season: %d", seasonRequests)
	}
	if demo.TMDBID != 0 || demo.PosterURL != "" {
		t.Fatal("demo item should not be enriched")
	}
}

func TestNoConfidentMatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/search/") {
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{
				"id": 1, "title": "Completely Different", "release_date": "1999-01-01",
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"genres": []any{}})
	}))
	defer server.Close()
	e := New("key", "zh-CN", false)
	e.BaseURL = server.URL
	it := &model.Item{ID: "x", Type: model.TypeMovie, Name: "My Movie", Year: 1999}
	if err := e.Enrich(context.Background(), []*model.Item{it}); err != nil {
		t.Fatal(err)
	}
	if it.TMDBID != 0 || it.PosterURL != "" {
		t.Fatalf("wrong match accepted: %+v", it)
	}
}

// Anime folders are often named with the romaji title while TMDb returns the
// localised name. The English fallback must still match and localise the hit.
func TestRomanizedFolderFallsBackToEnglish(t *testing.T) {
	var zhSearches, enSearches int
	mux := http.NewServeMux()
	mux.HandleFunc("/search/tv", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("language") {
		case "zh-CN":
			zhSearches++
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "en-US":
			enSearches++
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{
				"id": 62715, "name": "KonoSuba: God's Blessing on This Wonderful World!",
				"original_name": "この素晴らしい世界に祝福を！",
				"overview":      "A shut-in dies and is sent to a fantasy world.",
				"poster_path":   "/konosuba.jpg", "first_air_date": "2016-01-14",
				"vote_average": 8.1,
			}}})
		}
	})
	mux.HandleFunc("/tv/62715", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("language") != "zh-CN" {
			t.Errorf("details language = %q", r.URL.Query().Get("language"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 62715, "name": "为美好的世界献上祝福！",
			"original_name": "この素晴らしい世界に祝福を！",
			"overview":      "家里蹲少年转生到异世界。", "poster_path": "/konosuba.jpg",
			"first_air_date": "2016-01-14", "vote_average": 8.1,
		})
	})
	mux.HandleFunc("/tv/62715/images", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"logos": []any{}})
	})
	mux.HandleFunc("/tv/62715/credits", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"cast": []any{}})
	})
	mux.HandleFunc("/genre/tv/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"genres": []any{}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	e := New("key", "zh-CN", false)
	e.BaseURL = server.URL
	e.ImageBase = server.URL + "/img"

	it := &model.Item{ID: "kono", Type: model.TypeSeries, Name: "Konosuba", Year: 2016, LibraryID: "lib"}
	if err := e.Enrich(context.Background(), []*model.Item{it}); err != nil {
		t.Fatal(err)
	}
	if zhSearches < 1 || enSearches != 1 {
		t.Fatalf("search attempts zh=%d en=%d", zhSearches, enSearches)
	}
	if it.TMDBID != 62715 {
		t.Fatalf("TMDB id = %d", it.TMDBID)
	}
	if it.Name != "为美好的世界献上祝福！" {
		t.Fatalf("localised title = %q", it.Name)
	}
	if !strings.HasSuffix(it.PosterURL, "/w780/konosuba.jpg") {
		t.Fatalf("poster = %q", it.PosterURL)
	}
	if it.Overview != "家里蹲少年转生到异世界。" {
		t.Fatalf("overview = %q", it.Overview)
	}
}

// A second scan of the same, already enriched catalog must not hit TMDb again;
// startScan rebuilds items from disk, so MergeCached provides the marker.
func TestEnrichSkipsAlreadyEnriched(t *testing.T) {
	var requests int
	mux := http.NewServeMux()
	handle := func(body func() any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			requests++
			_ = json.NewEncoder(w).Encode(body())
		}
	}
	mux.HandleFunc("/search/movie", handle(func() any {
		return map[string]any{"results": []map[string]any{{
			"id": 1, "title": "Film", "original_title": "Film", "poster_path": "/f.jpg",
			"release_date": "2020-01-01", "vote_average": 7.0,
		}}}
	}))
	mux.HandleFunc("/movie/1/images", handle(func() any { return map[string]any{"logos": []any{}} }))
	mux.HandleFunc("/movie/1/credits", handle(func() any { return map[string]any{"cast": []any{}} }))
	mux.HandleFunc("/genre/movie/list", handle(func() any { return map[string]any{"genres": []any{}} }))
	server := httptest.NewServer(mux)
	defer server.Close()

	e := New("key", "zh-CN", false)
	e.BaseURL = server.URL
	e.ImageBase = server.URL + "/img"
	item := &model.Item{ID: "m", Type: model.TypeMovie, Name: "Film", Year: 2020}

	if err := e.Enrich(context.Background(), []*model.Item{item}); err != nil {
		t.Fatal(err)
	}
	if requests == 0 {
		t.Fatal("first enrichment made no requests")
	}
	before := requests
	if err := e.Enrich(context.Background(), []*model.Item{item}); err != nil {
		t.Fatal(err)
	}
	if requests != before {
		t.Fatalf("second enrichment made %d extra requests", requests-before)
	}
}

// A pinned TMDb id must win over the name, so odd file names and manual
// matches survive rescans.
func TestLookupUsesStoredIDs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/603", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("language") != "zh-CN" {
			t.Errorf("details language = %q", r.URL.Query().Get("language"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 603, "title": "The Matrix", "original_title": "The Matrix",
			"overview": "A hacker discovers reality.", "poster_path": "/poster.jpg",
			"release_date": "1999-03-31", "vote_average": 8.2, "runtime": 136,
		})
	})
	mux.HandleFunc("/movie/603/images", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"logos": []any{}})
	})
	mux.HandleFunc("/movie/603/credits", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"cast": []any{}})
	})
	mux.HandleFunc("/genre/movie/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"genres": []any{}})
	})
	mux.HandleFunc("/find/tt0133093", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"movie_results": []map[string]any{{"id": 603, "title": "The Matrix"}},
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	e := New("key", "zh-CN", false)
	e.BaseURL = server.URL
	e.ImageBase = server.URL + "/img"

	pinned := &model.Item{ID: "a", Type: model.TypeMovie, Name: "完全不对的名字", LibraryID: "lib", TMDBID: 603}
	fromIMDB := &model.Item{ID: "b", Type: model.TypeMovie, Name: "another wrong name", LibraryID: "lib", IMDBID: "tt0133093"}
	if err := e.Enrich(context.Background(), []*model.Item{pinned, fromIMDB}); err != nil {
		t.Fatal(err)
	}
	if pinned.TMDBID != 603 || pinned.Name != "The Matrix" || pinned.RuntimeTicks != 0 {
		t.Fatalf("pinned item = %+v", pinned)
	}
	if fromIMDB.TMDBID != 603 || fromIMDB.Name != "The Matrix" {
		t.Fatalf("imdb item = %+v", fromIMDB)
	}
}

func TestMatchScoreRejectsLookAlikes(t *testing.T) {
	exact := searchResult{Title: "The Matrix", ReleaseDate: "1999-03-31"}
	if got := matchScore("The Matrix", 1999, exact, 0); got < 9 {
		t.Fatalf("exact score = %d", got)
	}
	sequel := searchResult{Title: "The Matrix Reloaded", ReleaseDate: "2003-05-15", Runtime: 138}
	if got := matchScore("The Matrix", 1999, sequel, 136*60*10_000_000); got >= minMatchScore {
		t.Fatalf("sequel accepted with score %d", got)
	}
	// A near name plus the right year is enough; the runtime adds confidence.
	typo := searchResult{Title: "The Matrix", ReleaseDate: "1999-03-31", Runtime: 136}
	if got := matchScore("The Matrx", 1999, typo, 136*60*10_000_000); got < minMatchScore {
		t.Fatalf("near name rejected with score %d", got)
	}
}

func TestDetailsReadsIMDBAndCertification(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/movie/603", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("append_to_response"); got != "external_ids,release_dates,keywords" {
			t.Errorf("append_to_response = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 603, "title": "The Matrix",
			"external_ids": map[string]any{"imdb_id": "tt0133093"},
			"release_dates": map[string]any{"results": []map[string]any{
				{"iso_3166_1": "US", "release_dates": []map[string]any{{"certification": "R"}}},
			}},
		})
	})
	mux.HandleFunc("/movie/603/images", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"logos": []any{}})
	})
	mux.HandleFunc("/movie/603/credits", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"cast": []any{}})
	})
	mux.HandleFunc("/genre/movie/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"genres": []any{}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	e := New("key", "zh-CN", false)
	e.BaseURL = server.URL
	e.ImageBase = server.URL + "/img"
	item := &model.Item{ID: "a", Type: model.TypeMovie, Name: "The Matrix", LibraryID: "lib", TMDBID: 603}
	if err := e.Enrich(context.Background(), []*model.Item{item}); err != nil {
		t.Fatal(err)
	}
	if item.IMDBID != "tt0133093" || item.OfficialRating != "R" {
		t.Fatalf("imdb/rating = %q/%q", item.IMDBID, item.OfficialRating)
	}
}
