package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

// ── Domain types ──────────────────────────────────────────────────────────────

// Book holds all information scraped for a single book.
type Book struct {
	Title        string `json:"title"`
	Price        string `json:"price"`
	Rating       string `json:"rating"`
	Availability string `json:"availability"`
	ImageURL     string `json:"image_url"`
	LocalImage   string `json:"local_image,omitempty"` // set after image download
}

// ScraperStats records what the paginated scraper accomplished.
type ScraperStats struct {
	PagesScraped int
	BooksFound   int
	Errors       int
	StartTime    time.Time
	EndTime      time.Time
}

// pageResult carries the output of one concurrent page fetch.
type pageResult struct {
	page  int
	books []Book
	doc   *html.Node // needed to extract the next-page URL
	err   error
}

// ── HTTP helper ───────────────────────────────────────────────────────────────

// httpClient is shared; a 15-second timeout applies to every request.
var httpClient = &http.Client{Timeout: 15 * time.Second}

// fetchWithBackoff GETs url and retries up to maxRetries times using
// exponential backoff with ±25 % jitter.
//
//	delay after attempt n = 2^(n-1) seconds   (1 s → 2 s → 4 s …)
func fetchWithBackoff(rawURL string, maxRetries int) (*http.Response, error) {
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		resp, err := httpClient.Get(rawURL)
		if err == nil && resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		// Close any partial body and record the error before sleeping.
		if err != nil {
			lastErr = fmt.Errorf("attempt %d: %w", attempt, err)
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("attempt %d: status %d — %s",
				attempt, resp.StatusCode, strings.TrimSpace(string(body)))
		}

		if attempt == maxRetries {
			break
		}

		// 2^(attempt-1) seconds ± 25 % jitter.
		base := math.Pow(2, float64(attempt-1))
		jitter := base * 0.25 * (rand.Float64()*2 - 1)
		delay := time.Duration((base+jitter)*1000) * time.Millisecond
		fmt.Printf("  [backoff] retry in %.1fs (attempt %d/%d): %v\n",
			delay.Seconds(), attempt, maxRetries, lastErr)
		time.Sleep(delay)
	}

	return nil, fmt.Errorf("all %d attempts failed; last error: %w", maxRetries, lastErr)
}

// ── Page fetch + parse ────────────────────────────────────────────────────────

// fetchPage GETs rawURL (with exponential-backoff retry) and returns the
// parsed HTML document.
func fetchPage(rawURL string) (*html.Node, error) {
	resp, err := fetchWithBackoff(rawURL, 3)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read body: %w", err)
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML: %w", err)
	}
	return doc, nil
}

// ── Book extraction ───────────────────────────────────────────────────────────

// extractBooks walks doc and returns every <article class="product_pod">.
func extractBooks(doc *html.Node) []Book {
	var books []Book
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "article" {
			for _, attr := range n.Attr {
				if attr.Key == "class" && strings.Contains(attr.Val, "product_pod") {
					if b := extractBookData(n); b.Title != "" {
						books = append(books, b)
					}
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return books
}

// extractBookData pulls fields from a single product_pod article node.
func extractBookData(n *html.Node) Book {
	var book Book
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "img":
				for _, attr := range n.Attr {
					if attr.Key == "src" {
						src := strings.ReplaceAll(attr.Val, "../../",
							"https://books.toscrape.com/")
						book.ImageURL = src
					}
				}
			case "a":
				for _, attr := range n.Attr {
					if attr.Key == "title" && book.Title == "" {
						book.Title = attr.Val
					}
				}
			case "p":
				class := getAttr(n, "class")
				switch {
				case strings.Contains(class, "price_color"):
					book.Price = strings.TrimSpace(nodeText(n))
				case strings.HasPrefix(class, "star-rating"):
					if parts := strings.Fields(class); len(parts) == 2 {
						book.Rating = parts[1]
					}
				case strings.Contains(class, "availability"):
					book.Availability = strings.TrimSpace(nodeText(n))
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return book
}

// ── Pagination ────────────────────────────────────────────────────────────────

// getNextPageURL finds the "next" <li> and resolves its href against currentURL.
func getNextPageURL(doc *html.Node, currentURL string) (string, bool) {
	var nextHref string

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if nextHref != "" {
			return
		}
		if n.Type == html.ElementNode && n.Data == "li" {
			for _, attr := range n.Attr {
				if attr.Key == "class" && strings.Contains(attr.Val, "next") {
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						if c.Type == html.ElementNode && c.Data == "a" {
							nextHref = getAttr(c, "href")
						}
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	if nextHref == "" {
		return "", false
	}

	base, err := url.Parse(currentURL)
	if err != nil {
		return "", false
	}
	ref, err := url.Parse(nextHref)
	if err != nil {
		return "", false
	}
	return base.ResolveReference(ref).String(), true
}

// ── Concurrent paginated scraper ──────────────────────────────────────────────

// scrapePaginatedBooks scrapes up to maxPages pages starting at baseURL.
//
// Strategy:
//  1. Build the full list of page URLs up-front (following "next" links) — this
//     is necessarily sequential because each next-URL depends on parsing the
//     current page.
//  2. Fetch every page concurrently using a worker pool capped at maxWorkers.
//  3. Collect results in page order and return them together with stats.
func scrapePaginatedBooks(baseURL string, maxPages, maxWorkers int) ([]Book, *ScraperStats, error) {
	stats := &ScraperStats{StartTime: time.Now()}

	// ── Phase 1: discover all page URLs (sequential, needed for pagination) ──
	fmt.Println("Discovering page URLs…")
	pageURLs := []string{baseURL}

	// Fetch just the first page to start walking the "next" chain.
	firstDoc, err := fetchPage(baseURL)
	if err != nil {
		return nil, stats, fmt.Errorf("failed to fetch first page: %w", err)
	}

	current := baseURL
	for len(pageURLs) < maxPages {
		next, ok := getNextPageURL(firstDoc, current)
		if !ok {
			break
		}
		pageURLs = append(pageURLs, next)
		current = next

		// Fetch the next page's doc so we can find *its* "next" link.
		if len(pageURLs) < maxPages {
			firstDoc, err = fetchPage(next)
			if err != nil {
				fmt.Printf("  Warning: could not fetch page %d to find next URL: %v\n",
					len(pageURLs)+1, err)
				break
			}
		}
	}
	fmt.Printf("Found %d page(s) to scrape\n\n", len(pageURLs))

	// ── Phase 2: scrape all pages concurrently ────────────────────────────────
	results := make([]pageResult, len(pageURLs))
	sem := make(chan struct{}, maxWorkers) // concurrency cap
	var wg sync.WaitGroup

	for i, pageURL := range pageURLs {
		wg.Add(1)
		go func(idx int, u string) {
			defer wg.Done()

			sem <- struct{}{}        // acquire slot
			defer func() { <-sem }() // release slot

			fmt.Printf("Scraping page %d/%d: %s\n", idx+1, len(pageURLs), u)

			doc, err := fetchPage(u)
			if err != nil {
				results[idx] = pageResult{page: idx + 1, err: err}
				fmt.Printf("  [page %d] error: %v\n", idx+1, err)
				return
			}

			books := extractBooks(doc)
			fmt.Printf("  [page %d] found %d books\n", idx+1, len(books))
			results[idx] = pageResult{page: idx + 1, books: books, doc: doc}
		}(i, pageURL)
	}
	wg.Wait()

	// ── Collect results in page order ─────────────────────────────────────────
	var allBooks []Book
	for _, r := range results {
		if r.err != nil {
			stats.Errors++
			continue
		}
		allBooks = append(allBooks, r.books...)
		stats.PagesScraped++
		stats.BooksFound += len(r.books)
	}

	stats.EndTime = time.Now()
	return allBooks, stats, nil
}

// ── Concurrent image downloader ───────────────────────────────────────────────

// downloadImage fetches imageURL and writes it to destDir/<filename>.
// The filename is taken from the last path segment of the URL.
func downloadImage(imageURL, destDir string) (string, error) {
	if imageURL == "" {
		return "", fmt.Errorf("empty image URL")
	}

	segments := strings.Split(imageURL, "/")
	filename := segments[len(segments)-1]
	if filename == "" {
		filename = "cover.jpg"
	}
	destPath := filepath.Join(destDir, filename)

	// Skip re-downloading if file already exists.
	if _, err := os.Stat(destPath); err == nil {
		return destPath, nil
	}

	resp, err := fetchWithBackoff(imageURL, 3)
	if err != nil {
		return "", fmt.Errorf("image fetch failed: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read image bytes: %w", err)
	}

	if err := os.WriteFile(destPath, data, 0644); err != nil {
		return "", fmt.Errorf("failed to write image: %w", err)
	}
	return destPath, nil
}

// downloadImages fetches all cover images concurrently (up to maxWorkers at once)
// and fills each book's LocalImage field with the saved path.
func downloadImages(books []Book, destDir string, maxWorkers int) {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not create image dir: %v\n", err)
		return
	}

	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex // protects writes to books[i].LocalImage

	fmt.Printf("\nDownloading %d cover images (%d workers)…\n",
		len(books), maxWorkers)

	for i := range books {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			sem <- struct{}{}
			defer func() { <-sem }()

			path, err := downloadImage(books[idx].ImageURL, destDir)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  [img] skip %q: %v\n",
					books[idx].Title, err)
				return
			}

			mu.Lock()
			books[idx].LocalImage = path
			mu.Unlock()

			fmt.Printf("  [img] %s\n", filepath.Base(path))
		}(i)
	}
	wg.Wait()
	fmt.Println("Image download complete.")
}

// ── Statistics ────────────────────────────────────────────────────────────────

func printStats(stats *ScraperStats) {
	duration := stats.EndTime.Sub(stats.StartTime).Seconds()

	var avgPerPage float64
	if stats.PagesScraped > 0 {
		avgPerPage = float64(stats.BooksFound) / float64(stats.PagesScraped)
	}

	fmt.Println("\n=== Scraping Statistics ===")
	fmt.Printf("Pages scraped:      %d\n", stats.PagesScraped)
	fmt.Printf("Total books found:  %d\n", stats.BooksFound)
	fmt.Printf("Errors:             %d\n", stats.Errors)
	fmt.Printf("Duration:           %.1f seconds\n", duration)
	fmt.Printf("Avg books/page:     %.1f\n", avgPerPage)
}

// ── JSON persistence ──────────────────────────────────────────────────────────

func saveBooksToJSON(books []Book, filename string) error {
	data, err := json.MarshalIndent(books, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}
	if err := os.WriteFile(filename, data, 0644); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}
	return nil
}

// ── HTML helpers ──────────────────────────────────────────────────────────────

func getAttr(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func nodeText(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

func parsePrice(price string) float64 {
	price = strings.NewReplacer("£", "", "Â", "").Replace(price)
	val, _ := strconv.ParseFloat(strings.TrimSpace(price), 64)
	return val
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	baseURL := "http://books.toscrape.com/catalogue/page-1.html"
	maxPages := 5
	maxWorkers := 3 // concurrent page fetches

	fmt.Printf("Starting paginated scraper…\n")
	fmt.Printf("Max pages:   %d\n", maxPages)
	fmt.Printf("Workers:     %d\n\n", maxWorkers)

	// ── Scrape pages concurrently ─────────────────────────────────────────────
	books, stats, err := scrapePaginatedBooks(baseURL, maxPages, maxWorkers)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Fatal error: %v\n", err)
		os.Exit(1)
	}

	printStats(stats)

	// ── Price summary ─────────────────────────────────────────────────────────
	if len(books) > 0 {
		var minP, maxP, sum float64
		minP = math.MaxFloat64
		for _, b := range books {
			p := parsePrice(b.Price)
			sum += p
			if p < minP {
				minP = p
			}
			if p > maxP {
				maxP = p
			}
		}
		fmt.Printf("\nPrice range:  £%.2f – £%.2f  (avg £%.2f)\n",
			minP, maxP, sum/float64(len(books)))
	}

	// ── Download cover images concurrently ────────────────────────────────────
	downloadImages(books, "images", 5)

	// ── Save to JSON ──────────────────────────────────────────────────────────
	const filename = "paginated_books.json"
	if err := saveBooksToJSON(books, filename); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving JSON: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\nSaved %d books to %s\n", len(books), filename)
}
