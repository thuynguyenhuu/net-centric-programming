package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

// Book holds all information scraped for a single book.
type Book struct {
	Title        string `json:"title"`
	Price        string `json:"price"`
	Rating       string `json:"rating"`
	Availability string `json:"availability"`
	ImageURL     string `json:"image_url"`
	LocalImage   string `json:"local_image,omitempty"` // path after download
}

// ── HTTP helpers ──────────────────────────────────────────────────────────────

// httpClient is shared across all requests; it enforces a global timeout.
var httpClient = &http.Client{Timeout: 15 * time.Second}

// fetchWithBackoff GETs a URL and retries up to maxRetries times using
// exponential backoff with ±25 % jitter on each delay.
//
//	delay after attempt n = 2^(n-1) seconds  (1 s, 2 s, 4 s, …)
func fetchWithBackoff(url string, maxRetries int) (*http.Response, error) {
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		resp, err := httpClient.Get(url)
		if err == nil && resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		// Record the error and close any partial body before retrying.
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

		// Exponential backoff: 2^(attempt-1) seconds, ±25 % jitter.
		base := math.Pow(2, float64(attempt-1))        // 1, 2, 4 …
		jitter := base * 0.25 * (rand.Float64()*2 - 1) // ±25 %
		delay := time.Duration((base+jitter)*1000) * time.Millisecond
		fmt.Printf("  [backoff] retrying in %.1fs (attempt %d/%d): %v\n",
			delay.Seconds(), attempt, maxRetries, lastErr)
		time.Sleep(delay)
	}

	return nil, fmt.Errorf("all %d attempts failed; last error: %w", maxRetries, lastErr)
}

// ── Page scraping ─────────────────────────────────────────────────────────────

// scrapeBooks fetches url, parses the HTML, and returns every book on the page.
func scrapeBooks(url string) ([]Book, error) {
	fmt.Println("Scraping books from:", url)

	resp, err := fetchWithBackoff(url, 3)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch page: %w", err)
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

	var books []Book

	// Walk the full tree and collect every <article class="product_pod">.
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "article" {
			for _, attr := range n.Attr {
				if attr.Key == "class" && strings.Contains(attr.Val, "product_pod") {
					books = append(books, extractBookData(n))
					return // no nested articles — skip children
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	return books, nil
}

// extractBookData pulls Title, Price, Rating, Availability, and ImageURL
// from a single <article class="product_pod"> node.
func extractBookData(n *html.Node) Book {
	var book Book

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {

			// <img src="../../media/cache/.../cover.jpg">
			case "img":
				for _, attr := range n.Attr {
					if attr.Key == "src" {
						src := strings.ReplaceAll(attr.Val, "../../",
							"https://books.toscrape.com/")
						book.ImageURL = src
					}
				}

			// <h3><a title="Full Title">…</a></h3>
			case "a":
				for _, attr := range n.Attr {
					if attr.Key == "title" && book.Title == "" {
						book.Title = attr.Val
					}
				}

			// <p class="price_color">  <p class="star-rating Three">  <p class="availability">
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

// ── Concurrent image downloader ───────────────────────────────────────────────

// downloadImage fetches imageURL and saves it inside destDir.
// The filename is derived from the last path segment of the URL.
// Returns the local file path on success.
func downloadImage(imageURL, destDir string) (string, error) {
	if imageURL == "" {
		return "", fmt.Errorf("empty image URL")
	}

	// Derive a safe filename from the last URL segment.
	segments := strings.Split(imageURL, "/")
	filename := segments[len(segments)-1]
	if filename == "" {
		filename = "cover.jpg"
	}
	destPath := filepath.Join(destDir, filename)

	// Skip if already downloaded.
	if _, err := os.Stat(destPath); err == nil {
		return destPath, nil
	}

	resp, err := fetchWithBackoff(imageURL, 3)
	if err != nil {
		return "", fmt.Errorf("download failed for %s: %w", imageURL, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read image body: %w", err)
	}

	if err := os.WriteFile(destPath, data, 0644); err != nil {
		return "", fmt.Errorf("failed to write image: %w", err)
	}

	return destPath, nil
}

// downloadImages downloads all book cover images concurrently, using a
// semaphore to cap the number of parallel HTTP requests (maxWorkers).
// Each book's LocalImage field is filled in-place after a successful download.
func downloadImages(books []Book, destDir string, maxWorkers int) {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not create image dir: %v\n", err)
		return
	}

	// Semaphore: a buffered channel controls concurrency.
	sem := make(chan struct{}, maxWorkers)

	var wg sync.WaitGroup
	var mu sync.Mutex // guards writes to books[i].LocalImage

	fmt.Printf("\nDownloading %d cover images (up to %d parallel)…\n",
		len(books), maxWorkers)

	for i := range books {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			sem <- struct{}{}        // acquire
			defer func() { <-sem }() // release

			path, err := downloadImage(books[idx].ImageURL, destDir)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  [img] skip %q: %v\n",
					books[idx].Title, err)
				return
			}

			mu.Lock()
			books[idx].LocalImage = path
			mu.Unlock()

			fmt.Printf("  [img] saved %s\n", filepath.Base(path))
		}(i)
	}

	wg.Wait()
	fmt.Println("Image download complete.")
}

// ── JSON persistence ──────────────────────────────────────────────────────────

// saveBooksToJSON marshals books to indented JSON and writes it to filename.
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

// ── Statistics ────────────────────────────────────────────────────────────────

// priceStats returns the min, max, and average numeric price across all books.
func priceStats(books []Book) (min, max, avg float64) {
	if len(books) == 0 {
		return
	}

	min = math.MaxFloat64
	var sum float64

	for _, b := range books {
		p := parsePrice(b.Price)
		sum += p
		if p < min {
			min = p
		}
		if p > max {
			max = p
		}
	}

	avg = sum / float64(len(books))
	return
}

// ── Helpers ───────────────────────────────────────────────────────────────────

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
	url := "http://books.toscrape.com/catalogue/page-1.html"

	// ── Scrape ───────────────────────────────────────────────────────────────
	books, err := scrapeBooks(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error scraping: %v\n", err)
		os.Exit(1)
	}
	if len(books) == 0 {
		fmt.Fprintln(os.Stderr, "No books found — check URL or page structure.")
		os.Exit(1)
	}

	fmt.Printf("Found %d books\n\n", len(books))

	// ── Per-book preview ──────────────────────────────────────────────────────
	for i, b := range books {
		fmt.Printf("Book %d:\n", i+1)
		fmt.Printf("  Title:        %s\n", b.Title)
		fmt.Printf("  Price:        %s\n", b.Price)
		fmt.Printf("  Rating:       %s\n", b.Rating)
		fmt.Printf("  Availability: %s\n", b.Availability)
	}

	// ── Summary stats ─────────────────────────────────────────────────────────
	minP, maxP, avgP := priceStats(books)
	fmt.Println("\nSummary:")
	fmt.Printf("  Total books:   %d\n", len(books))
	fmt.Printf("  Min price:     £%.2f\n", minP)
	fmt.Printf("  Max price:     £%.2f\n", maxP)
	fmt.Printf("  Average price: £%.2f\n", avgP)

	// ── Download images concurrently ──────────────────────────────────────────
	downloadImages(books, "images", 5)

	// ── Save to JSON ──────────────────────────────────────────────────────────
	const filename = "books.json"
	if err := saveBooksToJSON(books, filename); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving JSON: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\nSaved %d books to %s\n", len(books), filename)
}
