package scanner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JulienTant/blogwatcher-cli/internal/model"
	"github.com/JulienTant/blogwatcher-cli/internal/rss"
	"github.com/JulienTant/blogwatcher-cli/internal/scraper"
	"github.com/JulienTant/blogwatcher-cli/internal/storage"
	"github.com/stretchr/testify/require"
)

const sampleFeed = `<?xml version="1.0" encoding="UTF-8" ?>
<rss version="2.0">
<channel>
<title>Example Feed</title>
<item>
<title>First</title>
<link>https://example.com/1</link>
</item>
<item>
<title>Second</title>
<link>https://example.com/2</link>
</item>
</channel>
</rss>`

func newTestScanner() *Scanner {
	client := &http.Client{Timeout: 2 * time.Second}
	return NewScanner(rss.NewFetcher(client), scraper.NewScraper(client))
}

func TestScanBlogRSS(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			return
		}
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	blog, err := db.AddBlog(ctx, model.Blog{Name: "Test", URL: "https://example.com", FeedURL: server.URL})
	require.NoError(t, err, "add blog")

	result, scanErr := newTestScanner().ScanBlog(ctx, db, blog)
	require.NoError(t, scanErr)
	require.Equal(t, 2, result.NewArticles)
	require.Equal(t, "rss", result.Source)

	articles, err := db.ListArticles(ctx, false, nil, nil, nil, nil)
	require.NoError(t, err, "list articles")
	require.Len(t, articles, 2)
}

func TestScanBlogScraperFallback(t *testing.T) {
	ctx := context.Background()
	html := `<!DOCTYPE html>
<html>
<body>
  <article><h2><a href="/one">First</a></h2></article>
</body>
</html>`

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if _, writeErr := w.Write([]byte(html)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			return
		}
	})
	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	blog, err := db.AddBlog(ctx, model.Blog{Name: "Test", URL: server.URL, FeedURL: server.URL + "/feed.xml", ScrapeSelector: "article h2 a"})
	require.NoError(t, err, "add blog")

	result, scanErr := newTestScanner().ScanBlog(ctx, db, blog)
	require.NoError(t, scanErr)
	require.Equal(t, "scraper", result.Source)
	require.Equal(t, 1, result.NewArticles)
}

func TestScanAllBlogsConcurrent(t *testing.T) {
	ctx := context.Background()

	feedTemplate := `<?xml version="1.0" encoding="UTF-8" ?>
<rss version="2.0"><channel><title>%s</title>
<item><title>Post 1</title><link>https://%s.example.com/1</link></item>
<item><title>Post 2</title><link>https://%s.example.com/2</link></item>
</channel></rss>`

	mux := http.NewServeMux()
	for _, name := range []string{"a", "b"} {
		feed := fmt.Sprintf(feedTemplate, name, name, name)
		mux.HandleFunc("/"+name+"/feed", func(w http.ResponseWriter, r *http.Request) {
			if _, writeErr := w.Write([]byte(feed)); writeErr != nil {
				http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			}
		})
	}
	server := httptest.NewServer(mux)
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	for _, name := range []string{"a", "b"} {
		_, err := db.AddBlog(ctx, model.Blog{
			Name:    "Test-" + name,
			URL:     "https://" + name + ".example.com",
			FeedURL: server.URL + "/" + name + "/feed",
		})
		require.NoError(t, err, "add blog %s", name)
	}

	results, err := newTestScanner().ScanAllBlogs(ctx, db, 2)
	require.NoError(t, err, "scan all blogs")
	require.Len(t, results, 2)
}

func openTestDB(t *testing.T) *storage.Database {
	t.Helper()
	path := filepath.Join(t.TempDir(), "blogwatcher-cli.db")
	db, err := storage.OpenDatabase(context.Background(), path)
	require.NoError(t, err, "open database")
	return db
}

func TestScanBlogRespectsExistingArticles(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			return
		}
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	blog, err := db.AddBlog(ctx, model.Blog{Name: "Test", URL: "https://example.com", FeedURL: server.URL})
	require.NoError(t, err, "add blog")

	_, err = db.AddArticle(ctx, model.Article{BlogID: blog.ID, Title: "First", URL: "https://example.com/1", DiscoveredDate: ptrTime(time.Now())})
	require.NoError(t, err, "add article")

	result, scanErr := newTestScanner().ScanBlog(ctx, db, blog)
	require.NoError(t, scanErr)
	require.Equal(t, 1, result.NewArticles)
}

func TestScanBlogRSSWithCategories(t *testing.T) {
	ctx := context.Background()
	feedWithCategories := `<?xml version="1.0" encoding="UTF-8" ?>
<rss version="2.0">
<channel>
<title>Example Feed</title>
<item>
<title>First</title>
<link>https://example.com/1</link>
<category>Go</category>
<category>Programming</category>
</item>
<item>
<title>Second</title>
<link>https://example.com/2</link>
</item>
</channel>
</rss>`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, writeErr := w.Write([]byte(feedWithCategories)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			return
		}
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	blog, err := db.AddBlog(ctx, model.Blog{Name: "Test", URL: "https://example.com", FeedURL: server.URL})
	require.NoError(t, err, "add blog")

	result, scanErr := newTestScanner().ScanBlog(ctx, db, blog)
	require.NoError(t, scanErr)
	require.Equal(t, 2, result.NewArticles)

	articles, err := db.ListArticles(ctx, false, nil, nil, nil, nil)
	require.NoError(t, err, "list articles")
	require.Len(t, articles, 2)

	// Find the article with categories
	var withCat *model.Article
	var withoutCat *model.Article
	for i := range articles {
		if articles[i].Title == "First" {
			withCat = &articles[i]
		} else {
			withoutCat = &articles[i]
		}
	}
	require.NotNil(t, withCat)
	require.Equal(t, []string{"Go", "Programming"}, withCat.Categories)

	require.NotNil(t, withoutCat)
	require.Nil(t, withoutCat.Categories)
}

func TestScanBlogRetriesTransientError(t *testing.T) {
	ctx := context.Background()
	var requestCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requestCount.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	blog, err := db.AddBlog(ctx, model.Blog{Name: "RetryTest", URL: "https://example.com", FeedURL: server.URL})
	require.NoError(t, err)

	result, scanErr := newTestScanner().ScanBlog(ctx, db, blog)
	require.NoError(t, scanErr)
	require.Equal(t, 2, result.NewArticles)
	require.Equal(t, "rss", result.Source)
	require.GreaterOrEqual(t, requestCount.Load(), int32(2), "should have retried at least once")
}

func TestScanBlogRetriesExhausted(t *testing.T) {
	ctx := context.Background()
	var requestCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	blog, err := db.AddBlog(ctx, model.Blog{Name: "ExhaustedTest", URL: "https://example.com", FeedURL: server.URL})
	require.NoError(t, err)

	_, scanErr := newTestScanner().ScanBlog(ctx, db, blog)
	require.Error(t, scanErr)
	require.Contains(t, scanErr.Error(), "failed to fetch feed")
	require.Equal(t, int32(3), requestCount.Load(), "should have tried 3 times (initial + 2 retries)")
}

func TestScanAllBlogsPartialFailure(t *testing.T) {
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/good/feed" {
			if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
				http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			}
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	_, err := db.AddBlog(ctx, model.Blog{Name: "good-blog", URL: "https://good.example.com", FeedURL: server.URL + "/good/feed"})
	require.NoError(t, err)
	_, err = db.AddBlog(ctx, model.Blog{Name: "bad-blog", URL: "https://bad.example.com", FeedURL: server.URL + "/bad/feed"})
	require.NoError(t, err)

	results, scanErr := newTestScanner().ScanAllBlogs(ctx, db, 2)
	require.NoError(t, scanErr, "ScanAllBlogs should not return an error for blog-level failures")
	require.Len(t, results, 2)

	var good, bad *ScanResult
	for i := range results {
		switch results[i].BlogName {
		case "good-blog":
			good = &results[i]
		case "bad-blog":
			bad = &results[i]
		}
	}
	require.NotNil(t, good)
	require.NotNil(t, bad)

	require.Empty(t, good.Error)
	require.Equal(t, 2, good.NewArticles)

	require.NotEmpty(t, bad.Error)
	require.Contains(t, bad.Error, "failed to fetch feed")
}

func TestScanAllBlogsPartialFailureSequential(t *testing.T) {
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/good/feed" {
			if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
				http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			}
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	_, err := db.AddBlog(ctx, model.Blog{Name: "good-blog", URL: "https://good.example.com", FeedURL: server.URL + "/good/feed"})
	require.NoError(t, err)
	_, err = db.AddBlog(ctx, model.Blog{Name: "bad-blog", URL: "https://bad.example.com", FeedURL: server.URL + "/bad/feed"})
	require.NoError(t, err)

	results, scanErr := newTestScanner().ScanAllBlogs(ctx, db, 1)
	require.NoError(t, scanErr, "ScanAllBlogs should not return an error for blog-level failures")
	require.Len(t, results, 2)

	var good, bad *ScanResult
	for i := range results {
		switch results[i].BlogName {
		case "good-blog":
			good = &results[i]
		case "bad-blog":
			bad = &results[i]
		}
	}
	require.NotNil(t, good)
	require.NotNil(t, bad)

	require.Empty(t, good.Error)
	require.Equal(t, 2, good.NewArticles)

	require.NotEmpty(t, bad.Error)
	require.Contains(t, bad.Error, "failed to fetch feed")
}

func TestScanAllBlogsPropagatesContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel() // cancel context while handling request
		w.WriteHeader(http.StatusOK)
		if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	_, err := db.AddBlog(ctx, model.Blog{Name: "cancel-blog", URL: "https://cancel.example.com", FeedURL: server.URL})
	require.NoError(t, err)

	_, scanErr := newTestScanner().ScanAllBlogs(ctx, db, 1)
	require.Error(t, scanErr, "should propagate context cancellation as a fatal error")
	require.ErrorIs(t, scanErr, context.Canceled)
}

func TestScanAllBlogsPropagatesContextCancellationConcurrent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusOK)
		if _, writeErr := w.Write([]byte(sampleFeed)); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	_, err := db.AddBlog(ctx, model.Blog{Name: "cancel-blog", URL: "https://cancel.example.com", FeedURL: server.URL})
	require.NoError(t, err)

	_, scanErr := newTestScanner().ScanAllBlogs(ctx, db, 2)
	require.Error(t, scanErr, "should propagate context cancellation as a fatal error")
	require.ErrorIs(t, scanErr, context.Canceled)
}

func TestScanAllBlogsResilientToTimeoutAndDuplicateURLs(t *testing.T) {
	ctx := context.Background()

	dupFeed := `<?xml version="1.0" encoding="UTF-8" ?>
<rss version="2.0"><channel><title>Dup Feed</title>
<item><title>Item 1</title><link>https://dup.example.com/same</link></item>
<item><title>Item 2</title><link>https://dup.example.com/same</link></item>
</channel></rss>`

	healthyFeed := `<?xml version="1.0" encoding="UTF-8" ?>
<rss version="2.0"><channel><title>Blanket Feed</title>
<item><title>Blanket Post</title><link>https://blanket.example.com/1</link></item>
</channel></rss>`

	mux := http.NewServeMux()
	mux.HandleFunc("/timeout", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusGatewayTimeout)
	})
	mux.HandleFunc("/dup/feed", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(dupFeed))
	})
	mux.HandleFunc("/healthy/feed", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(healthyFeed))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	db := openTestDB(t)
	defer func() { require.NoError(t, db.Close()) }()

	// (a) unreachable/timeout blog (with no feed_url so it enters DiscoverFeedURL and times out)
	b1, err := db.AddBlog(ctx, model.Blog{Name: "1-timeout-blog", URL: server.URL + "/timeout"})
	require.NoError(t, err)
	// (b) blog with duplicate article URLs in batch + cross-blog duplicate collision
	b2, err := db.AddBlog(ctx, model.Blog{Name: "2-dup-blog", URL: "https://dup1.example.com", FeedURL: server.URL + "/dup/feed"})
	require.NoError(t, err)
	b3, err := db.AddBlog(ctx, model.Blog{Name: "3-dup-collision-blog", URL: "https://dup2.example.com", FeedURL: server.URL + "/dup/feed"})
	require.NoError(t, err)
	// (c) healthy blog ordered after both
	b4, err := db.AddBlog(ctx, model.Blog{Name: "4-healthy-after", URL: "https://blanket.example.com", FeedURL: server.URL + "/healthy/feed"})
	require.NoError(t, err)

	fastClient := &http.Client{Timeout: 50 * time.Millisecond}
	sc := NewScanner(rss.NewFetcher(fastClient), scraper.NewScraper(fastClient))

	results, scanErr := sc.ScanAllBlogs(ctx, db, 2)
	require.NoError(t, scanErr, "scan must not abort on per-blog timeout or duplicate URLs")
	require.Len(t, results, 4)

	require.NotEmpty(t, results[0].Error, "timeout blog should record error")
	require.Empty(t, results[1].Error)
	require.Empty(t, results[2].Error)
	require.Empty(t, results[3].Error)
	require.Equal(t, 1, results[3].NewArticles, "healthy blog ordered after failures must ingest")

	// Verify DB state: b1 not scanned, b2/b3/b4 have last_scanned set, b4 has articles
	b1After, err := db.GetBlog(ctx, b1.ID)
	require.NoError(t, err)
	require.Nil(t, b1After.LastScanned)
	for _, id := range []int64{b2.ID, b3.ID, b4.ID} {
		bAfter, err := db.GetBlog(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, bAfter.LastScanned, "blog %d must update last_scanned", id)
	}
	b4Articles, err := db.ListArticles(ctx, false, &b4.ID, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, b4Articles, 1)
}

func ptrTime(value time.Time) *time.Time {
	return &value
}
