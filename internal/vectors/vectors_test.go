package vectors

import (
	"path/filepath"
	"strings"
	"testing"

	"nuvio/internal/model"
)

func TestStorePutSearchAndPrune(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "embeddings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version string
	if err := s.db.QueryRow("SELECT vec_version()").Scan(&version); err != nil {
		t.Fatalf("sqlite-vec is not loaded: %v", err)
	}
	if version == "" {
		t.Fatal("sqlite-vec returned an empty version")
	}

	if err := s.Put("a", "test", "float32", "zh-CN", "h1", []float32{2, 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("b", "test", "float32", "zh-CN", "h2", []float32{0, 3}); err != nil {
		t.Fatal(err)
	}
	if s.Dims() != 2 || s.Count() != 2 || s.Model() != "test" {
		t.Fatalf("store stats: dims=%d count=%d model=%q", s.Dims(), s.Count(), s.Model())
	}

	hits := s.Search([]float32{1, 0}, 2, nil)
	if len(hits) != 2 || hits[0].ID != "a" || hits[1].ID != "b" {
		t.Fatalf("search hits = %+v", hits)
	}
	filtered := s.Search([]float32{1, 0}, 2, func(id string) bool { return id != "b" })
	if len(filtered) != 1 || filtered[0].ID != "a" {
		t.Fatalf("filtered search hits = %+v", filtered)
	}

	if err := s.Prune(map[string]bool{"a": true}); err != nil {
		t.Fatal(err)
	}
	if s.Count() != 1 {
		t.Fatalf("count after prune = %d", s.Count())
	}
	if _, ok := s.Get("b"); ok {
		t.Fatal("pruned entry still present")
	}
	vec, ok := s.Vector("a")
	if !ok || len(vec) != 2 {
		t.Fatalf("vector = %v, ok = %v", vec, ok)
	}
	// "a" is [2, 0] normalized to [1, 0].
	if vec[0] < 0.99 || vec[1] > 0.01 {
		t.Fatalf("vector a = %v", vec)
	}
	if _, ok := s.Vector("b"); ok {
		t.Fatal("pruned entry still has a vector")
	}
}

func TestDocumentIncludesEpisodes(t *testing.T) {
	if got := Document(&model.Item{Type: model.TypeSeason, Name: "Season 1"}); got != "" {
		t.Fatalf("season document = %q", got)
	}
	doc := Document(&model.Item{
		Type: model.TypeEpisode, Name: "The Beginning", SeriesName: "Severance",
		SeasonNumber: 1, EpisodeNumber: 2, Overview: "Mark returns to work.",
	})
	if doc == "" || Hash(doc) == "" || !strings.Contains(doc, "Severance") || !strings.Contains(doc, "S01E02") {
		t.Fatalf("episode document = %q", doc)
	}
	movie := Document(&model.Item{Type: model.TypeMovie, Name: "The Matrix", Year: 1999, Genres: []string{"Action"}})
	if movie == "" || Hash(movie) == "" {
		t.Fatal("movie document is empty")
	}
	tagged := Document(&model.Item{Type: model.TypeMovie, Name: "Ember Orbit", Tags: []string{"太空", "家庭"}})
	if !strings.Contains(tagged, "标签: 太空, 家庭") {
		t.Fatalf("movie tags missing from document: %q", tagged)
	}
}

func TestStoreInt8Format(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "embeddings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.Put("a", "test", "int8", "zh-CN", "h", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if s.Format() != "int8" {
		t.Fatalf("format = %q", s.Format())
	}
	hits := s.Search([]float32{1, 0}, 1, nil)
	if len(hits) != 1 || hits[0].ID != "a" {
		t.Fatalf("int8 search = %+v", hits)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM vec_items_int8_2`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("int8 vec table rows = %d, err=%v", n, err)
	}
	vec, ok := s.Vector("a")
	if !ok || len(vec) != 2 || vec[0] < 0.99 || vec[1] > 0.01 {
		t.Fatalf("int8 vector = %v, ok = %v", vec, ok)
	}
}
