package catalog

import (
	"reflect"
	"strings"
	"testing"

	"nuvio/internal/model"
)

func searchFixture() []*model.Item {
	items := []*model.Item{
		{ID: "abc", Name: "abc", SortName: "abc", Type: model.TypeMovie, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "xabcx", Name: "xabcx", SortName: "xabcx", Type: model.TypeMovie, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "alpha", Name: "Alpha Beta", SortName: "Alpha Beta", Type: model.TypeMovie, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "gamma", Name: "The Great Gamma", SortName: "The Great Gamma", Type: model.TypeMovie, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "aaa", Name: "aaa aaa", SortName: "aaa aaa", Type: model.TypeMovie, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "cjk", Name: "信号漂移", SortName: "信号漂移", Type: model.TypeMovie, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "cjk2", Name: "星际余烬", SortName: "星际余烬", Type: model.TypeMovie, LibraryID: "lib2", ParentID: "lib2"},
		{ID: "series1", Name: "Signal Drift", SortName: "Signal Drift", Type: model.TypeSeries, LibraryID: "lib1", ParentID: "lib1"},
		{ID: "ep1", Name: "Pilot Episode", SortName: "Pilot Episode", SeriesName: "Signal Drift", SeriesID: "series1", Type: model.TypeEpisode, LibraryID: "lib1", ParentID: "series1"},
		{ID: "ep2", Name: "Second Episode", SortName: "Second Episode", SeriesName: "Signal Drift", SeriesID: "series1", Type: model.TypeEpisode, LibraryID: "lib1", ParentID: "series1"},
		{ID: "long", Name: strings.Repeat("x", 1000) + "tail", SortName: "long", Type: model.TypeMovie, LibraryID: "lib2", ParentID: "lib2"},
	}
	return items
}

// TestSearchIndexMatchesScan checks the indexed path against the original
// full scan. Both catalogs share the fixture, but the reference has no index,
// so Query must fall back to scanning every item.
func TestSearchIndexMatchesScan(t *testing.T) {
	indexed := New()
	indexed.Replace(nil, searchFixture())

	scanned := New()
	scanned.Replace(nil, searchFixture())
	scanned.mu.Lock()
	scanned.searchGrams = nil
	scanned.mu.Unlock()

	cases := []struct {
		name string
		q    Query
		keep func(*model.Item) bool
	}{
		{name: "infix", q: Query{Search: "abc", Limit: 10}},
		{name: "case-folded", q: Query{Search: "ABC", Limit: 10}},
		{name: "series-name", q: Query{Search: "signal", Limit: 10}},
		{name: "cjk-infix", q: Query{Search: "漂移", Limit: 10}},
		{name: "cjk-prefix", q: Query{Search: "信号", Limit: 10}},
		{name: "one-byte-fallback", q: Query{Search: "a", Limit: 10}},
		{name: "two-byte-fallback", q: Query{Search: "ab", Limit: 10}},
		{name: "no-match", q: Query{Search: "zzz", Limit: 10}},
		{name: "repeated-grams", q: Query{Search: "aaa", Limit: 10}},
		{name: "desc", q: Query{Search: "e", Desc: true, Limit: 10}},
		{name: "desc-indexed", q: Query{Search: "episode", Desc: true, Limit: 10}},
		{name: "page-scan", q: Query{Search: "e", Start: 1, Limit: 2}},
		{name: "page-indexed", q: Query{Search: "abc", Start: 1, Limit: 1}},
		{name: "type-filter", q: Query{Search: "e", Types: []string{model.TypeEpisode}, Limit: 10}},
		{name: "keep-filter", q: Query{Search: "e", Limit: 10}, keep: func(it *model.Item) bool {
			return it.LibraryID == "lib2"
		}},
		{name: "scoped-parent", q: Query{Search: "episode", ParentID: "series1", Limit: 10}},
		{name: "scoped-recursive", q: Query{Search: "signal", ParentID: "series1", Recursive: true, Limit: 10}},
		{name: "long-term-match", q: Query{Search: strings.Repeat("x", 900), Limit: 10}},
		{name: "long-term-miss", q: Query{Search: strings.Repeat("x", 900) + "zzz", Limit: 10}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotTotal := indexed.Query(tc.q, tc.keep)
			want, wantTotal := scanned.Query(tc.q, tc.keep)
			if gotTotal != wantTotal {
				t.Fatalf("total = %d, want %d", gotTotal, wantTotal)
			}
			if gotIDs, wantIDs := itemIDs(got), itemIDs(want); !reflect.DeepEqual(gotIDs, wantIDs) {
				t.Fatalf("ids = %v, want %v", gotIDs, wantIDs)
			}
		})
	}
}

func itemIDs(items []*model.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}
