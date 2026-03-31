# Net-Centric Programming Lab 04 Report
- **Group 1:**
-- *Student 1: Le Thien Doanh ID: ITCSIU22237
-- *Student 2: Nguyễn Hữu Thụy ID: ITCSIU22141
- **Lab:** Web Crawling & HTTP API Integration
___
**Content**
[toc]
___
## Overview

This submission implements all required Lab 04 tasks in Go:

- Task 1.1: Book Information Scraper
- Task 2.1: TMDB (The Movie Database) API Client
- Task 2.2: Multi-Source Movie Aggregator
- Task 3.1: Paginated Content Scraper
- Task 4.1: Movie Database Builder

The code is organized as one runnable Go program per task inside separate folders so that each task can be built and tested independently.

## Project Structure

```text
lab04/
├── go.mod
├── REPORT.md
├── task1_1/
│   └── main.go
├── task2_1/
│   └── main.go
├── task2_2/
│   └── main.go
├── task3_1/
│   └── main.go
└── task4_1/
    └── main.go
```

## Task 1.1: Book Information Scraper

**Goal:** Scrape book information from `books.toscrape.com` and save results to JSON.

**Implementation summary:**

- Fetches HTML from `http://books.toscrape.com/catalogue/page-1.html`
- Walks the HTML tree looking for `<article class="product_pod">` containers
- Extracts title from `<a title="...">`, price from `<p class="price_color">`, rating from `<p class="star-rating ...">`, and availability from `<p class="availability">`
- Image URL is resolved from the `<img src="...">` attribute to a full absolute URL
- Cleans price string with `strings.Replace` to strip `£` before parsing float for stats
- Saves all 20 books to `books.json` with pretty-printed JSON

**How to run:**
```bash
cd lab04
go run ./task1_1/
```

**Expected output:**
```
Scraping books from: http://books.toscrape.com/catalogue/page-1.html
Found 20 books

Book 1:
  Title: A Light in the Attic
  Price: £51.77
  Rating: Three
  Availability: In stock

Summary:
  Total books: 20
  Average price: £45.32

Saved 20 books to books.json
```

**Source code:**
```go=
[task1_1/main.go]
```

---

## Task 2.1: TMDB API Client

**Goal:** Create a client for the TMDB API to search and fetch movie information.

**Implementation summary:**

- `TMDBClient` struct holds the API key, HTTP client (15s timeout), and a cached `GenreMap`
- Shared `get()` helper handles URL building, status checking, JSON decoding, and **exponential back-off** on rate limits (429) and network errors — delay is `attempt²` seconds: 1s → 4s → 9s
- `loadGenres()` populates `GenreMap` once at startup; inline anonymous struct avoids an unnecessary named type
- `searchMovies()` maps genre IDs to names using `GenreMap`, guards against empty poster paths
- `getMovieDetails()` fetches full genre names directly from the detail endpoint (no ID lookup needed)
- Poster images are downloaded **concurrently** — one goroutine per movie, results collected via a buffered channel
- API key is read from the `TMDB_API_KEY` environment variable

**How to run:**
```powershell
$env:TMDB_API_KEY = "your_api_key_here"
go run ./task2_1/
```

**Expected output:**
```
Loading movie genres...
Loaded 19 genres

Searching for: inception
Found 20 movies

Movie 1:
  ID: 27205
  Title: Inception
  Release Date: 2010-07-15
  Rating: 8.4/10
  Genres: [Action, Science Fiction, Adventure]
  Overview: Cobb, a skilled thief who commits corporate espionage...

Saved 20 movies to tmdb_results.json
```

**Source code:**
```go=
[task2_1/main.go]
```

---

## Task 2.2: Multi-Source Movie Aggregator

**Goal:** Combine multiple data sources concurrently and produce a deduplicated, merged movie list.

**Implementation summary:**

- `MovieSource` interface (`GetMovies`, `GetName`) lets any source plug in without changing the aggregator
- `TMDBSource` wraps the TMDB client; includes **lazy genre reload** — if startup load failed, it retries automatically before the first search
- `MockScraperSource` returns deterministic mock records for testing deduplication logic
- `MovieAggregator.Search()` fires one goroutine per source; results are written into a pre-indexed slice by goroutine index so **no mutex is needed** on the write path
- Deduplication uses **token-overlap similarity** (better than Levenshtein for movie titles — "The Amazing Spider-Man" vs "Spider-Man" shares key tokens)
- `mergeMovies()` keeps the higher rating, fills missing fields from the secondary record, unions genres in stable order, and combines source labels (e.g. `"TMDB+MovieScraper"`)
- Similarity threshold: 0.85

**How to run:**
```powershell
$env:TMDB_API_KEY = "your_api_key_here"
go run ./task2_2/
```

**Expected output:**
```
=== Multi-Source Movie Aggregator ===
Searching for: spider-man

Querying TMDB... Found 10 results
Querying MovieScraper... Found 2 results

Found 12 movies after deduplication

1. Spider-Man: No Way Home (2021)
   Source: TMDB
   Rating: 8.1/10
   Genres: [Action, Adventure, Science Fiction]

=== Movie Aggregation Report ===
Total movies found: 12

Movies by Source:
  - TMDB: 10 movies
  - MovieScraper: 2 movies

Top Genres:
  - Action: 10
  - Adventure: 7

Average Rating: 7.4/10

Saved 12 movies to aggregated_movies.json
```

**Source code:**
```go=
[task2_2/main.go]
```

---

## Task 3.1: Paginated Content Scraper

**Goal:** Scrape multiple pages of books with pagination, retry logic, rate limiting, and statistics.

**Implementation summary:**

- `scrapePaginatedBooks()` iterates up to `maxPages`, following the "next" pagination link each time
- `scrapePageWithDoc()` returns both the extracted books and the parsed HTML document in one call — the retry loop covers the full fetch+parse operation, not just the fetch
- Retry logic: up to 3 attempts per page with **exponential back-off** (1s, 2s, 3s delays); failed pages use `continue` to skip and keep going rather than aborting the entire run
- `getNextPageURL()` finds `<li class="next"><a href="...">` and resolves the relative href against the current page URL using `url.Parse` + `base.ResolveReference()` — handles both relative and absolute hrefs correctly
- Rate limit: 1 second between pages, placed naturally so it only fires when the loop continues (no sleep after the last page)
- `ScraperStats` tracks pages scraped, books found, errors, start/end time, and average books per page

**How to run:**
```bash
go run ./task3_1/
```

**Expected output:**
```
Starting paginated scraper...
Max pages: 5

Scraping page 1/5...
  Found 20 books
Scraping page 2/5...
  Found 20 books
Scraping page 3/5...
  Found 20 books
Scraping page 4/5...
  Found 20 books
Scraping page 5/5...
  Found 20 books
No more pages.

=== Scraping Statistics ===
Pages scraped:        5
Total books found:    100
Errors:               0
Duration:             5.2 seconds
Average books/page:   20.0

Saved 100 books to paginated_books.json
```

**Source code:**
```go=
[task3_1/main.go]
```

---

## Task 4.1: Movie Database Builder

**Goal:** Build a complete movie database with CRUD operations, indexes, statistics, and a concurrent collection pipeline.

**Implementation summary:**

- `MovieDatabase` maintains four indexes: `Movies` (by ID), `Genres`, `Directors`, and `Years` — all kept in sync on every write
- Full CRUD: `Add` (duplicate-safe), `Get`, `Search` (case-insensitive title scan), `Update` (Delete + Add pattern so index logic lives in one place), `Delete` (cleans all indexes cleanly)
- `GetByGenre`, `GetByYear`, `GetByDirector` all use a shared `lookupByIDs` helper that returns results sorted by rating descending
- **Concurrent collection pipeline**: all 17 search queries fire as goroutines simultaneously; a semaphore (`make(chan struct{}, 4)`) caps concurrent API calls to 4 to stay within TMDB's rate limit, cutting total fetch time by ~4×
- The TMDB client uses the same `attempt²` **exponential back-off** as Tasks 2.1 and 2.2
- Per-query cap of 10 new movies prevents any single franchise from dominating the database
- `PrintStatistics()` reports: movies by genre (sorted), decade distribution, rating buckets (8-10 / 7-8 / 5-7 / 0-5), and top 5 directors

**How to run:**
```powershell
$env:TMDB_API_KEY = "your_api_key_here"
go run ./task4_1/
```

**Expected output:**
```
=== Movie Database Builder ===

Loading movie genres from TMDB...
Loaded 19 genres

Building movie database (concurrent fetch)...
  [marvel] Added 10 new movies (found 20 total)
  [star wars] Added 10 new movies (found 20 total)
  ...

=== Movie Database Statistics ===
Total Movies:    147
Total Genres:    15
Total Directors: 0
Year Range:      42 entries

Movies by Genre:
  - Action:              68 movies
  - Adventure:           52 movies
  - Science Fiction:     41 movies

Movies by Decade:
  - 1990s: 4 movies
  - 2000s: 18 movies
  - 2010s: 61 movies
  - 2020s: 64 movies

Rating Distribution:
  - 8-10: 12 movies
  - 7-8:  48 movies
  - 5-7:  79 movies
  - 0-5:  8 movies

✓ Database saved successfully!
  File:   movie_database.json
  Size:   234 KB
  Movies: 147
```

**Source code:**
```go=
[task4_1/main.go]
```

---

## Key Concepts Demonstrated

- **HTTP & Scraping** — GET requests, HTML tree traversal, relative URL resolution, rate limiting
- **API Integration** — API key auth, JSON parsing with inline anonymous structs, genre ID mapping
- **Resilience** — Exponential back-off (`attempt²`: 1s → 4s → 9s) on network errors and 429s, per-page retry with `continue` instead of `break`
- **Concurrency** — Goroutines for parallel source querying, semaphore (`chan struct{}`) to cap concurrent API calls, buffered channels for poster downloads
- **Deduplication** — Token-overlap similarity (better than Levenshtein for movie titles), full field merging across sources
- **Database & Indexing** — Inverted indexes (genre/director/year → IDs), CRUD with `Update = Delete + Add` to keep indexes in sync

---

## Notes

- API key is read from `$env:TMDB_API_KEY` — never hard-coded in source
- Tasks 2.2 and 4.1 inline the TMDB client because separate `package main` folders can't import each other; a proper fix would be `internal/tmdb/`
- All JSON output files are written to the project root (`lab04/`)
- Poster images are cached locally in `posters/` and skipped on re-runs

---

## Conclusion

This lab built up from a simple HTML scraper to a concurrent multi-source movie database, introducing pagination, retries, rate limiting, and deduplication along the way. The patterns — API auth, response normalization, concurrent fetching, local indexing — map directly onto the MangaDex project. The main takeaway is that production-quality scrapers spend more effort on the unhappy path (errors, duplicates, rate limits) than the happy one.