// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/http/response"
	"miniflux.app/v2/internal/mediaproxy"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/rewrite"
	"miniflux.app/v2/internal/reader/sanitizer"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/urllib"
)

const (
	imagePath     = "/folo/media/image/"
	imagePurpose  = "folo-image"
	maxImageBytes = 8 << 20
	enclosureKind = 6
	maxMediaItems = 50
)

func mediaOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || config.Opts.HTTPS() || os.Getenv("FOLO_SECURE_COOKIE") == "1" ||
		strings.HasPrefix(config.Opts.RootURL(), "https://") {
		scheme = "https"
	}
	origin, err := rsshub.HTTPURL(scheme + "://" + r.Host)
	if err != nil || origin.Path != "/" || origin.RawQuery != "" {
		return config.Opts.RootURL()
	}
	return strings.TrimSuffix(origin.String(), "/")
}

func feedIconURL(feed *model.Feed) any {
	if feed.Icon != nil && feed.Icon.ExternalIconID != "" {
		return config.Opts.RootURL() + config.Opts.BasePath() + "/feed-icon/" + url.PathEscape(feed.Icon.ExternalIconID)
	}
	if feed.IconURL != "" {
		return nullString(proxiedImage(config.Opts.RootURL(), mediaURL(feed.IconURL, feed.SiteURL, feed)))
	}
	return nil
}

// mediaURL validates a resource URL before it is exposed or signed. Externally
// hosted resources without an explicitly trusted feed scope use standard ports.
func mediaURL(raw, base string, feed *model.Feed) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if base != "" {
		absolute, err := urllib.ResolveToAbsoluteURL(base, raw)
		if err != nil {
			return nil
		}
		raw = absolute
	}
	target, err := rsshub.HTTPURL(raw)
	if err != nil {
		return nil
	}
	if feed != nil && fetcher.IsSameSiteURL(target.String(), feed.FeedURL) {
		query := target.Query()
		for key := range query {
			if strings.EqualFold(key, "key") || strings.EqualFold(key, "code") {
				return nil
			}
		}
	}
	if usablePublicResource(target) {
		return target
	}
	if feed == nil {
		return nil
	}
	scope := rsshub.OrdinaryScope(target)
	feedURL, err := rsshub.HTTPURL(feed.FeedURL)
	if scope != nil && err == nil && rsshub.Within(feedURL, scope.Base) {
		return target
	}
	return nil
}

func usablePublicResource(target *url.URL) bool {
	host := target.Hostname()
	if target.Port() != "" || strings.Contains(host, "%") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !urllib.IsNonPublicIP(ip)
	}
	// Browsers accept compact and non-decimal IPv4 spellings that net.ParseIP
	// rejects, including 127.1 and 0x7f.0.0.1.
	lastLabel := host[strings.LastIndexByte(host, '.')+1:]
	if strings.Trim(lastLabel, "0123456789") == "" || strings.HasPrefix(lastLabel, "0x") {
		return false
	}
	return strings.Contains(host, ".") && !strings.HasSuffix(host, ".localhost") &&
		!strings.HasSuffix(host, ".local") && !strings.HasSuffix(host, ".internal")
}

func proxiedImage(origin string, target *url.URL) string {
	if target == nil {
		return ""
	}
	digest, encoded := mediaproxy.SignedURLParts(target.String(), imagePurpose)
	return origin + config.Opts.BasePath() + imagePath + digest + "/" + encoded
}

func imageProxy(w http.ResponseWriter, r *http.Request) error {
	if len(r.PathValue("resource")) > 5500 || len(r.PathValue("digest")) > 44 {
		return bad(403, "Invalid image URL")
	}
	signed, ok := mediaproxy.VerifyURLParts(r.PathValue("digest"), r.PathValue("resource"), imagePurpose)
	if !ok {
		return bad(403, "Invalid image URL")
	}
	target, err := rsshub.HTTPURL(signed)
	if err != nil {
		return bad(403, "Invalid image URL")
	}
	scope := rsshub.OrdinaryScope(target)
	if scope == nil && !usablePublicResource(target) {
		return bad(403, "Image source is not allowed")
	}
	request := fetcher.NewRequestBuilder().WithFoloPublicResource(r.Context(), scope).
		WithTimeout(config.Opts.MediaProxyHTTPClientTimeout()).WithoutCompression().
		WithUserAgent("", config.Opts.HTTPClientUserAgent()).WithHeader("Accept", "image/*")
	if referer := rewrite.GetRefererForURL(target.String()); referer != "" {
		request.WithHeader("Referer", referer)
	}
	upstream, err := request.ExecuteRequest(target.String())
	if err != nil {
		if errors.Is(err, fetcher.ErrPrivateNetworkHost) || errors.Is(err, fetcher.ErrFoloScope) {
			return bad(403, "Image source is not allowed")
		}
		return bad(502, "Image source is unavailable")
	}
	defer upstream.Body.Close()
	if upstream.StatusCode != http.StatusOK {
		return bad(502, "Image source is unavailable")
	}
	if upstream.ContentLength > maxImageBytes {
		return bad(413, "Image is too large")
	}
	body, err := io.ReadAll(io.LimitReader(upstream.Body, maxImageBytes+1))
	if err != nil {
		return bad(502, "Image source is unavailable")
	}
	if len(body) > maxImageBytes {
		return bad(413, "Image is too large")
	}
	imageType := http.DetectContentType(body)
	// net/http doesn't recognize AVIF; verify its ISO BMFF brand.
	if len(body) >= 16 && bytes.Equal(body[4:8], []byte("ftyp")) && (string(body[8:12]) == "avif" || string(body[8:12]) == "avis") {
		imageType = "image/avif"
	}
	if !strings.HasPrefix(imageType, "image/") {
		return bad(415, "Image source did not return a supported image")
	}
	w.Header().Set("Content-Type", imageType)
	w.Header().Set("Content-Security-Policy", response.ContentSecurityPolicyForUntrustedContent)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
	return nil
}

type entryMediaItem struct {
	URL             string `json:"url"`
	Type            string `json:"type"`
	PreviewImageURL string `json:"preview_image_url,omitempty"`
	Width           int    `json:"width,omitempty"`
	Height          int    `json:"height,omitempty"`
}

type entryAttachment struct {
	URL              string `json:"url"`
	MIME             string `json:"mime_type,omitempty"`
	Size             int64  `json:"size_in_bytes,omitempty"`
	ID               string `json:"id,omitempty"`
	MediaProgression int64  `json:"media_progression,omitempty"`
}

func entryMedia(entry *model.Entry, origin string) ([]entryMediaItem, []entryAttachment) {
	photos := make([]entryMediaItem, 0)
	videos := make([]entryMediaItem, 0)
	attachments := make([]entryAttachment, 0)
	photoIndex := make(map[string]int)
	seenMedia := make(map[string]bool)
	seenAttachments := make(map[string]bool)
	addPhoto := func(raw string, width, height int) {
		target := mediaURL(raw, entry.URL, entry.Feed)
		if target == nil || width == 1 || height == 1 {
			return
		}
		if i, exists := photoIndex[target.String()]; exists {
			if photos[i].Width == 0 && width > 0 {
				photos[i].Width = width
			}
			if photos[i].Height == 0 && height > 0 {
				photos[i].Height = height
			}
			return
		}
		if len(photos) >= maxMediaItems || seenMedia[target.String()] {
			return
		}
		seenMedia[target.String()] = true
		photoIndex[target.String()] = len(photos)
		photos = append(photos, entryMediaItem{URL: proxiedImage(origin, target), Type: "photo", Width: width, Height: height})
	}
	addAttachment := func(raw, rawMIME, poster string, enclosure *model.Enclosure) {
		target := mediaURL(raw, entry.URL, entry.Feed)
		if target == nil || len(attachments) >= maxMediaItems || seenAttachments[target.String()] {
			return
		}
		mimeType := attachmentMIME(target, rawMIME)
		if strings.HasPrefix(mimeType, "image/") {
			addPhoto(raw, 0, 0)
			return
		}
		if mimeType == "text/html" && !trustedVideoEmbed(target) {
			return
		}
		seenAttachments[target.String()] = true
		attachment := entryAttachment{URL: target.String(), MIME: mimeType}
		if enclosure != nil {
			attachment.Size = enclosure.Size
			attachment.MediaProgression = enclosure.MediaProgression
			if enclosure.ID > 0 {
				attachment.ID = idOf(enclosureKind, enclosure.ID)
			}
		}
		attachments = append(attachments, attachment)

		if strings.HasPrefix(mimeType, "video/") && !seenMedia[target.String()] {
			seenMedia[target.String()] = true
			videos = append(videos, entryMediaItem{
				URL: target.String(), Type: "video", PreviewImageURL: proxiedImage(origin, mediaURL(poster, entry.URL, entry.Feed)),
			})
		}
	}

	// Native enclosures have stable storage IDs and playback position. Add them
	// first; RSSHub providers sometimes only supply a cover or player in HTML.
	for _, enclosure := range entry.Enclosures {
		mimeType := enclosure.MimeType
		if enclosure.IsImage() && !strings.HasPrefix(mimeType, "image/") {
			mimeType = "image/*"
		}
		addAttachment(enclosure.URL, mimeType, "", enclosure)
	}
	if entry.Content != "" {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(entry.Content))
		if err == nil {
			doc.Find("img, picture source, video[poster]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
				w, _ := strconv.Atoi(node.AttrOr("width", ""))
				h, _ := strconv.Atoi(node.AttrOr("height", ""))
				src := node.AttrOr("poster", node.AttrOr("src", node.AttrOr("data-src", "")))
				if mediaURL(src, entry.URL, entry.Feed) == nil {
					for _, candidate := range sanitizer.ParseSrcSetAttribute(node.AttrOr("srcset", "")) {
						if mediaURL(candidate.ImageURL, entry.URL, entry.Feed) != nil {
							src = candidate.ImageURL
							break
						}
					}
				}
				addPhoto(src, max(w, 0), max(h, 0))
				return len(photos) < maxMediaItems
			})
			doc.Find("audio, video, audio source, video source, iframe[src]").EachWithBreak(func(_ int, node *goquery.Selection) bool {
				tag := goquery.NodeName(node)
				element := node
				if tag == "source" {
					element = node.Parent()
					tag = goquery.NodeName(element)
				}
				mimeType := node.AttrOr("type", tag+"/*")
				if tag == "iframe" {
					mimeType = "text/html"
				}
				addAttachment(node.AttrOr("src", ""), mimeType, element.AttrOr("poster", ""), nil)
				return len(attachments) < maxMediaItems
			})
		}
	}
	if len(photos) > 0 {
		for i := range videos {
			if videos[i].PreviewImageURL == "" {
				videos[i].PreviewImageURL = photos[0].URL
			}
		}
	}
	return append(photos, videos...), attachments
}

func attachmentMIME(target *url.URL, value string) string {
	normalized, _, _ := mime.ParseMediaType(value)
	if normalized == "" || normalized == "application/octet-stream" || strings.HasSuffix(normalized, "/*") {
		if target != nil {
			guess, _, _ := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(path.Ext(target.Path))))
			if guess != "" && (normalized == "" || normalized == "application/octet-stream" || strings.HasPrefix(guess, strings.TrimSuffix(normalized, "*"))) {
				return guess
			}
		}
	}
	return normalized
}

func trustedVideoEmbed(target *url.URL) bool {
	if target.Scheme != "https" || target.Port() != "" {
		return false
	}
	switch target.Hostname() {
	case "player.bilibili.com":
		return target.Path == "/player.html"
	case "www.youtube.com", "www.youtube-nocookie.com", "youtube.com", "youtube-nocookie.com":
		return strings.HasPrefix(target.Path, "/embed/")
	case "player.vimeo.com":
		return strings.HasPrefix(target.Path, "/video/")
	default:
		return false
	}
}

func entryContent(entry *model.Entry, content, base, origin string) string {
	clean := sanitizer.SanitizeHTML(base, content, &sanitizer.SanitizerOptions{})
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(clean))
	if err != nil {
		return clean
	}
	doc.Find("img, picture source, video[poster]").Each(func(_ int, node *goquery.Selection) {
		for _, attribute := range []string{"src", "poster"} {
			if goquery.NodeName(node) == "video" && attribute == "src" {
				continue
			}
			if raw, ok := node.Attr(attribute); ok {
				if src := proxiedImage(origin, mediaURL(raw, base, entry.Feed)); src != "" {
					node.SetAttr(attribute, src)
				} else {
					node.RemoveAttr(attribute)
				}
			}
		}
		if raw, ok := node.Attr("srcset"); ok {
			candidates := sanitizer.ParseSrcSetAttribute(raw)
			filtered := candidates[:0]
			for _, candidate := range candidates {
				candidate.ImageURL = proxiedImage(origin, mediaURL(candidate.ImageURL, base, entry.Feed))
				if candidate.ImageURL != "" {
					filtered = append(filtered, candidate)
				}
			}
			node.SetAttr("srcset", filtered.String())
		}
	})
	doc.Find("audio[src], audio source[src], video[src], video source[src]").Each(func(_ int, node *goquery.Selection) {
		if target := mediaURL(node.AttrOr("src", ""), base, entry.Feed); target != nil {
			node.SetAttr("src", target.String())
		} else {
			node.RemoveAttr("src")
		}
	})
	html, err := doc.FindMatcher(goquery.Single("body")).Html()
	if err != nil {
		return clean
	}
	return html
}

func (s *server) saveMediaProgress(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		EntryID, EnclosureID string
		Position             *int64
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if req.Position == nil || *req.Position < 0 || *req.Position > 31*24*60*60 {
		return bad(422, "Invalid playback position")
	}
	entryID, err := readID(entryKind, req.EntryID)
	if err != nil {
		return err
	}
	id, err := readID(enclosureKind, req.EnclosureID)
	if err != nil {
		return err
	}
	enclosure, err := s.store.EnclosureByID(uid(r), id)
	if err != nil {
		return err
	}
	if enclosure == nil || enclosure.EntryID != entryID {
		return bad(404, "Enclosure not found")
	}
	target := mediaURL(enclosure.URL, "", nil)
	mimeType := attachmentMIME(target, enclosure.MimeType)
	if !strings.HasPrefix(mimeType, "audio/") && !strings.HasPrefix(mimeType, "video/") {
		return bad(422, "Enclosure does not support playback")
	}
	saved, err := s.store.UpdateEnclosureProgression(uid(r), entryID, id, *req.Position)
	if err != nil {
		return err
	}
	if !saved {
		return bad(404, "Enclosure not found")
	}
	return success(w)
}

func articleRequest(ctx context.Context, target *url.URL, userAgent string) *fetcher.RequestBuilder {
	return fetcher.NewRequestBuilder().WithFoloPublicResource(ctx, rsshub.OrdinaryScope(target)).
		WithTimeout(config.Opts.HTTPClientTimeout()).WithUserAgent(userAgent, config.Opts.HTTPClientUserAgent())
}
