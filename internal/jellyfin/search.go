package jellyfin

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"nuvio/internal/ai"
	"nuvio/internal/catalog"
	"nuvio/internal/hls"
	"nuvio/internal/model"
	"nuvio/internal/vectors"
)

type aiSearchResponse struct {
	Items            []itemDTO `json:"Items"`
	TotalRecordCount int       `json:"TotalRecordCount"`
	StartIndex       int       `json:"StartIndex"`
	Mode             string    `json:"Mode"`
}

// embeddingClient returns the configured semantic-search client, or nil when
// the feature is disabled or incomplete.
func (a *API) embeddingClient() *ai.Client {
	st := a.Store.Settings()
	if !st.AISearchEnabled || st.AIEmbeddingURL == "" || st.AIEmbeddingModel == "" {
		return nil
	}
	return ai.NewEmbedding(st.AIEmbeddingURL, st.AIEmbeddingKey, st.AIEmbeddingModel)
}

func (a *API) handleAISearch(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, ""))
	if !ok {
		return
	}
	var body struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, 400, "Invalid request format")
		return
	}
	query := strings.TrimSpace(body.Query)
	if query == "" {
		writeError(w, 400, "query is required")
		return
	}
	if len([]rune(query)) > 300 {
		query = string([]rune(query)[:300])
	}
	limit := body.Limit
	if limit <= 0 {
		limit = 24
	}
	if limit > 50 {
		limit = 50
	}

	keyword, _ := a.Catalog.Query(catalog.Query{
		Search:    query,
		Types:     []string{model.TypeMovie, model.TypeSeries, model.TypeEpisode},
		Recursive: true,
		Limit:     60,
	}, func(it *model.Item) bool { return canSeeItem(u, it) })

	scores := map[string]float64{}
	addRank := func(id string, rank int) {
		scores[id] += 1 / float64(60+rank+1)
	}
	for i, it := range keyword {
		addRank(it.ID, i)
	}

	mode := "keyword"
	client := a.embeddingClient()
	st := a.Store.Settings()
	if client != nil && a.Vectors != nil && a.Vectors.Count() > 0 && a.Vectors.Model() == st.AIEmbeddingModel {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		vecs, err := client.Embed(ctx, []string{query})
		cancel()
		if err == nil && len(vecs) == 1 {
			vectors.Normalize(vecs[0])
			hits := a.Vectors.Search(vecs[0], limit*5, func(id string) bool {
				it, ok := a.Catalog.Get(id)
				return ok && canSeeItem(u, it)
			})
			for i, hit := range hits {
				addRank(hit.ID, i)
			}
			mode = "hybrid"
		} else if err != nil {
			log.Printf("AI search embedding failed: %v", err)
		}
	}

	if len(scores) == 0 {
		writeJSON(w, 200, aiSearchResponse{Items: []itemDTO{}, Mode: mode})
		return
	}
	ids := make([]string, 0, len(scores))
	for id := range scores {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return scores[ids[i]] > scores[ids[j]] })

	uv := a.userState(u, true)
	items := make([]itemDTO, 0, limit)
	for _, id := range ids {
		it, ok := a.Catalog.Get(id)
		if !ok || !canSeeItem(u, it) {
			continue
		}
		items = append(items, a.buildItem(it, uv, false, ""))
		if len(items) == limit {
			break
		}
	}
	writeJSON(w, 200, aiSearchResponse{Items: items, TotalRecordCount: len(items), Mode: mode})
}

// handleRecommendations builds a taste vector from the user's recent activity
// and returns its nearest movies and series. It stays local: no prompt or
// history is sent to the model, only stored embeddings are read.
func (a *API) handleRecommendations(w http.ResponseWriter, r *http.Request) {
	u, ok := a.resolveUser(w, r, requestUserID(r, r.PathValue("userId")))
	if !ok {
		return
	}
	limit := hls.ParseInt(queryValues(r).Get("limit"), 18)
	if limit <= 0 {
		limit = 18
	}
	if limit > 50 {
		limit = 50
	}
	empty := queryResult{Items: []itemDTO{}}

	st := a.Store.Settings()
	if !st.AISearchEnabled || a.Vectors == nil || a.Vectors.Count() == 0 || a.Vectors.Model() != st.AIEmbeddingModel {
		writeJSON(w, 200, empty)
		return
	}

	// Resume entries are already newest first; completed plays add the rest
	// of the user's recent taste.
	seeds := a.Store.ResumableIDs(u.ID)
	seeds = append(seeds, a.Store.RecentPlayedIDs(u.ID, 20)...)
	if len(seeds) == 0 {
		writeJSON(w, 200, empty)
		return
	}
	seen := a.Store.PlayedIDs(u.ID)

	var sum []float32
	used := 0
	for _, id := range seeds {
		id = normalizeID(id)
		seen[id] = true
		it, ok := a.Catalog.Get(id)
		if !ok || !canSeeItem(u, it) {
			continue
		}
		key := it.ID
		if it.Type == model.TypeEpisode && it.SeriesID != "" {
			key = it.SeriesID
			seen[key] = true
		}
		vec, ok := a.Vectors.Vector(key)
		if !ok {
			continue
		}
		if sum == nil {
			sum = make([]float32, len(vec))
		}
		if len(vec) != len(sum) {
			continue
		}
		for i := range vec {
			sum[i] += vec[i]
		}
		used++
		if used == 40 {
			break
		}
	}
	if used == 0 {
		writeJSON(w, 200, empty)
		return
	}
	vectors.Normalize(sum)

	hits := a.Vectors.Search(sum, limit*4, func(id string) bool {
		if seen[id] {
			return false
		}
		it, ok := a.Catalog.Get(id)
		return ok && !it.Adult && canSeeItem(u, it) &&
			(it.Type == model.TypeMovie || it.Type == model.TypeSeries)
	})
	uv := a.userState(u, true)
	out := make([]itemDTO, 0, limit)
	for _, hit := range hits {
		if hit.Score <= 0.15 {
			continue
		}
		it, ok := a.Catalog.Get(hit.ID)
		if !ok || seen[it.ID] || !canSeeItem(u, it) {
			continue
		}
		out = append(out, a.buildItem(it, uv, false, ""))
		if len(out) == limit {
			break
		}
	}
	writeJSON(w, 200, queryResult{Items: out, TotalRecordCount: len(out), StartIndex: 0})
}
