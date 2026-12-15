package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/everpcpc/pixiv"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const inlineResultID = "artwork"
const inlineCarouselResultID = "artwork:carousel"
const inlineMergedResultID = "artwork:merged"
const inlineBarsResultID = "artwork:merged:bars"
const inlineFeedbackID = "feedback:"
const inlineSlideshowLimit = 50

func inlineFeedback(id, title, description, message string) map[string]any {
	return map[string]any{
		"type": "article", "id": inlineFeedbackID + id, "title": title, "description": description,
		"input_message_content": map[string]any{"message_text": message, "disable_web_page_preview": true},
	}
}

func inlinePreferenceFailure() []any {
	message := "Could not load preferences. Please try again."
	return []any{inlineFeedback("preferences", "Could not load preferences", "Please try again.", message)}
}

func inlineLink(text string) *url.URL {
	link, err := url.Parse(strings.TrimSpace(text))
	if err != nil || (link.Scheme != "https" && link.Scheme != "http") || !supportedLink(link) || link.User != nil {
		return nil
	}
	if path, ok := strings.CutSuffix(link.Path, "/"); ok {
		link.Path = path
		link.RawPath = ""
	}

	if link.Host == "pixiv.net" || link.Host == "www.pixiv.net" {
		if strings.HasPrefix(link.Path, "/en/artworks/") {
			link.Path = strings.TrimPrefix(link.Path, "/en")
			link.RawPath = ""
		}
		id, ok := strings.CutPrefix(link.Path, "/artworks/")
		n, err := strconv.ParseUint(id, 10, 64)
		if !ok || err != nil || n == 0 {
			return nil
		}
	} else {
		parts := strings.Split(strings.TrimPrefix(link.Path, "/"), "/")
		if kind, index := xMediaSelection(link); index > 0 {
			parts = parts[:3]
			link.Path = "/" + strings.Join(parts, "/") + "/" + kind + "/" + strconv.Itoa(index)
			link.RawPath = ""
		}
		if len(parts) != 3 || parts[0] == "" || parts[1] != "status" {
			return nil
		}
		id, err := strconv.ParseUint(parts[2], 10, 64)
		if err != nil || id == 0 {
			return nil
		}
	}

	photo, depth := 0, -1
	if link.Host == "pixiv.net" || link.Host == "www.pixiv.net" {
		photo, _ = strconv.Atoi(link.Query().Get("photo"))
	} else {
		depth = xPostDepth(link)
	}
	link.RawQuery = ""
	if photo > 0 {
		link.RawQuery = url.Values{"photo": {strconv.Itoa(photo)}}.Encode()
	}
	if depth >= 0 {
		link.RawQuery = url.Values{"depth": {strconv.Itoa(depth)}}.Encode()
	}
	link.Fragment = ""
	return link
}

func inlineQueryLink(query string) *url.URL {
	link, _ := inlineQuerySelection(inlineQueryParts(query))
	return link
}

type inlineQueryPart struct {
	link   *url.URL
	number int
}

func inlineQueryParts(query string) (*url.URL, int) {
	parts := inlineQueryLinks(query)
	if len(parts) == 0 {
		return nil, -1
	}
	return parts[0].link, parts[0].number
}

func inlineQueryLinks(query string) []inlineQueryPart {
	var parts []inlineQueryPart
	words := strings.Fields(query)
	for i, word := range words {
		link := inlineLink(word)
		if link == nil {
			continue
		}
		if link.Host == "pixiv.net" || link.Host == "www.pixiv.net" {
			link.RawQuery = ""
		}
		number := -1
		if i+1 < len(words) && strings.Trim(words[i+1], "0123456789") == "" {
			if n, err := strconv.Atoi(words[i+1]); err == nil {
				number = n
			}
		}
		parts = append(parts, inlineQueryPart{link, number})
	}
	return parts
}

func inlineQuerySelection(link *url.URL, n int) (*url.URL, bool) {
	if link == nil || n <= 0 {
		return link, false
	}
	if xLinkHosts[strings.ToLower(link.Host)] {
		link = xPostLink(link)
		link.Path += "/media/" + strconv.Itoa(n)
	} else {
		link.RawQuery = url.Values{"photo": {strconv.Itoa(n)}}.Encode()
	}
	return link, true
}

func preferredInlineLink(ctx context.Context, db *sql.DB, user int64, link *url.URL, explicit bool) (*url.URL, error) {
	if link == nil || explicit || xLinkHosts[strings.ToLower(link.Host)] && xPostDepth(link) >= 0 {
		return link, nil
	}
	_, span := startInlineSpan(ctx, "sqlite.photo_preference")
	defer span.End()
	link, err := preferredPhotoLink(db, user, link)
	inlineSpanError(span, err)
	return link, err
}

func inlinePhoto(photo previewPhoto) map[string]any {
	result := map[string]any{"type": "photo"}
	if photo.fileID != "" {
		result["photo_file_id"] = photo.fileID
	} else {
		result["photo_url"], result["thumbnail_url"] = photo.photoURL, photo.thumbnailURL
		result["photo_width"], result["photo_height"] = photo.width, photo.height
	}
	return result
}

func cachedInlineResult(ctx context.Context, a artwork, previews *thumbnails) map[string]any {
	var photo previewPhoto
	if strings.HasPrefix(a.ID, inlineCarouselIDPrefix) {
		photo = previewPhoto{fileID: a.Photos[0]}
	} else {
		photo = previews.savedPhoto(ctx, a)
	}
	result := inlinePhoto(photo)
	result["id"], result["title"], result["description"] = a.ID, a.Author, a.Text
	if len(a.Photos) == 1 && (strings.HasSuffix(a.ID, ":merged") || strings.HasSuffix(a.ID, ":merged:bars")) {
		result["id"] = a.ID + ":preview"
		result["input_message_content"] = map[string]any{
			"message_text": "Loading merged artwork…", "disable_web_page_preview": true,
		}
		wait := map[string]any{"text": "Please wait…", "disabled": map[string]any{}}
		result["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{wait}}}
	} else {
		result["input_message_content"] = map[string]any{"rich_message": richArtwork(a)}
	}
	return result
}

func mediaType(a artwork, i int) string {
	if len(a.Types) == 0 {
		return "photo"
	}
	return a.Types[i]
}

func richArtwork(a artwork) map[string]any {
	if len(a.Photos) > 1 {
		return slideshow(a)
	}
	kind := mediaType(a, 0)
	if kind == "animation" {
		address := a.URL
		if link := inlineLink(a.URL); link != nil && pixivPhotoIndex(link) > 0 {
			link.RawQuery = ""
			address = link.String()
		}
		return map[string]any{"blocks": []any{map[string]any{
			"type": "animation", "animation": map[string]any{"type": "animation", "media": a.Photos[0]},
			"caption": map[string]any{"text": []any{map[string]any{"type": "url", "text": a.Author, "url": address}}},
		}}}
	}
	media := []any{map[string]any{"id": "0", "media": map[string]any{"type": kind, "media": a.Photos[0]}}}
	markup := `<img src="tg://photo?id=0"/>`
	if kind == "video" {
		markup = `<video src="tg://video?id=0"></video>`
	}
	html := fmt.Sprintf("<figure>%s<figcaption>%s</figcaption></figure>", markup, strings.TrimSuffix(a.Caption, "\n"))
	return map[string]any{"html": html, "media": media}
}

func slideshow(a artwork) map[string]any {
	var markup strings.Builder
	markup.WriteString("<tg-slideshow>")
	media := make([]any, 0, len(a.Photos))
	for i, id := range a.Photos {
		key := strconv.Itoa(i)
		kind := mediaType(a, i)
		if kind == "video" {
			fmt.Fprintf(&markup, `<video src="tg://video?id=%s"></video>`, key)
		} else {
			fmt.Fprintf(&markup, `<img src="tg://photo?id=%s"/>`, key)
		}
		media = append(media, map[string]any{"id": key, "media": map[string]any{"type": kind, "media": id}})
	}
	fmt.Fprintf(&markup, "<figcaption>%s</figcaption></tg-slideshow>", strings.TrimSuffix(a.Caption, "\n"))
	return map[string]any{"html": markup.String(), "media": media}
}

func inlineHistory(ctx context.Context, db *sql.DB, query *tgbotapi.InlineQuery, source string, previews *thumbnails) ([]any, string) {
	offset, err := strconv.Atoi(query.Offset)
	if err != nil || offset < 0 {
		offset = 0
	}
	history, err := loadInlineHistory(ctx, db, query.From.ID, offset, source)
	if err != nil {
		log.Printf("loading inline history: %v", err)
	}
	nextOffset := ""
	if len(history) > 50 {
		history = history[:50]
		nextOffset = strconv.Itoa(offset + 50)
	}
	results := []any{}
	for _, a := range history {
		results = append(results, cachedInlineResult(ctx, a, previews))
	}
	return results, nextOffset
}

func historyFilters(query string) (source string, invert, ok bool) {
	for word := range strings.FieldsSeq(query) {
		switch {
		case word == "." && !invert:
			invert = true
		case word == "x" && source == "":
			source = "x"
		case word == "p" && source == "":
			source = "pixiv"
		default:
			return "", false, false
		}
	}
	return source, invert, true
}

func inlineHistoryView(ctx context.Context, db *sql.DB, query *tgbotapi.InlineQuery, source string, invert bool, previews *thumbnails) ([]any, string) {
	_, span := startInlineSpan(ctx, "sqlite.history_view_preference")
	pictures, err := pictureHistoryEnabled(db, query.From.ID)
	inlineSpanError(span, err)
	span.End()
	if err != nil {
		log.Printf("loading history view: %v", err)
		return inlinePreferenceFailure(), ""
	}
	if invert {
		pictures = !pictures
	}
	if pictures {
		return inlinePictureHistory(ctx, db, query, source)
	}
	return inlineHistory(ctx, db, query, source, previews)
}

func loadInlineHistory(ctx context.Context, db *sql.DB, user int64, offset int, source string) ([]artwork, error) {
	_, span := startInlineSpan(ctx, "sqlite.artwork_history")
	defer span.End()
	history, err := artworkHistory(db, user, offset, source)
	inlineSpanError(span, err)
	return history, err
}

func inlinePictureHistory(ctx context.Context, db *sql.DB, query *tgbotapi.InlineQuery, source string) ([]any, string) {
	postOffset, mediaIndex := 0, 0
	if post, media, ok := strings.Cut(query.Offset, ":"); ok {
		p, pErr := strconv.Atoi(post)
		m, mErr := strconv.Atoi(media)
		if pErr == nil && mErr == nil && p >= 0 && m >= 0 {
			postOffset, mediaIndex = p, m
		}
	}

	history, err := loadInlineHistory(ctx, db, query.From.ID, postOffset, source)
	if err != nil {
		log.Printf("loading inline history: %v", err)
	}

	results := []any{}
	for post, a := range history {
		start := 0
		if post == 0 {
			start = mediaIndex
		}
		for i := start; i < len(a.Photos); i++ {
			if len(results) == 50 {
				return results, fmt.Sprintf("%d:%d", postOffset+post, i)
			}
			result := cachedPictureResult(a, i)
			results = append(results, result)
		}
	}
	return results, ""
}

func cachedPictureResult(a artwork, i int) map[string]any {
	kind := mediaType(a, i)
	result := map[string]any{"id": a.ID + ":item:" + strconv.Itoa(i), "title": a.Author, "description": a.Text}
	switch kind {
	case "video":
		result["type"], result["video_file_id"] = "video", a.Photos[i]
	case "animation":
		result["type"], result["mpeg4_file_id"] = "mpeg4_gif", a.Photos[i]
	default:
		result["type"], result["photo_file_id"] = "photo", a.Photos[i]
	}
	if kind == "photo" {
		result["caption"], result["parse_mode"] = strings.TrimSuffix(a.Caption, "\n"), "HTML"
	} else {
		aItem := a
		aItem.Photos, aItem.Types = []string{a.Photos[i]}, []string{kind}
		result["input_message_content"] = map[string]any{"rich_message": richArtwork(aItem)}
	}
	return result
}

type artworkQueryResult struct {
	result map[string]any
	cache  string
}

func inlineArtworkResult(ctx context.Context, db *sql.DB, link *url.URL, previews *thumbnails, instant bool) artworkQueryResult {
	ctx, span := startInlineSpan(ctx, "inline.variant.artwork")
	defer span.End()
	a, err := findInlineArtwork(ctx, db, artworkID(link))
	cache := "miss"
	if err != nil {
		log.Printf("loading cached artwork: %v", err)
		cache = "error"
	}
	if a != nil {
		return artworkQueryResult{cachedInlineResult(ctx, *a, previews), "hit"}
	}

	photo, ok := previews.newPhoto(ctx, link, instant)
	if !ok {
		return artworkQueryResult{cache: cache}
	}
	result := inlinePhoto(photo)
	result["id"], result["title"] = inlineResultID, "Artwork"
	result["input_message_content"] = map[string]any{
		"message_text": "Loading artwork…", "disable_web_page_preview": true,
		"entities": []any{map[string]any{"type": "text_link", "offset": 0, "length": 16, "url": link.String()}},
	}
	wait := map[string]any{"text": "Please wait…", "disabled": map[string]any{}}
	result["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{wait}}}
	return artworkQueryResult{result, cache}
}

func inlineMergedPhotoResult(link *url.URL, photo previewPhoto, bars bool) map[string]any {
	result := inlinePhoto(photo)
	result["id"], result["title"] = inlineMergedResultID, "Merged"
	if bars {
		result["id"], result["title"] = inlineBarsResultID, "Merged with bars"
	}
	result["input_message_content"] = map[string]any{
		"message_text": "Loading merged artwork…", "disable_web_page_preview": true,
		"entities": []any{map[string]any{"type": "text_link", "offset": 0, "length": 23, "url": link.String()}},
	}
	wait := map[string]any{"text": "Please wait…", "disabled": map[string]any{}}
	result["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{wait}}}
	return result
}

func inlineMergedResult(ctx context.Context, link *url.URL, previews *thumbnails, instant bool, bars bool) map[string]any {
	ctx, span := startInlineSpan(ctx, "inline.variant.merged", attribute.Bool("preview.bars", bars))
	defer span.End()
	photo, ok := previews.mergedPhotoVariant(ctx, link, instant, bars)
	if !ok {
		return nil
	}
	return inlineMergedPhotoResult(link, photo, bars)
}

func inlineMergedFallbackResult(link *url.URL, previews *thumbnails, bars bool) map[string]any {
	photo, ok := previews.mergedFallbackPhoto(link, bars)
	if !ok {
		return nil
	}
	return inlineMergedPhotoResult(link, photo, bars)
}

type artworkQueryAnswer struct {
	results []any
	cache   string
	outcome string
}

func inlineArtworkResults(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails, explicit bool) artworkQueryAnswer {
	return inlineArtworkResultsWithin(ctx, db, user, link, previews, explicit, inlinePreviewBudget)
}

func inlineArtworkResultsWithin(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails, explicit bool, budget time.Duration) artworkQueryAnswer {
	ctx, span := startInlineSpan(ctx, "inline.preview_wait")
	defer span.End()
	// Give per-variant waits a soft deadline slightly inside the overall budget so
	// ready previews are returned (and stragglers degrade to early URLs) instead of
	// discarding everything on timeout.
	softBudget := budget - 150*time.Millisecond
	if softBudget <= 0 {
		softBudget = budget
	}
	softCtx, cancel := context.WithTimeout(ctx, softBudget)
	defer cancel()
	results := make(chan artworkQueryAnswer, 1)
	go func() { results <- previewArtworkResults(softCtx, db, user, link, previews, explicit) }()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case ready := <-results:
		return ready
	case <-timer.C:
		span.AddEvent("preview_budget_exceeded")
		if xPostDepth(link) >= 0 {
			return inlinePostViewsFallback(ctx, db, user, link, previews)
		}
		return inlineArtworkFallback(ctx, db, user, link, previews, explicit)
	}
}

func inlinePostViewsFallback(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails) artworkQueryAnswer {
	results := inlinePostViews(ctx, db, user, link, previews, true, true)
	return artworkQueryAnswer{results: results, outcome: "fallback"}
}

func inlinePostViews(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails, instant, placeholdersOnly bool) []any {
	var earlyPost *fxRichPost
	var allowEarly bool
	if !instant {
		meta := previews.start(ctx, xPostLink(link))
		select {
		case <-meta.sourceDone:
			earlyPost = meta.source.post
			allowEarly = meta.sourceOK && meta.source.hasDimensions()
		default:
		}
	}
	original := make(chan map[string]any, 1)
	go func() {
		original <- inlinePostTextResult(ctx, link, previews, translationSettings{}, instant, earlyPost, allowEarly)
	}()
	translation, err := loadTranslationSettings(db, user)
	if err != nil {
		log.Printf("loading post translation: %v", err)
		return []any{<-original}
	}
	translated := make(chan map[string]any, 1)
	go func() {
		if earlyPost != nil && !previews.xPosts.offersTranslation(link, translation) {
			translated <- nil
			return
		}
		translated <- inlinePostTextResult(ctx, link, previews, translation, instant, earlyPost, allowEarly)
	}()
	results := postImageOptions(ctx, db, user, link, previews, translation, instant, placeholdersOnly)
	results = append(results, <-original)
	if option := <-translated; option != nil && previews.xPosts.offersTranslation(link, translation) {
		results = append(results, option)
	}
	return results
}

func inlineArtworkFallback(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails, explicit bool) artworkQueryAnswer {
	ctx = context.WithoutCancel(ctx)
	art := inlineArtworkResult(ctx, db, link, previews, true)
	var results []any
	if art.result != nil {
		results = append(results, art.result)
	}
	if explicit {
		return artworkQueryAnswer{results, art.cache, "fallback"}
	}
	if result := inlineMergedFallbackResult(link, previews, false); result != nil {
		results = append(results, result)
	}
	if result := inlineMergedFallbackResult(link, previews, true); result != nil {
		results = append(results, result)
	}
	if xLinkHosts[strings.ToLower(link.Host)] {
		results = append(results, inlinePostViews(ctx, db, user, link, previews, true, true)...)
	}
	return artworkQueryAnswer{results, art.cache, "fallback"}
}

func previewArtworkResults(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails, explicit bool) artworkQueryAnswer {
	ctx, span := startInlineSpan(ctx, "inline.build_artwork_results")
	defer span.End()
	_, preferences := startInlineSpan(ctx, "sqlite.instant_inline_settings")
	settings, err := loadInstantInlineSettings(db, user)
	inlineSpanError(preferences, err)
	preferences.End()
	instant := settings.X

	if link.Host == "pixiv.net" || link.Host == "www.pixiv.net" {
		instant = settings.Pixiv
	}
	if err != nil {
		log.Printf("loading instant inline settings: %v", err)
		return artworkQueryAnswer{results: inlinePreferenceFailure(), outcome: "preference_error"}
	}
	span.SetAttributes(attribute.Bool("inline.instant", instant), attribute.Bool("inline.explicit_media", explicit))
	if xLinkHosts[strings.ToLower(link.Host)] && xPostDepth(link) >= 0 {
		return artworkQueryAnswer{results: inlinePostViews(ctx, db, user, link, previews, instant, false), outcome: "ok"}
	}
	if !instant {
		if err := inlinePreviewSource(ctx, db, link, previews); err != nil {
			if errors.Is(err, errXPostNotFound) {
				title, detail := "Post not found (404)", "Check the link and try again."
				feedback := inlineFeedback("source", title, detail, title+". "+detail+"\n\n"+link.String())
				return artworkQueryAnswer{[]any{feedback}, "miss", "not_found"}
			}
			return inlineArtworkFallback(ctx, db, user, link, previews, explicit)
		}
	}
	if explicit {
		result := inlineArtworkResult(ctx, db, link, previews, instant)
		if result.result != nil {
			return artworkQueryAnswer{[]any{result.result}, result.cache, "ok"}
		}
		return artworkQueryAnswer{cache: result.cache, outcome: "empty"}
	}
	normal := make(chan artworkQueryResult, 1)
	merged := make(chan map[string]any, 1)
	bars := make(chan map[string]any, 1)
	go func() { normal <- inlineArtworkResult(ctx, db, link, previews, instant) }()
	go func() { merged <- inlineMergedResult(ctx, link, previews, instant, false) }()
	go func() { bars <- inlineMergedResult(ctx, link, previews, instant, true) }()

	var postViews []any
	if xLinkHosts[strings.ToLower(link.Host)] {
		postViews = inlinePostViews(ctx, db, user, link, previews, instant, false)
	}

	var results []any
	art := <-normal
	if art.result != nil {
		results = append(results, art.result)
	}
	if result := <-merged; result != nil {
		results = append(results, result)
	}
	if result := <-bars; result != nil {
		results = append(results, result)
	}
	results = append(results, postViews...)
	return artworkQueryAnswer{results, art.cache, "ok"}
}

func findInlineArtwork(ctx context.Context, db *sql.DB, id string) (*artwork, error) {
	_, span := startInlineSpan(ctx, "sqlite.artwork_lookup")
	defer span.End()
	a, err := findArtwork(db, id)
	span.SetAttributes(attribute.Bool("cache.hit", a != nil))
	inlineSpanError(span, err)
	return a, err
}

func inlinePreviewSource(ctx context.Context, db *sql.DB, link *url.URL, previews *thumbnails) error {
	cached, err := findInlineArtwork(ctx, db, artworkID(link))
	if err != nil {
		log.Printf("loading cached artwork: %v", err)
	}
	if cached != nil {
		return nil
	}
	ctx, span := startInlineSpan(ctx, "preview.wait_source")
	defer span.End()
	work := previews.warmup(ctx, link, 0)
	span.AddLink(trace.Link{SpanContext: work.spanContext})
	select {
	case <-work.sourceDone:
		if errors.Is(work.sourceErr, errNoXMedia) {
			return nil
		}
		inlineSpanError(span, work.sourceErr)
		return work.sourceErr
	case <-ctx.Done():
		inlineSpanError(span, context.DeadlineExceeded)
		return context.DeadlineExceeded
	case <-time.After(inlinePreviewBudget):
		inlineSpanError(span, context.DeadlineExceeded)
		return context.DeadlineExceeded
	}
}

func inlinePostDepthLink(ctx context.Context, link *url.URL, number int, previews *thumbnails) *url.URL {
	if number < 0 {
		return nil
	}
	if _, media := xMediaSelection(link); media > 0 {
		return nil
	}
	if number == 0 {
		return withPostDepth(link, 0)
	}

	work := previews.start(ctx, xPostLink(link))
	timer := time.NewTimer(inlinePreviewBudget)
	defer timer.Stop()
	select {
	case <-work.sourceDone:
		if work.hasContext {
			return withPostDepth(link, number)
		}
	case <-timer.C:
	}
	return nil
}

type inlineQueryReport struct {
	route, cache, outcome string
}

func inlineQueryResults(ctx context.Context, db *sql.DB, query *tgbotapi.InlineQuery, previews *thumbnails, report *inlineQueryReport) ([]any, string) {
	ctx, span := startInlineSpan(ctx, "inline.build_results")
	defer span.End()

	if family, filter, ok := themeQuery(query.Query); ok {
		report.route = "theme"
		return themeResults(db, query.From.ID, family, filter, previews), ""
	}
	if mode, filter, ok := translationQuery(query.Query); ok {
		report.route = "translation"
		return translationResults(db, query, mode, filter)
	}
	if _, ok := timezoneQuery(query.Query); ok {
		report.route = "timezone"
		return timezoneResults(query)
	}
	if source, invert, ok := historyFilters(query.Query); ok {
		report.route = "history"
		return inlineHistoryView(ctx, db, query, source, invert, previews)
	}
	parts := inlineQueryLinks(query.Query)
	if len(parts) > 1 {
		report.route = "carousel"
		answer := inlineCarouselResult(ctx, db, query.From.ID, parts, previews)
		report.cache, report.outcome = answer.cache, answer.outcome
		return answer.results, ""
	}
	if len(parts) == 1 {
		return inlineSinglePostResults(ctx, db, query.From.ID, parts[0], previews, report), ""
	}
	report.route = "guide"
	guide := "Search guide\n\n" +
		"• Paste an X or Pixiv post link to choose a view.\n" +
		"• Add a number after the link to select a media item or page, or reply/quote depth for X posts with context.\n" +
		"• Leave the query empty for history; use x or p to filter, and . to switch history view.\n" +
		"• Use theme light or theme dark to choose a post image theme.\n" +
		"• Use language target or language ignore to search languages.\n" +
		"• Use tz to search time zones. Use /settings for more options."
	return []any{inlineFeedback("guide", "Query not understood", "Select for a usage guide.", guide)}, ""
}

func inlineSinglePostResults(ctx context.Context, db *sql.DB, user int64, part inlineQueryPart, previews *thumbnails, report *inlineQueryReport) []any {
	deadline := time.Now().Add(inlinePreviewBudget)
	original, number := part.link, part.number
	link, explicit := inlineQuerySelection(original, number)
	report.route = "pixiv"
	if xLinkHosts[strings.ToLower(original.Host)] {
		report.route = "x"
		if depthLink := inlinePostDepthLink(ctx, original, number, previews); depthLink != nil {
			link, explicit = depthLink, false
		}
	}
	link, err := preferredInlineLink(ctx, db, user, link, explicit)
	if err != nil {
		log.Printf("loading photo preference: %v", err)
		report.outcome = "preference_error"
		return inlinePreferenceFailure()
	}
	answer := inlineArtworkResultsWithin(ctx, db, user, link, previews, explicit, time.Until(deadline))
	if answer.cache != "" {
		report.cache = answer.cache
	}
	report.outcome = answer.outcome
	return answer.results
}

func handleInlineQuery(received time.Time, bot *tgbotapi.BotAPI, db *sql.DB, query *tgbotapi.InlineQuery, previews *thumbnails) {
	until := time.Now().Add(inlineAnswerBudget)
	ctx, span := startInlineRoot(context.Background(), "inline.query", received)
	inlineDispatch(ctx, received)

	report := inlineQueryReport{cache: "n/a", outcome: "ok"}
	defer func() {
		span.SetAttributes(
			attribute.String("inline.route", report.route),
			attribute.String("inline.cache", report.cache),
			attribute.String("inline.outcome", report.outcome),
		)
		span.End()
		recordInlineLatency(ctx, received, "query", report.route, report.cache, report.outcome)
	}()

	results, nextOffset := inlineQueryResults(ctx, db, query, previews, &report)
	span.SetAttributes(
		attribute.Int("inline.result_count", len(results)),
		attribute.Bool("inline.has_next_page", nextOffset != ""),
	)
	_, encoding := startInlineSpan(ctx, "inline.encode_results")
	encoded, err := json.Marshal(results)
	inlineSpanError(encoding, err)
	encoding.End()
	if err != nil {
		report.outcome = "encode_error"
		inlineSpanError(span, err)
		log.Printf("encoding inline results: %v", err)
		return
	}
	params := tgbotapi.Params{
		"inline_query_id": query.ID, "results": string(encoded), "cache_time": "0",
		"is_personal": "true", "next_offset": nextOffset,
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	ctx, answer := startInlineSpan(ctx, "inline.answer")
	defer answer.End()
	bot = telegramWithContext(bot, ctx)
	if _, err := retryInline(&inlineRetry{until: until, span: answer}, func() (*tgbotapi.APIResponse, error) {
		return bot.MakeRequest("answerInlineQuery", params)
	}); err != nil {
		report.outcome = "answer_error"
		inlineSpanError(answer, err)
		inlineSpanError(span, err)
		log.Printf("answering inline query: %v", err)
	}
}

func handleChosenInlineResult(received time.Time, bot *tgbotapi.BotAPI, app *pixiv.AppPixivAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, queue *mediaQueue, previews *thumbnails) {
	if strings.HasPrefix(chosen.ResultID, inlineFeedbackID) {
		return
	}
	ctx, span := startInlineRoot(context.Background(), "inline.chosen", received)
	inlineDispatch(ctx, received)
	route, outcome := "history", "ok"
	defer func() {
		span.SetAttributes(attribute.String("inline.route", route), attribute.String("inline.outcome", outcome))
		span.End()
		recordInlineLatency(ctx, received, "chosen", route, "n/a", outcome)
	}()
	if strings.HasPrefix(chosen.ResultID, "theme:") {
		route = "theme"
		handleThemeSelection(telegramWithContext(bot, ctx), db, chosen)
		return
	}
	if strings.HasPrefix(chosen.ResultID, "language:") {
		route = "translation"
		handleTranslationSelection(telegramWithContext(bot, ctx), db, chosen)
		return
	}
	if strings.HasPrefix(chosen.ResultID, "timezone:") {
		route = "timezone"
		handleTimezoneSelection(telegramWithContext(bot, ctx), db, chosen)
		return
	}
	link, theme := chosenPostLink(chosen)
	cachedID, cachedPreview := strings.CutSuffix(chosen.ResultID, ":preview")
	if !cachedPreview && theme == "" && !isPostTextResult(chosen.ResultID) && chosen.ResultID != inlineResultID && chosen.ResultID != inlineCarouselResultID && chosen.ResultID != inlineMergedResultID && chosen.ResultID != inlineBarsResultID {
		id := chosen.ResultID
		if parent, index, ok := strings.Cut(id, ":item:"); ok {
			if n, err := strconv.Atoi(index); err == nil && n >= 0 {
				id = parent
			}
		}

		if err := recordInlineSelection(ctx, db, chosen.From.ID, id); err != nil {
			outcome = "storage_error"
			inlineSpanError(span, err)
			log.Printf("recording inline selection: %v", err)
		}
		return
	}
	route = "artwork"
	switch {
	case cachedPreview:
		route = "cached_artwork"
	case theme != "":
		route = "post_image"
	case isPostTextResult(chosen.ResultID):
		route = "post_text"
	case chosen.ResultID == inlineCarouselResultID:
		route = "carousel"
	case chosen.ResultID == inlineMergedResultID:
		route = "merged"
	case chosen.ResultID == inlineBarsResultID:
		route = "merged_bars"
	}
	if chosen.InlineMessageID == "" {
		outcome = "missing_message"
		log.Print("missing inline message ID")
		return
	}
	_, wait := startInlineSpan(ctx, "inline.delivery_queue")
	result, err := queue.submit(chosen.From.ID, func() error {
		wait.End()
		deliveryCtx, delivery := startInlineSpan(ctx, "inline.deliver")
		defer delivery.End()
		err := deliverChosenInlineResult(deliveryCtx, bot, app, db, chosen, cacheChat, link, route, cachedID, theme, previews)
		inlineSpanError(delivery, err)
		return err
	})
	label := "artwork"
	if isPostTextResult(chosen.ResultID) {
		label = "post"
	}
	failure := ""
	if err != nil {
		outcome = "queue_rejected"
		inlineSpanError(wait, err)
		wait.End()
		inlineSpanError(span, err)
		failure = fmt.Sprintf("Could not load %s: %s. Please retry later.", label, err)
	} else if err := <-result; err != nil {
		outcome = "delivery_error"
		inlineSpanError(span, err)
		log.Printf("processing chosen inline result: %v", err)
		failure = fmt.Sprintf("Could not load %s. Please try again.", label)
		if _, ok := errors.AsType[unavailablePhotoError](err); ok || errors.Is(err, errXPostNotFound) {
			failure = fmt.Sprintf("Could not load %s: %s.", label, err)
		}
	}
	if failure != "" {
		showInlineDeliveryFailure(ctx, bot, chosen, failure)
	}
}

func chosenPostLink(chosen *tgbotapi.ChosenInlineResult) (*url.URL, string) {
	original, number := inlineQueryParts(chosen.Query)
	link, _ := inlineQuerySelection(original, number)
	if original == nil || !xLinkHosts[strings.ToLower(original.Host)] {
		return link, ""
	}
	_, media := xMediaSelection(original)
	if media == 0 && number >= 0 {
		depthLink := withPostDepth(original, number)
		if isPostTextResult(chosen.ResultID) || postImageTheme(chosen.ResultID, depthLink) != "" {
			link = depthLink
		}
	}
	return link, postImageTheme(chosen.ResultID, link)
}

func showInlineDeliveryFailure(ctx context.Context, bot *tgbotapi.BotAPI, chosen *tgbotapi.ChosenInlineResult, failure string) {
	for word := range strings.FieldsSeq(chosen.Query) {
		if inlineLink(word) != nil {
			failure += "\n\n" + word
			break
		}
	}
	params := tgbotapi.Params{
		"inline_message_id": chosen.InlineMessageID, "text": failure,
		"reply_markup": `{"inline_keyboard":[]}`,
	}
	ctx, repair := startInlineSpan(ctx, "inline.delivery_failure_message")
	defer repair.End()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	until, _ := ctx.Deadline()
	retry := &inlineRetry{until: until, span: repair}
	if err := editInlineMessage(telegramWithContext(bot, ctx), retry, "editMessageText", params); err != nil {
		inlineSpanError(repair, err)
		log.Printf("editing inline failure message: %v", err)
	}
}

func deliverChosenInlineResult(ctx context.Context, bot *tgbotapi.BotAPI, app *pixiv.AppPixivAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, link *url.URL, route, cachedID, theme string, previews *thumbnails) error {
	retry := newInlineDelivery(ctx, bot, chosen.InlineMessageID)
	ctx, cancel := context.WithDeadline(ctx, retry.until)
	defer cancel()
	bot = telegramWithContext(bot, ctx)
	switch route {
	case "carousel":
		return editInlineCarousel(ctx, bot, app, db, chosen, cacheChat, retry)
	case "cached_artwork":
		return editCachedInlineArtwork(ctx, bot, db, chosen, cachedID, retry)
	case "post_image":
		return editInlinePostImage(ctx, bot, db, chosen, cacheChat, link, theme, previews, retry)
	case "post_text":
		if link == nil || !xLinkHosts[strings.ToLower(link.Host)] {
			return fmt.Errorf("invalid X post URL")
		}
		return editInlinePostTextCached(ctx, bot, db, chosen, cacheChat, link, previews, retry)
	default:
		return editInlineArtwork(ctx, bot, app, db, chosen, cacheChat, previews, retry)
	}
}

func recordInlineSelection(ctx context.Context, db *sql.DB, user int64, id string) error {
	_, span := startInlineSpan(ctx, "sqlite.record_selection")
	defer span.End()
	err := selectArtwork(db, user, id)
	inlineSpanError(span, err)
	return err
}

func editCachedInlineArtwork(ctx context.Context, bot *tgbotapi.BotAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, id string, retry *inlineRetry) error {
	a, err := findInlineArtwork(ctx, db, id)
	if err != nil {
		return err
	}
	if a == nil {
		return fmt.Errorf("cached artwork not found")
	}
	payload, err := json.Marshal(map[string]any{
		"type": mediaType(*a, 0), "media": a.Photos[0], "caption": a.Caption, "parse_mode": "HTML",
	})
	if err != nil {
		return err
	}
	params := tgbotapi.Params{
		"inline_message_id": chosen.InlineMessageID, "media": string(payload),
		"reply_markup": `{"inline_keyboard":[]}`,
	}
	if err := editInlineMessage(bot, retry, "editMessageMedia", params); err != nil {
		return err
	}
	if err := recordInlineSelection(ctx, db, chosen.From.ID, id); err != nil {
		log.Printf("recording inline selection: %v", err)
	}
	return nil
}

func editInlineArtwork(ctx context.Context, bot *tgbotapi.BotAPI, app *pixiv.AppPixivAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, previews *thumbnails, retry *inlineRetry) error {
	link, explicit := inlineQuerySelection(inlineQueryParts(chosen.Query))
	if link == nil {
		return fmt.Errorf("invalid artwork URL")
	}

	link, err := preferredInlineLink(ctx, db, chosen.From.ID, link, explicit)
	if err != nil {
		return err
	}
	a := artwork{ID: artworkID(link), URL: link.String()}
	merge := ""
	switch chosen.ResultID {
	case inlineMergedResultID:
		merge = "1"
		a.ID += ":merged"
	case inlineBarsResultID:
		merge = "bars"
		a.ID += ":merged:bars"
	}
	var postCache *xPostCache
	if previews != nil {
		postCache = previews.xPosts
	}
	downloading := inlineMediaProgress(bot, chosen.InlineMessageID, "Downloading")
	photos, err := retryInline(retry, func() ([]any, error) {
		address := *link
		photos, err := fetchArtPhotosCached(ctx, app, &address, &a, merge, downloading, postCache)
		if err == nil {
			link = &address
		}
		return photos, err
	})
	if err != nil {
		return err
	}
	if len(photos) == 0 {
		if xLinkHosts[strings.ToLower(link.Host)] {
			themes, err := loadPostImageThemes(db, chosen.From.ID)
			if err != nil {
				return err
			}
			return editInlinePostImage(ctx, bot, db, chosen, cacheChat, link, themes.Dark, previews, retry)
		}
		return fmt.Errorf("artwork has no photos")
	}
	if len(photos) > inlineSlideshowLimit {
		return fmt.Errorf("inline slideshow exceeds %d photos: %d", inlineSlideshowLimit, len(photos))
	}

	uploading := inlineMediaProgress(bot, chosen.InlineMessageID, "Uploading")
	if len(photos) == 1 && isMovingMediaKind(mediaBase(photos[0]).Type) {
		inlineUploadStep(bot, chosen.InlineMessageID, 0, 1)
	}
	cacheCtx, upload := startInlineSpan(ctx, "inline.upload_artwork", attribute.Int("media.count", len(photos)))
	err = cacheInlineArtworkMedia(telegramWithContext(bot, cacheCtx), cacheChat, photos, &a, uploading, retry)
	inlineSpanError(upload, err)
	upload.End()
	if err != nil {
		return err
	}
	if len(photos) == 1 && isMovingMediaKind(mediaBase(photos[0]).Type) {
		inlineUploadStep(bot, chosen.InlineMessageID, 1, 1)
	}

	first := mediaBase(photos[0])
	a.Caption = first.Caption
	params := tgbotapi.Params{"inline_message_id": chosen.InlineMessageID, "reply_markup": `{"inline_keyboard":[]}`}
	method := "editMessageMedia"
	var payload any = map[string]any{"type": a.Types[0], "media": a.Photos[0], "caption": a.Caption, "parse_mode": first.ParseMode}
	if len(a.Photos) > 1 {
		method = "editMessageText"
		payload = slideshow(a)
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding inline artwork: %w", err)
	}
	if len(a.Photos) == 1 {
		params["media"] = string(encoded)
	} else {
		params["rich_message"] = string(encoded)
	}
	if err := editInlineMessage(bot, retry, method, params); err != nil {
		return fmt.Errorf("editing inline artwork: %w", err)
	}

	_, storing := startInlineSpan(ctx, "sqlite.save_artwork_selection")
	err = saveSelection(db, chosen.From.ID, a)
	inlineSpanError(storing, err)
	storing.End()
	if err != nil {
		log.Printf("saving inline artwork: %v", err)
	} else if previews != nil && merge == "" {
		previews.warmArtwork(ctx, inlineLink(a.URL), len(a.Photos))
	}
	return nil
}

func inlineMediaProgress(bot *tgbotapi.BotAPI, messageID, phase string) func(done, total int) {
	var (
		mu   sync.Mutex
		last time.Time
	)
	return func(done, total int) {
		if total < 2 || messageID == "" {
			return
		}
		mu.Lock()
		if done != 0 && done != total && time.Since(last) < time.Second {
			mu.Unlock()
			return
		}
		last = time.Now()
		mu.Unlock()
		filled := done * 8 / total
		label := fmt.Sprintf("%s %s%s %d/%d", phase, strings.Repeat("█", filled), strings.Repeat("░", 8-filled), done, total)
		if err := editInlineButton(bot, messageID, label); err != nil {
			log.Printf("updating inline media progress: %v", err)
		}
	}
}

func inlineUploadStep(bot *tgbotapi.BotAPI, messageID string, done, total int) {
	if messageID == "" || total <= 0 {
		return
	}
	filled := done * 8 / total
	label := fmt.Sprintf("Uploading %s%s %d/%d", strings.Repeat("█", filled), strings.Repeat("░", 8-filled), done, total)
	if err := editInlineButton(bot, messageID, label); err != nil {
		log.Printf("updating inline media progress: %v", err)
	}
}

func isMovingMediaKind(kind string) bool {
	return kind == "video" || kind == "animation" || kind == "gif"
}

func cacheInlineArtworkMedia(bot *tgbotapi.BotAPI, chat string, media []any, a *artwork, progress func(done, total int), retry *inlineRetry) error {
	if progress != nil {
		progress(0, len(media))
	}
	for start := 0; start < len(media); {
		end := start + 1
		if mediaBase(media[start]).Type == "photo" {
			for end < min(start+10, len(media)) && mediaBase(media[end]).Type == "photo" {
				end++
			}
		}
		if end-start == 1 {
			kind, id, err := cacheInlineMediaWithVideoRetry(bot, chat, media[start], true, retry)
			if err != nil {
				return err
			}
			a.Photos = append(a.Photos, id)
			a.Types = append(a.Types, kind)
		} else {
			ids, err := cacheInlinePhotoAlbum(bot, chat, media[start:end], retry)
			if err != nil {
				return err
			}
			a.Photos = append(a.Photos, ids...)
			for range ids {
				a.Types = append(a.Types, "photo")
			}
		}
		if progress != nil {
			progress(end, len(media))
		}
		start = end
	}
	return nil
}

func cacheInlinePhotoAlbum(bot *tgbotapi.BotAPI, chat string, photos []any, retry *inlineRetry) ([]string, error) {
	chatID, channel, err := inlineCacheTarget(chat)
	if err != nil {
		return nil, err
	}
	send := func(items []any) ([]tgbotapi.Message, error) {
		group := tgbotapi.NewMediaGroup(chatID, items)
		group.ChannelUsername = channel
		return retryInlineTelegram(retry, func() ([]tgbotapi.Message, error) { return bot.SendMediaGroup(group) })
	}
	messages, err := send(photos)
	if telegramURLFailure(err) {
		uploaded, retryErr := downloadInlineAlbumURLs(photos, retry)
		if retryErr == nil && uploaded != nil {
			log.Printf("Warning: Telegram rejected inline album URLs; retrying with uploads: %v", err)
			messages, err = send(uploaded)
		} else if retryErr != nil {
			return nil, fmt.Errorf("uploading inline photo album: %w", retryErr)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("uploading inline photo album: %w", err)
	}

	messageIDs := make([]int, 0, len(messages))
	for _, message := range messages {
		messageIDs = append(messageIDs, message.MessageID)
	}
	enqueueCacheDelete(bot, chat, messageIDs...)
	if len(messages) != len(photos) {
		return nil, fmt.Errorf("inline upload returned %d of %d photos", len(messages), len(photos))
	}
	ids := make([]string, 0, len(messages))
	for _, message := range messages {
		id, err := inlinePhotoID(message)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func downloadInlineAlbumURLs(photos []any, retry *inlineRetry) ([]any, error) {
	var indices []int
	for i, item := range photos {
		if photo, ok := item.(tgbotapi.InputMediaPhoto); ok {
			if _, isURL := photo.Media.(tgbotapi.FileURL); isURL {
				indices = append(indices, i)
			}
		}
	}
	if len(indices) == 0 {
		return nil, nil
	}
	client := &http.Client{Timeout: 30 * time.Second}
	updated := append([]any(nil), photos...)
	download := func(j int) error {
		i := indices[j]
		photo := updated[i].(tgbotapi.InputMediaPhoto)
		address := photo.Media.(tgbotapi.FileURL)
		file, err := retryInline(retry, func() (tgbotapi.FileBytes, error) {
			return downloadPhotoForUpload(client, address)
		})
		if err != nil {
			return err
		}
		photo.Media = file
		updated[i] = photo
		return nil
	}
	if err := downloadGallery(len(indices), download, nil); err != nil {
		return nil, err
	}
	return updated, nil
}

func inlineCacheTarget(chat string) (int64, string, error) {
	if strings.HasPrefix(chat, "@") {
		return 0, chat, nil
	}
	id, err := strconv.ParseInt(chat, 10, 64)
	if err != nil || id == 0 {
		return 0, "", fmt.Errorf("invalid INLINE_CACHE_CHAT_ID: %q", chat)
	}
	return id, "", nil
}

func cacheInlineMedia(bot *tgbotapi.BotAPI, chat string, item any) (string, string, error) {
	return cacheInlineMediaWithVideoRetry(bot, chat, item, true, nil)
}

func cacheInlineMediaWithVideoRetry(bot *tgbotapi.BotAPI, chat string, item any, retryVideo bool, retry *inlineRetry) (string, string, error) {
	chatID, channel, err := inlineCacheTarget(chat)
	if err != nil {
		return "", "", err
	}

	base := mediaBase(item)
	send := func() (tgbotapi.Message, error) {
		if base.Type == "animation" {
			config := tgbotapi.NewAnimation(chatID, base.Media)
			config.ChannelUsername = channel
			return bot.Send(config)
		}
		if base.Type == "video" {
			video := item.(tgbotapi.InputMediaVideo)
			video.BaseInputMedia = base
			config := streamingVideo(chatID, video)
			config.ChannelUsername = channel
			return bot.Send(config)
		}
		config := tgbotapi.NewPhoto(chatID, base.Media)
		config.ChannelUsername = channel
		return bot.Send(config)
	}
	message, err := retryInlineTelegram(retry, send)
	if address, ok := base.Media.(tgbotapi.FileURL); ok && telegramURLFailure(err) {
		switch {
		case retryVideo && base.Type == "video":
			file, downloadErr := retryInline(retry, func() (tgbotapi.FilePath, error) { return downloadVideo(string(address)) })
			if downloadErr != nil {
				return "", "", fmt.Errorf("uploading inline media: %w", downloadErr)
			}
			defer func() { _ = os.Remove(string(file)) }()
			base.Media = file
			message, err = retryInlineTelegram(retry, send)
		case base.Type == "photo":
			log.Printf("Warning: Telegram rejected inline photo URL; retrying with upload: %v", err)
			client := &http.Client{Timeout: 30 * time.Second}
			file, downloadErr := retryInline(retry, func() (tgbotapi.FileBytes, error) {
				return downloadPhotoForUpload(client, address)
			})
			if downloadErr != nil {
				return "", "", fmt.Errorf("uploading inline media: %w", downloadErr)
			}
			base.Media = file
			message, err = retryInlineTelegram(retry, send)
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("uploading inline media: %w", err)
	}

	enqueueCacheDelete(bot, chat, message.MessageID)

	if base.Type == "animation" {
		if message.Animation == nil || message.Animation.FileID == "" {
			return "", "", fmt.Errorf("inline upload returned no animation")
		}
		return "animation", message.Animation.FileID, nil
	}
	if base.Type == "video" {
		if retryVideo && message.Animation != nil && message.Animation.FileID != "" {
			return "animation", message.Animation.FileID, nil
		}
		if message.Video == nil || message.Video.FileID == "" {
			return "", "", fmt.Errorf("inline upload returned no video")
		}
		return "video", message.Video.FileID, nil
	}
	id, err := inlinePhotoID(message)
	return "photo", id, err
}

func inlinePhotoID(message tgbotapi.Message) (string, error) {
	if len(message.Photo) == 0 || message.Photo[len(message.Photo)-1].FileID == "" {
		return "", fmt.Errorf("inline upload returned no photo")
	}
	return message.Photo[len(message.Photo)-1].FileID, nil
}
