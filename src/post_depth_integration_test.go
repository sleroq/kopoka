package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestInlineXPostDepth(t *testing.T) {
	db := testArtworkDB(t)
	api := &postTextServer{t: t}
	server := httptest.NewServer(postDepthFixture(t, api))
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = redirectTransport{target, original}
	t.Cleanup(func() { http.DefaultTransport = original })
	bot, err := tgbotapi.NewBotAPIWithAPIEndpoint("token", server.URL+"/bot%s/%s")
	if err != nil {
		t.Fatal(err)
	}
	user := &tgbotapi.User{ID: 1}
	if err := toggleInstantInline(db, user.ID, "x"); err != nil {
		t.Fatal(err)
	}
	previews := testPreviews(t, db, bot)
	previews.client.Transport = http.DefaultTransport
	queue := newMediaQueue(mediaLimits{concurrency: 1, queuePerUser: 20, perHour: 100, perDay: 600})
	const address = "https://x.com/user/status/5"
	plain := inlineLink(address)
	translation := defaultTranslationSettings()
	if err := savePostImage(db, plain, "light", defaultTimezone, translation, "photo", "default-card", ""); err != nil {
		t.Fatal(err)
	}

	for _, depth := range []int{0, 1, 2} {
		t.Run(strconv.Itoa(depth), func(t *testing.T) {
			link := withPostDepth(plain, depth)
			query := address + " " + strconv.Itoa(depth)
			request, err := preparePostImageWithClient(previews.client, link, "light", defaultTimezone, translation)
			if err != nil {
				t.Fatal(err)
			}
			assertPostImageDepth(t, request, depth)

			handleInlineQuery(time.Now(), bot, db, &tgbotapi.InlineQuery{ID: "q", From: user, Query: query}, previews)
			imageID := postImageID(link, "light")
			assertUncachedPostViews(t, api.results, imageID)

			chosen := &tgbotapi.ChosenInlineResult{From: user, ResultID: inlinePostTextID, InlineMessageID: "inline", Query: query}
			handleChosenInlineResult(time.Now(), bot, nil, db, chosen, "@cache", queue, previews)
			markup := api.edits[len(api.edits)-1].Get("rich_message")
			assertPostTextDepth(t, markup, depth)

			file := "card-depth-" + strconv.Itoa(depth)
			if err := savePostImage(db, link, "light", defaultTimezone, translation, "photo", file, ""); err != nil {
				t.Fatal(err)
			}
			chosen.ResultID = imageID + ":cached"
			handleChosenInlineResult(time.Now(), bot, nil, db, chosen, "@cache", queue, previews)
			if media := api.edits[len(api.edits)-1].Get("media"); !strings.Contains(media, file) {
				t.Fatalf("wrong cached image: %s", media)
			}

			blocks, err := previews.postTextPreviewBlocks(context.Background(), link, translationSettings{})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.HasPrefix(blocks[0].Text, "Reply thread"); got != (depth > 0) {
				t.Fatalf("wrong preview context: %+v", blocks)
			}
		})
	}

	quoteOnly := "https://x.com/user/status/6 1"
	handleInlineQuery(time.Now(), bot, db, &tgbotapi.InlineQuery{ID: "q", From: user, Query: quoteOnly}, previews)
	for _, result := range api.results {
		if result["id"] == inlinePostTextID {
			return
		}
	}
	t.Fatalf("quote-only post lost depth views: %v", api.results)
}

func assertPostImageDepth(t *testing.T, request renderRequest, depth int) {
	t.Helper()
	if request.Post.Text != "Linked post" || len(request.ReplyChain) != depth || (request.Post.Quote != nil) != (depth >= 1) || (depth == 0 && request.HasMore) {
		t.Fatalf("incorrect image depth: %+v", request)
	}
	if depth >= 1 && (request.ReplyChain[depth-1].Quote != nil) != (depth >= 2) {
		t.Fatalf("incorrect depth for parent's quote: %+v", request.ReplyChain)
	}
}

func assertUncachedPostViews(t *testing.T, results []map[string]any, imageID string) {
	t.Helper()
	var ids []string
	for _, result := range results {
		id := result["id"].(string)
		if (!isPostTextResult(id) && !strings.HasPrefix(id, "post-image:")) || strings.HasSuffix(id, ":cached") {
			t.Fatalf("unexpected inline result %q", id)
		}
		ids = append(ids, id)
	}
	if !slices.Contains(ids, inlinePostTextID) || !slices.Contains(ids, inlineTranslatedPostTextID) || !slices.Contains(ids, imageID) {
		t.Fatalf("missing post views: %v", ids)
	}
}

func assertPostTextDepth(t *testing.T, markup string, depth int) {
	t.Helper()
	for body, minDepth := range map[string]int{
		"Linked post": 0, "Quoted post": 1, "Parent post": 1, "Reply thread": 1,
		"Grandparent post": 2, "Quoted by parent": 2,
	} {
		if strings.Contains(markup, body) != (depth >= minDepth) {
			t.Fatalf("unexpected post visibility for %q at depth %d: %s", body, depth, markup)
		}
	}
}

func postDepthFixture(t *testing.T, telegram http.Handler) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/status/") {
			telegram.ServeHTTP(w, r)
			return
		}
		if r.URL.RawQuery != "" {
			t.Errorf("unexpected upstream query: %s", r.URL)
		}
		var tweet string
		switch strings.TrimSuffix(r.URL.Path, "/en") {
		case "/user/status/5":
			tweet = `{"text":"Linked post","author":{"name":"Linked","screen_name":"user"},"replying_to_status":"4",
				"quote":{"text":"Quoted post","author":{"name":"Quoted","screen_name":"quote"}}}`
		case "/user/status/6":
			tweet = `{"text":"Link with quote only","author":{"name":"Linked","screen_name":"user"},
				"quote":{"text":"Quoted post","author":{"name":"Quoted","screen_name":"quote"}}}`
		case "/i/status/4":
			tweet = `{"text":"Parent post","author":{"name":"Parent","screen_name":"parent"},"replying_to_status":"3",
				"quote":{"text":"Quoted by parent","author":{"name":"Parent quote","screen_name":"parentquote"}}}`
		case "/i/status/3":
			tweet = `{"text":"Grandparent post","author":{"name":"Grandparent","screen_name":"grandparent"}}`
		default:
			t.Errorf("unexpected post request: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"code":200,"tweet":%s}`, tweet)
	})
}
