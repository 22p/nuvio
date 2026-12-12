package jellyfin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"nuvio/internal/demo"
	"nuvio/internal/model"
	"nuvio/internal/vectors"
)

func TestAISearchUsesVectors(t *testing.T) {
	embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float32{1, 0, 0}}},
		})
	}))
	defer embed.Close()

	a, h := newTestAPI(t)
	u, tok := testUser(t, a)
	vec, err := vectors.Open(filepath.Join(t.TempDir(), "embeddings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer vec.Close()
	a.Vectors = vec
	a.Store.UpdateSettings(func(st *model.ServerSettings) {
		st.AISearchEnabled = true
		st.AIEmbeddingURL = embed.URL
		st.AIEmbeddingModel = "test"
	})

	var movie *model.Item
	for _, it := range demo.Items() {
		if it.Type == model.TypeMovie {
			movie = it
			break
		}
	}
	if movie == nil {
		t.Fatal("demo has no movie")
	}
	if err := vec.Put(movie.ID, "test", "float32", "zh-CN", "h", []float32{1, 0, 0}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/Items/AI/Search?userId="+u.ID, strings.NewReader(`{"query":"zzzz-not-a-title"}`))
	req.Header.Set("Content-Type", "application/json")
	setToken(req, tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items []itemDTO
		Mode  string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Mode != "hybrid" || len(out.Items) == 0 || out.Items[0].Id != movie.ID {
		t.Fatalf("search = %+v", out)
	}
}

// demoByName returns the first demo item with the given title.
func demoByName(name string) *model.Item {
	for _, it := range demo.Items() {
		if it.Name == name {
			return it
		}
	}
	return nil
}

func TestSimilarUsesVectors(t *testing.T) {
	a, h := newTestAPI(t)
	u, tok := testUser(t, a)
	vec, err := vectors.Open(filepath.Join(t.TempDir(), "embeddings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer vec.Close()
	a.Vectors = vec
	a.Store.UpdateSettings(func(st *model.ServerSettings) {
		st.AISearchEnabled = true
		st.AIEmbeddingModel = "test"
	})

	source := demoByName("星际余烬")
	close := demoByName("远山淡影")
	far := demoByName("霓虹港湾")
	if source == nil || close == nil || far == nil {
		t.Fatal("demo items missing")
	}
	for id, v := range map[string][]float32{
		source.ID: {1, 0, 0},
		close.ID:  {0.95, 0.05, 0},
		far.ID:    {0, 1, 0},
	} {
		if err := vec.Put(id, "test", "float32", "zh-CN", "h", v); err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest("GET", "/Items/"+source.ID+"/Similar?userId="+u.ID, nil)
	setToken(req, tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out queryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) == 0 || out.Items[0].Id != close.ID {
		t.Fatalf("similar = %+v", out.Items)
	}
}

func TestRecommendationsUseTasteVector(t *testing.T) {
	a, h := newTestAPI(t)
	u, tok := testUser(t, a)
	vec, err := vectors.Open(filepath.Join(t.TempDir(), "embeddings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer vec.Close()
	a.Vectors = vec
	a.Store.UpdateSettings(func(st *model.ServerSettings) {
		st.AISearchEnabled = true
		st.AIEmbeddingModel = "test"
	})

	seed := demoByName("星际余烬")
	close := demoByName("远山淡影")
	far := demoByName("霓虹港湾")
	if seed == nil || close == nil || far == nil {
		t.Fatal("demo items missing")
	}
	a.Store.SetPlayed(u.ID, seed.ID, true)
	for id, v := range map[string][]float32{
		seed.ID:  {1, 0, 0},
		close.ID: {0.95, 0.05, 0},
		far.ID:   {0, 1, 0},
	} {
		if err := vec.Put(id, "test", "float32", "zh-CN", "h", v); err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest("GET", "/Items/Recommendations?userId="+u.ID, nil)
	setToken(req, tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out queryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) == 0 || out.Items[0].Id != close.ID {
		t.Fatalf("recommendations = %+v", out.Items)
	}
	for _, it := range out.Items {
		if it.Id == seed.ID {
			t.Fatal("recommendations include an already watched item")
		}
	}
}

// With no embedding store the endpoint must still answer, using the genre
// fallback that existed before vectors were introduced.
func TestSimilarWithoutVectors(t *testing.T) {
	a, h := newTestAPI(t)
	u, tok := testUser(t, a)
	source := demoByName("星际余烬")
	if source == nil {
		t.Fatal("demo item missing")
	}
	req := httptest.NewRequest("GET", "/Items/"+source.ID+"/Similar?userId="+u.ID, nil)
	setToken(req, tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out queryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) == 0 {
		t.Fatal("expected genre fallback results")
	}
	for _, it := range out.Items {
		if it.Id == source.ID {
			t.Fatal("similar includes the source item")
		}
	}
}

// Without vectors the home recommendation row receives an empty 200 rather
// than an error, so the client simply hides it.
func TestRecommendationsWithoutVectors(t *testing.T) {
	a, h := newTestAPI(t)
	u, tok := testUser(t, a)
	if seed := demoByName("星际余烬"); seed != nil {
		a.Store.SetPlayed(u.ID, seed.ID, true)
	}
	req := httptest.NewRequest("GET", "/Items/Recommendations?userId="+u.ID, nil)
	setToken(req, tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out queryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 0 {
		t.Fatalf("recommendations = %+v", out.Items)
	}
}
