package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

const (
	inlinePostTextID           = "post:text"
	inlineTranslatedPostTextID = "post:text:translated"
)

func isPostTextResult(id string) bool {
	return id == inlinePostTextID || id == inlineTranslatedPostTextID
}

func inlinePostTextResult(ctx context.Context, link *url.URL, previews *thumbnails, translation translationSettings, instant bool, earlyPost *fxRichPost, allowEarly bool) map[string]any {
	result := inlinePhoto(previews.postTextPreviewEarly(ctx, link, translation, instant, earlyPost, allowEarly))
	result["id"], result["title"] = inlinePostTextID, "Post with text"
	if translation.Target != "" {
		result["id"], result["title"] = inlineTranslatedPostTextID, "Post translated to "+languageName(translation.Target)
	}
	result["description"] = "Post, quote and reply thread"
	result["input_message_content"] = map[string]any{
		"message_text": "Loading X post…", "disable_web_page_preview": true,
		"entities": []any{map[string]any{"type": "text_link", "offset": 0, "length": 15, "url": xPostLink(link).String()}},
	}
	result["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{
		map[string]any{"text": "Please wait…", "disabled": map[string]any{}},
	}}}
	return result
}

func xPostAttachments(post *fxRichPost) ([]xMedia, error) {
	if post == nil || post.Media == nil {
		return nil, nil
	}
	images := post.Media.All
	if len(images) == 0 {
		images = append([]fxImage(nil), post.Media.Photos...)
		for _, video := range post.Media.Videos {
			if video.Type == "" {
				video.Type = "video"
			}
			images = append(images, video)
		}
	}

	media := make([]xMedia, 0, len(images))
	for _, image := range images {
		kind := image.Type
		switch kind {
		case "", "photo":
			kind = "photo"
		case "video", "gif":
		default:
			return nil, fmt.Errorf("unsupported FxTwitter media type %q", kind)
		}
		if image.URL == "" {
			return nil, fmt.Errorf("FxTwitter response missing media URL")
		}
		address := image.URL
		if kind == "photo" {
			address = xPhotoURL(address)
		}
		item := xMedia{Type: kind, URL: address}
		if kind == "video" || kind == "gif" {
			item.FallbackURLs = image.videoFallbackURLs()
		}
		media = append(media, item)
	}
	return media, nil
}

func (image fxImage) videoFallbackURLs() []string {
	slices.SortStableFunc(image.Formats, func(a, b fxVideoFormat) int { return cmp.Compare(b.Bitrate, a.Bitrate) })
	seen := map[string]bool{image.URL: true}
	var urls []string
	for _, format := range image.Formats {
		if format.Container == "mp4" && format.URL != "" && !seen[format.URL] {
			urls = append(urls, format.URL)
			seen[format.URL] = true
		}
	}
	return urls
}

type cachedPostMedia struct {
	kind, id string
}

func inputPostMedia(item xMedia) any {
	if item.Type == "video" || item.Type == "gif" {
		return tgbotapi.NewInputMediaVideo(tgbotapi.FileURL(item.URL))
	}
	return tgbotapi.NewInputMediaPhoto(tgbotapi.FileURL(item.URL))
}

func cachePostMedia(bot *tgbotapi.BotAPI, cacheChat string, media []xMedia, progress func(done, total int), r *inlineRetry) ([]cachedPostMedia, error) {
	if len(media) == 0 {
		return nil, nil
	}
	cached := make([]cachedPostMedia, len(media))
	if len(media) == 1 {
		input := inputPostMedia(media[0])
		id, err := cachePostMediaItem(bot, cacheChat, media[0], input, r)
		if err != nil {
			return nil, err
		}
		cached[0] = cachedPostMedia{kind: mediaBase(input).Type, id: id}
		return cached, nil
	}
	upload := func(i int) error {
		input := inputPostMedia(media[i])
		id, err := cachePostMediaItem(bot, cacheChat, media[i], input, r)
		if err != nil {
			return err
		}
		cached[i] = cachedPostMedia{kind: mediaBase(input).Type, id: id}
		return nil
	}
	if err := downloadGallery(len(media), upload, progress); err != nil {
		return nil, err
	}
	return cached, nil
}

func cachePostMediaItem(bot *tgbotapi.BotAPI, cacheChat string, item xMedia, input any, r *inlineRetry) (string, error) {
	if os.Getenv("TELEGRAM_BOT_API_URL") != "" && mediaBase(input).Type == "video" {
		_, id, err := cacheInlineMediaWithVideoRetry(bot, cacheChat, input, true, r)
		return id, err
	}
	_, id, err := cacheInlineMediaWithVideoRetry(bot, cacheChat, input, false, r)
	for _, address := range item.FallbackURLs {
		if mediaBase(input).Type != "video" || !telegramURLFailure(err) {
			break
		}
		item.URL = address
		input = inputPostMedia(item)
		_, id, err = cacheInlineMediaWithVideoRetry(bot, cacheChat, input, false, r)
	}
	if mediaBase(input).Type == "video" && telegramURLFailure(err) {
		_, id, err = cacheInlineMediaWithVideoRetry(bot, cacheChat, input, true, r)
	}
	return id, err
}

func richPostMedia(markup *strings.Builder, media []cachedPostMedia, offset int) {
	if len(media) > 1 {
		markup.WriteString("<tg-slideshow>")
	}
	for i, item := range media {
		id := strconv.Itoa(offset + i)
		if item.kind == "video" {
			fmt.Fprintf(markup, `<video src="tg://video?id=%s"></video>`, id)
		} else {
			fmt.Fprintf(markup, `<img src="tg://photo?id=%s"/>`, id)
		}
	}
	if len(media) > 1 {
		markup.WriteString("</tg-slideshow>")
	}
}

func (p *postPoll) text() string {
	if p == nil {
		return ""
	}
	var lines []string
	for _, choice := range p.Choices {
		filled := int(math.Round(max(0, min(100, choice.Percentage)) / 10))
		bar := strings.Repeat("■", filled) + strings.Repeat("□", 10-filled)
		lines = append(lines, fmt.Sprintf("%s %s %g%%", bar, choice.Label, choice.Percentage))
	}
	footer := fmt.Sprintf("%d votes", p.TotalVotes)
	if display := p.forDisplay(); display.TimeLeftEN != "" {
		footer += " · " + display.TimeLeftEN
	}
	return strings.Join(append(lines, footer), "\n")
}

func richPostBody(text string) string {
	return strings.ReplaceAll(html.EscapeString(text), "\n", "<br>")
}

var postTextLinks = regexp.MustCompile(`https?://[^\s<>]+|@[A-Za-z0-9_]{1,15}`)

func postLinkedBodyHTML(value string) string {
	var markup strings.Builder
	end := 0
	for _, match := range postTextLinks.FindAllStringIndex(value, -1) {
		start := match[0]
		if value[start] == '@' && start > 0 {
			previous, _ := utf8.DecodeLastRuneInString(value[:start])
			if unicode.IsLetter(previous) || unicode.IsDigit(previous) || previous == '_' || previous == '@' {
				continue
			}
		}
		label := strings.TrimRight(value[start:match[1]], ".,!?;:)]")
		target := label
		if label[0] == '@' {
			target = "https://x.com/" + label[1:]
		}
		markup.WriteString(html.EscapeString(value[end:start]))
		fmt.Fprintf(&markup, `<a href="%s">%s</a>`, html.EscapeString(target), html.EscapeString(label))
		end = start + len(label)
	}
	markup.WriteString(html.EscapeString(value[end:]))
	return markup.String()
}

func richPostLinkedBody(value string) string {
	return strings.ReplaceAll(postLinkedBodyHTML(value), "\n", "<br>")
}

func richPostAuthor(post *fxRichPost) string {
	return "<b>" + xPostAuthorHTML(post) + "</b>"
}

func postMediaCaption(post *fxRichPost) string {
	text, poll := post.Text, post.Poll.text()
	if text != "" {
		text = "\n\n" + text
	}
	if poll != "" {
		poll = "\n\n" + poll
	}
	// Keep posts that exceed Telegram's caption limit in a rich message.
	if utf8.RuneCountInString(post.Author.Name+" on X"+text+poll) > 1024 {
		return ""
	}
	return richPostAuthor(post) + " on X" + postLinkedBodyHTML(text) + html.EscapeString(poll)
}

func limitRichPostText(post *fxRichPost, parents []*fxRichPost) map[*fxRichPost]string {
	posts := []*fxRichPost{post}
	if post.Quote != nil {
		posts = append(posts, post.Quote)
	}
	for _, parent := range slices.Backward(parents) {
		posts = append(posts, parent)
		if parent.Quote != nil {
			posts = append(posts, parent.Quote)
		}
	}
	remaining := 32768 - 64
	for _, p := range posts {
		remaining -= utf8.RuneCountInString(p.Author.Name) + 4
	}
	polls := make(map[*fxRichPost]string, len(posts))
	limit := func(value string) string {
		runes := []rune(value)
		if len(runes) <= remaining {
			remaining -= len(runes)
			return value
		}
		if remaining <= 0 {
			return ""
		}
		value = string(runes[:remaining-1]) + "…"
		remaining = 0
		return value
	}
	for _, p := range posts {
		p.Text = limit(p.Text)
		polls[p] = limit(p.Poll.text())
	}
	return polls
}

func richXPost(post *fxRichPost, parents []*fxRichPost, more bool, cached map[*fxRichPost][]cachedPostMedia, attachments []cachedPostMedia) map[string]any {
	polls := limitRichPostText(post, parents)
	offsets := make(map[*fxRichPost]int)
	offset := 0
	for _, p := range append([]*fxRichPost{post, post.Quote}, parents...) {
		if p == nil {
			continue
		}
		offsets[p] = offset
		offset += len(cached[p])
		if p != post && p.Quote != nil {
			offsets[p.Quote] = offset
			offset += len(cached[p.Quote])
		}
	}
	var markup strings.Builder
	var details func(*fxRichPost, bool)
	details = func(p *fxRichPost, includeQuote bool) {
		markup.WriteString("<details><summary>")
		markup.WriteString(richPostAuthor(p))
		markup.WriteString("</summary>")
		if p.Text != "" {
			markup.WriteString("<p>")
			markup.WriteString(richPostLinkedBody(p.Text))
			markup.WriteString("</p>")
		}
		if polls[p] != "" {
			markup.WriteString("<p>")
			markup.WriteString(richPostBody(polls[p]))
			markup.WriteString("</p>")
		}
		richPostMedia(&markup, cached[p], offsets[p])
		if includeQuote && p.Quote != nil {
			details(p.Quote, false)
		}
		markup.WriteString("</details>")
	}
	thread := len(parents) > 0 || more
	if thread {
		markup.WriteString(`<p>Reply thread on `)
		if link := inlineLink(post.URL); link != nil {
			fmt.Fprintf(&markup, `<a href="%s">X</a>`, html.EscapeString(link.String()))
		} else {
			markup.WriteString("X")
		}
		markup.WriteString(":</p>")
		if more {
			markup.WriteString("<p>…</p>")
		}
		for _, parent := range parents {
			details(parent, true)
		}
	}
	markup.WriteString("<p>")
	if thread {
		markup.WriteString("<br>")
	}
	markup.WriteString(richPostAuthor(post))
	if thread {
		markup.WriteString(":</p>")
	} else {
		markup.WriteString(" on X</p>")
	}
	if post.Text != "" {
		markup.WriteString("<p>")
		markup.WriteString(richPostLinkedBody(post.Text))
		markup.WriteString("</p>")
	}
	if polls[post] != "" {
		markup.WriteString("<p>")
		markup.WriteString(richPostBody(polls[post]))
		markup.WriteString("</p>")
	}
	richPostMedia(&markup, cached[post], offsets[post])
	if post.Quote != nil {
		details(post.Quote, false)
	}

	media := make([]any, 0, len(attachments))
	for i, item := range attachments {
		media = append(media, map[string]any{
			"id": strconv.Itoa(i), "media": map[string]any{"type": item.kind, "media": item.id},
		})
	}
	result := map[string]any{"html": markup.String()}
	if len(media) > 0 {
		result["media"] = media
	}
	return result
}

func renderInlinePostText(post *fxRichPost, parents []*fxRichPost, more bool, byPost map[*fxRichPost][]cachedPostMedia, cached []cachedPostMedia) (string, tgbotapi.Params, error) {
	if len(cached) == 1 && post.Quote == nil && len(parents) == 0 && !more {
		if caption := postMediaCaption(post); caption != "" {
			payload, err := json.Marshal(map[string]any{
				"type": cached[0].kind, "media": cached[0].id, "caption": caption, "parse_mode": "HTML",
				"show_caption_above_media": true,
			})
			return "editMessageMedia", tgbotapi.Params{"media": string(payload)}, err
		}
	}
	payload, err := json.Marshal(richXPost(post, parents, more, byPost, cached))
	return "editMessageText", tgbotapi.Params{"rich_message": string(payload)}, err
}

func editInlinePostText(ctx context.Context, bot *tgbotapi.BotAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, link *url.URL, r *inlineRetry) error {
	return editInlinePostTextCached(ctx, bot, db, chosen, cacheChat, link, nil, r)
}

func editInlinePostTextCached(ctx context.Context, bot *tgbotapi.BotAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, link *url.URL, previews *thumbnails, r *inlineRetry) error {
	type thread struct {
		post    *fxRichPost
		parents []*fxRichPost
		more    bool
	}
	ctx, span := startInlineSpan(ctx, "post_text.materialize")
	defer span.End()
	var postCache *xPostCache
	client := &http.Client{Timeout: 10 * time.Second}
	if previews != nil {
		postCache = previews.xPosts
		if previews.client != nil {
			client = previews.client
		}
	}
	var translation translationSettings
	if chosen.ResultID == inlineTranslatedPostTextID {
		var err error
		translation, err = loadTranslationSettings(db, chosen.From.ID)
		if err != nil {
			return err
		}
	}
	_, fetch := startInlineSpan(ctx, "post_text.fetch")
	result, err := retryInline(r, func() (thread, error) {
		post, parents, more, err := loadXPostThreadCached(client, link, postCache, translation)
		return thread{post, parents, more}, err
	})
	inlineSpanError(fetch, err)
	fetch.End()
	if err != nil {
		return err
	}

	post, parents, more := result.post, result.parents, result.more
	posts := []*fxRichPost{post, post.Quote}
	for _, parent := range parents {
		posts = append(posts, parent, parent.Quote)
	}
	var attachments []xMedia
	counts := make(map[*fxRichPost]int)
	for _, p := range posts {
		media, err := xPostAttachments(p)
		if err != nil {
			return err
		}
		if p != nil {
			counts[p] = len(media)
		}
		attachments = append(attachments, media...)
	}
	if len(attachments) > 50 {
		return fmt.Errorf("post exceeds Telegram's 50 attachment limit")
	}
	uploading := inlineMediaProgress(bot, chosen.InlineMessageID, "Uploading")
	if len(attachments) == 1 && isMovingMediaKind(attachments[0].Type) {
		inlineUploadStep(bot, chosen.InlineMessageID, 0, 1)
	}
	_, upload := startInlineSpan(ctx, "post_text.cache_upload")
	cached, err := cachePostMedia(bot, cacheChat, attachments, uploading, r)
	inlineSpanError(upload, err)
	upload.End()
	if err != nil {
		return err
	}
	if len(attachments) == 1 && isMovingMediaKind(attachments[0].Type) {
		inlineUploadStep(bot, chosen.InlineMessageID, 1, 1)
	}
	byPost := make(map[*fxRichPost][]cachedPostMedia)
	offset := 0
	for _, p := range posts {
		if p == nil {
			continue
		}
		count := counts[p]
		byPost[p] = cached[offset : offset+count]
		offset += count
	}
	_, render := startInlineSpan(ctx, "post_text.render_message")
	method, params, err := renderInlinePostText(post, parents, more, byPost, cached)
	inlineSpanError(render, err)
	render.End()
	if err != nil {
		return err
	}
	params["inline_message_id"] = chosen.InlineMessageID
	params["reply_markup"] = `{"inline_keyboard":[]}`

	if err := editInlineMessage(bot, r, method, params); err != nil {
		return fmt.Errorf("editing inline post: %w", err)
	}
	if err := recordInlineSelection(ctx, db, chosen.From.ID, artworkID(xPostLink(link))); err != nil {
		log.Printf("recording inline post text selection: %v", err)
	}
	return nil
}

func xPostLinkHTML(post *fxRichPost, label string) string {
	label = html.EscapeString(label)
	link := inlineLink(post.URL)
	if link == nil || !xLinkHosts[link.Host] {
		link = inlineLink("https://x.com/" + post.Author.ScreenName + "/status/" + post.ID)
	}
	if link == nil {
		return label
	}
	return `<a href="` + html.EscapeString(link.String()) + `">` + label + `</a>`
}

func xPostAuthorHTML(post *fxRichPost) string {
	return xPostLinkHTML(post, post.Author.Name)
}
