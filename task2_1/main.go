package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	TMDBBaseURL   = "https://api.themoviedb.org/3"
	TMDBImageBase = "https://image.tmdb.org/t/p/w500"
)

// ── API response types ────────────────────────────────────────────────────────

type TMDBSearchResponse struct {
	Page    int `json:"page"`
	Results []struct {
		ID          int     `json:"id"`
		Title       string  `json:"title"`
		Overview    string  `json:"overview"`
		ReleaseDate string  `json:"release_date"`
		VoteAverage float64 `json:"vote_average"`
		GenreIDs    []int   `json:"genre_ids"`
		PosterPath  string  `json:"poster_path"`
	} `json:"results"`
	TotalResults int `json:"total_results"`
}

// ── Domain type ───────────────────────────────────────────────────────────────

type Movie struct {
	ID          int      `json:"id"`
	Title       string   `json:"title"`
	Overview    string   `json:"overview"`
	ReleaseDate string   `json:"release_date"`
	Rating      float64  `json:"rating"`
	Genres      []string `json:"genres"`
	PosterURL   string   `json:"poster_url"`
}

// ── Client ────────────────────────────────────────────────────────────────────

type TMDBClient struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
	GenreMap   map[int]string
}

func NewTMDBClient(apiKey string) *TMDBClient {
	return &TMDBClient{
		APIKey:  apiKey,
		BaseURL: TMDBBaseURL,
		HTTPClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		GenreMap: make(map[int]string),
	}
}

// get is a shared helper that builds the URL, fires the request with true
// exponential back-off on 429, checks the status, and decodes JSON into dst.
func (c *TMDBClient) get(endpoint string, params url.Values, dst any) error {
	params.Set("api_key", c.APIKey)
	fullURL := fmt.Sprintf("%s%s?%s", c.BaseURL, endpoint, params.Encode())

	const maxRetries = 4
	for attempt := 1; attempt <= maxRetries; attempt++ {
		resp, err := c.HTTPClient.Get(fullURL)
		if err != nil {
			if attempt == maxRetries {
				return fmt.Errorf("request failed after %d attempts: %w", maxRetries, err)
			}
			wait := time.Duration(attempt*attempt) * time.Second // 1s, 4s, 9s
			fmt.Printf("  [retry %d/%d] network error, waiting %s\n", attempt, maxRetries, wait)
			time.Sleep(wait)
			continue
		}

		// 429: rate-limited — back off and retry.
		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt == maxRetries {
				return fmt.Errorf("rate limited after %d attempts", maxRetries)
			}
			wait := time.Duration(attempt*attempt) * time.Second // 1s, 4s, 9s
			fmt.Printf("  [retry %d/%d] rate limited (429), waiting %s\n", attempt, maxRetries, wait)
			time.Sleep(wait)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
		}

		err = json.NewDecoder(resp.Body).Decode(dst)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("failed to decode response: %w", err)
		}
		return nil
	}
	return fmt.Errorf("all %d attempts exhausted", maxRetries)
}

// posterURL builds a full image URL from a relative poster path.
func posterURL(path string) string {
	if path == "" {
		return ""
	}
	return TMDBImageBase + path
}

// downloadPoster fetches a poster image and saves it to disk.
// Returns the local filename on success, or "" if skipped/failed.
func downloadPoster(posterPath, title string) string {
	if posterPath == "" {
		return ""
	}

	// Derive a safe filename from the poster path (e.g. /abc123.jpg → abc123.jpg).
	filename := "posters/" + strings.TrimPrefix(posterPath, "/")

	// Create posters directory if it doesn't exist.
	if err := os.MkdirAll("posters", 0755); err != nil {
		return ""
	}

	// Skip if already downloaded.
	if _, err := os.Stat(filename); err == nil {
		return filename
	}

	resp, err := http.Get(TMDBImageBase + posterPath)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		fmt.Printf("  Warning: could not download poster for %q: %v\n", title, err)
		return ""
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	if err := os.WriteFile(filename, data, 0644); err != nil {
		return ""
	}
	return filename
}

// genreNames converts a slice of genre IDs to names using the cached map.
func (c *TMDBClient) genreNames(ids []int) []string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		if name, ok := c.GenreMap[id]; ok {
			names = append(names, name)
		}
	}
	return names
}

// ── loadGenres ────────────────────────────────────────────────────────────────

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
		c.GenreMap[g.ID] = g.Name
	}
	return nil
}

// ── searchMovies ──────────────────────────────────────────────────────────────

func (c *TMDBClient) searchMovies(query string) ([]Movie, error) {
	params := url.Values{}
	params.Set("query", query)

	var raw TMDBSearchResponse
	if err := c.get("/search/movie", params, &raw); err != nil {
		return nil, err
	}

	movies := make([]Movie, 0, len(raw.Results))
	for _, r := range raw.Results {
		movies = append(movies, Movie{
			ID:          r.ID,
			Title:       r.Title,
			Overview:    r.Overview,
			ReleaseDate: r.ReleaseDate,
			Rating:      r.VoteAverage,
			Genres:      c.genreNames(r.GenreIDs),
			PosterURL:   posterURL(r.PosterPath),
		})
	}
	return movies, nil
}

// ── getMovieDetails ───────────────────────────────────────────────────────────

func (c *TMDBClient) getMovieDetails(id int) (*Movie, error) {
	var raw struct {
		ID          int     `json:"id"`
		Title       string  `json:"title"`
		Overview    string  `json:"overview"`
		ReleaseDate string  `json:"release_date"`
		VoteAverage float64 `json:"vote_average"`
		PosterPath  string  `json:"poster_path"`
		Genres      []struct {
			Name string `json:"name"`
		} `json:"genres"`
	}
	if err := c.get(fmt.Sprintf("/movie/%d", id), url.Values{}, &raw); err != nil {
		return nil, err
	}

	genres := make([]string, 0, len(raw.Genres))
	for _, g := range raw.Genres {
		genres = append(genres, g.Name)
	}

	return &Movie{
		ID:          raw.ID,
		Title:       raw.Title,
		Overview:    raw.Overview,
		ReleaseDate: raw.ReleaseDate,
		Rating:      raw.VoteAverage,
		Genres:      genres,
		PosterURL:   posterURL(raw.PosterPath),
	}, nil
}

// ── saveMoviesToJSON ──────────────────────────────────────────────────────────

func saveMoviesToJSON(movies []Movie, filename string) error {
	data, err := json.MarshalIndent(movies, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}
	if err := os.WriteFile(filename, data, 0644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	return nil
}

// ── main ──────────────────────────────────────────────────────────────────────

func main() {
	apiKey := os.Getenv("TMDB_API_KEY")
	if apiKey == "" {
		apiKey = "YOUR_API_KEY_HERE"
	}

	client := NewTMDBClient(apiKey)

	// ── Load genres ───────────────────────────────────────────────────────────
	fmt.Println("Loading movie genres...")
	if err := client.loadGenres(); err != nil {
		fmt.Fprintf(os.Stderr, "Error loading genres: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Loaded %d genres\n\n", len(client.GenreMap))

	// ── Search ────────────────────────────────────────────────────────────────
	query := "inception"
	fmt.Printf("Searching for: %s\n", query)

	movies, err := client.searchMovies(query)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error searching movies: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Found %d movies\n\n", len(movies))

	// ── Display + download posters concurrently ───────────────────────────────
	// Launch one goroutine per movie to download its poster in parallel.
	type posterResult struct {
		index    int
		filename string
	}
	posterCh := make(chan posterResult, len(movies))

	for i, m := range movies {
		go func(idx int, movie Movie) {
			// Extract the path portion from the full URL for the download helper.
			path := strings.TrimPrefix(movie.PosterURL, TMDBImageBase)
			local := downloadPoster(path, movie.Title)
			posterCh <- posterResult{idx, local}
		}(i, m)
	}

	// Collect poster download results into a map.
	localPosters := make(map[int]string, len(movies))
	for range movies {
		r := <-posterCh
		localPosters[r.index] = r.filename
	}
	close(posterCh)

	for i, m := range movies {
		overview := m.Overview
		if len(overview) > 120 {
			overview = overview[:120] + "..."
		}
		fmt.Printf("Movie %d:\n", i+1)
		fmt.Printf("  ID:           %d\n", m.ID)
		fmt.Printf("  Title:        %s\n", m.Title)
		fmt.Printf("  Release Date: %s\n", m.ReleaseDate)
		fmt.Printf("  Rating:       %.1f/10\n", m.Rating)
		fmt.Printf("  Genres:       [%s]\n", strings.Join(m.Genres, ", "))
		fmt.Printf("  Overview:     %s\n", overview)
		if p := localPosters[i]; p != "" {
			fmt.Printf("  Poster:       %s\n", p)
		}
		fmt.Println()
	}

	// ── Fetch full details for the top result ─────────────────────────────────
	if len(movies) > 0 {
		fmt.Printf("Fetching full details for: %s (ID %d)...\n", movies[0].Title, movies[0].ID)
		detail, err := client.getMovieDetails(movies[0].ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching details: %v\n", err)
		} else {
			fmt.Printf("  Genres (from details): [%s]\n", strings.Join(detail.Genres, ", "))
			fmt.Printf("  Poster URL: %s\n\n", detail.PosterURL)
		}
	}

	// ── Save ──────────────────────────────────────────────────────────────────
	const filename = "tmdb_results.json"
	if err := saveMoviesToJSON(movies, filename); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving JSON: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Saved %d movies to %s\n", len(movies), filename)
}
