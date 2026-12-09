// Package catalog keeps the in-memory media index and answers browse queries.
package catalog

import (
	"cmp"
	"crypto/md5"
	"encoding/hex"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"nuvio/internal/model"
)

// View is a library decorated with its item count.
type View struct {
	Library   *model.Library
	ItemCount int
	AddedAt   time.Time
}

// Catalog is a concurrency-safe index over all scanned items.
type Catalog struct {
	mu         sync.RWMutex
	items      map[string]*model.Item
	children   map[string][]string
	lowerNames map[string]string
	genres     map[string]string
	persons    map[string]model.Person
	views      []*model.Library
	scanning   bool
	lastScan   time.Time
	lastError  string
	scanned    int

	// Pre-sorted views used by the default SortName path. They are rebuilt on
	// Replace and never mutated afterwards, so Query can walk them without
	// allocating or sorting per request.
	sortedAll      []*model.Item
	sortedChildren map[string][]*model.Item
	sortedSeries   map[string][]*model.Item
	sortedLibrary  map[string][]*model.Item
	// sortedContent is sortedAll without Video rows, backing the default
	// root browse (four content types, videos excluded).
	sortedContent []*model.Item

	// Per-series episodes in watch order plus each episode's position. Built
	// once per scan so NextUp does not rebuild and re-sort every show on every
	// request.
	seriesOrdered map[string][]*model.Item
	episodePos    map[string]episodePosition

	// Series grouped by library, so NextUp lists a library without copying and
	// re-filtering its whole child index per request.
	librarySeries map[string][]*model.Item

	// searchGrams maps every 3-byte gram of an item's folded name and series
	// name to positions in sortedAll. Postings are built in sortedAll order,
	// so intersecting them yields rows already in default sort order. A query
	// term under three bytes cannot use the index and falls back to a scan.
	searchGrams map[uint32][]int32
}

// episodePosition locates an episode inside its series' watch order.
type episodePosition struct {
	seriesID string
	index    int
}

// New creates an empty catalog.
func New() *Catalog {
	return &Catalog{
		items:          map[string]*model.Item{},
		children:       map[string][]string{},
		lowerNames:     map[string]string{},
		genres:         map[string]string{},
		persons:        map[string]model.Person{},
		sortedChildren: map[string][]*model.Item{},
		sortedSeries:   map[string][]*model.Item{},
		sortedLibrary:  map[string][]*model.Item{},
		seriesOrdered:  map[string][]*model.Item{},
		episodePos:     map[string]episodePosition{},
		librarySeries:  map[string][]*model.Item{},
		searchGrams:    map[uint32][]int32{},
	}
}

// Replace swaps the whole catalog after a scan.
func (c *Catalog) Replace(views []*model.Library, items []*model.Item) {
	byID := make(map[string]*model.Item, len(items))
	children := map[string][]string{}
	// Precompute the case-folded sort name once per scan; Query then sorts
	// without allocating on every comparison.
	lowerNames := make(map[string]string, len(items))
	// People are not library items, but image requests address them by id.
	// Index them here so a detail page with two dozen cast members does not
	// rescan the whole catalog for every avatar request.
	persons := make(map[string]model.Person)
	// Genres are addressed by a hashed id too; index the id back to its name
	// so genre detail and artwork requests do not scan every item.
	genres := make(map[string]string)
	for _, it := range items {
		byID[it.ID] = it
		children[it.ParentID] = append(children[it.ParentID], it.ID)
		lowerNames[it.ID] = strings.ToLower(it.SortName)
		it.SearchName = strings.ToLower(it.Name)
		it.SearchSeries = strings.ToLower(it.SeriesName)
		for _, g := range it.Genres {
			if name := strings.TrimSpace(g); name != "" {
				genres[GenreKey(name)] = name
			}
		}
		for _, p := range it.People {
			if strings.TrimSpace(p.Name) == "" {
				continue
			}
			key := PersonKey(p.Name)
			if old, ok := persons[key]; !ok || (old.ImageURL == "" && p.ImageURL != "") {
				persons[key] = p
			}
		}
	}
	for parent := range children {
		ids := children[parent]
		sort.SliceStable(ids, func(i, j int) bool {
			a, b := byID[ids[i]], byID[ids[j]]
			if a.Type == model.TypeEpisode && b.Type == model.TypeEpisode {
				if a.SeasonNumber != b.SeasonNumber {
					return a.SeasonNumber < b.SeasonNumber
				}
				if a.EpisodeNumber != b.EpisodeNumber {
					return a.EpisodeNumber < b.EpisodeNumber
				}
			}
			return lowerNames[ids[i]] < lowerNames[ids[j]]
		})
	}

	// Build the natural watch order for each series once per scan. NextUp
	// walks this list plus the user's history instead of traversing children
	// and sorting every show's episodes on every request.
	seriesOrdered := make(map[string][]*model.Item)
	episodePos := make(map[string]episodePosition)
	for _, it := range items {
		if it.Type != model.TypeSeries {
			continue
		}
		var eps []*model.Item
		for _, childID := range children[it.ID] {
			child := byID[childID]
			switch child.Type {
			case model.TypeSeason:
				for _, epID := range children[childID] {
					if ep := byID[epID]; ep.Type == model.TypeEpisode {
						eps = append(eps, ep)
					}
				}
			case model.TypeEpisode:
				eps = append(eps, child)
			}
		}
		sort.SliceStable(eps, func(i, j int) bool {
			if eps[i].SeasonNumber != eps[j].SeasonNumber {
				return eps[i].SeasonNumber < eps[j].SeasonNumber
			}
			return eps[i].EpisodeNumber < eps[j].EpisodeNumber
		})
		seriesOrdered[it.ID] = eps
		for i, ep := range eps {
			episodePos[ep.ID] = episodePosition{seriesID: it.ID, index: i}
		}
	}

	// Series grouped by library, in scan order; NextUp only needs the group,
	// not the full child index.
	librarySeries := make(map[string][]*model.Item)
	for _, it := range items {
		if it.Type == model.TypeSeries {
			librarySeries[it.LibraryID] = append(librarySeries[it.LibraryID], it)
		}
	}

	// Build the default SortName indexes once per scan. Browsing by the
	// default sort then walks a ready-made slice instead of sorting every
	// request.
	sortedAll := make([]*model.Item, 0, len(items))
	sortedSeries := map[string][]*model.Item{}
	sortedLibrary := map[string][]*model.Item{}
	for _, it := range items {
		sortedAll = append(sortedAll, it)
		if it.Type == model.TypeEpisode && it.SeriesID != "" {
			sortedSeries[it.SeriesID] = append(sortedSeries[it.SeriesID], it)
		}
		if it.Type != model.TypeSeason {
			sortedLibrary[it.LibraryID] = append(sortedLibrary[it.LibraryID], it)
		}
	}
	sortedChildren := make(map[string][]*model.Item, len(children))
	for parent, ids := range children {
		list := make([]*model.Item, 0, len(ids))
		for _, id := range ids {
			list = append(list, byID[id])
		}
		sortedChildren[parent] = list
	}
	sortByLowerName := func(list []*model.Item) {
		sort.Slice(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if ka, kb := lowerNames[a.ID], lowerNames[b.ID]; ka != kb {
				return ka < kb
			}
			return a.ID < b.ID
		})
	}
	sortByLowerName(sortedAll)
	for _, list := range sortedChildren {
		sortByLowerName(list)
	}
	for _, list := range sortedSeries {
		sortByLowerName(list)
	}
	for _, list := range sortedLibrary {
		sortByLowerName(list)
	}
	// Trigram index over the folded names. Built after sorting so postings
	// are ordered by the default SortName order.
	searchGrams := buildSearchGrams(sortedAll)
	// Root browsing asks for the four content types; keep that view ready so
	// the common case pages it without walking every item.
	sortedContent := make([]*model.Item, 0, len(sortedAll))
	for _, it := range sortedAll {
		switch it.Type {
		case model.TypeMovie, model.TypeSeries, model.TypeSeason, model.TypeEpisode:
			sortedContent = append(sortedContent, it)
		}
	}

	c.mu.Lock()
	c.items = byID
	c.children = children
	c.lowerNames = lowerNames
	c.genres = genres
	c.persons = persons
	c.views = views
	c.scanned = len(items)
	c.lastScan = time.Now()
	c.scanning = false
	c.lastError = ""
	c.sortedAll = sortedAll
	c.sortedContent = sortedContent
	c.sortedChildren = sortedChildren
	c.sortedSeries = sortedSeries
	c.sortedLibrary = sortedLibrary
	c.seriesOrdered = seriesOrdered
	c.episodePos = episodePos
	c.librarySeries = librarySeries
	c.searchGrams = searchGrams
	c.mu.Unlock()
}

// gram packs three bytes into one key. Windows are byte-based, matching the
// byte semantics of strings.Contains, so multi-byte text indexes correctly.
func gram(b []byte, i int) uint32 {
	return uint32(b[i])<<16 | uint32(b[i+1])<<8 | uint32(b[i+2])
}

// buildSearchGrams indexes the folded name and series name of every item in
// sorted order. Duplicate grams per item are dropped so a posting list never
// repeats the same row.
func buildSearchGrams(sorted []*model.Item) map[uint32][]int32 {
	out := make(map[uint32][]int32, min(len(sorted), 1<<16))
	grams := make([]uint32, 0, 64)
	var text []byte
	for pos, it := range sorted {
		text = text[:0]
		text = append(text, it.SearchName...)
		if it.SearchSeries != "" {
			text = append(text, '\n')
			text = append(text, it.SearchSeries...)
		}
		if len(text) < 3 {
			continue
		}
		grams = grams[:0]
		for i := 0; i+3 <= len(text); i++ {
			grams = append(grams, gram(text, i))
		}
		slices.Sort(grams)
		for i, g := range grams {
			if i > 0 && g == grams[i-1] {
				continue
			}
			out[g] = append(out[g], int32(pos))
		}
	}
	return out
}

// PersonKey is the stable id exposed for a cast member. People have no
// library item of their own, so the id is derived from the name.
func PersonKey(name string) string {
	sum := md5.Sum([]byte("person:" + strings.ToLower(strings.TrimSpace(name))))
	return hex.EncodeToString(sum[:])
}

// Person returns a cast member by the id used in Jellyfin DTOs.
func (c *Catalog) Person(id string) (model.Person, bool) {
	c.mu.RLock()
	p, ok := c.persons[id]
	c.mu.RUnlock()
	return p, ok
}

// GenreKey is the stable id exposed for a genre.
func GenreKey(name string) string {
	sum := md5.Sum([]byte("genre:" + strings.ToLower(strings.TrimSpace(name))))
	return hex.EncodeToString(sum[:])
}

// Genre returns the display name for a genre id.
func (c *Catalog) Genre(id string) (string, bool) {
	c.mu.RLock()
	name, ok := c.genres[id]
	c.mu.RUnlock()
	return name, ok
}

// SetLastScan restores the persisted scan timestamp after loading the catalog.
func (c *Catalog) SetLastScan(t time.Time) {
	if t.IsZero() {
		return
	}
	c.mu.Lock()
	c.lastScan = t
	c.mu.Unlock()
}

// SetViews updates the view list before items are scanned.
func (c *Catalog) SetViews(views []*model.Library) {
	c.mu.Lock()
	c.views = views
	c.mu.Unlock()
}

// Add merges a single new item (currently unused but handy for incremental scans).
func (c *Catalog) Add(it *model.Item) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[it.ID] = it
	c.children[it.ParentID] = append(c.children[it.ParentID], it.ID)
}

// SetScanning updates the scan status shown in the admin UI.
func (c *Catalog) SetScanning(v bool) {
	c.mu.Lock()
	c.scanning = v
	c.mu.Unlock()
}

// SetScanError records a failed scan.
func (c *Catalog) SetScanError(msg string) {
	c.mu.Lock()
	c.scanning = false
	c.lastError = msg
	c.mu.Unlock()
}

// Status describes the last scan.
type Status struct {
	Scanning  bool      `json:"scanning"`
	LastScan  time.Time `json:"lastScan"`
	LastError string    `json:"lastError,omitempty"`
	ItemCount int       `json:"itemCount"`
}

// Status returns a snapshot of scan state.
func (c *Catalog) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Status{Scanning: c.scanning, LastScan: c.lastScan, LastError: c.lastError, ItemCount: c.scanned}
}

// Get resolves an item id.
func (c *Catalog) Get(id string) (*model.Item, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	it, ok := c.items[id]
	return it, ok
}

// Views returns the configured libraries with item counts.
func (c *Catalog) Views() []View {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]View, 0, len(c.views))
	for _, lib := range c.views {
		out = append(out, View{Library: lib, ItemCount: len(c.children[lib.ID]), AddedAt: lib.AddedAt})
	}
	return out
}

// Children returns the direct children of an item or library.
func (c *Catalog) Children(parentID string) []*model.Item {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := c.children[parentID]
	out := make([]*model.Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := c.items[id]; ok {
			out = append(out, it)
		}
	}
	return out
}

// SeriesEpisodes returns a series' episodes in season/episode order. The
// returned slice is shared with the catalog and must not be modified.
func (c *Catalog) SeriesEpisodes(seriesID string) []*model.Item {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.seriesOrdered[seriesID]
}

// EpisodePosition locates an episode inside its series' watch order.
func (c *Catalog) EpisodePosition(episodeID string) (seriesID string, index int, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	pos, ok := c.episodePos[episodeID]
	return pos.seriesID, pos.index, ok
}

// LibrarySeries returns a library's series in scan order. The returned slice
// is shared with the catalog and must not be modified.
func (c *Catalog) LibrarySeries(libraryID string) []*model.Item {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.librarySeries[libraryID]
}

// Query is a browse request. User-specific filtering happens in keep before
// pagination so page sizes stay correct.
type Query struct {
	ParentID     string
	Types        []string
	Recursive    bool
	Search       string
	SortBy       string
	Desc         bool
	Start        int
	Limit        int
	Genres       []string
	Years        []int
	ExcludeTypes []string
	IDs          []string
	IsFolder     *bool
}

// Query returns a page of items and the total count after filtering.
func (c *Catalog) Query(q Query, keep func(*model.Item) bool) ([]*model.Item, int) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	typeSet := map[string]bool{}
	for _, t := range q.Types {
		typeSet[t] = true
	}
	excludeSet := map[string]bool{}
	for _, t := range q.ExcludeTypes {
		excludeSet[t] = true
	}
	term := strings.ToLower(q.Search)
	// The common browse asks for the four content types and excludes only
	// videos. A switch beats two map lookups per candidate there; other type
	// filters still use the maps.
	defaultTypes := len(q.Types) == 4 &&
		typeSet[model.TypeMovie] && typeSet[model.TypeSeries] &&
		typeSet[model.TypeSeason] && typeSet[model.TypeEpisode]
	singleExclude := ""
	if len(q.ExcludeTypes) == 1 {
		singleExclude = q.ExcludeTypes[0]
	}
	// Default root browse: the precomputed content view already contains
	// exactly the requested rows, so no per-candidate pass is needed.
	if q.ParentID == "" && isSortNameSort(q.SortBy) && defaultTypes &&
		(len(q.ExcludeTypes) == 0 || (len(q.ExcludeTypes) == 1 && singleExclude == model.TypeVideo)) &&
		keep == nil && term == "" && len(q.Genres) == 0 && len(q.Years) == 0 &&
		q.IsFolder == nil && len(q.IDs) == 0 {
		return c.pageContentLocked(q), len(c.sortedContent)
	}
	match := func(it *model.Item) bool {
		if defaultTypes {
			switch it.Type {
			case model.TypeMovie, model.TypeSeries, model.TypeSeason, model.TypeEpisode:
			default:
				return false
			}
		} else if len(typeSet) > 0 && !typeSet[it.Type] {
			return false
		}
		if singleExclude != "" {
			if it.Type == singleExclude {
				return false
			}
		} else if len(excludeSet) > 0 && excludeSet[it.Type] {
			return false
		}
		if q.IsFolder != nil {
			isFolder := it.Type == model.TypeSeries || it.Type == model.TypeSeason
			if isFolder != *q.IsFolder {
				return false
			}
		}
		if term != "" && !matchSearch(it, term) {
			return false
		}
		if len(q.Genres) > 0 {
			found := false
			for _, want := range q.Genres {
				for _, g := range it.Genres {
					if strings.EqualFold(g, want) {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			if !found {
				return false
			}
		}
		if len(q.Years) > 0 {
			found := false
			for _, year := range q.Years {
				if it.Year == year {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return keep == nil || keep(it)
	}

	// Whole-catalog search: narrow the candidates with the trigram index,
	// then verify with the same substring test. Scoped searches (a parent)
	// and non-default sorts keep the scan path.
	if term != "" && q.ParentID == "" && isSortNameSort(q.SortBy) && len(q.IDs) == 0 {
		if positions, ok := c.searchPositionsLocked(term); ok {
			return c.pagePositionsLocked(positions, q, match)
		}
	}

	// Default sort: walk the pre-sorted view and page in one pass. This
	// avoids the per-request sort and the full-size candidate copy.
	if isSortNameSort(q.SortBy) {
		if sorted, ok := c.sortedCandidatesLocked(q); ok {
			return c.pageSortedLocked(sorted, q, match)
		}
	}

	candidates := c.candidatesLocked(q)
	// Reuse the candidate backing array for filtering: at most one write per
	// read, so no second full-size slice is needed.
	matched := candidates[:0]
	for _, it := range candidates {
		if match(it) {
			matched = append(matched, it)
		}
	}
	total := len(matched)
	start, end := PageBounds(q.Start, q.Limit, total)
	if start == end {
		return []*model.Item{}, total
	}
	return c.sortedPage(matched, q.SortBy, q.Desc, start, end), total
}

func isSortNameSort(sortBy string) bool {
	return sortBy == "" || strings.EqualFold(sortBy, "sortname")
}

// sortedCandidatesLocked returns the pre-sorted view matching q. The result is
// shared and must not be mutated. ok is false when the query needs a custom
// order (explicit ids or a non-default sort).
func (c *Catalog) sortedCandidatesLocked(q Query) (items []*model.Item, ok bool) {
	if len(q.IDs) > 0 {
		return nil, false
	}
	if q.ParentID == "" {
		return c.sortedAll, true
	}
	if _, ok := c.items[q.ParentID]; !ok {
		// Library view.
		if q.Recursive {
			return c.sortedLibrary[q.ParentID], true
		}
		return c.sortedChildren[q.ParentID], true
	}
	parent := c.items[q.ParentID]
	if q.Recursive && parent.Type == model.TypeSeries {
		return c.sortedSeries[parent.ID], true
	}
	return c.sortedChildren[parent.ID], true
}

// pageSortedLocked filters an already sorted list and returns one page plus
// the total match count. It allocates only the output page.
func (c *Catalog) pageSortedLocked(sorted []*model.Item, q Query, match func(*model.Item) bool) ([]*model.Item, int) {
	start := q.Start
	if start < 0 {
		start = 0
	}
	limit := q.Limit
	capHint := 0
	if limit > 0 {
		capHint = limit
		if remaining := len(sorted) - start; remaining < capHint {
			capHint = remaining
		}
		if capHint < 0 {
			capHint = 0
		}
	}
	out := make([]*model.Item, 0, capHint)
	total := 0
	add := func(it *model.Item) {
		if total >= start && (limit <= 0 || len(out) < limit) {
			out = append(out, it)
		}
		total++
	}
	if q.Desc {
		for i := len(sorted) - 1; i >= 0; i-- {
			if it := sorted[i]; match(it) {
				add(it)
			}
		}
		return out, total
	}
	for _, it := range sorted {
		if match(it) {
			add(it)
		}
	}
	return out, total
}

// pageContentLocked pages the precomputed default content view. It allocates
// only the returned page, mirroring pageSortedLocked's bounds handling.
func (c *Catalog) pageContentLocked(q Query) []*model.Item {
	start, end := PageBounds(q.Start, q.Limit, len(c.sortedContent))
	if start >= end {
		return nil
	}
	out := make([]*model.Item, 0, end-start)
	if q.Desc {
		last := len(c.sortedContent) - 1
		for i := last - start; i > last-end; i-- {
			out = append(out, c.sortedContent[i])
		}
		return out
	}
	return append(out, c.sortedContent[start:end]...)
}

// maxGramBytes caps how much of a query term is turned into grams. Any item
// containing the full term contains this prefix, so filtering on the prefix
// still yields a superset; the substring check rejects the rest. The cap
// keeps a hostile, very long searchTerm from allocating work proportional to
// its length.
const maxGramBytes = 256

// searchPositionsLocked returns the sortedAll positions whose folded text
// contains every trigram of term. ok is false when the term is too short to
// index or the index is unavailable, so the caller falls back to a scan.
// Intersecting postings returns a superset of the true matches; the caller's
// substring check removes grams that merely appear out of order.
func (c *Catalog) searchPositionsLocked(term string) ([]int32, bool) {
	if len(term) < 3 || c.searchGrams == nil {
		return nil, false
	}
	raw := []byte(term)
	if len(raw) > maxGramBytes {
		raw = raw[:maxGramBytes]
	}
	grams := make([]uint32, 0, len(raw)-2)
	for i := 0; i+3 <= len(raw); i++ {
		grams = append(grams, gram(raw, i))
	}
	slices.Sort(grams)
	lists := make([][]int32, 0, len(grams))
	for i, g := range grams {
		if i > 0 && g == grams[i-1] {
			continue
		}
		postings := c.searchGrams[g]
		if len(postings) == 0 {
			return nil, true
		}
		lists = append(lists, postings)
	}
	// Intersect shortest first so the working set shrinks as early as
	// possible.
	slices.SortFunc(lists, func(a, b []int32) int { return cmp.Compare(len(a), len(b)) })
	out := lists[0]
	for _, list := range lists[1:] {
		out = intersectPostings(out, list)
		if len(out) == 0 {
			break
		}
	}
	return out, true
}

func intersectPostings(a, b []int32) []int32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	// Postings are intersected shortest first, so a is never the longer list.
	// When a is much smaller, probe it in b instead of walking the long list
	// again for every gram.
	if len(a)*8 < len(b) {
		out := make([]int32, 0, len(a))
		for _, v := range a {
			if _, ok := slices.BinarySearch(b, v); ok {
				out = append(out, v)
			}
		}
		return out
	}
	out := make([]int32, 0, len(a))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

// pagePositionsLocked pages index positions that are already in sortedAll
// order. It mirrors pageSortedLocked's bounds handling.
func (c *Catalog) pagePositionsLocked(positions []int32, q Query, match func(*model.Item) bool) ([]*model.Item, int) {
	start := q.Start
	if start < 0 {
		start = 0
	}
	limit := q.Limit
	capHint := 0
	if limit > 0 {
		capHint = limit
		if remaining := len(positions) - start; remaining < capHint {
			capHint = remaining
		}
		if capHint < 0 {
			capHint = 0
		}
	}
	out := make([]*model.Item, 0, capHint)
	total := 0
	add := func(it *model.Item) {
		if total >= start && (limit <= 0 || len(out) < limit) {
			out = append(out, it)
		}
		total++
	}
	if q.Desc {
		for i := len(positions) - 1; i >= 0; i-- {
			if it := c.sortedAll[positions[i]]; match(it) {
				add(it)
			}
		}
		return out, total
	}
	for _, p := range positions {
		if it := c.sortedAll[p]; match(it) {
			add(it)
		}
	}
	return out, total
}

// topK returns the indices of the k best items under ord, in order. A binary
// heap over plain ints keeps the worst kept candidate at the root, so each
// remaining item costs O(log k) comparisons with no interface boxing.
func topK(n, k int, ord func(i, j int) int) []int {
	idx := make([]int, 0, k)
	for i := 0; i < n; i++ {
		if len(idx) < k {
			idx = append(idx, i)
			siftUp(idx, len(idx)-1, ord)
			continue
		}
		if ord(i, idx[0]) < 0 {
			idx[0] = i
			siftDown(idx, 0, ord)
		}
	}
	slices.SortFunc(idx, ord)
	return idx
}

// siftUp restores the "root is worst" invariant after appending an item.
func siftUp(idx []int, j int, ord func(i, j int) int) {
	for j > 0 {
		p := (j - 1) / 2
		if ord(idx[p], idx[j]) >= 0 {
			return
		}
		idx[p], idx[j] = idx[j], idx[p]
		j = p
	}
}

// siftDown restores the "root is worst" invariant after replacing the root.
func siftDown(idx []int, i int, ord func(i, j int) int) {
	n := len(idx)
	for {
		left := 2*i + 1
		if left >= n {
			return
		}
		worst := left
		if right := left + 1; right < n && ord(idx[left], idx[right]) < 0 {
			worst = right
		}
		if ord(idx[i], idx[worst]) >= 0 {
			return
		}
		idx[i], idx[worst] = idx[worst], idx[i]
		i = worst
	}
}

// sortedPage returns items[start:end] in the requested order. A bounded page
// selects only the top `end` items with a heap (O(n log end)); the full sort is
// reserved for unbounded requests. Either way keys are resolved once and each
// comparison calls the key comparator once, not twice.
func (c *Catalog) sortedPage(items []*model.Item, sortBy string, desc bool, start, end int) []*model.Item {
	var byKey func(i, j int) int
	switch strings.ToLower(sortBy) {
	case "datecreated", "datelastcontentadded", "premieredate":
		byKey = func(i, j int) int { return items[i].AddedAt.Compare(items[j].AddedAt) }
	case "communityrating":
		byKey = func(i, j int) int { return cmp.Compare(items[i].Rating, items[j].Rating) }
	case "productionyear":
		byKey = func(i, j int) int { return cmp.Compare(items[i].Year, items[j].Year) }
	case "runtime":
		byKey = func(i, j int) int { return cmp.Compare(items[i].RuntimeTicks, items[j].RuntimeTicks) }
	case "random":
		byKey = func(i, j int) int { return strings.Compare(items[i].ID, items[j].ID) }
	default:
		keys := make([]string, len(items))
		for i, it := range items {
			if k, ok := c.lowerNames[it.ID]; ok {
				keys[i] = k
			} else {
				keys[i] = strings.ToLower(it.SortName)
			}
		}
		byKey = func(i, j int) int { return strings.Compare(keys[i], keys[j]) }
	}
	// Total order: key first, then ID so the heap and full-sort paths agree
	// even when many items share a sort key (e.g. "Season 1" or identical
	// episode titles). Without this, paging could skip or repeat tied items.
	ord := func(i, j int) int {
		if n := byKey(i, j); n != 0 {
			return n
		}
		return strings.Compare(items[i].ID, items[j].ID)
	}
	if desc {
		asc := ord
		ord = func(i, j int) int { return asc(j, i) }
	}

	var order []int
	if end < len(items) {
		order = topK(len(items), end, ord)
	} else {
		order = make([]int, len(items))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, ord)
	}
	out := make([]*model.Item, end-start)
	for i, idx := range order[start:end] {
		out[i] = items[idx]
	}
	return out
}

// PageBounds maps a client supplied start/limit pair onto [0,total]. Negative
// starts are treated as zero, a limit of zero or less means "to the end", and
// the arithmetic avoids start+limit overflowing for extreme query values.
func PageBounds(start, limit, total int) (int, int) {
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	if limit <= 0 || limit > total-start {
		return start, total
	}
	return start, start + limit
}

func (c *Catalog) candidatesLocked(q Query) []*model.Item {
	if len(q.IDs) > 0 {
		// Client supplied ids are the only source that can repeat, so dedup
		// here instead of charging every browse request for a map.
		out := make([]*model.Item, 0, len(q.IDs))
		seen := make(map[string]bool, len(q.IDs))
		for _, id := range q.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			if it, ok := c.items[id]; ok {
				out = append(out, it)
			}
		}
		return out
	}
	if q.ParentID != "" {
		if _, ok := c.items[q.ParentID]; !ok {
			// A library view.
			if q.Recursive {
				out := []*model.Item{}
				for _, it := range c.items {
					if it.LibraryID == q.ParentID && it.Type != model.TypeSeason {
						out = append(out, it)
					}
				}
				return out
			}
			return mapItems(c.items, c.children[q.ParentID])
		}
		parent := c.items[q.ParentID]
		if q.Recursive && parent.Type == model.TypeSeries {
			out := []*model.Item{}
			for _, it := range c.items {
				if it.SeriesID == parent.ID && it.Type == model.TypeEpisode {
					out = append(out, it)
				}
			}
			return out
		}
		if q.Recursive && parent.Type == model.TypeSeason {
			return mapItems(c.items, c.children[parent.ID])
		}
		return mapItems(c.items, c.children[parent.ID])
	}
	// Global query (search).
	out := make([]*model.Item, 0, len(c.items))
	for _, it := range c.items {
		out = append(out, it)
	}
	return out
}

func mapItems(byID map[string]*model.Item, ids []string) []*model.Item {
	out := make([]*model.Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	return out
}

// matchSearch expects term to be lower cased by the caller. Name and series
// name are folded once per scan into fields on the item, so a query does not
// allocate a lower-cased copy per candidate.
func matchSearch(it *model.Item, term string) bool {
	name := it.SearchName
	if name == "" {
		name = strings.ToLower(it.Name)
	}
	if strings.Contains(name, term) {
		return true
	}
	series := it.SearchSeries
	if series == "" && it.SeriesName != "" {
		series = strings.ToLower(it.SeriesName)
	}
	return series != "" && strings.Contains(series, term)
}

// All returns every item (used by admin statistics).
func (c *Catalog) All() []*model.Item {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*model.Item, 0, len(c.items))
	for _, it := range c.items {
		out = append(out, it)
	}
	return out
}

// Counts summarises the catalog.
func (c *Catalog) Counts() map[string]int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := map[string]int{}
	for _, it := range c.items {
		out[it.Type]++
	}
	out["Total"] = len(c.items)
	return out
}
