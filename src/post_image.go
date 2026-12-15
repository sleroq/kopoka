package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image/jpeg"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const postImageVersion = 16
const defaultPostImageTheme = "dark"

type postImage struct {
	URL string `json:"url"`
}
type postVideo struct {
	ThumbnailURL string `json:"thumbnail_url"`
}
type postMediaItem struct {
	URL          string   `json:"url"`
	Type         string   `json:"type"`
	ThumbnailURL string   `json:"thumbnail_url,omitempty"`
	FallbackURLs []string `json:"fallback_urls,omitempty"`
}
type postMedia struct {
	Items    []postMediaItem `json:"items,omitempty"`
	Photos   []postImage     `json:"photos,omitempty"`
	Videos   []postVideo     `json:"videos,omitempty"`
	Mosaic   *postImage      `json:"mosaic,omitempty"`
	Carousel bool            `json:"carousel,omitempty"`
	Bars     bool            `json:"bars,omitempty"`
}
type postArticle struct {
	Title       string     `json:"title"`
	PreviewText string     `json:"preview_text"`
	CoverMedia  *postImage `json:"cover_media,omitempty"`
}
type postCard struct {
	Title  string     `json:"title"`
	Domain string     `json:"domain"`
	Image  *postImage `json:"image,omitempty"`
}
type postPoll struct {
	Choices []struct {
		Label      string  `json:"label"`
		Percentage float64 `json:"percentage"`
	} `json:"choices"`
	TotalVotes uint64 `json:"total_votes"`
	TimeLeftEN string `json:"time_left_en"`
}

type renderPost struct {
	AuthorName        string       `json:"author_name"`
	AuthorUsername    string       `json:"author_username"`
	AuthorAvatarURL   string       `json:"author_avatar_url"`
	Text              string       `json:"text"`
	TranslationSource string       `json:"translation_source,omitempty"`
	CreatedTimestamp  int64        `json:"-"`
	CreatedAt         string       `json:"created_at,omitempty"`
	Likes             uint64       `json:"likes,omitempty"`
	Retweets          uint64       `json:"retweets,omitempty"`
	Replies           uint64       `json:"replies,omitempty"`
	Media             *postMedia   `json:"media,omitempty"`
	Quote             *renderPost  `json:"quote,omitempty"`
	Article           *postArticle `json:"article,omitempty"`
	Card              *postCard    `json:"card,omitempty"`
	Poll              *postPoll    `json:"poll,omitempty"`
}
type renderRequest struct {
	Scene      bool              `json:"scene,omitempty"`
	Theme      string            `json:"theme"`
	Post       renderPost        `json:"post"`
	ReplyChain []renderPost      `json:"reply_chain,omitempty"`
	HasMore    bool              `json:"has_more_in_chain,omitempty"`
	Images     map[string][]byte `json:"images,omitempty"`
}

type fxVideoFormat struct {
	URL       string `json:"url"`
	Container string `json:"container"`
	Bitrate   int    `json:"bitrate"`
}

type fxImage struct {
	URL          string          `json:"url"`
	ThumbnailURL string          `json:"thumbnail_url"`
	Type         string          `json:"type"`
	Width        int             `json:"width"`
	Height       int             `json:"height"`
	Formats      []fxVideoFormat `json:"formats"`
}
type fxRichPost struct {
	Lang     string `json:"lang"`
	ID       string `json:"id"`
	URL      string `json:"url"`
	Text     string `json:"text"`
	Created  int64  `json:"created_timestamp"`
	Likes    uint64 `json:"likes"`
	Retweets uint64 `json:"retweets"`
	Replies  uint64 `json:"replies"`
	Author   struct {
		Name       string `json:"name"`
		ScreenName string `json:"screen_name"`
		AvatarURL  string `json:"avatar_url"`
	} `json:"author"`
	Translation *struct {
		SourceLang string `json:"source_lang"`
		TargetLang string `json:"target_lang"`
		Text       string `json:"text"`
	} `json:"translation"`
	ReplyingToStatus string       `json:"replying_to_status"`
	Media            *fxRichMedia `json:"media"`
	Quote            *fxRichPost  `json:"quote"`
	Article          *struct {
		Title       string `json:"title"`
		PreviewText string `json:"preview_text"`
		CoverMedia  *struct {
			MediaInfo struct {
				URL string `json:"original_img_url"`
			} `json:"media_info"`
		} `json:"cover_media"`
	} `json:"article"`
	Card *fxLinkCard `json:"card"`
	Poll *postPoll   `json:"poll"`
}

type fxRichMedia struct {
	Photos []fxImage `json:"photos"`
	Videos []fxImage `json:"videos"`
	All    []fxImage `json:"all"`
	Mosaic *struct {
		Formats struct {
			JPEG string `json:"jpeg"`
		} `json:"formats"`
	} `json:"mosaic"`
}

type fxLinkCard struct {
	URL    string   `json:"url"`
	Title  string   `json:"title"`
	Domain string   `json:"domain"`
	Image  *fxImage `json:"image"`
}

func (i fxImage) image() postImage { return postImage{URL: i.URL} }

func (p *fxRichPost) sourceLanguage() string {
	if p.Translation != nil && p.Translation.SourceLang != "" {
		return p.Translation.SourceLang
	}
	return p.Lang
}

func (p *fxRichPost) displayText(translation translationSettings) (text, source string) {
	source = p.sourceLanguage()
	if p.Translation == nil || p.Translation.Text == "" || !translation.translates(source) {
		return p.Text, ""
	}
	return p.Translation.Text, languageName(source)
}

func (p fxRichPost) normalize(translation translationSettings) (renderPost, error) {
	if p.Author.Name == "" || p.Author.ScreenName == "" {
		return renderPost{}, fmt.Errorf("FxTwitter response missing author")
	}
	out := renderPost{
		AuthorName: p.Author.Name, AuthorUsername: p.Author.ScreenName,
		AuthorAvatarURL:  p.Author.AvatarURL,
		CreatedTimestamp: p.Created, Likes: p.Likes, Retweets: p.Retweets, Replies: p.Replies,
		Media: p.Media.normalize(), Poll: p.Poll.forDisplay(),
	}
	out.Text, out.TranslationSource = p.displayText(translation)
	if p.Quote != nil {
		q, err := p.Quote.normalize(translation)
		if err != nil {
			return out, err
		}
		out.Quote = &q
	}
	if p.Article != nil {
		out.Article = &postArticle{Title: p.Article.Title, PreviewText: p.Article.PreviewText}
		if p.Article.CoverMedia != nil {
			i := p.Article.CoverMedia.MediaInfo
			out.Article.CoverMedia = &postImage{URL: i.URL}
		}
	}
	if out.Media == nil && out.Article == nil {
		out.Card = p.Card.normalize()
		if out.Card != nil && p.Card.URL != "" {
			out.Text = strings.TrimRight(out.Text, " \t\n\r")
			out.Text = strings.TrimRight(strings.TrimSuffix(out.Text, p.Card.URL), " \t\n\r")
		}
	}
	return out, nil
}

func (p *postPoll) forDisplay() *postPoll {
	if p == nil {
		return nil
	}
	poll := *p
	if poll.TimeLeftEN != "" && poll.TimeLeftEN != "Final results" && !strings.HasSuffix(poll.TimeLeftEN, " left") {
		poll.TimeLeftEN += " left"
	}
	return &poll
}

func (m *fxRichMedia) normalize() *postMedia {
	if m == nil {
		return nil
	}
	items := m.All
	if len(items) == 0 {
		items = append([]fxImage(nil), m.Photos...)
		for _, video := range m.Videos {
			if video.Type == "" {
				video.Type = "video"
			}
			items = append(items, video)
		}
	}

	out := &postMedia{}
	var ordered []postMediaItem
	for _, item := range items {
		kind := item.Type
		switch kind {
		case "photo", "":
			kind = "photo"
			out.Photos = append(out.Photos, item.image())
		case "video", "gif":
			out.Videos = append(out.Videos, postVideo{ThumbnailURL: item.ThumbnailURL})
		}
		attachment := postMediaItem{
			URL: item.URL, Type: kind,
			ThumbnailURL: item.ThumbnailURL, FallbackURLs: item.videoFallbackURLs(),
		}
		ordered = append(ordered, attachment)
	}
	if len(out.Videos) > 0 {
		out.Items = ordered
	} else if len(out.Photos) == 0 && m.Mosaic != nil && m.Mosaic.Formats.JPEG != "" {
		out.Mosaic = &postImage{URL: m.Mosaic.Formats.JPEG}
	}
	if out.Mosaic == nil && len(out.Photos) == 0 && len(out.Videos) == 0 {
		return nil
	}
	return out
}

func (c *fxLinkCard) normalize() *postCard {
	if c == nil || c.Title == "" {
		return nil
	}
	out := &postCard{Title: c.Title, Domain: c.Domain}
	if out.Domain == "" {
		if link, err := url.Parse(c.URL); err == nil {
			out.Domain = link.Hostname()
		}
	}
	if c.Image != nil && c.Image.URL != "" {
		image := c.Image.image()
		out.Image = &image
	}
	return out
}

func fetchRichPost(client *http.Client, link *url.URL, target string) (*fxRichPost, error) {
	var response struct {
		Code    int         `json:"code"`
		Message string      `json:"message"`
		Tweet   *fxRichPost `json:"tweet"`
	}
	if err := fetchXResponse(client, link, "api.fxtwitter.com", target, &response); err != nil {
		return nil, err
	}
	if response.Code == http.StatusNotFound {
		return nil, errXPostNotFound
	}
	if response.Code != http.StatusOK || response.Tweet == nil {
		if response.Code >= 100 && response.Code <= 599 && response.Code != http.StatusOK {
			return nil, upstreamHTTPError{operation: "FxTwitter API", status: response.Code}
		}
		return nil, fmt.Errorf("FxTwitter API error %d: %s", response.Code, response.Message)
	}
	return response.Tweet, nil
}
func preparePostImage(link *url.URL, theme, zone string, translation translationSettings) (renderRequest, error) {
	return preparePostImageWithClient(&http.Client{Timeout: 10 * time.Second}, link, theme, zone, translation)
}

func preparePostImageWithClient(client *http.Client, link *url.URL, theme, zone string, translation translationSettings) (renderRequest, error) {
	request, bars, err := preparePostImageVariants(client, link, zone, translation, !strings.HasSuffix(theme, "-bars"))
	if strings.HasSuffix(theme, "-bars") {
		request = bars
	}
	request.Theme = strings.TrimSuffix(theme, "-bars")
	return request, err
}

func preparePostImageVariants(client *http.Client, link *url.URL, zone string, translation translationSettings, mergeMain bool) (renderRequest, renderRequest, error) {
	return preparePostImageVariantsCached(client, link, zone, translation, mergeMain, nil, nil)
}

func preparePostImageVariantsCached(client *http.Client, link *url.URL, zone string, translation translationSettings, mergeMain bool, posts *xPostCache, mediaCache *mediaByteCache) (renderRequest, renderRequest, error) {
	location, err := time.LoadLocation(zone)
	if err != nil {
		return renderRequest{}, renderRequest{}, err
	}

	source, err := posts.fetch(client, xPostLink(link), translation.Target)
	if err != nil {
		return renderRequest{}, renderRequest{}, err
	}
	depth := xPostDepth(link)
	source.limitQuotes(depth)
	post, err := source.normalize(translation)
	if err != nil {
		return renderRequest{}, renderRequest{}, err
	}
	chain, more, err := source.replyChain(client, translation, depth, posts)
	if err != nil {
		return renderRequest{}, renderRequest{}, err
	}
	post = post.inTimezone(location)
	for i := range chain {
		chain[i] = chain[i].inTimezone(location)
	}
	request := renderRequest{Post: post, ReplyChain: chain, HasMore: more, Images: map[string][]byte{}}
	bars := request
	if request.Post.Media != nil {
		media := *request.Post.Media
		if media.hasBars() {
			media.Carousel = true
			media.Bars = true
		}
		bars.Post.Media = &media
	}
	if err := loadAllPostAssets(client, &request, mergeMain, mediaCache); err != nil {
		return request, bars, err
	}
	return request, bars, nil
}

func (p renderPost) inTimezone(location *time.Location) renderPost {
	if p.CreatedTimestamp != 0 {
		p.CreatedAt = time.Unix(p.CreatedTimestamp, 0).In(location).Format("3:04 PM · Jan 2, 2006")
	}
	if p.Quote != nil {
		quote := p.Quote.inTimezone(location)
		p.Quote = &quote
	}
	return p
}

func (p *fxRichPost) replyChain(client *http.Client, translation translationSettings, depth int, posts *xPostCache) ([]renderPost, bool, error) {
	var chain []renderPost
	for len(chain) < replyDepthLimit(depth) && p.ReplyingToStatus != "" {
		id, err := strconv.ParseUint(p.ReplyingToStatus, 10, 64)
		if err != nil || id == 0 {
			return nil, false, fmt.Errorf("invalid FxTwitter reply parent")
		}
		link := &url.URL{Scheme: "https", Host: "x.com", Path: "/i/status/" + strconv.FormatUint(id, 10)}
		p, err = posts.fetch(client, link, translation.Target)
		if err != nil {
			return nil, false, err
		}
		if depth >= 0 {
			p.limitQuotes(depth - len(chain) - 1)
		}
		post, err := p.normalize(translation)
		if err != nil {
			return nil, false, err
		}
		chain = append(chain, post)
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, depth != 0 && p.ReplyingToStatus != "", nil
}

func (p renderPost) imageURLs() []string {
	var urls []string

	if p.AuthorAvatarURL != "" {
		urls = append(urls, p.AuthorAvatarURL)
	}
	urls = append(urls, p.Media.imageURLs()...)
	if p.Article != nil && p.Article.CoverMedia != nil {
		urls = append(urls, p.Article.CoverMedia.URL)
	}
	if p.Card != nil && p.Card.Image != nil {
		urls = append(urls, p.Card.Image.URL)
	}
	return urls
}

type postAssetRef struct {
	key      string
	fetchURL string
}

func collectPostAssets(p renderPost, seen map[string]bool, out *[]postAssetRef) error {
	multiPhoto := p.Media != nil && len(p.Media.Items) == 0 && len(p.Media.Photos) >= 2
	for _, u := range p.imageURLs() {
		if u == "" {
			return fmt.Errorf("FxTwitter response missing image URL")
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		fetchURL := xPreviewPhotoURL(u)
		if multiPhoto {
			fetchURL = xPhotoURL(u)
		}
		*out = append(*out, postAssetRef{key: u, fetchURL: fetchURL})
	}
	if p.Quote != nil {
		return collectPostAssets(*p.Quote, seen, out)
	}
	return nil
}

func preparePostPhotos(p renderPost, images map[string][]byte, mergePhotos bool) error {
	if p.Media != nil && len(p.Media.Items) == 0 && mergePhotos {
		if err := p.Media.preparePhotos(images); err != nil {
			return err
		}
	}
	if p.Quote != nil {
		return preparePostPhotos(*p.Quote, images, true)
	}
	return nil
}

func loadAllPostAssets(client *http.Client, request *renderRequest, mergeMain bool, mediaCache *mediaByteCache) error {
	seen := make(map[string]bool, len(request.Images))
	for k := range request.Images {
		seen[k] = true
	}
	var refs []postAssetRef
	if err := collectPostAssets(request.Post, seen, &refs); err != nil {
		return err
	}
	for _, p := range request.ReplyChain {
		if err := collectPostAssets(p, seen, &refs); err != nil {
			return err
		}
	}
	if len(refs) > 0 {
		downloaded := make([][]byte, len(refs))
		err := downloadGallery(len(refs), func(i int) error {
			data, err := mediaCache.fetch(client, refs[i].fetchURL, 10_000_000)
			downloaded[i] = data
			return err
		}, nil)
		if err != nil {
			return err
		}
		for i, ref := range refs {
			request.Images[ref.key] = downloaded[i]
		}
	}
	if err := preparePostPhotos(request.Post, request.Images, mergeMain); err != nil {
		return err
	}
	for _, p := range request.ReplyChain {
		if err := preparePostPhotos(p, request.Images, true); err != nil {
			return err
		}
	}
	return nil
}

func renderPostImage(request renderRequest) ([]byte, error) {
	data, err := runRenderer(request)
	if err != nil {
		return nil, err
	}
	if len(data) > 10_000_000 {
		return nil, fmt.Errorf("rendered JPEG exceeds Telegram size limit")
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("invalid rendered JPEG: %w", err)
	}
	width, height := config.Width, config.Height
	if width <= 0 || height <= 0 || width+height > 10000 || max(width, height) > 20*min(width, height) {
		return nil, fmt.Errorf("invalid rendered JPEG dimensions %dx%d", width, height)
	}
	return data, nil
}
func postImageID(link *url.URL, theme string) string {
	return "post-image:" + theme + ":" + strings.TrimPrefix(postViewID(link), "x:")
}
func postImageTheme(id string, link *url.URL) string {
	for _, option := range postImageThemeCatalog {
		for _, theme := range []string{option.ID, option.ID + "-bars"} {
			if id == postImageID(link, theme) || id == postImageID(link, theme)+":cached" {
				return theme
			}
		}
	}
	return ""
}
func findPostImage(db *sql.DB, id, theme, zone string, translation translationSettings) (tgbotapi.BaseInputMedia, error) {
	var file string
	var media tgbotapi.BaseInputMedia
	row := db.QueryRow(`SELECT file_id,caption,media_type FROM post_image_cache WHERE artwork_id=? AND theme=? AND timezone=? AND translation_key=? AND render_version=?`,
		id, theme, zone, translation.key(), postImageVersion)
	err := row.Scan(&file, &media.Caption, &media.Type)
	if err == sql.ErrNoRows {
		return media, nil
	}
	media.Media, media.ParseMode = tgbotapi.FileID(file), "HTML"
	return media, err
}
func postImageOptions(ctx context.Context, db *sql.DB, user int64, link *url.URL, previews *thumbnails, translation translationSettings, instant, placeholdersOnly bool) []any {
	zone, err := loadUserTimezone(db, user)
	if err != nil {
		log.Printf("loading post image timezone: %v", err)
		return nil
	}
	themes, err := loadPostImageThemes(db, user)
	if err != nil {
		log.Printf("loading post image themes: %v", err)
		return nil
	}

	ctx, span := startInlineSpan(ctx, "post_image.results")
	defer span.End()

	var metadata *thumbnailWork
	var onlyBars bool
	var earlyPost *fxRichPost
	var allowEarly bool
	if !placeholdersOnly {
		metadata = previews.start(ctx, xPostLink(link))
		span.AddLink(trace.Link{SpanContext: metadata.spanContext})
		wait := time.NewTimer(8 * time.Second)
		select {
		case <-metadata.sourceDone:
			onlyBars = metadata.moving || !metadata.sourceOK && !errors.Is(metadata.sourceErr, errNoXMedia)
			earlyPost = metadata.source.post
			allowEarly = metadata.sourceOK && metadata.source.hasDimensions()
		case <-ctx.Done():
			onlyBars = true
		case <-wait.C:
			onlyBars = true
		}
		wait.Stop()
	} else if previews != nil {
		earlyPost = previews.xPosts.peek(xPostLink(link))
	}

	ownMedia := previewPostMedia(earlyPost)
	metaHasBars := len(ownMedia) > 1
	metaDuplicateBars := earlyPost != nil && !onlyBars && len(ownMedia) > 4

	var work *postImagePreviewWork
	var barsAvailable chan bool
	if !instant {
		var wanted []string
		switch {
		case onlyBars:
			wanted = []string{themes.Light + "-bars", themes.Dark + "-bars"}
		case earlyPost != nil && (!metaHasBars || metaDuplicateBars):
			wanted = []string{themes.Light, themes.Dark}
		default:
			wanted = []string{themes.Light, themes.Dark, themes.Light + "-bars", themes.Dark + "-bars"}
		}
		work = previews.startPostImageThemes(ctx, link, zone, translation, wanted...)
		if !allowEarly {
			barsAvailable = make(chan bool, 1)
			go func() { barsAvailable <- work.postImageHasBars(ctx) }()
		}
	}

	showBars := true
	if allowEarly || (placeholdersOnly && earlyPost != nil) {
		showBars = metaHasBars
	} else if barsAvailable != nil {
		showBars = <-barsAvailable
	}
	duplicateBars := metaDuplicateBars || previews.duplicatePostImageBars(link, zone, translation, work)

	imageThemes := []string{themes.Light, themes.Dark, themes.Light + "-bars", themes.Dark + "-bars"}
	var selected []string
	for i, theme := range imageThemes {
		if i < 2 && !onlyBars || i >= 2 && (onlyBars || showBars && !duplicateBars) {
			selected = append(selected, theme)
		}
	}
	postImages := make([]chan map[string]any, len(selected))
	for i, theme := range selected {
		result := make(chan map[string]any, 1)
		postImages[i] = result
		go func(theme string) {
			result <- postImageResultEarly(ctx, db, link, theme, zone, translation, previews, work, earlyPost, allowEarly)
		}(theme)
	}
	results := make([]any, 0, len(postImages))
	for _, result := range postImages {
		results = append(results, <-result)
	}
	return results
}

func postImageResult(ctx context.Context, db *sql.DB, link *url.URL, theme, zone string, translation translationSettings, previews *thumbnails, work *postImagePreviewWork) map[string]any {
	return postImageResultEarly(ctx, db, link, theme, zone, translation, previews, work, nil, false)
}

func postImageResultEarly(ctx context.Context, db *sql.DB, link *url.URL, theme, zone string, translation translationSettings, previews *thumbnails, work *postImagePreviewWork, earlyPost *fxRichPost, allowEarly bool) map[string]any {
	_, span := startInlineSpan(ctx, "post_image.cache_lookup")
	media, err := findPostImage(db, postViewID(link), theme, zone, translation)
	inlineSpanError(span, err)
	span.SetAttributes(attribute.Bool("cache.hit", media.Type != ""))
	span.End()
	if err != nil {
		log.Printf("loading cached post image: %v", err)
	}
	result := inlinePhoto(previews.postImagePreviewEarly(ctx, link, theme, zone, translation, work, earlyPost, allowEarly))
	result["id"] = postImageID(link, theme)
	baseTheme := strings.TrimSuffix(theme, "-bars")
	result["title"] = "Post image · " + strings.ToUpper(baseTheme[:1]) + baseTheme[1:]
	if baseTheme != theme {
		result["title"] = result["title"].(string) + " · Bars"
	}
	if media.Type != "" {
		result["id"] = postImageID(link, theme) + ":cached"
	}
	result["input_message_content"] = map[string]any{
		"message_text": "Loading post image…", "disable_web_page_preview": true,
		"entities": []any{map[string]any{"type": "text_link", "offset": 0, "length": 19, "url": link.String()}},
	}
	wait := map[string]any{"text": "Please wait…", "disabled": map[string]any{}}
	result["reply_markup"] = map[string]any{"inline_keyboard": []any{[]any{wait}}}
	return result
}
func postImageMedia(ctx context.Context, db *sql.DB, link *url.URL, theme, zone string, translation translationSettings, previews *thumbnails) (any, error) {
	ctx, span := startInlineSpan(ctx, "post_image.materialize")
	defer span.End()

	_, lookup := startInlineSpan(ctx, "post_image.cache_lookup")
	cached, err := findPostImage(db, postViewID(link), theme, zone, translation)
	inlineSpanError(lookup, err)
	lookup.SetAttributes(attribute.Bool("cache.hit", cached.Type != ""))
	lookup.End()
	if err != nil {
		return nil, err
	}
	if cached.Type != "" {
		return postImageInput(cached), nil
	}
	if previews != nil {
		if variant := previews.existingPostImagePreview(link, theme, zone, translation); variant != nil {
			_, wait := startInlineSpan(ctx, "post_image.preview_wait")
			wait.AddLink(trace.Link{SpanContext: variant.spanContext})
			<-variant.done
			wait.End()
			if variant.request.hasMotion() {
				_, render := startInlineSpan(ctx, "post_image.render_media")
				media, err := renderPostMedia(link, variant.request)
				inlineSpanError(render, err)
				render.End()
				return media, err
			}
			photo, err := variant.photo()
			if err == nil {
				return photo, nil
			}
			log.Printf("reusing post image preview for %s (%s): %v", link, theme, err)
		}
	}
	_, prepare := startInlineSpan(ctx, "post_image.fetch_prepare")
	request, err := preparePostImage(link, theme, zone, translation)
	inlineSpanError(prepare, err)
	prepare.End()
	if err != nil {
		return nil, err
	}
	_, render := startInlineSpan(ctx, "post_image.render_media")
	media, err := renderPostMedia(link, request)
	inlineSpanError(render, err)
	render.End()
	return media, err
}

func postImageCaption(link *url.URL, request renderRequest) string {
	return fmt.Sprintf(`<a href="%s">%s</a>`,
		html.EscapeString(xPostLink(link).String()), html.EscapeString(request.Post.AuthorName))
}

func savePostImage(db *sql.DB, link *url.URL, theme, zone string, translation translationSettings, kind, fileID, caption string) error {
	_, err := db.Exec(`INSERT INTO post_image_cache(artwork_id,theme,timezone,translation_key,render_version,media_type,file_id,caption) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(artwork_id,theme,timezone,translation_key,render_version) DO UPDATE SET media_type=excluded.media_type,file_id=excluded.file_id,caption=excluded.caption`,
		postViewID(link), theme, zone, translation.key(), postImageVersion, kind, fileID, caption)
	return err
}

func sendPostImage(bot *tgbotapi.BotAPI, db *sql.DB, message *tgbotapi.Message, link *url.URL, theme string) error {
	zone, err := loadUserTimezone(db, message.From.ID)
	if err != nil {
		return err
	}
	translation, err := loadTranslationSettings(db, message.From.ID)
	if err != nil {
		return err
	}
	media, err := postImageMedia(context.Background(), db, link, theme, zone, translation, nil)
	if err != nil {
		return err
	}
	ids, err := sendPhotosWithIDs(bot, message.Chat.ID, message.MessageID, []any{media})
	if err != nil {
		return err
	}
	if len(ids) == 1 {
		base := mediaBase(media)
		if err := savePostImage(db, link, theme, zone, translation, base.Type, ids[0], base.Caption); err != nil {
			log.Printf("saving chat post image: %v", err)
		}
	}
	return nil
}

func editInlinePostImage(ctx context.Context, bot *tgbotapi.BotAPI, db *sql.DB, chosen *tgbotapi.ChosenInlineResult, cacheChat string, link *url.URL, theme string, previews *thumbnails, r *inlineRetry) error {
	zone, err := loadUserTimezone(db, chosen.From.ID)
	if err != nil {
		return err
	}
	translation, err := loadTranslationSettings(db, chosen.From.ID)
	if err != nil {
		return err
	}

	media, err := retryInline(r, func() (any, error) {
		return postImageMedia(ctx, db, link, theme, zone, translation, previews)
	})
	if err != nil {
		return err
	}
	base := mediaBase(media)
	file, cached := base.Media.(tgbotapi.FileID)
	if !cached {
		if isMovingMediaKind(base.Type) {
			inlineUploadStep(bot, chosen.InlineMessageID, 0, 1)
		}
		uploadCtx, upload := startInlineSpan(ctx, "post_image.cache_upload")
		_, id, err := cacheInlineMediaWithVideoRetry(telegramWithContext(bot, uploadCtx), cacheChat, media, true, r)
		inlineSpanError(upload, err)
		upload.End()
		if err != nil {
			return err
		}
		if isMovingMediaKind(base.Type) {
			inlineUploadStep(bot, chosen.InlineMessageID, 1, 1)
		}
		if err := savePostImage(db, link, theme, zone, translation, base.Type, id, base.Caption); err != nil {
			log.Printf("saving inline post image: %v", err)
		}
		file = tgbotapi.FileID(id)
	}
	payload, err := json.Marshal(map[string]any{
		"type": base.Type, "media": file, "caption": base.Caption, "parse_mode": base.ParseMode,
	})
	if err != nil {
		return err
	}
	params := tgbotapi.Params{
		"inline_message_id": chosen.InlineMessageID, "media": string(payload),
		"reply_markup": `{"inline_keyboard":[]}`,
	}
	if err := editInlineMessage(bot, r, "editMessageMedia", params); err != nil {
		return err
	}
	if err := recordInlineSelection(ctx, db, chosen.From.ID, artworkID(xPostLink(link))); err != nil {
		log.Printf("recording inline post image selection: %v", err)
	}
	return nil
}
