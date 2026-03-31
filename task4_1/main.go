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

// ── Shared types (from Task 2.1 / 2.2) ───────────────────────────────────────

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

// ── TMDB client ───────────────────────────────────────────────────────────────

const (
	tmdbBase   = "https://api.themoviedb.org/3"
	posterBase = "https://image.tmdb.org/t/p/w500"
)

type TMDBClient struct {
	apiKey     string
	httpClient *http.Client
	genreMap   map[int]string
}

func newTMDBClient(apiKey string) *TMDBClient {
	return &TMDBClient{
		apiKey:     apiKey,
		httpClient: &http.Client{Timeout: 15 * time.Second},
		genreMap:   make(map[int]string),
	}
}

// get fires a request with true exponential back-off on network errors and 429s.
// Delays: 1s → 4s → 9s (attempt² seconds).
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
			wait := time.Duration(attempt*attempt) * time.Second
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

func (c *TMDBClient) searchMovies(query string) ([]MovieInfo, error) {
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
			PosterPath  string  `json:"poster_path"`
		} `json:"results"`
	}
	if err := c.get("/search/movie", params, &raw); err != nil {
		return nil, err
	}

	now := time.Now().Format(time.RFC3339)
	movies := make([]MovieInfo, 0, len(raw.Results))
	for _, r := range raw.Results {
		genres := make([]string, 0, len(r.GenreIDs))
		for _, id := range r.GenreIDs {
			if name, ok := c.genreMap[id]; ok {
				genres = append(genres, name)
			}
		}
		movies = append(movies, MovieInfo{
			ID:          strconv.Itoa(r.ID),
			Title:       r.Title,
			Year:        extractYear(r.ReleaseDate),
			Description: r.Overview,
			Genres:      genres,
			Rating:      r.VoteAverage,
			Source:      "TMDB",
			LastUpdated: now,
		})
	}
	return movies, nil
}

func extractYear(dateStr string) int {
	if len(dateStr) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(dateStr[:4])
	return y
}

// ── MovieDatabase ─────────────────────────────────────────────────────────────

type MovieDatabase struct {
	Movies      map[string]MovieInfo `json:"movies"`
	Genres      map[string][]string  `json:"genres"`
	Directors   map[string][]string  `json:"directors"`
	Years       map[int][]string     `json:"years"`
	LastUpdated time.Time            `json:"last_updated"`
	TotalCount  int                  `json:"total_count"`
}

func NewMovieDatabase() *MovieDatabase {
	return &MovieDatabase{
		Movies:    make(map[string]MovieInfo),
		Genres:    make(map[string][]string),
		Directors: make(map[string][]string),
		Years:     make(map[int][]string),
	}
}

// ── CRUD ──────────────────────────────────────────────────────────────────────

func (db *MovieDatabase) Add(movie MovieInfo) error {
	if _, exists := db.Movies[movie.ID]; exists {
		return fmt.Errorf("movie already exists: %s", movie.ID)
	}
	db.Movies[movie.ID] = movie
	for _, genre := range movie.Genres {
		db.Genres[genre] = append(db.Genres[genre], movie.ID)
	}
	if movie.Director != "" {
		db.Directors[movie.Director] = append(db.Directors[movie.Director], movie.ID)
	}
	if movie.Year > 0 {
		db.Years[movie.Year] = append(db.Years[movie.Year], movie.ID)
	}
	db.TotalCount++
	return nil
}

func (db *MovieDatabase) Get(id string) (*MovieInfo, error) {
	movie, exists := db.Movies[id]
	if !exists {
		return nil, fmt.Errorf("movie not found: %s", id)
	}
	return &movie, nil
}

// Update uses Delete+Add so index maintenance lives in one place.
func (db *MovieDatabase) Update(movie MovieInfo) error {
	if _, exists := db.Movies[movie.ID]; !exists {
		return fmt.Errorf("movie not found: %s", movie.ID)
	}
	db.Delete(movie.ID)
	return db.Add(movie)
}

func (db *MovieDatabase) Delete(id string) error {
	movie, exists := db.Movies[id]
	if !exists {
		return fmt.Errorf("movie not found: %s", id)
	}
	db.removeFromIndexes(movie)
	delete(db.Movies, id)
	db.TotalCount--
	return nil
}

func (db *MovieDatabase) Search(query string) ([]MovieInfo, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	var results []MovieInfo
	for _, movie := range db.Movies {
		if strings.Contains(strings.ToLower(movie.Title), q) {
			results = append(results, movie)
		}
	}
	sortByRating(results)
	return results, nil
}

func (db *MovieDatabase) GetByGenre(genre string) ([]MovieInfo, error) {
	return db.lookupByIDs(db.Genres[genre])
}

func (db *MovieDatabase) GetByYear(year int) ([]MovieInfo, error) {
	return db.lookupByIDs(db.Years[year])
}

func (db *MovieDatabase) GetByDirector(director string) ([]MovieInfo, error) {
	return db.lookupByIDs(db.Directors[director])
}

func (db *MovieDatabase) Save(filename string) error {
	data, err := json.MarshalIndent(db, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal: %w", err)
	}
	if err := os.WriteFile(filename, data, 0644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	return nil
}

func (db *MovieDatabase) Load(filename string) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}
	return json.Unmarshal(data, db)
}

// ── Index helpers ─────────────────────────────────────────────────────────────

func (db *MovieDatabase) removeFromIndexes(m MovieInfo) {
	for _, g := range m.Genres {
		db.Genres[g] = removeID(db.Genres[g], m.ID)
	}
	if m.Director != "" {
		db.Directors[m.Director] = removeID(db.Directors[m.Director], m.ID)
	}
	if m.Year > 0 {
		db.Years[m.Year] = removeID(db.Years[m.Year], m.ID)
	}
}

func removeID(ids []string, target string) []string {
	out := ids[:0]
	for _, id := range ids {
		if id != target {
			out = append(out, id)
		}
	}
	return out
}

func (db *MovieDatabase) lookupByIDs(ids []string) ([]MovieInfo, error) {
	results := make([]MovieInfo, 0, len(ids))
	for _, id := range ids {
		if m, err := db.Get(id); err == nil {
			results = append(results, *m)
		}
	}
	sortByRating(results)
	return results, nil
}

func sortByRating(movies []MovieInfo) {
	sort.Slice(movies, func(i, j int) bool {
		return movies[i].Rating > movies[j].Rating
	})
}

// ── Statistics ────────────────────────────────────────────────────────────────

func (db *MovieDatabase) PrintStatistics() {
	fmt.Println("\n=== Movie Database Statistics ===")
	fmt.Printf("Total Movies:    %d\n", db.TotalCount)
	fmt.Printf("Total Genres:    %d\n", len(db.Genres))
	fmt.Printf("Total Directors: %d\n", len(db.Directors))
	fmt.Printf("Year Range:      %d entries\n", len(db.Years))

	// Movies by genre (sorted by count).
	fmt.Println("\nMovies by Genre:")
	type genreEntry struct {
		name  string
		count int
	}
	genres := make([]genreEntry, 0, len(db.Genres))
	for g, ids := range db.Genres {
		genres = append(genres, genreEntry{g, len(ids)})
	}
	sort.Slice(genres, func(i, j int) bool { return genres[i].count > genres[j].count })
	for _, g := range genres {
		fmt.Printf("  - %-20s %d movies\n", g.name+":", g.count)
	}

	// Decade distribution — iterate movies directly (no double-counting).
	fmt.Println("\nMovies by Decade:")
	decades := make(map[int]int)
	for _, m := range db.Movies {
		if m.Year > 0 {
			decades[(m.Year/10)*10]++
		}
	}
	decadeList := make([]int, 0, len(decades))
	for d := range decades {
		decadeList = append(decadeList, d)
	}
	sort.Ints(decadeList)
	for _, d := range decadeList {
		fmt.Printf("  - %ds: %d movies\n", d, decades[d])
	}

	// Rating distribution — 4 meaningful buckets for movies.
	fmt.Println("\nRating Distribution:")
	buckets := map[string]int{"8-10": 0, "7-8": 0, "5-7": 0, "0-5": 0}
	for _, m := range db.Movies {
		switch {
		case m.Rating >= 8:
			buckets["8-10"]++
		case m.Rating >= 7:
			buckets["7-8"]++
		case m.Rating >= 5:
			buckets["5-7"]++
		default:
			buckets["0-5"]++
		}
	}
	for _, label := range []string{"8-10", "7-8", "5-7", "0-5"} {
		fmt.Printf("  - %-6s %d movies\n", label+":", buckets[label])
	}

	// Top 5 directors.
	if len(db.Directors) > 0 {
		fmt.Println("\nTop Directors:")
		type dirEntry struct {
			name  string
			count int
		}
		dirs := make([]dirEntry, 0, len(db.Directors))
		for d, ids := range db.Directors {
			dirs = append(dirs, dirEntry{d, len(ids)})
		}
		sort.Slice(dirs, func(i, j int) bool { return dirs[i].count > dirs[j].count })
		for i, d := range dirs {
			if i == 5 {
				break
			}
			fmt.Printf("  - %s: %d movies\n", d.name, d.count)
		}
	}
}

// ── Collection pipeline ───────────────────────────────────────────────────────

// buildMovieDatabase fetches all queries concurrently (one goroutine per query),
// then merges results into the database safely with a mutex.
func buildMovieDatabase(apiKey string) (*MovieDatabase, error) {
	db := NewMovieDatabase()
	client := newTMDBClient(apiKey)

	fmt.Println("Loading movie genres from TMDB...")
	if err := client.loadGenres(); err != nil {
		return nil, fmt.Errorf("failed to load genres: %w", err)
	}
	fmt.Printf("Loaded %d genres\n\n", len(client.genreMap))

	searchQueries := []string{
		"marvel", "dc comics", "star wars", "harry potter",
		"action", "comedy", "drama", "horror", "thriller",
		"romance", "sci-fi", "fantasy", "animation",
		"2024", "2023", "2022", "classic movies",
	}

	fmt.Println("Building movie database (concurrent fetch)...")

	type queryResult struct {
		query  string
		index  int
		movies []MovieInfo
		err    error
	}

	resultsCh := make(chan queryResult, len(searchQueries))
	var wg sync.WaitGroup

	// Semaphore: cap concurrent API calls to 4 to respect rate limits.
	sem := make(chan struct{}, 4)

	for i, query := range searchQueries {
		wg.Add(1)
		go func(idx int, q string) {
			defer wg.Done()
			sem <- struct{}{}        // acquire
			defer func() { <-sem }() // release

			movies, err := client.searchMovies(q)
			resultsCh <- queryResult{query: q, index: idx, movies: movies, err: err}
		}(i, query)
	}

	// Close channel once all goroutines finish.
	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	// Collect results in arrival order; merge into DB under a mutex.
	var mu sync.Mutex
	totals := make(map[string][2]int) // query → [added, found]

	for r := range resultsCh {
		if r.err != nil {
			fmt.Printf("  [%s] Error: %v\n", r.query, r.err)
			continue
		}

		added := 0
		mu.Lock()
		for _, m := range r.movies {
			if added >= 10 {
				break
			}
			if _, exists := db.Movies[m.ID]; !exists {
				if db.Add(m) == nil {
					added++
				}
			}
		}
		totals[r.query] = [2]int{added, len(r.movies)}
		mu.Unlock()
	}

	// Print results in original query order for readable output.
	for i, q := range searchQueries {
		_ = i
		if t, ok := totals[q]; ok {
			fmt.Printf("  [%s] Added %d new movies (found %d total)\n", q, t[0], t[1])
		}
	}

	db.LastUpdated = time.Now()
	fmt.Println("\nDatabase building complete!")
	return db, nil
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	fmt.Println("=== Movie Database Builder ===")
	fmt.Println()

	apiKey := os.Getenv("TMDB_API_KEY")
	if apiKey == "" {
		apiKey = "YOUR_TMDB_API_KEY"
	}

	db, err := buildMovieDatabase(apiKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error building database: %v\n", err)
		os.Exit(1)
	}

	db.PrintStatistics()

	fmt.Println("\n=== Testing Search Functions ===")

	fmt.Println("\nSearching for 'spider':")
	results, _ := db.Search("spider")
	for i, m := range results {
		if i == 3 {
			break
		}
		fmt.Printf("  %d. %s (%d) — %.1f/10\n", i+1, m.Title, m.Year, m.Rating)
	}

	if len(db.Genres) > 0 {
		topGenre, topCount := "", 0
		for g, ids := range db.Genres {
			if len(ids) > topCount {
				topGenre, topCount = g, len(ids)
			}
		}
		fmt.Printf("\nTop 3 movies in genre '%s':\n", topGenre)
		genreMovies, _ := db.GetByGenre(topGenre)
		for i, m := range genreMovies {
			if i == 3 {
				break
			}
			fmt.Printf("  %d. %s (%d)\n", i+1, m.Title, m.Year)
		}
	}

	const filename = "movie_database.json"
	if err := db.Save(filename); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving database: %v\n", err)
		os.Exit(1)
	}

	info, _ := os.Stat(filename)
	fmt.Printf("\n✓ Database saved successfully!\n")
	fmt.Printf("  File:   %s\n", filename)
	fmt.Printf("  Size:   %d KB\n", info.Size()/1024)
	fmt.Printf("  Movies: %d\n", db.TotalCount)
}
