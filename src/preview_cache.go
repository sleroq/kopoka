package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	previewCacheTTL        = 5 * time.Minute
	previewPostCacheCap    = 256
	previewMediaCacheCap   = 64
	previewMediaCacheLimit = 5 * 1024 * 1024
)

type xPostCacheKey struct {
	id     string
	target string
}

type cachedXPost struct {
	done    chan struct{}
	post    *fxRichPost
	err     error
	fetched time.Time
}

type xPostCache struct {
	mu      sync.Mutex
	entries map[xPostCacheKey]*cachedXPost
}

func newXPostCache() *xPostCache {
	return &xPostCache{entries: make(map[xPostCacheKey]*cachedXPost)}
}

func (c *xPostCache) fetch(client *http.Client, link *url.URL, target string) (*fxRichPost, error) {
	if c == nil {
		return fetchRichPost(client, xPostLink(link), target)
	}
	id := artworkID(xPostLink(link))
	key := xPostCacheKey{id: id, target: target}

	c.mu.Lock()
	now := time.Now()
	for k, e := range c.entries {
		if !e.fetched.IsZero() && now.Sub(e.fetched) >= previewCacheTTL {
			delete(c.entries, k)
		}
	}
	entry := c.entries[key]
	var cross *cachedXPost
	if entry == nil && target == "" {
		// Any translated FxTwitter response contains the exact untranslated tweet fields.
		for k, e := range c.entries {
			if k.id == id && k.target != "" {
				cross = e
				break
			}
		}
	}
	if entry == nil && cross == nil {
		if len(c.entries) >= previewPostCacheCap {
			evictOldestPost(c.entries)
		}
		entry = &cachedXPost{done: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()

		post, err := fetchRichPost(client, xPostLink(link), target)
		c.mu.Lock()
		entry.post, entry.err, entry.fetched = post, err, time.Now()
		if err != nil {
			delete(c.entries, key)
		}
		close(entry.done)
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return cloneRichPost(post, false), nil
	}
	c.mu.Unlock()

	if cross != nil {
		<-cross.done
		if cross.err == nil && cross.post != nil {
			return cloneRichPost(cross.post, true), nil
		}
		// Cross-target fetch failed; fall back to fetching the exact target.
		return c.fetchDirect(client, link, key)
	}

	<-entry.done
	if entry.err != nil {
		return nil, entry.err
	}
	return cloneRichPost(entry.post, false), nil
}

func (c *xPostCache) fetchDirect(client *http.Client, link *url.URL, key xPostCacheKey) (*fxRichPost, error) {
	c.mu.Lock()
	entry := c.entries[key]
	if entry == nil {
		entry = &cachedXPost{done: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()

		post, err := fetchRichPost(client, xPostLink(link), key.target)
		c.mu.Lock()
		entry.post, entry.err, entry.fetched = post, err, time.Now()
		if err != nil {
			delete(c.entries, key)
		}
		close(entry.done)
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return cloneRichPost(post, false), nil
	}
	c.mu.Unlock()
	<-entry.done
	if entry.err != nil {
		return nil, entry.err
	}
	return cloneRichPost(entry.post, false), nil
}

func (c *xPostCache) peek(link *url.URL) *fxRichPost {
	return cloneRichPost(c.peekTranslation(link, ""), true)
}

// The returned post belongs to the cache and must not be modified.
func (c *xPostCache) peekTranslation(link *url.URL, target string) *fxRichPost {
	if c == nil {
		return nil
	}
	id := artworkID(xPostLink(link))
	c.mu.Lock()
	defer c.mu.Unlock()
	post := c.entries[xPostCacheKey{id: id, target: target}].ready()
	if post != nil && (target == "" || post.sourceLanguage() != "") {
		return post
	}
	for key, entry := range c.entries {
		if key.id == id {
			if other := entry.ready(); other != nil && (post == nil || other.sourceLanguage() != "") {
				post = other
			}
		}
	}
	return post
}

func (entry *cachedXPost) ready() *fxRichPost {
	if entry == nil {
		return nil
	}
	select {
	case <-entry.done:
		if entry.err == nil && time.Since(entry.fetched) < previewCacheTTL {
			return entry.post
		}
	default:
	}
	return nil
}

func evictOldestPost(entries map[xPostCacheKey]*cachedXPost) {
	var oldestKey xPostCacheKey
	var oldest time.Time
	for k, e := range entries {
		if !e.fetched.IsZero() && (oldest.IsZero() || e.fetched.Before(oldest)) {
			oldestKey, oldest = k, e.fetched
		}
	}
	if !oldest.IsZero() {
		delete(entries, oldestKey)
	}
}

func cloneRichPost(p *fxRichPost, clearTranslation bool) *fxRichPost {
	if p == nil {
		return nil
	}
	cp := *p
	if clearTranslation {
		cp.Translation = nil
	} else if p.Translation != nil {
		t := *p.Translation
		cp.Translation = &t
	}
	if p.Media != nil {
		m := *p.Media
		m.Photos = append([]fxImage(nil), p.Media.Photos...)
		m.Videos = append([]fxImage(nil), p.Media.Videos...)
		m.All = append([]fxImage(nil), p.Media.All...)
		cp.Media = &m
	}
	if p.Quote != nil {
		cp.Quote = cloneRichPost(p.Quote, clearTranslation)
	}
	if p.Poll != nil {
		poll := *p.Poll
		poll.Choices = append(poll.Choices[:0:0], p.Poll.Choices...)
		cp.Poll = &poll
	}
	return &cp
}

type cachedMediaBytes struct {
	done    chan struct{}
	data    []byte
	err     error
	fetched time.Time
}

type mediaByteCache struct {
	mu      sync.Mutex
	entries map[string]*cachedMediaBytes
}

func newMediaByteCache() *mediaByteCache {
	return &mediaByteCache{entries: make(map[string]*cachedMediaBytes)}
}

func (c *mediaByteCache) fetch(client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	if c == nil {
		return downloadBytes(client, rawURL, maxBytes)
	}
	c.mu.Lock()
	now := time.Now()
	for k, e := range c.entries {
		if !e.fetched.IsZero() && now.Sub(e.fetched) >= previewCacheTTL {
			delete(c.entries, k)
		}
	}
	entry := c.entries[rawURL]
	if entry == nil {
		if len(c.entries) >= previewMediaCacheCap {
			evictOldestMedia(c.entries)
		}
		entry = &cachedMediaBytes{done: make(chan struct{})}
		c.entries[rawURL] = entry
		c.mu.Unlock()

		data, err := downloadBytes(client, rawURL, maxBytes)
		c.mu.Lock()
		entry.data, entry.err, entry.fetched = data, err, time.Now()
		if err != nil || len(data) > previewMediaCacheLimit {
			delete(c.entries, rawURL)
		}
		close(entry.done)
		c.mu.Unlock()
		return data, err
	}
	c.mu.Unlock()

	<-entry.done
	if entry.err != nil {
		return nil, entry.err
	}
	if maxBytes > 0 && int64(len(entry.data)) > maxBytes {
		return nil, fmt.Errorf("fetching image %s: %d bytes exceeds limit", rawURL, len(entry.data))
	}
	return entry.data, nil
}

func evictOldestMedia(entries map[string]*cachedMediaBytes) {
	var oldestKey string
	var oldest time.Time
	for k, e := range entries {
		if !e.fetched.IsZero() && (oldest.IsZero() || e.fetched.Before(oldest)) {
			oldestKey, oldest = k, e.fetched
		}
	}
	if oldestKey != "" {
		delete(entries, oldestKey)
	}
}

func downloadBytes(client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching image: %w", err)
	}
	if req.URL.Hostname() == "pximg.net" || strings.HasSuffix(req.URL.Hostname(), ".pximg.net") {
		req.Header.Set("Referer", "https://www.pixiv.net/")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching image: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, upstreamHTTPError{operation: "fetching image", status: res.StatusCode}
	}
	var reader io.Reader = res.Body
	if maxBytes > 0 {
		reader = io.LimitReader(res.Body, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && (len(data) == 0 || int64(len(data)) > maxBytes) {
		return nil, fmt.Errorf("fetching image %s: HTTP %s, %d bytes", rawURL, res.Status, len(data))
	}
	return data, nil
}

// xPreviewPhotoURL uses Twitter's medium size (1200px) for single-photo previews
// and post cards (max 1100px wide), avoiding multi-megabyte originals.
func xPreviewPhotoURL(rawURL string) string {
	photoURL, err := url.Parse(rawURL)
	if err != nil || photoURL.Hostname() != "pbs.twimg.com" || !strings.HasPrefix(photoURL.Path, "/media/") {
		return rawURL
	}
	query := photoURL.Query()
	query.Set("name", "medium")
	photoURL.RawQuery = query.Encode()
	return photoURL.String()
}
