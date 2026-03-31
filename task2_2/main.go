package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── Unified type ──────────────────────────────────────────────────────────────

type MovieInfo struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Director    string   `json:"director,omitempty"`
	Year        int      `json:"year"`
	Description string   `json:"description"`
	Genres      []string `json:"genres"`
	Rating      float64  `json:"rating"`
	Duration    int      `json:"duration_minutes,omitempty"`
	Source      string   `json:"source"`
	LastUpdated string   `json:"last_updated"`
}

// ── Interface ─────────────────────────────────────────────────────────────────

type MovieSource interface {
	GetMovies(query string, limit int) ([]MovieInfo, error)
	GetName() string
}

// ── TMDB client (inlined — remove once internal/tmdb package is set up) ───────

const (
	tmdbBase   = "https://api.themoviedb.org/3"
	posterBase = "https://image.tmdb.org/t/p/w500"
)

type TMDBClient struct {
	apiKey     string
	httpClient *http.Client
	genreMap   map[int]string
}

func NewTMDBClient(apiKey string) *TMDBClient {
	return &TMDBClient{
		apiKey:     apiKey,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		genreMap:   make(map[int]string),
	}
}

// get fires a request with true exponential back-off on network errors and 429s.
func (c *TMDBClient) get(endpoint string, params url.Values, dst any) error {
	params.Set("api_key", c.apiKey)
	fullURL := fmt.Sprintf("%s%s?%s", tmdbBase, endpoint, params.Encode())

	const maxRetries = 4
	for attempt := 1; attempt <= maxRetries; attempt++ {
		resp, err := c.httpClient.Get(fullURL)
		if err != nil {
			if attempt == maxRetries {
				return fmt.Errorf("request failed after %d attempts: %w", maxRetries, err)
			}
			wait := time.Duration(attempt*attempt) * time.Second // 1s, 4s, 9s
			fmt.Printf("  [retry %d/%d] network error, waiting %s\n", attempt, maxRetries, wait)
			time.Sleep(wait)
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt == maxRetries {
				return fmt.Errorf("rate limited after %d attempts", maxRetries)
			}
			wait := time.Duration(attempt*attempt) * time.Second
			fmt.Printf("  [retry %d/%d] rate limited (429), waiting %s\n", attempt, maxRetries, wait)
			time.Sleep(wait)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
		}

		err = json.NewDecoder(resp.Body).Decode(dst)
		resp.Body.Close()
		return err
	}
	return fmt.Errorf("all %d attempts exhausted", maxRetries)
}

func (c *TMDBClient) loadGenres() error {
	var result struct {
		Genres []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"genres"`
	}
	if err := c.get("/genre/movie/list", url.Values{}, &result); err != nil {
		return err
	}
	for _, g := range result.Genres {
		c.genreMap[g.ID] = g.Name
	}
	return nil
}

// tmdbMovie is the raw search result used only inside this file.
type tmdbMovie struct {
	ID          int
	Title       string
	Overview    string
	ReleaseDate string
	Rating      float64
	Genres      []string
}

func (c *TMDBClient) searchMovies(query string) ([]tmdbMovie, error) {
	params := url.Values{}
	params.Set("query", query)

	var raw struct {
		Results []struct {
			ID          int     `json:"id"`
			Title       string  `json:"title"`
			Overview    string  `json:"overview"`
			ReleaseDate string  `json:"release_date"`
			VoteAverage float64 `json:"vote_average"`
			GenreIDs    []int   `json:"genre_ids"`
		} `json:"results"`
	}
	if err := c.get("/search/movie", params, &raw); err != nil {
		return nil, err
	}

	movies := make([]tmdbMovie, 0, len(raw.Results))
	for _, r := range raw.Results {
		genres := make([]string, 0, len(r.GenreIDs))
		for _, id := range r.GenreIDs {
			if name, ok := c.genreMap[id]; ok {
				genres = append(genres, name)
			}
		}
		movies = append(movies, tmdbMovie{
			ID:          r.ID,
			Title:       r.Title,
			Overview:    r.Overview,
			ReleaseDate: r.ReleaseDate,
			Rating:      r.VoteAverage,
			Genres:      genres,
		})
	}
	return movies, nil
}

// ── TMDBSource ────────────────────────────────────────────────────────────────

type TMDBSource struct {
	client *TMDBClient
}

func NewTMDBSource(apiKey string) *TMDBSource {
	c := NewTMDBClient(apiKey)
	if err := c.loadGenres(); err != nil {
		fmt.Fprintf(os.Stderr, "TMDB: failed to load genres: %v\n", err)
	}
	return &TMDBSource{client: c}
}

func (t *TMDBSource) GetName() string { return "TMDB" }

func (t *TMDBSource) GetMovies(query string, limit int) ([]MovieInfo, error) {
	// Lazy genre reload — if startup load failed, retry before first search.
	if len(t.client.genreMap) == 0 {
		if err := t.client.loadGenres(); err != nil {
			return nil, fmt.Errorf("failed to load genres: %w", err)
		}
	}

	movies, err := t.client.searchMovies(query)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(movies) > limit {
		movies = movies[:limit]
	}

	now := time.Now().Format(time.RFC3339)
	infos := make([]MovieInfo, 0, len(movies))
	for _, m := range movies {
		infos = append(infos, MovieInfo{
			ID:          strconv.Itoa(m.ID),
			Title:       m.Title,
			Year:        parseYear(m.ReleaseDate),
			Description: m.Overview,
			Genres:      m.Genres,
			Rating:      m.Rating,
			Source:      t.GetName(),
			LastUpdated: now,
		})
	}
	return infos, nil
}

// parseYear pulls the 4-digit year out of a "YYYY-MM-DD" date string.
func parseYear(date string) int {
	if len(date) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(date[:4])
	return y
}

// ── MockScraperSource ─────────────────────────────────────────────────────────

type MockScraperSource struct {
	name string
}

func NewMockScraperSource(name string) *MockScraperSource {
	return &MockScraperSource{name: name}
}

func (m *MockScraperSource) GetName() string { return m.name }

func (m *MockScraperSource) GetMovies(query string, limit int) ([]MovieInfo, error) {
	titleCased := strings.Title(strings.ToLower(query))
	now := time.Now().Format(time.RFC3339)

	mock := []MovieInfo{
		{
			ID:          "mock-1",
			Title:       "The " + titleCased,
			Year:        2019,
			Description: "A scraped entry about " + query,
			Genres:      []string{"Drama", "Action"},
			Rating:      7.5,
			Source:      m.name,
			LastUpdated: now,
		},
		{
			ID:          "mock-2",
			Title:       titleCased + ": Origins",
			Year:        2021,
			Description: "An origin story about " + query,
			Genres:      []string{"Action", "Adventure"},
			Rating:      6.8,
			Source:      m.name,
			LastUpdated: now,
		},
	}
	if limit > 0 && len(mock) > limit {
		mock = mock[:limit]
	}
	return mock, nil
}

// ── MovieAggregator ───────────────────────────────────────────────────────────

type MovieAggregator struct {
	Sources []MovieSource
}

func NewMovieAggregator(sources ...MovieSource) *MovieAggregator {
	return &MovieAggregator{Sources: sources}
}

// Search queries all sources concurrently, then deduplicates and sorts results.
func (a *MovieAggregator) Search(query string, limitPerSource int) ([]MovieInfo, error) {
	type result struct {
		name   string
		movies []MovieInfo
		err    error
	}

	// Pre-allocate result slots so goroutines write by index — no mutex needed.
	results := make([]result, len(a.Sources))
	var wg sync.WaitGroup

	for i, src := range a.Sources {
		wg.Add(1)
		go func(idx int, s MovieSource) {
			defer wg.Done()
			movies, err := s.GetMovies(query, limitPerSource)
			results[idx] = result{name: s.GetName(), movies: movies, err: err}
		}(i, src)
	}
	wg.Wait()

	var allMovies []MovieInfo
	for _, r := range results {
		if r.err != nil {
			// One source failing doesn't abort the whole search.
			fmt.Fprintf(os.Stderr, "Error from %s: %v\n", r.name, r.err)
			continue
		}
		fmt.Printf("Querying %s... Found %d results\n", r.name, len(r.movies))
		allMovies = append(allMovies, r.movies...)
	}

	deduped := deduplicateMovies(allMovies)

	sort.Slice(deduped, func(i, j int) bool {
		return deduped[i].Rating > deduped[j].Rating
	})
	return deduped, nil
}

// ── Deduplication ─────────────────────────────────────────────────────────────

const similarityThreshold = 0.85

func deduplicateMovies(movies []MovieInfo) []MovieInfo {
	merged := make([]MovieInfo, 0, len(movies))
	for _, candidate := range movies {
		matched := false
		for i, existing := range merged {
			if calculateSimilarity(candidate.Title, existing.Title) >= similarityThreshold {
				merged[i] = mergeMovies(existing, candidate)
				matched = true
				break
			}
		}
		if !matched {
			merged = append(merged, candidate)
		}
	}
	return merged
}

// mergeMovies combines two records: keeps the best data from each source.
func mergeMovies(a, b MovieInfo) MovieInfo {
	if b.Rating > a.Rating {
		a.Rating = b.Rating
	}
	if a.Director == "" {
		a.Director = b.Director
	}
	if a.Year == 0 {
		a.Year = b.Year
	}
	if a.Description == "" {
		a.Description = b.Description
	}
	if a.Duration == 0 {
		a.Duration = b.Duration
	}
	if !strings.Contains(a.Source, b.Source) {
		a.Source = a.Source + "+" + b.Source
	}
	// Stable genre union — preserves a's order, appends new ones from b.
	genreSet := make(map[string]struct{}, len(a.Genres))
	for _, g := range a.Genres {
		genreSet[g] = struct{}{}
	}
	for _, g := range b.Genres {
		if _, exists := genreSet[g]; !exists {
			a.Genres = append(a.Genres, g)
		}
	}
	a.LastUpdated = time.Now().Format(time.RFC3339)
	return a
}

// ── Similarity ────────────────────────────────────────────────────────────────

// calculateSimilarity returns 0.0–1.0 using token overlap, which handles movie
// title variants better than edit distance (e.g. "Spider-Man" vs "The Amazing
// Spider-Man" shares key tokens and scores high).
func calculateSimilarity(title1, title2 string) float64 {
	t1 := strings.ToLower(strings.TrimSpace(title1))
	t2 := strings.ToLower(strings.TrimSpace(title2))

	if t1 == t2 {
		return 1.0
	}
	if t1 == "" || t2 == "" {
		return 0.0
	}
	if strings.Contains(t1, t2) || strings.Contains(t2, t1) {
		return 0.8
	}
	words1 := strings.Fields(t1)
	words2 := strings.Fields(t2)
	wordSet := make(map[string]struct{}, len(words2))
	for _, w := range words2 {
		wordSet[w] = struct{}{}
	}
	matches := 0
	for _, w := range words1 {
		if _, ok := wordSet[w]; ok {
			matches++
		}
	}
	if len(words1) == 0 {
		return 0.0
	}
	return float64(matches) / float64(len(words1))
}

// ── Report ────────────────────────────────────────────────────────────────────

func generateReport(movies []MovieInfo) {
	fmt.Println("\n=== Movie Aggregation Report ===")
	fmt.Printf("Total movies found: %d\n\n", len(movies))

	sourceCount := make(map[string]int)
	for _, m := range movies {
		sourceCount[m.Source]++
	}
	fmt.Println("Movies by Source:")
	for src, count := range sourceCount {
		fmt.Printf("  - %s: %d movies\n", src, count)
	}

	genreCount := make(map[string]int)
	for _, m := range movies {
		for _, g := range m.Genres {
			genreCount[g]++
		}
	}
	type genreEntry struct {
		name  string
		count int
	}
	genres := make([]genreEntry, 0, len(genreCount))
	for g, c := range genreCount {
		genres = append(genres, genreEntry{g, c})
	}
	sort.Slice(genres, func(i, j int) bool {
		return genres[i].count > genres[j].count
	})
	fmt.Println("\nTop Genres:")
	for i, g := range genres {
		if i == 10 {
			break
		}
		fmt.Printf("  - %s: %d\n", g.name, g.count)
	}

	var total float64
	var rated int
	for _, m := range movies {
		if m.Rating > 0 {
			total += m.Rating
			rated++
		}
	}
	if rated > 0 {
		fmt.Printf("\nAverage Rating: %.2f/10\n", total/float64(rated))
	}
}

// ── Save ──────────────────────────────────────────────────────────────────────

func saveToJSON(movies []MovieInfo, filename string) error {
	data, err := json.MarshalIndent(movies, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}
	if err := os.WriteFile(filename, data, 0644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	fmt.Printf("\nSaved %d movies to %s\n", len(movies), filename)
	return nil
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	apiKey := os.Getenv("TMDB_API_KEY")
	if apiKey == "" {
		apiKey = "YOUR_TMDB_API_KEY"
	}

	aggregator := NewMovieAggregator(
		NewTMDBSource(apiKey),
		NewMockScraperSource("MovieScraper"),
	)

	query := "spider-man"
	fmt.Println("=== Multi-Source Movie Aggregator ===")
	fmt.Printf("Searching for: %s\n\n", query)

	movies, err := aggregator.Search(query, 10)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("\nFound %d movies after deduplication\n", len(movies))

	for i, m := range movies {
		if i == 3 {
			break
		}
		fmt.Printf("\n%d. %s (%d)\n", i+1, m.Title, m.Year)
		fmt.Printf("   Source: %s\n", m.Source)
		fmt.Printf("   Rating: %.1f/10\n", m.Rating)
		fmt.Printf("   Genres: %v\n", m.Genres)
	}

	generateReport(movies)

	if err := saveToJSON(movies, "aggregated_movies.json"); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving: %v\n", err)
		os.Exit(1)
	}
}
