package main

import (
	"context"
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

type postImagePreviewWork struct {
	spanContext trace.SpanContext
	variants    map[string]*postImagePreviewVariant
	prepared    chan struct{}
	request     renderRequest
	bars        renderRequest
	prepareErr  error
	barsKnown   bool
	hasBars     bool
	active      int
	failed      bool
	finished    time.Time
}
type postImagePreviewVariant struct {
	request                  renderRequest
	spanContext              trace.SpanContext
	done                     chan struct{}
	data, preview, thumbnail []byte
	width, height            int
	caption                  string
	err                      error
}

func (t *thumbnails) startPostImagePreview(ctx context.Context, link *url.URL, zone string, translation translationSettings, themes ...string) *postImagePreviewWork {
	exact := make([]string, 0, len(themes)*2)
	for _, base := range themes {
		exact = append(exact, base, base+"-bars")
	}
	return t.startPostImageThemes(ctx, link, zone, translation, exact...)
}

func (t *thumbnails) startPostImageThemes(ctx context.Context, link *url.URL, zone string, translation translationSettings, exactThemes ...string) *postImagePreviewWork {
	link = withPostDepth(link, xPostDepth(link))
	key := postImagePreviewKey(link, zone, translation)

	t.mu.Lock()
	defer t.mu.Unlock()
	for k, work := range t.postImageWork {
		if !work.finished.IsZero() && time.Since(work.finished) >= 5*time.Minute {
			delete(t.postImageWork, k)
		}
	}
	work := t.postImageWork[key]
	if work == nil {
		work = &postImagePreviewWork{prepared: make(chan struct{}), variants: make(map[string]*postImagePreviewVariant)}
		t.postImageWork[key] = work
		workCtx, span := startInlineBackground(ctx, "post_image.prepare")
		work.spanContext = span.SpanContext()
		go func() {
			defer span.End()
			_, queue := startInlineSpan(workCtx, "preview.worker_wait")
			t.workers <- struct{}{}
			queue.End()
			req, barsReq, prepErr := preparePostImageVariantsCached(
				t.client, link, zone, translation, true, t.xPosts, t.mediaCache,
			)
			work.request, work.bars, work.prepareErr = req, barsReq, prepErr
			inlineSpanError(span, work.prepareErr)
			work.barsKnown = work.prepareErr == nil
			work.hasBars = work.bars.Post.Media.hasBars()
			close(work.prepared)
			<-t.workers
		}()
	}
	for _, theme := range exactThemes {
		t.startPostImageVariant(ctx, work, link, key, theme)
	}
	return work
}

func (t *thumbnails) startPostImageVariant(ctx context.Context, work *postImagePreviewWork, link *url.URL, key, theme string) {
	if work.variants[theme] != nil {
		return
	}
	variant := &postImagePreviewVariant{done: make(chan struct{})}
	work.variants[theme] = variant
	work.active++
	work.finished = time.Time{}

	bars := strings.HasSuffix(theme, "-bars")
	ctx, span := startInlineBackground(ctx, "post_image.variant", attribute.Bool("preview.bars", bars))
	variant.spanContext = span.SpanContext()
	span.AddLink(trace.Link{SpanContext: work.spanContext})
	go func() {
		defer span.End()
		_, wait := startInlineSpan(ctx, "preview.prepare_wait")
		<-work.prepared
		wait.End()
		if bars && (work.duplicateBars() || work.barsKnown && !work.hasBars) {
			t.mu.Lock()
			normal := work.variants[strings.TrimSuffix(theme, "-bars")]
			t.mu.Unlock()
			if normal != nil {
				<-normal.done
				variant.request = normal.request
				variant.data, variant.preview, variant.thumbnail = normal.data, normal.preview, normal.thumbnail
				variant.width, variant.height = normal.width, normal.height
				variant.caption, variant.err = normal.caption, normal.err
				close(variant.done)
			} else {
				_, queue := startInlineSpan(ctx, "preview.worker_wait")
				t.workers <- struct{}{}
				queue.End()
				variant.render(ctx, t, link, work.bars, theme, work.prepareErr)
				<-t.workers
			}
		} else {
			_, queue := startInlineSpan(ctx, "preview.worker_wait")
			t.workers <- struct{}{}
			queue.End()
			request := work.request
			if bars {
				request = work.bars
			}
			variant.render(ctx, t, link, request, theme, work.prepareErr)
			<-t.workers
		}
		t.mu.Lock()
		inlineSpanError(span, variant.err)
		work.failed = work.failed || variant.err != nil
		work.active--
		if work.active == 0 {
			work.finished = time.Now()
			if work.failed {
				delete(t.postImageWork, key)
			}
		}
		t.mu.Unlock()
	}()
}

func (variant *postImagePreviewVariant) render(ctx context.Context, t *thumbnails, link *url.URL, request renderRequest, theme string, prepareErr error) {
	defer close(variant.done)
	variant.err = prepareErr
	if prepareErr != nil {
		return
	}
	request.Theme = strings.TrimSuffix(theme, "-bars")
	variant.request = request
	variant.caption = postImageCaption(link, request)
	_, render := startInlineSpan(ctx, "post_image.render")
	variant.data, variant.err = renderPostImage(request)
	inlineSpanError(render, variant.err)
	render.End()
	if variant.err != nil {
		return
	}
	blocks := []previewBlock{
		{Kind: "media", Image: variant.data, Video: request.hasMotion(), Count: 1},
		{Kind: "caption", Text: request.Post.AuthorName},
	}
	variant.thumbnail, variant.preview, variant.width, variant.height, variant.err = t.renderMessagePreview(ctx, blocks)
}

func (work *postImagePreviewWork) duplicateBars() bool {
	media := work.request.Post.Media
	return work.prepareErr == nil && media != nil && len(media.Items) == 0 && media.Carousel
}

func (t *thumbnails) duplicatePostImageBars(link *url.URL, zone string, translation translationSettings, work *postImagePreviewWork) bool {
	if work == nil {
		t.mu.Lock()
		work = t.postImageWork[postImagePreviewKey(link, zone, translation)]
		t.mu.Unlock()
	}
	if work != nil {
		select {
		case <-work.prepared:
			return work.duplicateBars()
		default:
		}
	}
	return false
}

func (work *postImagePreviewWork) postImageHasBars(ctx context.Context) bool {
	wait := time.NewTimer(8 * time.Second)
	defer wait.Stop()
	select {
	case <-work.prepared:
		return !work.barsKnown || work.hasBars
	case <-ctx.Done():
		return true
	case <-wait.C:
		return true
	}
}

func (t *thumbnails) postImagePreviewURL(link *url.URL, theme, zone string, translation translationSettings, width, height int, fallback bool) previewPhoto {
	address := *t.base
	address.Path += "/post-image-preview"
	q := url.Values{
		"url": {withPostDepth(link, xPostDepth(link)).String()}, "theme": {theme},
		"tz": {zone}, "v": {strconv.Itoa(postImageVersion)}, "frame": {strconv.Itoa(thumbnailRenderVersion)},
	}
	translation.setPreviewParams(q)
	if fallback {
		q.Set("fb", "1")
	}
	address.RawQuery = q.Encode()
	u := address.String()
	return previewPhoto{photoURL: u + "&size=large", thumbnailURL: u, width: width, height: height}
}

func (t *thumbnails) postImagePreview(ctx context.Context, link *url.URL, theme, zone string, translation translationSettings, work *postImagePreviewWork) previewPhoto {
	return t.postImagePreviewEarly(ctx, link, theme, zone, translation, work, nil, false)
}

func (t *thumbnails) postImagePreviewEarly(ctx context.Context, link *url.URL, theme, zone string, translation translationSettings, work *postImagePreviewWork, earlyPost *fxRichPost, allowEarly bool) previewPhoto {
	if work == nil {
		return t.postImagePlaceholder(strings.TrimSuffix(theme, "-bars"))
	}
	_, span := startInlineSpan(ctx, "post_image.preview_wait")
	defer span.End()
	link = withPostDepth(link, xPostDepth(link))
	t.mu.Lock()
	variant := work.variants[theme]
	t.mu.Unlock()
	if variant == nil {
		return t.postImagePlaceholder(strings.TrimSuffix(theme, "-bars"))
	}
	span.AddLink(trace.Link{SpanContext: variant.spanContext})

	select {
	case <-variant.done:
		if variant.err == nil {
			return t.postImagePreviewURL(link, theme, zone, translation, variant.width, variant.height, false)
		}
		inlineSpanError(span, variant.err)
		log.Printf("generating post image preview for %s (%s): %v", link, theme, variant.err)
		return t.postImagePlaceholder(strings.TrimSuffix(theme, "-bars"))
	default:
	}

	if allowEarly {
		w, h := estimatePostImageDimensions(earlyPost, t.botUsername())
		return t.postImagePreviewURL(link, theme, zone, translation, w, h, true)
	}

	wait := time.NewTimer(8 * time.Second)
	defer wait.Stop()
	select {
	case <-variant.done:
		if variant.err == nil {
			return t.postImagePreviewURL(link, theme, zone, translation, variant.width, variant.height, false)
		}
		inlineSpanError(span, variant.err)
		log.Printf("generating post image preview for %s (%s): %v", link, theme, variant.err)
	case <-ctx.Done():
		w, h := estimatePostImageDimensions(earlyPost, t.botUsername())
		return t.postImagePreviewURL(link, theme, zone, translation, w, h, true)
	case <-wait.C:
		inlineSpanError(span, context.DeadlineExceeded)
	}
	return t.postImagePlaceholder(strings.TrimSuffix(theme, "-bars"))
}

func postImagePreviewKey(link *url.URL, zone string, translation translationSettings) string {
	return postViewID(link) + ":" + zone + ":" + translation.key()
}

func (t *thumbnails) existingPostImagePreview(link *url.URL, theme, zone string, translation translationSettings) *postImagePreviewVariant {
	t.mu.Lock()
	defer t.mu.Unlock()
	if work := t.postImageWork[postImagePreviewKey(link, zone, translation)]; work != nil {
		return work.variants[theme]
	}
	return nil
}

func (variant *postImagePreviewVariant) photo() (tgbotapi.InputMediaPhoto, error) {
	<-variant.done
	if variant.err != nil {
		return tgbotapi.InputMediaPhoto{}, variant.err
	}
	photo := tgbotapi.NewInputMediaPhoto(tgbotapi.FileBytes{Name: "post.jpg", Bytes: variant.data})
	photo.Caption, photo.ParseMode = variant.caption, "HTML"
	return photo, nil
}

func (t *thumbnails) servePostImagePreview(w http.ResponseWriter, r *http.Request) {
	ctx, span := startInlineRoot(r.Context(), "preview.post_image.http", time.Now())
	defer span.End()
	for _, size := range r.URL.Query()["size"] {
		if size != "large" {
			http.Error(w, "invalid size", http.StatusBadRequest)
			return
		}
	}

	link := inlineLink(r.URL.Query().Get("url"))
	theme := r.URL.Query().Get("theme")
	zone := r.URL.Query().Get("tz")
	if zone == "" {
		zone = defaultTimezone
	}
	if _, err := time.LoadLocation(zone); err != nil {
		http.Error(w, "invalid timezone", http.StatusBadRequest)
		return
	}
	_, validTheme := themeOption(strings.TrimSuffix(theme, "-bars"))
	if link == nil || !xLinkHosts[strings.ToLower(link.Host)] || !validTheme {
		http.Error(w, "invalid URL or theme", http.StatusBadRequest)
		return
	}

	translation, ok := previewTranslation(r.URL.Query(), defaultTranslationSettings())
	if !ok {
		http.Error(w, "invalid translation settings", http.StatusBadRequest)
		return
	}
	work := t.startPostImageThemes(ctx, link, zone, translation, theme)
	t.mu.Lock()
	variant := work.variants[theme]
	t.mu.Unlock()
	span.AddLink(trace.Link{SpanContext: variant.spanContext})
	select {
	case <-r.Context().Done():
		return
	case <-variant.done:
		if variant.err != nil {
			inlineSpanError(span, variant.err)
			log.Printf("generating post image preview for %s (%s): %v", link, theme, variant.err)
			if r.URL.Query().Get("fb") == "1" {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(t.postImages[strings.TrimSuffix(theme, "-bars")])
				return
			}
			http.Error(w, "post image preview generation failed", http.StatusBadGateway)
			return
		}
		data := variant.thumbnail
		if r.URL.Query().Get("size") == "large" {
			data = variant.preview
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	}
}
