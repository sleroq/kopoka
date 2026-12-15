package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type offlinePreviewTransport struct{}

func (offlinePreviewTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("offline preview")
}

func testPreviews(t *testing.T, db *sql.DB, bot *tgbotapi.BotAPI) *thumbnails {
	t.Helper()
	previews, err := newThumbnails("https://preview.example.com", nil, bot, db, "@cache")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clearCacheDeletes)
	previews.client = &http.Client{Transport: offlinePreviewTransport{}}
	return previews
}

func thumbnailFixture(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{80, 170, 160, 255}}, image.Point{}, draw.Src)
	edges := []struct {
		bounds image.Rectangle
		color  color.RGBA
	}{
		{image.Rect(0, 0, width/12, height), color.RGBA{220, 40, 40, 255}},
		{image.Rect(width-width/12, 0, width, height), color.RGBA{40, 70, 220, 255}},
		{image.Rect(0, 0, width, height/12), color.RGBA{240, 180, 30, 255}},
		{image.Rect(0, height-height/12, width, height), color.RGBA{120, 40, 180, 255}},
	}
	for _, edge := range edges {
		draw.Draw(img, edge.bounds, &image.Uniform{C: edge.color}, image.Point{}, draw.Src)
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

type thumbnailTestServer struct {
	t                                                     *testing.T
	server                                                *httptest.Server
	fixture                                               []byte
	started, release, uploadStarted, uploadRelease        chan struct{}
	startOnce, releaseOnce, uploadOnce, uploadReleaseOnce sync.Once
	upstream, failures, uploads, downloads                atomic.Int32
	answers                                               chan []map[string]any
}

func newThumbnailTestServer(t *testing.T) *thumbnailTestServer {
	t.Helper()
	s := &thumbnailTestServer{
		t: t, fixture: thumbnailFixture(t, 1600, 1000), answers: make(chan []map[string]any, 10),
		started: make(chan struct{}), release: make(chan struct{}),
		uploadStarted: make(chan struct{}), uploadRelease: make(chan struct{}),
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

func (s *thumbnailTestServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/getMe"):
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
	case strings.HasSuffix(r.URL.Path, "/answerInlineQuery"):
		_ = r.ParseForm()

		var result []map[string]any
		if err := json.Unmarshal([]byte(r.FormValue("results")), &result); err != nil {
			s.t.Error(err)
		}
		s.answers <- result
		_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
	case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			s.t.Error(err)
		}
		if r.FormValue("chat_id") != "@cache" {
			s.t.Errorf("cache chat = %q", r.FormValue("chat_id"))
		}
		file, _, err := r.FormFile("photo")
		if err != nil {
			s.t.Error(err)
		} else {
			img, format, err := image.Decode(file)
			_ = file.Close()
			if err != nil || format != "jpeg" {
				s.t.Errorf("uploaded image: format %s, error %v", format, err)
			} else if img.Bounds().Dx() != 768 {
				s.t.Errorf("uploaded dimensions: %v", img.Bounds().Size())
			}
		}
		n := s.uploads.Add(1)
		if n == 1 {
			s.uploadOnce.Do(func() { close(s.uploadStarted) })
			<-s.uploadRelease
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"retry","parameters":{"retry_after":1}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"photo":[{"file_id":"thumbnail-%d"}]}}`, n, n)
	case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
		if err := r.ParseForm(); err != nil {
			s.t.Error(err)
		}
		if r.FormValue("chat_id") != "@cache" {
			s.t.Errorf("delete cache chat = %q", r.FormValue("chat_id"))
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
	case r.URL.Path == "/user/status/1":
		s.upstream.Add(1)
		s.startOnce.Do(func() { close(s.started) })
		<-s.release
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{"media": map[string]any{"all": []any{
			map[string]any{"type": "video", "url": s.server.URL + "/video.mp4", "thumbnail_url": s.server.URL + "/cover.png"},
			map[string]any{"type": "photo", "url": s.server.URL + "/cover.png"},
		}}}})
	case r.URL.Path == "/user/status/2", r.URL.Path == "/user/status/4":
		s.upstream.Add(1)
		if r.URL.Path == "/user/status/2" && s.failures.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{"media": map[string]any{
			"photos": []any{map[string]any{"type": "photo", "url": s.server.URL + "/small.png"}},
		}}})
	case r.URL.Path == "/cover.png":
		s.downloads.Add(1)
		_, _ = w.Write(s.fixture)
	case r.URL.Path == "/small.png":
		_, _ = w.Write(thumbnailFixture(s.t, 480, 300))
	default:
		http.NotFound(w, r)
	}
}

func TestInlineThumbnailFlow(t *testing.T) {
	s := newThumbnailTestServer(t)
	defer s.server.Close()
	target, _ := url.Parse(s.server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = redirectTransport{target, original}
	defer func() { http.DefaultTransport = original }()
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", s.server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	path := legacyThumbnailDB(t)
	db, err := openArtworkDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE thumbnail_cache SET render_version=4 WHERE artwork_id='x:1'`); err != nil {
		t.Fatal(err)
	}
	previews, err := newThumbnails("https://preview.example.com", nil, bot, db, "@cache")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clearCacheDeletes)
	previewServer := httptest.NewServer(previews)
	defer previewServer.Close()
	defer func() {
		s.releaseOnce.Do(func() { close(s.release) })
		s.uploadReleaseOnce.Do(func() { close(s.uploadRelease) })
	}()
	query := &tgbotapi.InlineQuery{ID: "query", From: &tgbotapi.User{ID: 1}, Query: "https://x.com/user/status/1"}

	answered := make(chan struct{})
	go func() {
		handleInlineQuery(time.Now(), bot, db, query, previews)
		close(answered)
	}()
	select {
	case <-s.started:
	case <-time.After(2 * time.Second):
		t.Fatal("thumbnail generation did not start")
	}
	select {
	case <-answered:
		t.Fatal("answered before generation finished")
	default:
	}
	s.releaseOnce.Do(func() { close(s.release) })
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("answer waited for upload")
	}
	result := (<-s.answers)[0]
	photoURL, thumbnailURL := uncachedThumbnailURLs(t, result)
	localURL := previewServer.URL + strings.TrimPrefix(thumbnailURL, "https://preview.example.com")
	largeURL := previewServer.URL + strings.TrimPrefix(photoURL, "https://preview.example.com")
	var images []image.Image
	for _, endpoint := range []string{localURL, largeURL} {
		res, err := http.Get(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		images = append(images, readThumbnail(t, res))
	}
	multi, large := images[0], images[1]
	if result["photo_width"] != float64(large.Bounds().Dx()) || result["photo_height"] != float64(large.Bounds().Dy()) {
		t.Fatalf("landscape frame dimensions: %#v", result)
	}
	if max(multi.Bounds().Dx(), multi.Bounds().Dy()) != 384 {
		t.Fatalf("landscape thumbnail size: %v", multi.Bounds().Size())
	}
	for _, img := range []image.Image{multi, large} {
		checkThumbnailEdges(t, img, image.Pt(1600, 1000))
	}
	select {
	case <-s.uploadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("thumbnail upload did not start")
	}
	s.uploadReleaseOnce.Do(func() { close(s.uploadRelease) })
	db = reopenCachedThumbnail(t, s, bot, db, path, previews, query)

	checkCachedThumbnails(t, db, bot, previews, s.answers)
	checkInstantThumbnail(t, db, bot, previews, s.answers, previewServer, &s.upstream)
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if result := (<-s.answers)[0]; result["photo_file_id"] != "thumbnail-2" {
		t.Fatalf("instant cached thumbnail: %#v", result)
	}
	checkInvalidArtworkThumbnails(t, db, bot, previews, s.answers)
	checkCachedSourceFailure(t, db, bot, previews, s.answers, previewServer)
	checkThumbnailFailures(t, db, previewServer.URL, "https://x.com/user/status/2", &s.uploads)
}

func reopenCachedThumbnail(t *testing.T, s *thumbnailTestServer, bot *tgbotapi.BotAPI, db *sql.DB, path string, previews *thumbnails, query *tgbotapi.InlineQuery) *sql.DB {
	t.Helper()

	awaitCachedThumbnail(t, db, "x:1", 0)
	awaitCachedThumbnail(t, db, "x:1", 2)
	var version int
	row := db.QueryRow(`SELECT render_version FROM thumbnail_cache WHERE artwork_id='x:1' AND media_count=0`)
	err := row.Scan(&version)
	if err != nil || version != thumbnailRenderVersion {
		t.Fatalf("cached render version: %d, %v", version, err)
	}
	if err := toggleInstantInline(db, query.From.ID, "x"); err != nil {
		t.Fatal(err)
	}
	before := s.upstream.Load()
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if cached := (<-s.answers)[0]; cached["photo_file_id"] != "thumbnail-2" || cached["photo_url"] != nil || cached["thumbnail_url"] != nil {
		t.Fatalf("cached thumbnail: %#v", cached)
	}
	if s.upstream.Load() != before {
		t.Fatal("cached query fetched source")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openArtworkDB(path)
	if err != nil {
		t.Fatal(err)
	}
	previews.db = db
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if cached := (<-s.answers)[0]; cached["photo_file_id"] != "thumbnail-2" || cached["photo_url"] != nil || cached["thumbnail_url"] != nil {
		t.Fatalf("reopened thumbnail: %#v", cached)
	}
	query.Query = "https://vxtwitter.com/other/status/1"
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if cached := (<-s.answers)[0]; cached["photo_file_id"] != "thumbnail-2" {
		t.Fatalf("thumbnail via alternate host: %#v", cached)
	}
	query.Query = "https://x.com/user/status/1"
	if s.upstream.Load() != before || s.downloads.Load() != 1 {
		t.Fatalf("metadata requests = %d (before %d), image downloads = %d; want no new metadata and 1 download",
			s.upstream.Load(), before, s.downloads.Load())
	}
	if err := toggleInstantInline(db, query.From.ID, "x"); err != nil {
		t.Fatal(err)
	}
	return db
}

func legacyThumbnailDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "thumbnails.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE thumbnail_cache (artwork_id TEXT NOT NULL, media_count INTEGER NOT NULL,
		file_id TEXT NOT NULL, PRIMARY KEY (artwork_id, media_count));
		INSERT INTO thumbnail_cache VALUES ('x:1', 0, 'old-square-thumbnail')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func uncachedThumbnailURLs(t *testing.T, result map[string]any) (string, string) {
	t.Helper()
	photo, pok := result["photo_url"].(string)
	thumbnail, tok := result["thumbnail_url"].(string)
	p, pe := url.Parse(photo)
	thumb, te := url.Parse(thumbnail)
	if !pok || !tok || pe != nil || te != nil || result["type"] != "photo" || p.Scheme != "https" || p.Host != "preview.example.com" || p.Path != "/thumbnail" || thumb.Scheme != p.Scheme || thumb.Host != p.Host || thumb.Path != p.Path {
		t.Fatalf("inline result: %#v", result)
	}
	pq, tq := p.Query(), thumb.Query()
	if pq.Get("size") != "large" || tq.Has("size") || tq.Get("url") == "" || tq.Get("v") != fmt.Sprint(thumbnailRenderVersion) {
		t.Fatalf("preview queries: %v, %v", pq, tq)
	}
	pq.Del("size")
	if !reflect.DeepEqual(pq, tq) {
		t.Fatalf("preview queries differ: %v, %v", pq, tq)
	}
	if result["photo_width"] == nil || result["photo_height"] == nil {
		t.Fatalf("missing dimensions: %#v", result)
	}
	return photo, thumbnail
}

func awaitCachedThumbnail(t *testing.T, db *sql.DB, id string, count int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fileID, err := findThumbnail(db, id, count)
		if err != nil {
			t.Fatal(err)
		}
		if fileID != "" {
			return fileID
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("thumbnail %s count %d not cached", id, count)
	return ""
}

func checkInstantThumbnail(t *testing.T, db *sql.DB, bot *tgbotapi.BotAPI, previews *thumbnails, answers <-chan []map[string]any, server *httptest.Server, upstream *atomic.Int32) {
	t.Helper()
	if err := toggleInstantInline(db, 1, "x"); err != nil {
		t.Fatal(err)
	}
	before := upstream.Load()
	// Keep the instant query separate from the source that fails on its first request.
	query := &tgbotapi.InlineQuery{ID: "query", From: &tgbotapi.User{ID: 1}, Query: "https://x.com/user/status/4"}
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if result := (<-answers)[0]; result["photo_url"] != "https://preview.example.com/thumbnail-placeholder-x.jpg" || result["thumbnail_url"] != result["photo_url"] {
		t.Fatalf("instant inline thumbnail: %#v", result)
	}
	if got := upstream.Load() - before; got != 1 {
		t.Fatalf("instant inline source requests = %d, want 1", got)
	}
	for _, source := range []string{"x", "pixiv"} {
		res, err := http.Get(server.URL + "/thumbnail-placeholder-" + source + ".jpg")
		if err != nil {
			t.Fatal(err)
		}
		_ = readThumbnail(t, res)
	}
	if upstream.Load() != before+1 {
		t.Fatal("placeholder contacted an upstream source")
	}
	awaitCachedThumbnail(t, db, "x:4", 0)
}

func checkInvalidArtworkThumbnails(t *testing.T, db *sql.DB, bot *tgbotapi.BotAPI, previews *thumbnails, answers <-chan []map[string]any) {
	t.Helper()
	for _, kind := range []string{"photo", "video"} {
		a := artwork{ID: "x:invalid", URL: "invalid", Photos: []string{"art-" + kind}, Types: []string{kind}}
		if err := saveSelection(db, 1, a); err != nil {
			t.Fatal(err)
		}
		handleInlineQuery(time.Now(), bot, db, &tgbotapi.InlineQuery{ID: "history", From: &tgbotapi.User{ID: 1}}, previews)
		result := (<-answers)[0]
		if result["photo_url"] != "https://preview.example.com/thumbnail-placeholder-x.jpg" ||
			!strings.Contains(fmt.Sprint(result["input_message_content"]), "art-"+kind) {
			t.Fatalf("invalid source %s: %#v", kind, result)
		}
	}
}

func checkCachedSourceFailure(t *testing.T, db *sql.DB, bot *tgbotapi.BotAPI, previews *thumbnails, answers <-chan []map[string]any, server *httptest.Server) {
	t.Helper()
	a := artwork{ID: "x:3", URL: "https://x.com/user/status/3", Author: "Artist", Photos: []string{"saved-photo"}}
	if err := saveSelection(db, 1, a); err != nil {
		t.Fatal(err)
	}
	query := &tgbotapi.InlineQuery{ID: "query", From: &tgbotapi.User{ID: 1}, Query: a.URL}
	handleInlineQuery(time.Now(), bot, db, query, previews)
	result := (<-answers)[0]
	rich := result["input_message_content"].(map[string]any)["rich_message"].(map[string]any)
	media := rich["media"].([]any)[0].(map[string]any)["media"].(map[string]any)
	if result["type"] != "photo" || media["media"] != "saved-photo" {
		t.Fatalf("cached artwork: %#v", result)
	}
	if result["photo_url"] != "https://preview.example.com/thumbnail-placeholder-x.jpg" {
		t.Fatalf("fallback: %#v", result)
	}
	res, err := http.Get(server.URL + "/thumbnail?url=" + url.QueryEscape(a.URL) + "&size=large")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status: %d", res.StatusCode)
	}
}

func checkThumbnailFailures(t *testing.T, db *sql.DB, baseURL, sourceURL string, uploads *atomic.Int32) {
	t.Helper()
	res, err := http.Get(baseURL + "/thumbnail?url=https%3A%2F%2Fexample.com%2Fimage")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid source status = %d", res.StatusCode)
	}

	before := uploads.Load()
	retryURL := baseURL + "/thumbnail?url=" + url.QueryEscape(sourceURL) + "&count=5"
	res, err = http.Get(retryURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("failed source status = %d", res.StatusCode)
	}

	res, err = http.Get(retryURL)
	if err != nil {
		t.Fatal(err)
	}
	small := readThumbnail(t, res)
	if max(small.Bounds().Dx(), small.Bounds().Dy()) != 384 {
		t.Fatalf("small source thumbnail: %v", small.Bounds().Size())
	}
	checkThumbnailEdges(t, small, image.Pt(480, 300))
	res, err = http.Get(retryURL + "&size=large")
	if err != nil {
		t.Fatal(err)
	}
	large := readThumbnail(t, res)
	if large.Bounds().Dx() != 768 {
		t.Fatalf("small source frame: %v", large.Bounds().Size())
	}
	checkThumbnailEdges(t, large, image.Pt(480, 300))

	res, err = http.Get(retryURL + "&size=invalid")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid size status: %d", res.StatusCode)
	}

	time.Sleep(100 * time.Millisecond)
	id, err := findThumbnail(db, "x:2", 5)
	if err != nil || id != "" || uploads.Load() != before {
		t.Fatalf("direct request cached a thumbnail: id %q, uploads %d, error %v", id, uploads.Load()-before, err)
	}
}

func checkCachedThumbnails(t *testing.T, db *sql.DB, bot *tgbotapi.BotAPI, previews *thumbnails, answers <-chan []map[string]any) {
	t.Helper()
	query := &tgbotapi.InlineQuery{ID: "query", From: &tgbotapi.User{ID: 1}, Query: "https://x.com/user/status/1"}
	a := artwork{
		ID: "x:1", URL: query.Query, Author: "Artist", Caption: `<a href="https://x.com/user/status/1">Artist</a>`,
		Photos: []string{"video-id"}, Types: []string{"video"},
	}
	if err := saveSelection(db, 1, a); err != nil {
		t.Fatal(err)
	}
	if err := savePreviewDimensions(db, a.ID, 1280, 800); err != nil {
		t.Fatal(err)
	}
	handleInlineQuery(time.Now(), bot, db, query, previews)
	cached := (<-answers)[0]
	rich := cached["input_message_content"].(map[string]any)["rich_message"].(map[string]any)
	media := rich["media"].([]any)[0].(map[string]any)["media"].(map[string]any)
	if cached["type"] != "photo" || cached["id"] != "x:1" || media["type"] != "video" || media["media"] != "video-id" || !strings.Contains(rich["html"].(string), "tg://video?id=0") {
		t.Fatalf("cached single result: %#v", cached)
	}
	if cached["photo_url"] != "https://preview.example.com/thumbnail-placeholder-x.jpg" {
		t.Fatalf("stale dimensions used for cached artwork: %#v", cached)
	}

	a.Photos, a.Types = []string{"photo-id"}, []string{"photo"}
	if err := saveSelection(db, 1, a); err != nil {
		t.Fatal(err)
	}
	handleInlineQuery(time.Now(), bot, db, query, previews)
	cached = (<-answers)[0]
	rich = cached["input_message_content"].(map[string]any)["rich_message"].(map[string]any)
	media = rich["media"].([]any)[0].(map[string]any)["media"].(map[string]any)
	if media["type"] != "photo" || media["media"] != "photo-id" || !strings.Contains(rich["html"].(string), "tg://photo?id=0") {
		t.Fatalf("cached photo result: %#v", cached)
	}

	a.Photos = []string{"video-id", "photo-id"}
	a.Types = []string{"video", "photo"}
	if err := saveSelection(db, 1, a); err != nil {
		t.Fatal(err)
	}
	query.Query = ""
	handleInlineQuery(time.Now(), bot, db, query, previews)
	cached = (<-answers)[0]
	rich = cached["input_message_content"].(map[string]any)["rich_message"].(map[string]any)
	if !strings.Contains(rich["html"].(string), "<tg-slideshow>") || len(rich["media"].([]any)) != 2 || cached["photo_file_id"] != "thumbnail-2" || rich["media"].([]any)[0].(map[string]any)["media"].(map[string]any)["media"] != "video-id" || rich["media"].([]any)[1].(map[string]any)["media"].(map[string]any)["media"] != "photo-id" {
		t.Fatalf("cached slideshow result: %#v", cached)
	}
}

func readThumbnail(t *testing.T, res *http.Response) image.Image {
	t.Helper()
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumbnail: %s, type %s", res.Status, res.Header.Get("Content-Type"))
	}
	img, format, err := image.Decode(res.Body)
	if err != nil || format != "jpeg" {
		t.Fatalf("thumbnail format: %s, %v", format, err)
	}
	return img
}

func previewMediaBounds(img image.Image, source image.Point) image.Rectangle {
	height := math.Max(70, math.Min(400, 344*float64(source.Y)/float64(source.X)))
	scale := float64(img.Bounds().Dx()) / 384
	return image.Rect(int(math.Round(20*scale)), int(math.Round(32*scale)),
		int(math.Round(364*scale)), int(math.Round((32+height)*scale)))
}

func checkThumbnailEdges(t *testing.T, img image.Image, source image.Point) {
	t.Helper()
	r := previewMediaBounds(img, source)
	leftR, leftG, leftB, _ := img.At(r.Min.X+r.Dx()/24, r.Min.Y+r.Dy()/4).RGBA()
	rightR, rightG, rightB, _ := img.At(r.Max.X-r.Dx()/24, r.Min.Y+r.Dy()/4).RGBA()
	if leftR <= leftG || leftR <= leftB || rightB <= rightR || rightB <= rightG {
		t.Fatal("preview lost the artwork's side edges")
	}
	if float64(source.Y)/float64(source.X) <= 400.0/344 {
		topR, topG, topB, _ := img.At(r.Min.X+r.Dx()/4, r.Min.Y+r.Dy()/24).RGBA()
		bottomR, bottomG, bottomB, _ := img.At(r.Min.X+r.Dx()/4, r.Max.Y-r.Dy()/24).RGBA()
		if topR <= topB || topG <= topB || bottomB <= bottomR || bottomB <= bottomG {
			t.Fatal("preview lost the artwork's top or bottom edge")
		}

	}
}

func TestPixivThumbnailFlow(t *testing.T) {
	fixture, err := os.ReadFile("testdata/thumbnail-portrait.webp")
	if err != nil {
		t.Fatal(err)
	}
	var previews *thumbnails
	var downloads, metadata atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/thumbnail":
			previews.ServeHTTP(w, r)
		case "/bottoken/getMe":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case "/bottoken/sendPhoto":
			_ = r.ParseMultipartForm(8 << 20)
			file, _, err := r.FormFile("photo")
			if err != nil {
				t.Error(err)
			} else {
				img, format, err := image.Decode(file)
				_ = file.Close()
				if err != nil || format != "jpeg" {
					t.Errorf("Pixiv upload format %s, error %v", format, err)
				} else if img.Bounds().Dx() != 768 {
					t.Errorf("Pixiv upload dimensions: %v", img.Bounds().Size())
				}
			}
			if r.FormValue("chat_id") != "@cache" {
				t.Errorf("cache chat: %q", r.FormValue("chat_id"))
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"photo":[{"file_id":"pixiv-thumbnail"}]}}`)
		case "/bottoken/deleteMessage":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/auth/token":
			_, _ = fmt.Fprint(w, `{"response":{"access_token":"access","refresh_token":"refresh","expires_in":3600,"user":{}}}`)
		case "/v1/illust/detail":
			metadata.Add(1)
			servePixivThumbnailDetail(w, r)
		case "/p0", "/p1":
			downloads.Add(1)
			scene := artScene(image.Rect(0, 0, 400, 320), 0)
			x := int(r.URL.Path[2]-'0') * 200
			_ = png.Encode(w, scene.SubImage(image.Rect(x, 0, x+200, 320)))
		case "/cover.jpg":
			if r.Referer() != "https://www.pixiv.net/" {
				t.Error("missing Pixiv image referer")
			}
			downloads.Add(1)
			_, _ = w.Write(fixture)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	base := server.Client().Transport.(*http.Transport).Clone()
	base.TLSClientConfig.ServerName = "127.0.0.1"
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	oldClient, oldTransport := http.DefaultClient, http.DefaultTransport
	http.DefaultClient, http.DefaultTransport = &http.Client{}, base
	t.Cleanup(func() {
		http.DefaultClient.Transport.(*pixivTransport).pixiv.CloseIdleConnections()
		base.CloseIdleConnections()
		http.DefaultClient, http.DefaultTransport = oldClient, oldTransport
	})
	t.Setenv("PIXIV_ACCESS_TOKEN", "access")
	t.Setenv("PIXIV_REFRESH_TOKEN", "refresh")
	t.Setenv("PIXIV_TOKEN_DEADLINE", "3600")
	app, err := setupPixivClient()
	if err != nil {
		t.Fatal(err)
	}
	db := testArtworkDB(t)
	bot, err := tgbotapi.NewBotAPIWithClient("token", server.URL+"/bot%s/%s", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	previews, err = newThumbnails(server.URL, app, bot, db, "@cache")
	if err != nil {
		t.Fatal(err)
	}
	link := inlineLink("https://www.pixiv.net/en/artworks/123")
	thumbnailURL := previews.url(context.Background(), link, 0)
	photoURL := thumbnailURL + "&size=large"
	checkPixivPreviews(t, server.Client(), photoURL, thumbnailURL)
	awaitCachedThumbnail(t, db, "pixiv:123", 0)
	awaitCachedThumbnail(t, db, "pixiv:123", 1)
	if downloads.Load() != 1 || metadata.Load() != 1 {
		t.Fatalf("Pixiv metadata requests: %d, image downloads: %d", metadata.Load(), downloads.Load())
	}
	checkPixivMergedPreview(t, previews, &downloads)
}

func servePixivThumbnailDetail(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("illust_id") == "124" {
		_, _ = fmt.Fprint(w, `{"illust":{"id":124,"type":"illust","page_count":1,
            "image_urls":{"large":"https://i.pximg.net/cover.jpg"},
            "meta_pages":[{"image_urls":{"original":"https://i.pximg.net/cover.jpg","large":"https://i.pximg.net/p0"}},
            {"image_urls":{"original":"https://i.pximg.net/cover.jpg","large":"https://i.pximg.net/p1"}}]}}`)
		return
	}
	_, _ = fmt.Fprint(w, `{"illust":{"id":123,"type":"illust","page_count":12,
        "image_urls":{"medium":"https://i.pximg.net/medium.png","large":"https://i.pximg.net/cover.jpg"}}}`)
}

func checkPixivMergedPreview(t *testing.T, previews *thumbnails, downloads *atomic.Int32) {
	t.Helper()
	_, large, actual, err := previews.generate(inlineLink("https://www.pixiv.net/artworks/124"))
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(large))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 768 || actual != 1 || downloads.Load() != 3 {
		t.Fatalf("Pixiv merged preview: size %v, count %d, downloads %d", img.Bounds().Size(), actual, downloads.Load())
	}
}

func checkPixivPreviews(t *testing.T, client *http.Client, photoURL, thumbnailURL string) {
	t.Helper()
	res, err := client.Get(photoURL)
	if err != nil {
		t.Fatal(err)
	}
	large := readThumbnail(t, res)
	if large.Bounds().Dx() != 768 {
		t.Fatalf("portrait frame size: %v", large.Bounds().Size())
	}
	checkThumbnailEdges(t, large, image.Pt(1000, 1600))
	res, err = client.Get(thumbnailURL)
	if err != nil {
		t.Fatal(err)
	}
	small := readThumbnail(t, res)
	if max(small.Bounds().Dx(), small.Bounds().Dy()) != 384 {
		t.Fatalf("portrait thumbnail size: %v", small.Bounds().Size())
	}
	checkThumbnailEdges(t, small, image.Pt(1000, 1600))
}

func TestMergedThumbnailSources(t *testing.T) {
	server, downloads, uploads := mergedThumbnailServer(t)
	defer server.Close()

	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	db := testArtworkDB(t)
	previews := testPreviews(t, db, bot)
	target, _ := url.Parse(server.URL)
	previews.client = &http.Client{Transport: redirectTransport{target, http.DefaultTransport}}

	link := inlineLink("https://x.com/user/status/10")
	work := previews.warmup(context.Background(), link, 0)
	<-work.done
	if work.err != nil {
		t.Fatal(work.err)
	}
	img, _, err := image.Decode(bytes.NewReader(work.large))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 768 || work.actual != 2 || work.photoCount != 3 {
		t.Fatalf("joined preview: dimensions %v, count %d", img.Bounds().Size(), work.actual)
	}

	awaitCachedThumbnail(t, db, "x:10", 2)
	before := downloads.Load()
	id := previews.cached(link, 2)
	if id != "joined-preview" || downloads.Load() != before || uploads.Load() != 1 {
		t.Fatal("merged count did not reuse cached preview")
	}

	for _, tc := range []struct {
		id            string
		count, actual int
	}{
		{"11", 3, 3}, {"12", 3, 2}, {"14", 4, 3},
	} {
		link := inlineLink("https://x.com/user/status/" + tc.id)
		source, err := previews.source(link)
		if err != nil || len(source.media) != tc.count {
			t.Fatalf("%s: source count %d: %v", tc.id, len(source.media), err)
		}
		_, large, actual, err := previews.generate(link)
		if err != nil {
			t.Fatal(err)
		}
		img, _, err := image.Decode(bytes.NewReader(large))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds().Dx() != 768 || actual != tc.actual {
			t.Fatalf("%s: size %v count %d", tc.id, img.Bounds().Size(), actual)
		}
	}

	if _, _, _, err := previews.generate(inlineLink("https://x.com/user/status/13")); err == nil {
		t.Fatal("later failed download was ignored")
	}
}

func mergedThumbnailServer(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	scene := artScene(image.Rect(0, 0, 400, 320), 0)
	encode := func(img image.Image) []byte {
		var data bytes.Buffer
		if err := png.Encode(&data, img); err != nil {
			t.Fatal(err)
		}
		return data.Bytes()
	}
	panels := [][]byte{
		encode(scene.SubImage(image.Rect(0, 0, 200, 320))),
		encode(scene.SubImage(image.Rect(200, 0, 400, 320))),
		encode(artScene(image.Rect(0, 0, 200, 320), 2)),
	}

	var server *httptest.Server
	downloads, uploads := &atomic.Int32{}, &atomic.Int32{}
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottoken/getMe":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case "/bottoken/sendPhoto":
			file, _, err := r.FormFile("photo")
			if err != nil {
				t.Error(err)
			} else {
				img, _, err := image.Decode(file)
				_ = file.Close()
				if err != nil {
					t.Error(err)
				} else if img.Bounds().Dx() != 768 {
					t.Errorf("uploaded merged preview: %v", img.Bounds().Size())
				}
			}
			uploads.Add(1)
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"photo":[{"file_id":"joined-preview"}]}}`)
		case "/bottoken/deleteMessage":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/p0", "/p1", "/p2":
			downloads.Add(1)
			_, _ = w.Write(panels[int(r.URL.Path[2]-'0')])
		case "/user/status/10", "/user/status/11", "/user/status/12", "/user/status/13", "/user/status/14":
			photo := func(n int) map[string]string {
				return map[string]string{"type": "photo", "url": fmt.Sprintf("%s/p%d", server.URL, n)}
			}
			video := map[string]string{"type": "video", "thumbnail_url": server.URL + "/p2"}
			var items []map[string]string
			switch r.URL.Path {
			case "/user/status/10":
				items = []map[string]string{photo(0), photo(1), photo(2)}
			case "/user/status/11":
				items = []map[string]string{photo(0), {"type": "video"}, photo(1)}
			case "/user/status/12":
				items = []map[string]string{video, photo(0), photo(1)}
			case "/user/status/13":
				items = []map[string]string{photo(0), {"type": "photo", "url": server.URL + "/missing"}}
			case "/user/status/14":
				items = []map[string]string{photo(2), {"type": "video"}, photo(0), photo(1)}
			}
			response := map[string]any{
				"code": 200, "tweet": map[string]any{"media": map[string]any{"all": items}},
			}
			_ = json.NewEncoder(w).Encode(response)
		default:
			http.NotFound(w, r)
		}
	}))
	return server, downloads, uploads
}

func TestThumbnailAspectRatios(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   image.Point
		merged bool
	}{
		{"landscape", image.Pt(640, 400), false}, {"portrait", image.Pt(400, 640), false},
		{"merged-landscape", image.Pt(640, 400), true}, {"merged-portrait", image.Pt(400, 640), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := aspectPanels(t, tc.size, tc.merged)

			uploaded := make(chan []byte, 1)
			server := aspectServer(t, parts, uploaded)
			defer server.Close()

			bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
			if err != nil {
				t.Fatal(err)
			}
			db := testArtworkDB(t)
			previews := testPreviews(t, db, bot)
			target, _ := url.Parse(server.URL)
			previews.client = &http.Client{Transport: redirectTransport{target, http.DefaultTransport}}

			link := inlineLink("https://x.com/user/status/20")
			work := previews.warmup(context.Background(), link, 0)
			<-work.done
			if work.err != nil {
				t.Fatal(work.err)
			}
			if work.actual != 1 {
				t.Fatalf("post-merge count = %d", work.actual)
			}

			var upload []byte
			select {
			case upload = <-uploaded:
			case <-time.After(5 * time.Second):
				t.Fatal("upload timed out")
			}

			source, _, err := image.Decode(bytes.NewReader(aspectPanels(t, tc.size, false)[0]))
			if err != nil {
				t.Fatal(err)
			}
			checkAspectPreviews(t, source, [][]byte{work.data, work.large, upload})
			if !bytes.Equal(upload, work.large) {
				t.Error("cached upload differs from large preview")
			}

			awaitCachedThumbnail(t, db, "x:20", 1)
			if id := previews.cached(link, 1); id != "aspect" {
				t.Fatalf("post-merge cache alias = %q", id)
			}
			// A cached artwork can request a preview under its post-merge count before the upload is available.
			cachedWork := previews.start(context.Background(), link)
			<-cachedWork.done
			if cachedWork.err != nil {
				t.Fatal(cachedWork.err)
			}
			if !bytes.Equal(cachedWork.data, work.data) || !bytes.Equal(cachedWork.large, work.large) {
				t.Error("post-merge cache key changed preview")
			}
		})
	}
}

func aspectPanels(t *testing.T, size image.Point, merged bool) [][]byte {
	t.Helper()
	scene := artScene(image.Rectangle{Max: size}, 0)
	edge, _, err := image.Decode(bytes.NewReader(thumbnailFixture(t, size.X, size.Y)))
	if err != nil {
		t.Fatal(err)
	}
	for _, rect := range []image.Rectangle{
		image.Rect(0, 0, size.X/12, size.Y), image.Rect(size.X-size.X/12, 0, size.X, size.Y),
		image.Rect(0, 0, size.X, size.Y/12), image.Rect(0, size.Y-size.Y/12, size.X, size.Y),
	} {
		draw.Draw(scene, rect, edge, rect.Min, draw.Src)
	}
	var parts [][]byte
	rects := []image.Rectangle{scene.Bounds()}
	if merged {
		rects = []image.Rectangle{image.Rect(0, 0, size.X/2, size.Y), image.Rect(size.X/2, 0, size.X, size.Y)}
	}
	for _, rect := range rects {
		var b bytes.Buffer
		if err := png.Encode(&b, scene.SubImage(rect)); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, b.Bytes())
	}
	return parts
}

func aspectServer(t *testing.T, parts [][]byte, uploaded chan<- []byte) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bottoken/getMe":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case "/bottoken/sendPhoto":
			file, _, err := r.FormFile("photo")
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = file.Close() }()
			var b bytes.Buffer
			if _, err := b.ReadFrom(file); err != nil {
				t.Error(err)
				return
			}
			uploaded <- b.Bytes()
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"photo":[{"file_id":"aspect"}]}}`)
		case "/bottoken/deleteMessage":
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/user/status/20":
			items := make([]map[string]string, len(parts))
			for i := range parts {
				items[i] = map[string]string{"type": "photo", "url": fmt.Sprintf("%s/p%d", server.URL, i)}
			}
			response := map[string]any{"code": 200, "tweet": map[string]any{"media": map[string]any{"all": items}}}
			_ = json.NewEncoder(w).Encode(response)
		case "/p0", "/p1":
			_, _ = w.Write(parts[int(r.URL.Path[2]-'0')])
		default:
			http.NotFound(w, r)
		}
	}))
	return server
}

func checkAspectPreviews(t *testing.T, source image.Image, data [][]byte) {
	t.Helper()
	for _, data := range data {
		img, format, err := image.Decode(bytes.NewReader(data))
		if err != nil || format != "jpeg" {
			t.Fatalf("image: %s %v", format, err)
		}
		size := img.Bounds().Size()
		if longest := max(size.X, size.Y); longest != 384 && size.X != 768 {
			t.Errorf("unexpected dimensions %v", size)
		}
		checkThumbnailEdges(t, img, source.Bounds().Size())
		checkPreviewPanel(t, img, source)
	}
}

func TestPreviewDimensionsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE artwork (id TEXT PRIMARY KEY, url TEXT NOT NULL, author TEXT NOT NULL, text TEXT NOT NULL, caption TEXT NOT NULL, photos TEXT NOT NULL, media_types TEXT NOT NULL DEFAULT '[]');
	CREATE TABLE history (sequence INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL, artwork_id TEXT NOT NULL, UNIQUE(user_id, artwork_id));
	CREATE TABLE thumbnail_cache (artwork_id TEXT NOT NULL, media_count INTEGER NOT NULL, file_id TEXT NOT NULL, render_version INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (artwork_id, media_count));
	INSERT INTO artwork VALUES ('x:1','https://x.com/user/status/1','','','','["media"]','["photo"]');
	INSERT INTO history(user_id,artwork_id) VALUES (1,'x:1');
	INSERT INTO thumbnail_cache VALUES ('x:1',1,'existing',?)`, thumbnailRenderVersion)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := openArtworkDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	a, err := findArtwork(db, "x:1")
	if err != nil || a.PreviewWidth != 0 || a.PreviewHeight != 0 {
		t.Fatalf("migrated: %+v, %v", a, err)
	}
	if id, err := findThumbnail(db, "x:1", 1); err != nil || id != "existing" {
		t.Fatalf("cache: %q, %v", id, err)
	}

	if err := savePreviewDimensions(db, "x:1", 1280, 800); err != nil {
		t.Fatal(err)
	}
	if err := saveSelection(db, 1, *a); err != nil {
		t.Fatal(err)
	}
	a, err = findArtwork(db, "x:1")
	if err != nil || a.PreviewWidth != 1280 || a.PreviewHeight != 800 {
		t.Fatalf("upsert lost dimensions: %+v, %v", a, err)
	}
}

func TestThumbnailXQuotedMedia(t *testing.T) {
	cases := []struct {
		name, tweet string
		want        thumbnailMedia
	}{
		{"quote photo", `{"media":{"all":[]},"quote":{"media":{"all":[{"type":"photo","url":"https://media/quote","thumbnail_url":"https://media/preview"}]}}}`, thumbnailMedia{Type: "photo", URL: "https://media/quote", ThumbnailURL: "https://media/preview"}},
		{"quote video", `{"quote":{"media":{"all":[{"type":"video","url":"https://media/video","thumbnail_url":"https://media/preview"}]}}}`, thumbnailMedia{Type: "video", URL: "https://media/video", ThumbnailURL: "https://media/preview"}},
		{"outer", `{"media":{"all":[{"type":"photo","url":"https://media/outer"}]},"quote":{"media":{"all":[{"type":"photo","url":"https://media/quote"}]}}}`, thumbnailMedia{Type: "photo", URL: "https://media/outer"}},
		{"no media", `{}`, thumbnailMedia{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: xPostTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: 200, Status: "OK",
					Body:   io.NopCloser(strings.NewReader(`{"code":200,"tweet":` + tc.tweet + `}`)),
					Header: make(http.Header), Request: r,
				}, nil
			})}
			link, _ := url.Parse("https://x.com/user/status/123")
			source, err := (&thumbnails{client: client}).xSource(link)
			if tc.want.URL == "" {
				if err == nil {
					t.Fatal("expected missing preview error")
				}
				return
			}
			if err != nil || len(source.media) != 1 || source.media[0] != tc.want {
				t.Fatalf("source = %+v, error = %v", source, err)
			}
		})
	}
}

func TestExtremeThumbnailUploads(t *testing.T) {
	uploads := make(chan image.Image, 2)
	server := extremeThumbnailServer(t, uploads)
	defer server.Close()

	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	db, err := openArtworkDB(filepath.Join(t.TempDir(), "artwork.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	previews := testPreviews(t, db, bot)
	target, _ := url.Parse(server.URL)
	previews.client = &http.Client{Transport: redirectTransport{target, http.DefaultTransport}}
	previewServer := httptest.NewServer(previews)
	defer previewServer.Close()

	for _, tc := range []struct {
		id       string
		portrait bool
	}{
		{"1", true}, {"2", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			link, _ := url.Parse("https://x.com/user/status/" + tc.id)
			photo, ok := previews.newPhoto(context.Background(), link, false)
			if !ok {
				t.Fatalf("photo: %+v, ok=%v", photo, ok)
			}
			for i, address := range []string{photo.thumbnailURL, photo.photoURL} {
				res, err := http.Get(previewServer.URL + strings.TrimPrefix(address, "https://preview.example.com"))
				if err != nil {
					t.Fatal(err)
				}
				img := readThumbnail(t, res)
				size := img.Bounds().Size()
				if i == 0 && max(size.X, size.Y) != 384 || i == 1 && size != image.Pt(photo.width, photo.height) {
					t.Fatalf("preview dimensions %v, photo %+v", size, photo)
				}
				checkExtremeThumbnail(t, img, tc.portrait)
			}
			select {
			case img := <-uploads:
				if img.Bounds().Size() != image.Pt(photo.width, photo.height) {
					t.Fatalf("uploaded dimensions %v, photo %+v", img.Bounds().Size(), photo)
				}
				checkExtremeThumbnail(t, img, tc.portrait)
			case <-time.After(5 * time.Second):
				t.Fatal("upload did not start")
			}
			awaitCachedThumbnail(t, db, "x:"+tc.id, 0)
		})
	}

	link, _ := url.Parse("https://x.com/user/status/3")
	if photo, ok := previews.newPhoto(context.Background(), link, false); ok {
		t.Fatalf("text-only post returned photo: %+v", photo)
	}
}

func extremeThumbnailServer(t *testing.T, uploads chan<- image.Image) *httptest.Server {
	t.Helper()

	fixtures := map[string][]byte{
		"portrait":  thumbnailFixture(t, 40, 1200),
		"landscape": thumbnailFixture(t, 1200, 40),
	}

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
			file, _, err := r.FormFile("photo")
			if err != nil {
				t.Error(err)
				return
			}
			img, _, err := image.Decode(file)
			_ = file.Close()
			if err != nil {
				t.Error(err)
				return
			}
			uploads <- img
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"photo":[{"file_id":"cached"}]}}`)
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasPrefix(r.URL.Path, "/user/status/"):
			id := strings.TrimPrefix(r.URL.Path, "/user/status/")
			if id == "3" {
				_, _ = fmt.Fprint(w, `{"code":200,"tweet":{}}`)
				return
			}
			name := "portrait"
			if id == "2" {
				name = "landscape"
			}
			photo := map[string]any{"type": "photo", "url": server.URL + "/" + name}
			media := map[string]any{"photos": []any{photo}}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{"media": media}})
		default:
			_, _ = w.Write(fixtures[strings.TrimPrefix(r.URL.Path, "/")])
		}
	}))
	return server
}

func checkExtremeThumbnail(t *testing.T, img image.Image, portrait bool) {
	t.Helper()
	source := image.Pt(1200, 60)
	if portrait {
		source = image.Pt(60, 1200)
	}
	bounds := previewMediaBounds(img, source)
	r, g, b, _ := img.At(bounds.Min.X+bounds.Dx()/2, bounds.Min.Y+bounds.Dy()/2).RGBA()
	if g <= r || b <= r {
		t.Errorf("extreme image content missing from preview: %v", bounds)
	}
}
