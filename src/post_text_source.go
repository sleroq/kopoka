package main

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
)

func replyDepthLimit(depth int) int {
	if depth < 0 {
		return 3
	}
	return depth
}

func (p *fxRichPost) limitQuotes(depth int) {
	if depth < 0 {
		return
	}
	for depth > 0 && p.Quote != nil {
		p = p.Quote
		depth--
	}
	p.Quote = nil
}

// Only consult metadata already fetched for previews. Instant and fallback
// results must not wait on extra requests to identify the source language.
func (posts *xPostCache) offersTranslation(link *url.URL, translation translationSettings) bool {
	depth := xPostDepth(link)
	for level := 0; ; level++ {
		post := posts.peekTranslation(link, translation.Target)
		if post == nil || translation.translates(post.sourceLanguage()) {
			return true
		}
		if post.Quote != nil && level != depth && translation.translates(post.Quote.sourceLanguage()) {
			return true
		}
		if level >= replyDepthLimit(depth) || post.ReplyingToStatus == "" {
			return false
		}
		link = &url.URL{Scheme: "https", Host: "x.com", Path: "/i/status/" + post.ReplyingToStatus}
	}
}

func (p *fxRichPost) translateThreadText(translation translationSettings) {
	for ; p != nil; p = p.Quote {
		text, source := p.displayText(translation)
		if source != "" {
			text = "Translated from " + source + "\n" + text
		}
		p.Text = text
	}
}

func loadXPostThread(client *http.Client, link *url.URL) (post *fxRichPost, parents []*fxRichPost, more bool, err error) {
	return loadXPostThreadCached(client, link, nil, translationSettings{})
}

func loadXPostThreadCached(client *http.Client, link *url.URL, posts *xPostCache, translation translationSettings) (post *fxRichPost, parents []*fxRichPost, more bool, err error) {
	postLink := xPostLink(link)
	post, err = posts.fetch(client, postLink, translation.Target)
	if err != nil {
		return nil, nil, false, err
	}
	if post.Author.Name == "" {
		return nil, nil, false, fmt.Errorf("FxTwitter response missing author name")
	}
	if post.URL == "" {
		post.URL = postLink.String()
	}

	depth := xPostDepth(link)
	post.limitQuotes(depth)
	post.translateThreadText(translation)
	current := post
	for len(parents) < replyDepthLimit(depth) && current.ReplyingToStatus != "" {
		id, parseErr := strconv.ParseUint(current.ReplyingToStatus, 10, 64)
		if parseErr != nil || id == 0 {
			log.Printf("invalid FxTwitter reply parent %q", current.ReplyingToStatus)
			more = true
			break
		}
		parentLink := &url.URL{Scheme: "https", Host: "x.com", Path: "/i/status/" + strconv.FormatUint(id, 10)}
		parent, fetchErr := posts.fetch(client, parentLink, translation.Target)
		if fetchErr != nil {
			log.Printf("fetching FxTwitter reply parent %s: %v", parentLink, fetchErr)
			more = true
			break
		}
		if parent.Author.Name == "" {
			log.Printf("FxTwitter reply parent %s missing author name", parentLink)
			more = true
			break
		}
		if parent.URL == "" {
			parent.URL = parentLink.String()
		}
		if depth >= 0 {
			parent.limitQuotes(depth - len(parents) - 1)
		}
		parent.translateThreadText(translation)
		parents = append(parents, parent)
		current = parent
	}
	more = more || depth != 0 && current.ReplyingToStatus != ""
	for i, j := 0, len(parents)-1; i < j; i, j = i+1, j-1 {
		parents[i], parents[j] = parents[j], parents[i]
	}
	return post, parents, more, nil
}
