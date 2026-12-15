package main

import (
	"bytes"
	"context"
	"go.opentelemetry.io/otel/trace"
	"image/jpeg"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const postTextPreviewVersion = 12

type postTextPreviewWork struct {
	spanContext   trace.SpanContext
	done          chan struct{}
	thumbnail     []byte
	large         []byte
	width, height int
	err           error
	finished      time.Time
}

func (t *thumbnails) startPostTextPreview(ctx context.Context, link *url.URL, translation translationSettings) *postTextPreviewWork {
	link = withPostDepth(link, xPostDepth(link))
	key := postViewID(link) + ":" + translation.key()
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, work := range t.postTextWork {
		if !work.finished.IsZero() && time.Since(work.finished) >= 5*time.Minute {
			delete(t.postTextWork, k)
		}
	}
	if work := t.postTextWork[key]; work != nil {
		return work
	}
	work := &postTextPreviewWork{done: make(chan struct{})}
	t.postTextWork[key] = work
	ctx, span := startInlineBackground(ctx, "post_text.preview_work")
	work.spanContext = span.SpanContext()
	go func() {
		defer span.End()
		_, queue := startInlineSpan(ctx, "preview.worker_wait")
		t.workers <- struct{}{}
		queue.End()
		blocks, err := t.postTextPreviewBlocks(ctx, link, translation)
		if err == nil {
			work.thumbnail, work.large, work.width, work.height, err = t.renderMessagePreview(ctx, blocks)
		}
		<-t.workers
		t.mu.Lock()
		inlineSpanError(span, err)
		work.err, work.finished = err, time.Now()
		if err != nil {
			delete(t.postTextWork, key)
		}
		close(work.done)
		t.mu.Unlock()
	}()
	return work
}

func (t *thumbnails) postTextPreviewURL(link *url.URL, translation translationSettings, width, height int, fallback bool) previewPhoto {
	address := *t.base
	address.Path += "/post-text-preview"
	q := url.Values{
		"url": {withPostDepth(link, xPostDepth(link)).String()},
		"v":   {strconv.Itoa(postTextPreviewVersion)},
	}
	if translation.Target != "" {
		translation.setPreviewParams(q)
	}
	if fallback {
		q.Set("fb", "1")
	}
	address.RawQuery = q.Encode()
	u := address.String()
	return previewPhoto{photoURL: u + "&size=large", thumbnailURL: u, width: width, height: height}
}

func (t *thumbnails) postTextPreviewEarly(ctx context.Context, link *url.URL, translation translationSettings, instant bool, earlyPost *fxRichPost, allowEarly bool) previewPhoto {
	placeholder := t.postTextPhoto(translation.Target != "")
	if instant {
		return placeholder
	}
	work := t.startPostTextPreview(ctx, link, translation)
	_, span := startInlineSpan(ctx, "post_text.preview_wait")
	defer span.End()
	span.AddLink(trace.Link{SpanContext: work.spanContext})
	select {
	case <-work.done:
		if work.err == nil {
			return t.postTextPreviewURL(link, translation, work.width, work.height, false)
		}
		inlineSpanError(span, work.err)
		log.Printf("generating post text preview for %s: %v", link, work.err)
		return placeholder
	default:
	}
	if allowEarly {
		w, h := estimatePostTextDimensions(earlyPost, t.botUsername())
		return t.postTextPreviewURL(link, translation, w, h, true)
	}
	wait := time.NewTimer(8 * time.Second)
	defer wait.Stop()
	select {
	case <-work.done:
		if work.err == nil {
			return t.postTextPreviewURL(link, translation, work.width, work.height, false)
		}
		inlineSpanError(span, work.err)
		log.Printf("generating post text preview for %s: %v", link, work.err)
	case <-ctx.Done():
		w, h := estimatePostTextDimensions(earlyPost, t.botUsername())
		return t.postTextPreviewURL(link, translation, w, h, true)
	case <-wait.C:
		inlineSpanError(span, context.DeadlineExceeded)
	}
	return placeholder
}

func (t *thumbnails) servePostTextPreview(w http.ResponseWriter, r *http.Request) {
	ctx, span := startInlineRoot(r.Context(), "preview.post_text.http", time.Now())
	defer span.End()
	q := r.URL.Query()
	link := inlineLink(q.Get("url"))
	size := q.Get("size")
	if link == nil || !xLinkHosts[strings.ToLower(link.Host)] || size != "" && size != "large" {
		http.Error(w, "invalid preview request", http.StatusBadRequest)
		return
	}
	translation, ok := previewTranslation(q, translationSettings{})
	if !ok {
		http.Error(w, "invalid translation settings", http.StatusBadRequest)
		return
	}

	work := t.startPostTextPreview(ctx, link, translation)
	span.AddLink(trace.Link{SpanContext: work.spanContext})
	select {
	case <-r.Context().Done():
		return
	case <-work.done:
		if work.err != nil {
			inlineSpanError(span, work.err)
			log.Printf("generating post text preview for %s: %v", link, work.err)
			if q.Get("fb") == "1" {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(t.postTextIcons[translation.Target != ""])
				return
			}
			http.Error(w, "post text preview generation failed", http.StatusBadGateway)
			return
		}
		data := work.thumbnail
		if size == "large" {
			data = work.large
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	}
}

func previewPostMedia(post *fxRichPost) []thumbnailMedia {
	if post == nil || post.Media == nil {
		return nil
	}
	items := post.Media.All
	if len(items) == 0 {
		items = append([]fxImage(nil), post.Media.Photos...)
		for _, video := range post.Media.Videos {
			if video.Type == "" {
				video.Type = "video"
			}
			items = append(items, video)
		}
	}
	media := make([]thumbnailMedia, 0, len(items))
	for _, item := range items {
		entry := thumbnailMedia{
			Type: item.Type, URL: item.URL, ThumbnailURL: item.ThumbnailURL,
			Width: item.Width, Height: item.Height,
		}
		media = append(media, entry)
	}
	return media
}

func (t *thumbnails) postTextMediaBlock(items []thumbnailMedia, carousel bool) (previewBlock, error) {
	count := 1
	if carousel {
		count = len(items)
		items = items[:1]
	}
	video := slices.ContainsFunc(items, thumbnailMedia.moving)
	posters := make([]thumbnailMedia, len(items))
	for i, item := range items {
		address := item.URL
		if item.moving() {
			address = item.ThumbnailURL
		}
		if address == "" {
			return previewBlock{Kind: "media", Image: t.postTextIcons[false], Video: video, Count: count}, nil
		}
		posters[i] = thumbnailMedia{Type: "photo", URL: address}
	}
	if len(posters) == 1 {
		data, err := t.mediaCache.fetch(t.client, xPreviewPhotoURL(posters[0].URL), 10_000_000)
		if err != nil {
			return previewBlock{}, err
		}
		return previewBlock{Kind: "media", Image: data, Video: video, Count: count}, nil
	}
	source := thumbnailSource{media: posters}
	media, err := t.downloadSource(source)
	if err != nil {
		return previewBlock{}, err
	}
	img, _, err := t.mergeSource(media, "1")
	if err != nil {
		return previewBlock{}, err
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 85}); err != nil {
		return previewBlock{}, err
	}
	return previewBlock{Kind: "media", Image: encoded.Bytes(), Video: video, Count: count}, nil
}

func (t *thumbnails) postTextPreviewBlocks(ctx context.Context, link *url.URL, translation translationSettings) ([]previewBlock, error) {
	_, span := startInlineSpan(ctx, "post_text.fetch")
	post, parents, more, err := loadXPostThreadCached(t.client, link, t.xPosts, translation)
	inlineSpanError(span, err)
	span.End()
	if err != nil {
		return nil, err
	}
	for _, p := range []*fxRichPost{post, post.Quote} {
		if _, err := xPostAttachments(p); err != nil {
			return nil, err
		}
	}
	return t.richPostPreviewBlocks(post, parents, more, translation.Target)
}

func previewReplyThread(parents []*fxRichPost, more bool) []previewBlock {
	if len(parents) == 0 && !more {
		return nil
	}
	blocks := []previewBlock{{Kind: "text", Text: "Reply thread on X:"}}
	if more {
		blocks = append(blocks, previewBlock{Kind: "text", Text: "…"})
	}
	for _, parent := range parents {
		blocks = append(blocks, previewBlock{Kind: "quote", Text: parent.Author.Name})
	}
	return blocks
}

func (t *thumbnails) richPostPreviewBlocks(post *fxRichPost, parents []*fxRichPost, more bool, target string) ([]previewBlock, error) {
	polls := limitRichPostText(post, parents)
	var blocks []previewBlock
	// Gallery clients can hide result titles, and only collapsed replies may be translated.
	if target != "" {
		blocks = append(blocks, previewBlock{Kind: "author", Text: "Translate to " + languageName(target)})
	}
	blocks = append(blocks, previewReplyThread(parents, more)...)
	author := post.Author.Name + " on X"
	if len(parents) > 0 || more {
		author = post.Author.Name + ":"
	}
	blocks = append(blocks, previewBlock{Kind: "author", Text: author})
	if post.Text != "" {
		blocks = append(blocks, previewBlock{Kind: "text", Text: post.Text})
	}
	if polls[post] != "" {
		blocks = append(blocks, previewBlock{Kind: "text", Text: polls[post]})
	}
	if own := previewPostMedia(post); len(own) > 0 {
		media, err := t.postTextMediaBlock(own, true)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, media)
	}
	if post.Quote != nil {
		blocks = append(blocks, previewBlock{Kind: "quote", Text: post.Quote.Author.Name})
	}
	return blocks, nil
}
