package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"

	"github.com/everpcpc/pixiv"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const inlineCarouselIDPrefix = "carousel:"

func resolveInlineCarousel(ctx context.Context, db *sql.DB, user int64, parts []inlineQueryPart) ([]*url.URL, string, error) {
	links := make([]*url.URL, 0, len(parts))
	addresses := make([]string, 0, len(parts))
	for _, part := range parts {
		original := *part.link
		link, explicit := inlineQuerySelection(&original, part.number)
		link, err := preferredInlineLink(ctx, db, user, link, explicit)
		if err != nil {
			return nil, "", err
		}
		links = append(links, link)
		addresses = append(addresses, link.String())
	}
	sum := sha256.Sum256([]byte(strings.Join(addresses, "\n")))
	return links, inlineCarouselIDPrefix + base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func inlineCarouselResult(ctx context.Context, db *sql.DB, user int64, parts []inlineQueryPart, previews *thumbnails) artworkQueryAnswer {
	links, id, err := resolveInlineCarousel(ctx, db, user, parts)
	if err != nil {
		log.Printf("loading photo preference: %v", err)
		return artworkQueryAnswer{results: inlinePreferenceFailure(), outcome: "preference_error"}
	}
	cached, err := findInlineArtwork(ctx, db, id)
	cache := "miss"
	if err != nil {
		log.Printf("loading cached carousel: %v", err)
		cache = "error"
	} else if cached != nil {
		return artworkQueryAnswer{[]any{cachedInlineResult(ctx, *cached, previews)}, "hit", "ok"}
	}
	photo, _ := previews.newPhoto(ctx, links[0], true)
	result := inlinePhoto(photo)
	result["id"], result["title"] = inlineCarouselResultID, "Artwork"
	result["input_message_content"] = map[string]any{"message_text": "Loading artwork…", "disable_web_page_preview": true}
	wait := map[string]any{"text": "Please wait…", "disabled": map[string]any{}}
	result["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{wait}}}
	return artworkQueryAnswer{[]any{result}, cache, "ok"}
}

func editInlineCarousel(ctx context.Context, bot *tgbotapi.BotAPI, app *pixiv.AppPixivAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, retry *inlineRetry) error {
	links, id, err := resolveInlineCarousel(ctx, db, chosen.From.ID, inlineQueryLinks(chosen.Query))
	if err != nil {
		return err
	}

	a := artwork{ID: id}
	downloading := inlineMediaProgress(bot, chosen.InlineMessageID, "Downloading")
	photos, err := collectCarouselPhotos(ctx, app, links, &a, downloading, retry)
	if err != nil {
		return err
	}

	uploading := inlineMediaProgress(bot, chosen.InlineMessageID, "Uploading")
	if err := cacheInlineArtworkMedia(bot, cacheChat, photos, &a, uploading, retry); err != nil {
		return err
	}
	payload, err := json.Marshal(slideshow(a))
	if err != nil {
		return fmt.Errorf("encoding inline carousel: %w", err)
	}
	params := tgbotapi.Params{
		"inline_message_id": chosen.InlineMessageID,
		"reply_markup":      `{"inline_keyboard":[]}`,
		"rich_message":      string(payload),
	}
	if err := editInlineMessage(bot, retry, "editMessageText", params); err != nil {
		return fmt.Errorf("editing inline carousel: %w", err)
	}
	if err := saveSelection(db, chosen.From.ID, a); err != nil {
		log.Printf("saving inline carousel: %v", err)
	}
	return nil
}

func collectCarouselPhotos(ctx context.Context, app *pixiv.AppPixivAPI, links []*url.URL, a *artwork, downloading func(done, total int), retry *inlineRetry) ([]any, error) {
	var photos []any
	var captions, authors []string
	seen := make(map[string]bool)
	if len(links) > 1 {
		downloading(0, len(links))
	}
	for i, link := range links {
		post := artwork{}
		var itemProgress func(done, total int)
		if len(links) == 1 {
			itemProgress = downloading
		}
		items, err := retryInline(retry, func() ([]any, error) {
			address := *link
			return fetchArtPhotos(ctx, app, &address, &post, "", itemProgress)
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", link, err)
		}
		if len(links) > 1 {
			downloading(i+1, len(links))
		}
		count := len(photos)
		for _, item := range items {
			if mediaBase(item).Type == "photo" {
				photos = append(photos, item)
			}
		}
		if len(photos) == count {
			return nil, fmt.Errorf("%s has no photos", link)
		}
		if len(photos) > inlineSlideshowLimit {
			return nil, fmt.Errorf("inline slideshow exceeds %d photos: %d", inlineSlideshowLimit, len(photos))
		}
		if !seen[post.Author] {
			caption := mediaBase(items[0]).Caption
			seen[post.Author] = true
			authors = append(authors, post.Author)
			captions = append(captions, strings.TrimSuffix(caption, "\n"))
		}
	}

	a.Author, a.Caption = strings.Join(authors, ", "), strings.Join(captions, ", ")
	return photos, nil
}
