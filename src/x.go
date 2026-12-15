package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var xLinkHosts = map[string]bool{
	"x.com": true, "twitter.com": true, "fxtwitter.com": true, "fixupx.com": true,
	"vxtwitter.com": true, "fixvx.com": true, "twittpr.com": true, "xfixup.com": true,
	"twitterez.com": true, "xeezz.com": true, "mbedfx.app": true,
	"megapenispoopenfarten.sex": true, "forsen.sex": true, "sorryifuckedyour.mom": true,
	"hotsinglesnear.you": true, "girlcockx.com": true, "hitlerx.com": true,
	"peepeepoopoodumdumtwitterx.org": true, "skibidix.com": true, "yiffx.com": true,
	"imthehottest18yearoldononlyfansx.com": true, "cunnyx.com": true, "boycuntx.com": true,
	"autistic.kids": true, "yaoisex.com": true, "niggerfaggotx.com": true, "gockx.com": true,
	"boypussyx.com": true, "forsenx.com": true, "ucobx.com": true, "catgirlsex.com": true,
	"stupidpenisx.com": true, "hotyurisex.com": true, "mpregx.com": true,
	"furryfeetx.com": true, "jobna.me": true, "boberx.com": true, "catgirlx.com": true,
	"chudx.com": true, "dammitx.com": true, "didyx.com": true, "dormiex.com": true,
	"elonmuskisan.uglyunfunnynazimanchildwithabrokenpenisx.com": true, "enbysex.com": true,
	"epsteinx.com": true, "fatbitchesx.com": true, "femboysx.com": true, "fixgirldix.com": true,
	"fuckelonx.com": true, "glorpx.com": true, "goatsx.com": true, "goyimx.com": true,
	"gubbyx.com": true, "hotyaoisex.com": true, "imthehottest18year01donon1yfansx.com": true,
	"juicyhagcunny.org": true, "kittycockx.com": true, "igb45.com": true,
	"lilgayboy45.com": true, "egapenispoopenfarten.sex": true, "meowerx.com": true,
	"pankomanko.com": true, "pawbsx.com": true, "pinkcatx.com": true,
	"pregnantmanx.com": true, "puppygirlsex.com": true, "samekosabax.com": true,
	"sandycheekscockvorex.com": true, "shimonx.com": true, "silver.gay": true,
}

type xMedia struct {
	Type         string   `json:"type"`
	URL          string   `json:"url"`
	FallbackURLs []string `json:"-"`
}

type xPost struct {
	Text   string
	Author string
	Media  []xMedia
}

func xMediaSelection(link *url.URL) (string, int) {
	parts := strings.Split(link.Path, "/")
	if len(parts) != 6 || parts[0] != "" || parts[1] == "" || parts[2] != "status" || (parts[4] != "photo" && parts[4] != "video" && parts[4] != "media") {
		return "", 0
	}
	id, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil || id == 0 {
		return "", 0
	}
	n, err := strconv.Atoi(parts[5])
	if err != nil || n <= 0 || strings.Trim(parts[5], "0123456789") != "" {
		return "", 0
	}
	return parts[4], n
}

func xPhotoIndex(link *url.URL) int {
	kind, index := xMediaSelection(link)
	if kind == "photo" {
		return index
	}
	return 0
}

func xMediaMatches(selection, kind string) bool {
	switch selection {
	case "photo":
		return kind == "" || kind == "photo"
	case "video":
		return kind == "video" || kind == "gif"
	case "media":
		return kind == "" || kind == "photo" || kind == "video" || kind == "gif"
	}
	return false
}

func xPostLink(link *url.URL) *url.URL {
	copy := *link
	if _, index := xMediaSelection(link); index > 0 {
		copy.Path = strings.Join(strings.Split(link.Path, "/")[:4], "/")
		copy.RawPath = ""
	}
	if query := link.Query(); query.Has("depth") && xLinkHosts[strings.ToLower(link.Host)] {
		query.Del("depth")
		copy.RawQuery = query.Encode()
	}
	return &copy
}

func xPostDepth(link *url.URL) int {
	depth, err := strconv.ParseUint(link.Query().Get("depth"), 10, strconv.IntSize-1)
	if err != nil {
		return -1
	}
	return int(depth)
}

func withPostDepth(link *url.URL, depth int) *url.URL {
	post := xPostLink(link)
	post.RawQuery, post.Fragment = "", ""
	if depth >= 0 {
		post.RawQuery = "depth=" + strconv.Itoa(depth)
	}
	return post
}

func postViewID(link *url.URL) string {
	id := artworkID(xPostLink(link))
	if depth := xPostDepth(link); depth >= 0 {
		id += ":depth:" + strconv.Itoa(depth)
	}
	return id
}

var errXPostNotFound = errors.New("post not found (404)")

type unavailablePhotoError struct {
	index int
	kind  string
}

func (e unavailablePhotoError) Error() string {
	kind := e.kind
	if kind == "" {
		kind = "photo"
	}
	return fmt.Sprintf("%s %d is unavailable", kind, e.index)
}

func selectXMedia(post *xPost, link *url.URL) error {
	kind, index := xMediaSelection(link)
	if index == 0 {
		return nil
	}
	if index > len(post.Media) || !xMediaMatches(kind, post.Media[index-1].Type) || post.Media[index-1].URL == "" {
		return unavailablePhotoError{index: index, kind: kind}
	}
	post.Media = post.Media[index-1 : index]
	return nil
}

func fetchXPost(link *url.URL, allowMissingURLs bool) (xPost, error) {
	return fetchXPostCached(link, allowMissingURLs, nil)
}

func fetchXPostCached(link *url.URL, allowMissingURLs bool, posts *xPostCache) (xPost, error) {
	if cached := posts.peek(link); cached != nil {
		if post, ok := xPostFromRich(cached, link); ok {
			return post, nil
		}
	}
	client := &http.Client{Timeout: 10 * time.Second}
	fx, fxErr := fetchFxPost(client, link)
	if fxErr == nil {
		return fx, nil
	}

	vx, vxErr := fetchVxPost(client, link)
	if vxErr == nil {
		return vx, nil
	}

	if allowMissingURLs {
		if validateXPostForLink(fx, "FxTwitter", link, false) == nil {
			return fx, nil
		}
		if validateXPostForLink(vx, "VxTwitter", link, false) == nil {
			return vx, nil
		}
	}

	for _, err := range []error{fxErr, vxErr} {
		if _, ok := errors.AsType[unavailablePhotoError](err); ok {
			return xPost{}, err
		}
	}
	if errors.Is(fxErr, errXPostNotFound) || errors.Is(vxErr, errXPostNotFound) {
		for _, err := range []error{fxErr, vxErr} {
			if _, retry := inlineRetryDelay(err, 0); retry {
				return xPost{}, err
			}
		}
		return xPost{}, errXPostNotFound
	}
	return xPost{}, fmt.Errorf("FxTwitter: %w; VxTwitter: %w", fxErr, vxErr)
}

func fetchXResponse(client *http.Client, link *url.URL, host, target string, response any) error {
	apiLink := *xPostLink(link)
	apiLink.Host = host
	if target != "" {
		apiLink.Path += "/" + target
	}
	res, err := client.Get(apiLink.String())
	if err != nil {
		return fmt.Errorf("fetching X link: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNotFound {
		return errXPostNotFound
	}
	if res.StatusCode != http.StatusOK {
		return upstreamHTTPError{operation: "fetching X link", status: res.StatusCode}
	}
	if err := json.NewDecoder(res.Body).Decode(response); err != nil {
		return fmt.Errorf("decoding X link response: %w", err)
	}
	return nil
}

func xPostFromRich(tweet *fxRichPost, link *url.URL) (xPost, bool) {
	if tweet == nil {
		return xPost{}, false
	}
	items := previewPostMedia(tweet)
	if len(items) == 0 && tweet.Quote != nil {
		items = previewPostMedia(tweet.Quote)
	}
	media := make([]xMedia, 0, len(items))
	for _, item := range items {
		media = append(media, xMedia{Type: item.Type, URL: item.URL})
	}
	post := xPost{Text: tweet.Text, Author: tweet.Author.Name, Media: media}
	if err := validateXPostForLink(post, "FxTwitter", link, true); err != nil {
		return xPost{}, false
	}
	return post, true
}

func fetchFxPost(client *http.Client, link *url.URL) (xPost, error) {
	type fxMedia struct {
		All    []xMedia `json:"all"`
		Photos []xMedia `json:"photos"`
	}

	var response struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Tweet   *struct {
			Text   string `json:"text"`
			Author struct {
				Name string `json:"name"`
			} `json:"author"`
			Media fxMedia `json:"media"`
			Quote struct {
				Media fxMedia `json:"media"`
			} `json:"quote"`
		} `json:"tweet"`
	}
	if err := fetchXResponse(client, link, "api.fxtwitter.com", "", &response); err != nil {
		return xPost{}, err
	}
	if response.Code == http.StatusNotFound {
		return xPost{}, errXPostNotFound
	}
	if response.Code != http.StatusOK || response.Tweet == nil {
		if response.Code >= 100 && response.Code <= 599 && response.Code != http.StatusOK {
			return xPost{}, upstreamHTTPError{operation: "FxTwitter API", status: response.Code}
		}
		return xPost{}, fmt.Errorf("API error %d: %s", response.Code, response.Message)
	}
	items := response.Tweet.Media.All
	if items == nil {
		items = response.Tweet.Media.Photos
	}
	if len(items) == 0 {
		items = response.Tweet.Quote.Media.All
		if items == nil {
			items = response.Tweet.Quote.Media.Photos
		}
	}
	post := xPost{Text: response.Tweet.Text, Author: response.Tweet.Author.Name, Media: items}
	if err := validateXPostForLink(post, "FxTwitter", link, true); err != nil {
		return post, err
	}
	return post, nil
}

func fetchVxPost(client *http.Client, link *url.URL) (xPost, error) {
	var response struct {
		Text     string   `json:"text"`
		UserName string   `json:"user_name"`
		Media    []xMedia `json:"media_extended"`
		Quote    struct {
			Media []xMedia `json:"media_extended"`
		} `json:"qrt"`
	}
	if err := fetchXResponse(client, link, "api.vxtwitter.com", "", &response); err != nil {
		return xPost{}, err
	}
	if len(response.Media) == 0 {
		response.Media = response.Quote.Media
	}
	for i := range response.Media {
		switch response.Media[i].Type {
		case "image":
			response.Media[i].Type = "photo"
		case "video", "gif":
		default:
			return xPost{}, fmt.Errorf("unsupported VxTwitter media type %q", response.Media[i].Type)
		}
	}
	post := xPost{Text: response.Text, Author: response.UserName, Media: response.Media}
	if err := validateXPostForLink(post, "VxTwitter", link, true); err != nil {
		return post, err
	}
	return post, nil
}

func xPhotoURL(rawURL string) string {
	photoURL, err := url.Parse(rawURL)
	if err != nil || photoURL.Hostname() != "pbs.twimg.com" || !strings.HasPrefix(photoURL.Path, "/media/") {
		return rawURL
	}
	query := photoURL.Query()
	query.Set("name", "large")
	photoURL.RawQuery = query.Encode()
	return photoURL.String()
}

func validateXPostForLink(post xPost, provider string, link *url.URL, requireURLs bool) error {
	if _, index := xMediaSelection(link); index > 0 {
		if err := selectXMedia(&post, link); err != nil {
			return err
		}
	}
	return validateXPost(post, provider, requireURLs)
}

func validateXPost(post xPost, provider string, requireURLs bool) error {
	if post.Author == "" {
		return fmt.Errorf("%s response missing author name", provider)
	}
	for i, media := range post.Media {
		if requireURLs && media.URL == "" {
			return fmt.Errorf("%s response missing photo URL at index %d", provider, i)
		}
		switch media.Type {
		case "", "photo", "video", "gif":
		default:
			return fmt.Errorf("unsupported %s media type %q", provider, media.Type)
		}
	}
	return nil
}
