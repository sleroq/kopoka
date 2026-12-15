package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestEarlyPreviewURLReturnAndAspectRatios(t *testing.T) {
	t.Setenv("KOPOKA_RENDERER", testPostImageRenderer(t))
	if !rendererUsesServer() {
		t.Fatal("real kopoka-render did not enable persistent server mode")
	}

	imgRelease := make(chan struct{})
	var releaseOnce sync.Once
	imgBytes := thumbnailFixture(t, 800, 1400)
	answers := make(chan []map[string]any, 4)

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot","username":"fast_bot"}}`)
		case strings.HasSuffix(r.URL.Path, "/answerInlineQuery"):
			_ = r.ParseForm()
			var res []map[string]any
			if err := json.Unmarshal([]byte(r.FormValue("results")), &res); err != nil {
				t.Error(err)
			}
			answers <- res
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasPrefix(r.URL.Path, "/user/status/500"):
			photo := map[string]any{
				"type": "photo", "url": server.URL + "/photo.png",
				"width": 800, "height": 1400,
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{
				"id": "500", "text": "Portrait art",
				"author": map[string]string{"name": "Artist", "screen_name": "user"},
				"media":  map[string]any{"all": []any{photo}, "photos": []any{photo}},
			}})
		case r.URL.Path == "/photo.png":
			<-imgRelease
			_, _ = w.Write(imgBytes)
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"), strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"photo":[{"file_id":"f1"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer releaseOnce.Do(func() { close(imgRelease) })

	target, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = redirectTransport{target, original}
	defer func() { http.DefaultTransport = original }()

	db := testArtworkDB(t)
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	previews := testPreviews(t, db, bot)
	previews.client = &http.Client{Transport: redirectTransport{target, original}}

	query := &tgbotapi.InlineQuery{ID: "q", From: &tgbotapi.User{ID: 1}, Query: "https://x.com/user/status/500"}
	done := make(chan struct{})
	go func() {
		handleInlineQuery(time.Now(), bot, db, query, previews)
		close(done)
	}()

	// Inline answer MUST return immediately after metadata while image downloads are still blocked.
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("inline query blocked waiting for image downloads/rendering")
	}

	results := <-answers
	if len(results) != 5 {
		t.Fatalf("expected 5 results (artwork, 2 post_image, 2 post_text), got %d: %v", len(results), results)
	}
	for _, r := range results {
		rawURL, _ := r["photo_url"].(string)
		if !strings.Contains(rawURL, "fb=1") {
			t.Fatalf("expected early fallback URL param on %s: %s", r["id"], rawURL)
		}
		w, _ := r["photo_width"].(float64)
		h, _ := r["photo_height"].(float64)
		if w != 768 || h <= w {
			t.Fatalf("expected portrait aspect ratio (768 x >768) for %s, got %vx%v", r["id"], w, h)
		}
	}

	// Unblock image downloads; every returned preview URL must now serve a rendered JPEG.
	releaseOnce.Do(func() { close(imgRelease) })
	verifyServedEarlyPreviews(t, previews, results)
}

func verifyServedEarlyPreviews(t *testing.T, previews *thumbnails, results []map[string]any) {
	t.Helper()
	for _, r := range results {
		u, err := url.Parse(r["photo_url"].(string))
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		previews.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned HTTP %d", u.Path, rec.Code)
		}
		img, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
		if err != nil || img.Bounds().Dx() != 768 {
			t.Fatalf("%s invalid JPEG %v: %v", u.Path, img.Bounds(), err)
		}
	}
}

func TestEarlyPreviewHTTPFallbackAndWorkerIsolation(t *testing.T) {
	t.Setenv("KOPOKA_RENDERER", testPostImageRenderer(t))
	uploadGate := make(chan struct{})
	var closeGate sync.Once
	var uploadsStarted atomic.Int32

	imgBytes := thumbnailFixture(t, 400, 300)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
			uploadsStarted.Add(1)
			<-uploadGate
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"photo":[{"file_id":"f"}]}}`)
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasPrefix(r.URL.Path, "/user/status/600"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{
				"author": map[string]string{"name": "A", "screen_name": "a"},
				"media":  map[string]any{"photos": []any{map[string]any{"type": "photo", "url": server.URL + "/broken"}}},
			}})
		case strings.HasPrefix(r.URL.Path, "/user/status/60"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{
				"author": map[string]string{"name": "A", "screen_name": "a"},
				"media":  map[string]any{"photos": []any{map[string]any{"type": "photo", "url": server.URL + "/ok.png", "width": 400, "height": 300}}},
			}})
		case r.URL.Path == "/ok.png":
			_, _ = w.Write(imgBytes)
		default:
			http.Error(w, "fail", http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	defer closeGate.Do(func() { close(uploadGate) })

	target, _ := url.Parse(server.URL)
	db := testArtworkDB(t)
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	previews := testPreviews(t, db, bot)
	previews.client = &http.Client{Transport: redirectTransport{target, http.DefaultTransport}}

	// Saturate all background cacheWorkers with blocked Telegram uploads.
	for i := 1; i <= 4; i++ {
		link := inlineLink(fmt.Sprintf("https://x.com/user/status/60%d", i))
		w := previews.warmup(context.Background(), link, 0)
		<-w.done
	}
	deadline := time.Now().Add(2 * time.Second)
	for uploadsStarted.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Interactive preview must complete immediately despite saturated cacheWorkers.
	interactive := previews.start(context.Background(), inlineLink("https://x.com/user/status/609"))
	select {
	case <-interactive.done:
		if interactive.err != nil {
			t.Fatalf("interactive preview failed: %v", interactive.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interactive preview starved by blocked cache uploads")
	}

	// Early URL with fb=1 must degrade to a valid placeholder JPEG (no-store) on render failure.
	for _, endpoint := range []string{
		"/thumbnail?url=" + url.QueryEscape("https://x.com/user/status/600") + "&fb=1",
		"/post-image-preview?url=" + url.QueryEscape("https://x.com/user/status/600") + "&theme=dark&tz=UTC&fb=1",
		"/post-text-preview?url=" + url.QueryEscape("https://x.com/user/status/600") + "&fb=1",
	} {
		rec := httptest.NewRecorder()
		previews.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: status=%d cache=%q", endpoint, rec.Code, rec.Header().Get("Cache-Control"))
		}
		if _, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil {
			t.Fatalf("%s invalid fallback image: %v", endpoint, err)
		}
	}
}

type cacheDeleteServer struct {
	server     *httptest.Server
	mu         sync.Mutex
	nextMsgID  int
	calls      []string
	failDelete atomic.Bool
	deleteDone chan struct{}
}

func newCacheDeleteServer(t *testing.T) *cacheDeleteServer {
	t.Helper()
	s := &cacheDeleteServer{deleteDone: make(chan struct{}, 4)}

	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
			s.mu.Lock()
			s.nextMsgID++
			id := s.nextMsgID
			s.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"photo":[{"file_id":"f%d"}]}}`, id, id)
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"), strings.HasSuffix(r.URL.Path, "/deleteMessages"):
			s.mu.Lock()
			if strings.HasSuffix(r.URL.Path, "/deleteMessages") {
				s.calls = append(s.calls, r.FormValue("message_ids"))
			} else {
				s.calls = append(s.calls, r.FormValue("message_id"))
			}
			s.mu.Unlock()
			if s.failDelete.Load() {
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":          false,
					"error_code":  429,
					"description": "Too Many Requests: retry after 30",
					"parameters":  map[string]int{"retry_after": 30},
				})
			} else {
				_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
			}
			s.deleteDone <- struct{}{}
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *cacheDeleteServer) deleteCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func TestBatchedAsyncCacheDeletes(t *testing.T) {
	prevDelay := cacheDeleteDelay
	cacheDeleteDelay = 30 * time.Millisecond
	t.Cleanup(func() { cacheDeleteDelay = prevDelay })

	mock := newCacheDeleteServer(t)
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", mock.server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}

	// Upload 4 photos in a burst; deletes must NOT happen immediately per pic.
	for i := range 4 {
		item := tgbotapi.NewInputMediaPhoto(tgbotapi.FileURL(fmt.Sprintf("https://example.com/%d.jpg", i)))
		if _, _, err := cacheInlineMedia(bot, "@cache", item); err != nil {
			t.Fatalf("upload %d: %v", i, err)
		}
	}
	if got := mock.deleteCalls(); len(got) != 0 {
		t.Fatalf("expected 0 immediate delete calls after burst, got %v", got)
	}

	// Debounce window fires once with all 4 IDs collapsed into a single deleteMessages call.
	select {
	case <-mock.deleteDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for batched delete")
	}
	if got := mock.deleteCalls(); len(got) != 1 || got[0] != "[1,2,3,4]" {
		t.Fatalf("delete calls = %v, want [[1,2,3,4]]", got)
	}

	// 429 failure on delete is best-effort: upload succeeds and delete is not retried.
	mock.failDelete.Store(true)
	item := tgbotapi.NewInputMediaPhoto(tgbotapi.FileURL("https://example.com/5.jpg"))
	if _, _, err := cacheInlineMedia(bot, "@cache", item); err != nil {
		t.Fatalf("upload 5: %v", err)
	}
	select {
	case <-mock.deleteDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for best-effort delete")
	}
	time.Sleep(80 * time.Millisecond)
	if got := mock.deleteCalls(); len(got) != 2 || got[1] != "5" {
		t.Fatalf("delete calls after 429 = %v, want no retries (2 calls total)", got)
	}
}

func TestInlineFallbackReturnsAllClickableOptions(t *testing.T) {
	prevBudget := inlinePreviewBudget
	inlinePreviewBudget = 200 * time.Millisecond
	t.Cleanup(func() { inlinePreviewBudget = prevBudget })

	release := make(chan struct{})
	var releaseOnce sync.Once
	answers := make(chan []map[string]any, 4)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case strings.HasSuffix(r.URL.Path, "/answerInlineQuery"):
			_ = r.ParseForm()
			var res []map[string]any
			if err := json.Unmarshal([]byte(r.FormValue("results")), &res); err != nil {
				t.Error(err)
			}
			answers <- res
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			<-release
			http.Error(w, "slow", http.StatusGatewayTimeout)
		}
	}))
	defer server.Close()
	defer releaseOnce.Do(func() { close(release) })

	target, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = redirectTransport{target, original}
	defer func() { http.DefaultTransport = original }()

	db := testArtworkDB(t)
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	previews := testPreviews(t, db, bot)
	previews.client = &http.Client{Transport: redirectTransport{target, original}}

	query := &tgbotapi.InlineQuery{ID: "q1", From: &tgbotapi.User{ID: 1}, Query: "https://x.com/user/status/700"}
	handleInlineQuery(time.Now(), bot, db, query, previews)
	results := <-answers
	if len(results) != 9 {
		t.Fatalf("fallback results = %d, want 9: %#v", len(results), results)
	}
	wantIDs := []string{
		inlineResultID, inlineMergedResultID, inlineBarsResultID,
		"post-image:light:700", "post-image:dark:700", "post-image:light-bars:700", "post-image:dark-bars:700",
		inlinePostTextID, inlineTranslatedPostTextID,
	}
	for i, want := range wantIDs {
		if results[i]["id"] != want {
			t.Fatalf("result[%d] = %v, want %s", i, results[i]["id"], want)
		}
	}

	explicit := &tgbotapi.InlineQuery{
		ID: "q2", From: &tgbotapi.User{ID: 1}, Query: "https://x.com/user/status/701 2",
	}
	handleInlineQuery(time.Now(), bot, db, explicit, previews)
	explicitResults := <-answers
	if len(explicitResults) != 1 || explicitResults[0]["id"] != inlineResultID {
		t.Fatalf("explicit fallback results = %#v, want single artwork", explicitResults)
	}
}

type photoURLFallbackMock struct {
	server           *httptest.Server
	mu               sync.Mutex
	urlRejects       int
	multipartUploads int
	albumRejects     int
	albumMultipart   int
	progress         []string
}

func newPhotoURLFallbackMock(t *testing.T) *photoURLFallbackMock {
	t.Helper()
	imgBytes := thumbnailFixture(t, 200, 150)
	m := &photoURLFallbackMock{}

	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case r.URL.Path == "/user/status/800":
			photos := []map[string]any{
				{"type": "photo", "url": m.server.URL + "/p1.jpg"},
				{"type": "photo", "url": m.server.URL + "/p2.jpg"},
				{"type": "photo", "url": m.server.URL + "/p3.jpg"},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": map[string]any{
				"id": "800", "text": "Gallery",
				"author": map[string]string{"name": "Artist", "screen_name": "user"},
				"media":  map[string]any{"all": photos, "photos": photos},
			}})
		case strings.HasPrefix(r.URL.Path, "/p") && strings.HasSuffix(r.URL.Path, ".jpg"):
			_, _ = w.Write(imgBytes)
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
			m.handleSendPhoto(w, r)
		case strings.HasSuffix(r.URL.Path, "/sendMediaGroup"):
			m.handleSendMediaGroup(w, r)
		case strings.HasSuffix(r.URL.Path, "/editMessageReplyMarkup"):
			_ = r.ParseForm()
			var markup struct {
				Keyboard [][]struct{ Text string } `json:"inline_keyboard"`
			}
			if err := json.Unmarshal([]byte(r.FormValue("reply_markup")), &markup); err == nil && len(markup.Keyboard) == 1 && len(markup.Keyboard[0]) == 1 {
				m.mu.Lock()
				m.progress = append(m.progress, markup.Keyboard[0][0].Text)
				m.mu.Unlock()
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/editMessageText"), strings.HasSuffix(r.URL.Path, "/deleteMessage"), strings.HasSuffix(r.URL.Path, "/deleteMessages"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *photoURLFallbackMock) handleSendPhoto(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		m.mu.Lock()
		m.multipartUploads++
		id := m.multipartUploads + 100
		m.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"photo":[{"file_id":"up-%d"}]}}`, id, id)
		return
	}
	_ = r.ParseForm()
	if strings.HasSuffix(r.FormValue("photo"), "/p2.jpg") {
		m.mu.Lock()
		m.urlRejects++
		m.mu.Unlock()
		_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)
		return
	}
	_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":10,"photo":[{"file_id":"url-ok"}]}}`)
}

func (m *photoURLFallbackMock) handleSendMediaGroup(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		m.mu.Lock()
		m.albumMultipart++
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"result": []map[string]any{
				{"message_id": 21, "photo": []map[string]string{{"file_id": "a1"}}},
				{"message_id": 22, "photo": []map[string]string{{"file_id": "a2"}}},
			},
		})
		return
	}
	m.mu.Lock()
	m.albumRejects++
	m.mu.Unlock()
	_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: failed to get HTTP URL content"}`)
}

func TestInlinePhotoURLFallbackAndProgress(t *testing.T) {
	mock := newPhotoURLFallbackMock(t)
	target, _ := url.Parse(mock.server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = redirectTransport{target, original}
	defer func() { http.DefaultTransport = original }()

	db := testArtworkDB(t)
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", mock.server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}

	chosen := &tgbotapi.ChosenInlineResult{
		From: &tgbotapi.User{ID: 1}, ResultID: inlinePostTextID,
		InlineMessageID: "inline-800", Query: "https://x.com/user/status/800",
	}
	link := inlineLink("https://x.com/user/status/800")
	if err := editInlinePostText(context.Background(), bot, db, chosen, "@cache", link, nil); err != nil {
		t.Fatalf("post text with rejected photo URL failed: %v", err)
	}
	mock.mu.Lock()
	urlRejects, multipartUploads := mock.urlRejects, mock.multipartUploads
	gotProgress := append([]string(nil), mock.progress...)
	mock.mu.Unlock()
	if urlRejects != 1 || multipartUploads != 1 {
		t.Fatalf("photo URL fallback: rejects=%d multipart=%d, want 1 and 1", urlRejects, multipartUploads)
	}
	if len(gotProgress) < 2 || gotProgress[0] != "Uploading ░░░░░░░░ 0/3" || gotProgress[len(gotProgress)-1] != "Uploading ████████ 3/3" {
		t.Fatalf("post text upload progress = %v, want start 0/3 and end 3/3", gotProgress)
	}

	album := []any{
		tgbotapi.NewInputMediaPhoto(tgbotapi.FileURL(mock.server.URL + "/p1.jpg")),
		tgbotapi.NewInputMediaPhoto(tgbotapi.FileURL(mock.server.URL + "/p2.jpg")),
	}
	ids, err := cacheInlinePhotoAlbum(bot, "@cache", album, nil)
	if err != nil || len(ids) != 2 {
		t.Fatalf("album URL fallback failed: ids=%v err=%v", ids, err)
	}
	mock.mu.Lock()
	albumRejects, albumMultipart := mock.albumRejects, mock.albumMultipart
	mock.mu.Unlock()
	if albumRejects != 1 || albumMultipart != 1 {
		t.Fatalf("album fallback: rejects=%d multipart=%d, want 1 and 1", albumRejects, albumMultipart)
	}
}
