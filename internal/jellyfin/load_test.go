package jellyfin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nuvio/internal/model"
	"nuvio/internal/store"
)

// TestLoadProfile is an opt-in load test. It builds a large synthetic catalog,
// seeds per-user playback history, then runs a mixed browse/auth/write workload
// at several worker counts and reports p50/p95/p99 latency and throughput.
//
//	NUVIO_LOAD=1 go test -run TestLoadProfile -v ./internal/jellyfin
//
// Set NUVIO_LOAD_MAX_P95 or NUVIO_LOAD_MAX_P99 (for example 500ms or 2s) to
// turn those percentiles into pass/fail ceilings.
//
// It is skipped by default so the normal test suite stays fast.
func TestLoadProfile(t *testing.T) {
	if os.Getenv("NUVIO_LOAD") != "1" {
		t.Skip("set NUVIO_LOAD=1 to run the load profile")
	}
	if testing.Short() {
		t.Skip("load profile skipped in -short mode")
	}
	runLoadProfile(t, loadConfig{
		movies:   maxInt(1, loadEnvInt("NUVIO_LOAD_MOVIES", 20000)),
		series:   maxInt(1, loadEnvInt("NUVIO_LOAD_SERIES", 5000)),
		seasons:  maxInt(1, loadEnvInt("NUVIO_LOAD_SEASONS", 2)),
		episodes: maxInt(1, loadEnvInt("NUVIO_LOAD_EPISODES", 4)),
		history:  loadEnvInt("NUVIO_LOAD_HISTORY", 5000),
		seconds:  maxInt(1, loadEnvInt("NUVIO_LOAD_SECONDS", 60)),
		levels:   loadWorkerLevels(os.Getenv("NUVIO_LOAD_WORKERS")),
	})
}

// Scaled profiles grow the same workload to 150k, 300k and 500k rows. Run one
// at a time so a finished catalog can be collected before the next one starts:
//
//	NUVIO_LOAD_SCALES=1 go test -run TestLoad150k -v ./internal/jellyfin
func TestLoad150k(t *testing.T) { runScaledProfile(t, 150_000) }
func TestLoad300k(t *testing.T) { runScaledProfile(t, 300_000) }
func TestLoad500k(t *testing.T) { runScaledProfile(t, 500_000) }

func runScaledProfile(t *testing.T, target int) {
	t.Helper()
	if os.Getenv("NUVIO_LOAD_SCALES") != "1" {
		t.Skip("set NUVIO_LOAD_SCALES=1 to run the scaled load profiles")
	}
	if testing.Short() {
		t.Skip("scaled load profile skipped in -short mode")
	}
	// movies = 10*series, and each series adds 11 rows (series + 2 seasons +
	// 8 episodes), so 21 rows per series unit lands close to the target.
	series := maxInt(1, target/21)
	levels := loadWorkerLevels(os.Getenv("NUVIO_LOAD_WORKERS"))
	if strings.TrimSpace(os.Getenv("NUVIO_LOAD_WORKERS")) == "" {
		levels = []int{16, 64}
	}
	t.Logf("scale target=%d", target)
	runLoadProfile(t, loadConfig{
		movies:   series * 10,
		series:   series,
		seasons:  2,
		episodes: 4,
		history:  loadEnvInt("NUVIO_LOAD_HISTORY", 5000),
		seconds:  maxInt(1, loadEnvInt("NUVIO_LOAD_SECONDS", 60)),
		levels:   levels,
	})
}

type loadConfig struct {
	movies, series, seasons, episodes int
	history, seconds                  int
	levels                            []int
}

func runLoadProfile(t *testing.T, cfg loadConfig) {
	t.Helper()

	a, h := newTestAPI(t)
	u, tok := testUser(t, a)
	views, items := buildLargeCatalog(cfg.movies, cfg.series, cfg.seasons, cfg.episodes)

	// Production rows always carry the full metadata blob: overview, cast,
	// artwork paths and media streams. Real libraries are never sparse, so the
	// load profile always uses them.
	enrichCatalog(items)
	logItemSizes(t, items, 500)

	// Optionally round-trip through the items table so the measured setup cost
	// includes the JSON encode/decode that happens on every scan and restart.
	if os.Getenv("NUVIO_LOAD_DB") == "1" {
		writeStart := time.Now()
		if err := a.Store.ReplaceItems(items); err != nil {
			t.Fatalf("persist items: %v", err)
		}
		writeDur := time.Since(writeStart)
		readStart := time.Now()
		loaded, err := a.Store.Items()
		if err != nil {
			t.Fatalf("reload items: %v", err)
		}
		readDur := time.Since(readStart)
		if len(loaded) != len(items) {
			t.Fatalf("reloaded %d rows, want %d", len(loaded), len(items))
		}
		t.Logf("items.data round-trip: rows=%d write=%s read=%s",
			len(items), writeDur.Round(time.Millisecond), readDur.Round(time.Millisecond))
		items = loaded
	}

	a.Catalog.Replace(views, items)

	// Give the user a realistic watch history so listing pays the same
	// per-user state cost it would in production.
	hist := cfg.history
	if hist > cfg.movies {
		hist = cfg.movies
	}
	for i := 0; i < hist; i++ {
		a.Store.SetProgress(u.ID, stressID("movie", i), int64(i*10_000_000), false)
	}

	var movieID, seriesID string
	for _, it := range items {
		if it.Type == model.TypeMovie && movieID == "" {
			movieID = it.ID
		}
		if it.Type == model.TypeSeries && seriesID == "" {
			seriesID = it.ID
		}
	}
	if movieID == "" || seriesID == "" {
		t.Fatal("catalog is missing a movie or series")
	}

	// One token per worker keeps the token lookup path distinct, like many
	// devices signing in separately.
	maxWorkers := 1
	for _, n := range cfg.levels {
		if n > maxWorkers {
			maxWorkers = n
		}
	}
	tokens := make([]string, maxWorkers)
	tokens[0] = tok
	for i := 1; i < len(tokens); i++ {
		tk, err := a.Store.IssueToken(u.ID, store.SessionMeta{DeviceName: "load", Client: "Nuvio Load"})
		if err != nil {
			t.Fatal(err)
		}
		tokens[i] = tk
	}

	ops := buildLoadOps(h, tokens, u.ID, movieID, len(items))
	t.Logf("catalog=%d items history=%d workers=%v duration=%ds cores=%d",
		len(items), hist, cfg.levels, cfg.seconds, runtime.GOMAXPROCS(0))

	for _, workers := range cfg.levels {
		if workers > len(tokens) {
			workers = len(tokens)
		}
		runLoadLevel(t, ops, workers, time.Duration(cfg.seconds)*time.Second)
	}
}

type loadOp struct {
	name   string
	weight int
	run    func(i int) int
}

func buildLoadOps(h http.Handler, tokens []string, userID, movieID string, total int) []loadOp {
	token := func(i int) string { return tokens[i%len(tokens)] }
	get := func(path string, i int) int {
		return rawGet(h, path, token(i)).Code
	}
	deepStart := total - 20
	if deepStart < 0 {
		deepStart = 0
	}
	return []loadOp{
		{
			name:   "items_first",
			weight: 30,
			run: func(i int) int {
				return get("/Items?userId="+userID+"&limit=20", i)
			},
		},
		{
			name:   "items_deep",
			weight: 10,
			run: func(i int) int {
				return get(fmt.Sprintf("/Items?userId=%s&startIndex=%d&limit=20", userID, deepStart), i)
			},
		},
		{
			name:   "search",
			weight: 12,
			run: func(i int) int {
				return get("/Items?userId="+userID+"&searchTerm=Movie%2000123&limit=20", i)
			},
		},
		{
			name:   "views",
			weight: 12,
			run: func(i int) int {
				return get("/UserViews?userId="+userID, i)
			},
		},
		{
			name:   "resume",
			weight: 12,
			run: func(i int) int {
				return get("/UserItems/Resume?userId="+userID+"&limit=20", i)
			},
		},
		{
			name:   "nextup",
			weight: 10,
			run: func(i int) int {
				return get("/Shows/NextUp?userId="+userID+"&limit=20", i)
			},
		},
		{
			name:   "auth",
			weight: 6,
			run: func(i int) int {
				return get("/Users/Me", i)
			},
		},
		{
			name:   "progress_write",
			weight: 8,
			run: func(i int) int {
				body := fmt.Sprintf(`{"ItemId":%q,"PositionTicks":%d,"IsPaused":false}`, movieID, i*10_000_000)
				return rawPost(h, "/Sessions/Playing/Progress", token(i), body).Code
			},
		},
	}
}

func runLoadLevel(t *testing.T, ops []loadOp, workers int, dur time.Duration) {
	t.Helper()

	weighted := make([]int, 0, 100)
	for i, op := range ops {
		for w := 0; w < op.weight; w++ {
			weighted = append(weighted, i)
		}
	}

	type result struct {
		lat  map[string][]time.Duration
		errs map[string]int
		n    map[string]int
	}
	results := make([]result, workers)
	for w := range results {
		results[w] = result{
			lat:  make(map[string][]time.Duration, len(ops)),
			errs: make(map[string]int, len(ops)),
			n:    make(map[string]int, len(ops)),
		}
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var served, failed int64
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(dur)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := &results[w]
			for i := 0; time.Now().Before(deadline); i++ {
				// Spread starting offsets across the whole weight table so
				// short runs still sample the tail operations.
				offset := w * len(weighted) / workers
				op := ops[weighted[(offset+i)%len(weighted)]]
				begin := time.Now()
				code := op.run(w)
				elapsed := time.Since(begin)
				r.lat[op.name] = append(r.lat[op.name], elapsed)
				r.n[op.name]++
				atomic.AddInt64(&served, 1)
				if code < 200 || code >= 300 {
					r.errs[op.name]++
					atomic.AddInt64(&failed, 1)
				}
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	merged := make(map[string][]time.Duration)
	errs := make(map[string]int)
	counts := make(map[string]int)
	for i := range results {
		for name, ds := range results[i].lat {
			merged[name] = append(merged[name], ds...)
			counts[name] += results[i].n[name]
			errs[name] += results[i].errs[name]
		}
	}

	all := make([]time.Duration, 0, int(served))
	for _, ds := range merged {
		all = append(all, ds...)
	}
	slices.Sort(all)
	if len(all) == 0 {
		t.Logf("workers=%d served=0", workers)
		return
	}
	p95 := all[len(all)*95/100]
	p99 := all[len(all)*99/100]
	maximum := all[len(all)-1]

	totalAlloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("workers=%d duration=%s served=%d failed=%d rps=%.0f p95=%s p99=%s max=%s alloc=%s/req gc=%d heap=%s",
		workers, elapsed.Round(time.Millisecond), served, failed,
		float64(served)/elapsed.Seconds(),
		p95.Round(time.Microsecond), p99.Round(time.Microsecond), maximum.Round(time.Microsecond),
		byteCount(totalAlloc/uint64(maxInt(1, int(served)))),
		after.NumGC-before.NumGC, byteCount(after.HeapAlloc))

	if limit := loadEnvDuration("NUVIO_LOAD_MAX_P95"); limit > 0 && p95 > limit {
		t.Fatalf("p95 %s exceeds NUVIO_LOAD_MAX_P95=%s at %d workers", p95.Round(time.Microsecond), limit, workers)
	}
	if limit := loadEnvDuration("NUVIO_LOAD_MAX_P99"); limit > 0 && p99 > limit {
		t.Fatalf("p99 %s exceeds NUVIO_LOAD_MAX_P99=%s at %d workers", p99.Round(time.Microsecond), limit, workers)
	}

	for _, op := range ops {
		ds := merged[op.name]
		if len(ds) == 0 {
			continue
		}
		slices.Sort(ds)
		t.Logf("  %-15s n=%-7d err=%-3d p50=%-8s p95=%-8s p99=%-8s max=%s",
			op.name, counts[op.name], errs[op.name],
			ds[len(ds)*50/100].Round(time.Microsecond),
			ds[len(ds)*95/100].Round(time.Microsecond),
			ds[len(ds)*99/100].Round(time.Microsecond),
			ds[len(ds)-1].Round(time.Microsecond))
	}
}

func loadEnvInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

// loadEnvDuration parses an optional latency ceiling such as "500ms" or "2s".
func loadEnvDuration(key string) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0
	}
	return d
}

func loadWorkerLevels(raw string) []int {
	if strings.TrimSpace(raw) == "" {
		return []int{16, 64, 128}
	}
	var out []int
	for _, part := range strings.Split(raw, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []int{16, 64, 128}
	}
	return out
}

func byteCount(n uint64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// enrichCatalog gives each synthetic item the metadata a real scanner stores in
// items.data: a long overview, cast, artwork and media streams. The resulting
// JSON is around 3 KB per row, the size seen in production libraries.
func enrichCatalog(items []*model.Item) {
	base := strings.Repeat("A detective returns to a town that forgot him. ", 16)
	for i, it := range items {
		it.Overview = fmt.Sprintf("%s Case %06d.", base, i)
		it.PremiereDate = fmt.Sprintf("%04d-%02d-%02dT00:00:00Z", 1980+i%45, 1+i%12, 1+i%28)
		it.Rating = 6 + float64(i%40)/10
		it.OfficialRating = "PG-13"
		it.Taglines = []string{"Every town keeps one secret.", "The truth rewinds."}
		it.Genres = []string{"Action", "Adventure", "Drama", "Mystery", "Sci-Fi"}
		it.People = make([]model.Person, 8)
		for p := range it.People {
			it.People[p] = model.Person{
				Name:     fmt.Sprintf("Actor %06d", i*8+p),
				Role:     fmt.Sprintf("Character %02d", p+1),
				Type:     "Actor",
				ImageURL: fmt.Sprintf("https://image.tmdb.org/t/p/w185/%016x.jpg", i*8+p),
			}
		}
		it.PosterPath = fmt.Sprintf("/media/posters/%06d.jpg", i)
		it.BackdropPath = fmt.Sprintf("/media/backdrops/%06d.jpg", i)
		it.LogoPath = fmt.Sprintf("/media/logos/%06d.png", i)
		it.ThumbPath = fmt.Sprintf("/media/thumbs/%06d.jpg", i)
		it.PosterURL = fmt.Sprintf("https://image.tmdb.org/t/p/w500/%016x.jpg", i)
		it.BackdropURL = fmt.Sprintf("https://image.tmdb.org/t/p/original/%016x.jpg", i)
		it.TMDBID = 100000 + i
		it.IMDBID = fmt.Sprintf("tt%07d", 1000000+i)
		it.MetadataSource = "tmdb"
		it.MetadataLanguage = "zh-CN"
		switch it.Type {
		case model.TypeMovie, model.TypeEpisode:
			it.Size = 8 << 30
			it.Container = "mkv"
			it.Path = fmt.Sprintf("/media/library/%06d.mkv", i)
			it.Media = &model.MediaInfo{
				Container:     "mkv",
				DurationTicks: it.RuntimeTicks,
				Size:          8 << 30,
				Bitrate:       12_000_000,
				VideoCodec:    "hevc",
				AudioCodec:    "eac3",
				Width:         3840,
				Height:        2160,
				VideoProfile:  "Main 10",
				FrameRate:     23.976,
				AudioChannels: 6,
				AudioTracks: []model.AudioTrack{
					{Index: 1, Language: "eng", Title: "English 5.1", Codec: "eac3", Channels: 6, Default: true},
					{Index: 2, Language: "zho", Title: "Mandarin 5.1", Codec: "ac3", Channels: 6},
				},
				Subtitles: []model.Subtitle{
					{Index: 3, Language: "zho", Title: "简体中文", Codec: "srt", Path: "/media/subs/zh.srt", Default: true},
					{Index: 4, Language: "eng", Title: "English", Codec: "srt", Embedded: true, StreamIndex: 4},
				},
			}
		}
	}
}

func logItemSizes(t *testing.T, items []*model.Item, sample int) {
	t.Helper()
	if sample > len(items) {
		sample = len(items)
	}
	step := len(items) / sample
	if step < 1 {
		step = 1
	}
	sizes := make([]int, 0, sample)
	sum := 0
	for i := 0; i < len(items) && len(sizes) < sample; i += step {
		raw, err := json.Marshal(items[i])
		if err != nil {
			t.Fatalf("marshal item: %v", err)
		}
		sizes = append(sizes, len(raw))
		sum += len(raw)
	}
	slices.Sort(sizes)
	t.Logf("items.data JSON: avg=%dB p50=%dB p95=%dB max=%dB sample=%d",
		sum/len(sizes), sizes[len(sizes)*50/100], sizes[len(sizes)*95/100], sizes[len(sizes)-1], len(sizes))
}
