package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type carouselTestResult struct {
	answer []map[string]any
	rich   struct {
		HTML  string `json:"html"`
		Media []struct {
			Media struct {
				Media string `json:"media"`
			} `json:"media"`
		} `json:"media"`
	}
	uploaded []string
	fetches  int
}

func carouselTestServer(t *testing.T) (*httptest.Server, *carouselTestResult) {
	t.Helper()
	landscape := thumbnailFixture(t, 480, 300)
	portrait := thumbnailFixture(t, 240, 560)

	result := &carouselTestResult{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"bot"}}`)
		case strings.HasPrefix(r.URL.Path, "/u/status/"):
			result.fetches++
			id := strings.TrimPrefix(r.URL.Path, "/u/status/")
			name := "A & <B>"
			if id == "3" {
				name = "C & D"
			}
			photos := []map[string]string{{"url": server.URL + "/image/" + id + "a"}}
			if id != "3" {
				photos = append(photos, map[string]string{"url": server.URL + "/image/" + id + "b"})
			}
			tweet := map[string]any{"author": map[string]string{"name": name}, "media": map[string]any{"photos": photos}}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "tweet": tweet})
		case r.URL.Path == "/image/1a":
			_, _ = w.Write(landscape)
		case strings.HasPrefix(r.URL.Path, "/image/"):
			_, _ = w.Write(portrait)
		case strings.HasSuffix(r.URL.Path, "/answerInlineQuery"):
			_ = r.ParseForm()
			if err := json.Unmarshal([]byte(r.FormValue("results")), &result.answer); err != nil {
				t.Error(err)
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/sendMediaGroup"):
			_ = r.ParseForm()
			var media []struct {
				Media string `json:"media"`
			}
			if err := json.Unmarshal([]byte(r.FormValue("media")), &media); err != nil {
				t.Error(err)
			}
			var messages []map[string]any
			for i, item := range media {
				result.uploaded = append(result.uploaded, item.Media)
				photo := []map[string]string{{"file_id": fmt.Sprintf("photo%d", i+1)}}
				messages = append(messages, map[string]any{"message_id": i + 1, "photo": photo})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": messages})
		case strings.HasSuffix(r.URL.Path, "/deleteMessages"), strings.HasSuffix(r.URL.Path, "/editMessageReplyMarkup"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			_ = r.ParseForm()
			if err := json.Unmarshal([]byte(r.FormValue("rich_message")), &result.rich); err != nil {
				t.Error(err)
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	return server, result
}

func TestInlineCarouselHTTP(t *testing.T) {
	db := testArtworkDB(t)
	server, result := carouselTestServer(t)

	target, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = redirectTransport{target, original}
	defer func() { http.DefaultTransport = original }()
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	previews := testPreviews(t, db, bot)

	query := &tgbotapi.InlineQuery{
		From: &tgbotapi.User{ID: 1}, ID: "query",
		Query: "look https://x.com/u/status/1 https://x.com/u/status/2 2 https://x.com/u/status/3",
	}
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if len(result.answer) != 1 || result.answer[0]["id"] != inlineCarouselResultID || result.fetches != 0 {
		t.Fatalf("answer=%v fetches=%d", result.answer, result.fetches)
	}

	queue := newMediaQueue(mediaLimits{concurrency: 1, queuePerUser: 20, perHour: 100, perDay: 600})
	chosen := &tgbotapi.ChosenInlineResult{
		From: query.From, Query: query.Query, ResultID: inlineCarouselResultID, InlineMessageID: "inline",
	}
	handleChosenInlineResult(time.Now(), bot, nil, db, chosen, "@cache", queue, previews)
	want := []string{
		server.URL + "/image/1a", server.URL + "/image/1b",
		server.URL + "/image/2b", server.URL + "/image/3a",
	}
	if !slices.Equal(result.uploaded, want) {
		t.Fatalf("uploaded %v want %v", result.uploaded, want)
	}
	caption := `<figcaption><a href="https://fxtwitter.com/u/status/1">A &amp; &lt;B&gt;</a>, ` +
		`<a href="https://fxtwitter.com/u/status/3">C &amp; D</a></figcaption>`
	if !strings.Contains(result.rich.HTML, "<tg-slideshow>") || !strings.Contains(result.rich.HTML, caption) || len(result.rich.Media) != 4 {
		t.Fatalf("rich=%+v", result.rich)
	}
	for i, media := range result.rich.Media {
		if media.Media.Media != fmt.Sprintf("photo%d", i+1) {
			t.Fatalf("media=%+v", result.rich.Media)
		}
	}

	handleInlineQuery(time.Now(), bot, db, query, previews)
	if len(result.answer) != 1 || !strings.HasPrefix(result.answer[0]["id"].(string), "carousel:") || result.answer[0]["photo_file_id"] != "photo1" || result.fetches != 3 {
		t.Fatalf("cached answer=%v fetches=%d", result.answer, result.fetches)
	}
	query.Query = ""
	handleInlineQuery(time.Now(), bot, db, query, previews)
	if len(result.answer) != 1 || !strings.HasPrefix(result.answer[0]["id"].(string), "carousel:") {
		t.Fatalf("history=%v", result.answer)
	}
}
