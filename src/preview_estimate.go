package main

import (
	"math"
	"strings"
	"unicode/utf8"
)

// Geometry constants matching renderer/src/preview.rs (384px CSS viewport @ 2x DPR = 768px).
const (
	previewViewportCSS = 384.0
	previewMediaCSS    = 344.0
	previewDPR         = 2.0
	previewWidthPx     = 768
	previewChromeCSS   = 64.0 // 40px root padding + 24px bubble padding
	previewBotCSS      = 26.0 // 13px * 1.35 + 8px gap
	previewCaptionCSS  = 28.0 // 15px * 1.35 + 8px gap
)

func (s thumbnailSource) hasDimensions() bool {
	if len(s.media) == 0 {
		return false
	}
	for _, item := range s.media {
		if item.Width <= 0 || item.Height <= 0 {
			return false
		}
	}
	return true
}

func previewMediaHeightCSS(width, height int, video bool) float64 {
	if width <= 0 || height <= 0 {
		return previewMediaCSS
	}
	maxH := 400.0
	if video {
		maxH = previewMediaCSS * 16.0 / 9.0
	}
	h := previewMediaCSS * float64(height) / float64(width)
	return min(maxH, max(70.0, h))
}

func mergedSourceDimensions(media []thumbnailMedia, bars bool) (width, height int, ok bool) {
	if len(media) < 2 {
		return 0, 0, false
	}
	for _, item := range media {
		if item.Width <= 0 || item.Height <= 0 {
			return 0, 0, false
		}
		height = max(height, item.Height)
	}
	for _, item := range media {
		if item.Height != height {
			width += max(1, (item.Width*height+item.Height/2)/item.Height)
		} else {
			width += item.Width
		}
	}
	if bars {
		gap := max(1, height*8/905)
		width += gap * (len(media) - 1)
	}
	return width, height, true
}

func mergedDimensionsValid(width, height int) bool {
	return width > 0 && height > 0 && width+height <= 10000 && width <= 20*height && height <= 20*width
}

func estimateThumbnailDimensions(source thumbnailSource, mode, botName string) (int, int) {
	var srcW, srcH int
	video := source.video
	if mode != "" {
		w, h, ok := mergedSourceDimensions(source.media, mode == "bars")
		if ok {
			srcW, srcH = w, h
		}
		for _, item := range source.media {
			video = video || item.moving()
		}
	} else if len(source.media) > 0 {
		srcW, srcH = source.media[0].Width, source.media[0].Height
		video = video || source.media[0].moving()
	}
	cssH := previewChromeCSS + previewMediaHeightCSS(srcW, srcH, video)
	if botName != "" {
		cssH += previewBotCSS
	}
	if source.author != "" {
		cssH += previewCaptionCSS
	}
	return previewWidthPx, max(1, int(math.Round(cssH*previewDPR)))
}

func estimateTextLines(text string, charsPerLine int) int {
	if text == "" {
		return 0
	}
	lines := 0
	for part := range strings.SplitSeq(text, "\n") {
		n := utf8.RuneCountInString(part)
		lines += max(1, (n+charsPerLine-1)/charsPerLine)
	}
	return lines
}

func estimatePostImageDimensions(post *fxRichPost, botName string) (int, int) {
	if post == nil {
		// Standard 3:4 portrait bubble when no metadata is available.
		return previewWidthPx, 1024
	}
	// Estimate card CSS height at 550px width (content 502px), then map through preview.rs media clamp.
	cardH := 150.0 + float64(estimateTextLines(post.Text, 52))*22.4
	moving := false
	if post.Media != nil {
		items := post.Media.All
		if len(items) == 0 {
			items = append(append([]fxImage(nil), post.Media.Photos...), post.Media.Videos...)
		}
		for _, item := range items {
			if item.Type == "video" || item.Type == "gif" {
				moving = true
			}
		}
		if len(items) == 1 && items[0].Width > 0 && items[0].Height > 0 {
			cardH += 502.0 * float64(items[0].Height) / float64(items[0].Width)
		} else if len(items) > 1 {
			cardH += 360.0
		}
	}
	if post.Quote != nil {
		cardH += 160.0 + float64(estimateTextLines(post.Quote.Text, 48))*20.0
	}
	if post.ReplyingToStatus != "" {
		cardH += 140.0
	}
	if post.Poll != nil {
		cardH += float64(len(post.Poll.Choices))*42.0 + 36.0
	}
	if post.Card != nil || post.Article != nil {
		cardH += 220.0
	}

	cssH := previewChromeCSS + previewMediaHeightCSS(550, int(math.Round(cardH)), moving) + previewCaptionCSS
	if botName != "" {
		cssH += previewBotCSS
	}
	return previewWidthPx, max(1, int(math.Round(cssH*previewDPR)))
}

func estimatePostTextDimensions(post *fxRichPost, botName string) (int, int) {
	if post == nil {
		return previewWidthPx, 900
	}
	cssH := previewChromeCSS + previewCaptionCSS // author line
	if botName != "" {
		cssH += previewBotCSS
	}
	if post.ReplyingToStatus != "" {
		cssH += 64.0
	}
	if post.Text != "" {
		lines := min(estimateTextLines(post.Text, 40), 10)
		cssH += float64(lines)*20.25 + 8.0
	}
	if post.Poll != nil {
		cssH += float64(len(post.Poll.Choices)+1)*20.25 + 8.0
	}
	if own := previewPostMedia(post); len(own) > 0 {
		cssH += previewMediaHeightCSS(own[0].Width, own[0].Height, own[0].moving()) + 8.0
	}
	if post.Quote != nil {
		cssH += 28.0
	}
	return previewWidthPx, max(1, int(math.Round(cssH*previewDPR)))
}
