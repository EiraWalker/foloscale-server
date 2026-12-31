// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/mediaproxy"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/reader/parser"
	"miniflux.app/v2/internal/reader/rewrite"
	"miniflux.app/v2/internal/storage"
)

func mediaTestOptions(t *testing.T) {
	t.Helper()
	t.Setenv("BASE_URL", "http://reader.example.org")
	t.Setenv("MEDIA_PROXY_PRIVATE_KEY", "fixture-only-media-signing-key")
	previous := config.Opts
	var err error
	config.Opts, err = config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { config.Opts = previous })
}

func TestMediaEntryModels(t *testing.T) {
	mediaTestOptions(t)
	fixture, err := os.ReadFile("testdata/bilibili-rsshub.xml")
	if err != nil {
		t.Fatal(err)
	}
	feed, err := parser.ParseFeed("https://rsshub.example.org/bilibili/user/video/946974", bytes.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range feed.Entries {
		entry.Feed = feed
	}

	const origin = "http://foloscale.example.org"
	if icon, ok := feedIconURL(feed).(string); !ok || !strings.Contains(icon, imagePath) {
		t.Fatalf("expected a proxy URL for the feed icon, got %v", feedIconURL(feed))
	}
	cover := entryModel(feed.Entries[0], false, origin)
	coverMedia := cover["media"].([]entryMediaItem)
	if _, hasContent := cover["content"]; hasContent {
		t.Fatal("the timeline unexpectedly includes article HTML")
	}
	if len(coverMedia) != 1 || coverMedia[0].Type != "photo" ||
		coverMedia[0].Width != 640 || coverMedia[0].Height != 360 ||
		!strings.HasPrefix(coverMedia[0].URL, origin+imagePath) {
		t.Fatalf("unexpected Bilibili media: %+v", coverMedia)
	}
	coverURL := verifyFixtureProxyURL(t, coverMedia[0].URL)
	if coverURL != "https://i0.hdslb.com/bfs/archive/fixture.jpg" || rewrite.GetRefererForURL(coverURL) != "https://www.bilibili.com/" {
		t.Fatalf("unexpected cover source: %s", coverURL)
	}
	attachments := cover["attachments"].([]entryAttachment)
	if len(attachments) != 1 || attachments[0].MIME != "text/html" ||
		attachments[0].URL != "https://player.bilibili.com/player.html?bvid=BV1xx411c7mD" {
		t.Fatalf("unexpected Bilibili attachments: %+v", attachments)
	}
	detail := entryModel(feed.Entries[0], true, origin)
	if !strings.Contains(detail["content"].(string), coverMedia[0].URL) {
		t.Fatal("entry HTML did not use the same proxied cover as the timeline")
	}

	episode := feed.Entries[1]
	for _, enclosure := range episode.Enclosures {
		if enclosure.IsAudio() {
			enclosure.ID = 99
			enclosure.MediaProgression = 43
		}
	}
	media, attachments := entryMedia(episode, origin)
	if len(media) != 3 || media[0].Width != 1280 || media[0].Height != 720 || media[2].Type != "video" ||
		media[2].PreviewImageURL != media[0].URL || verifyFixtureProxyURL(t, media[1].URL) != "https://cdn.example.org/episode.png" {
		t.Fatalf("unexpected Media RSS model: %+v", media)
	}
	if len(attachments) != 2 || attachments[0].MIME != "audio/mpeg" || attachments[0].Size != 123 ||
		attachments[0].ID != idOf(enclosureKind, 99) || attachments[0].MediaProgression != 43 || attachments[1].MIME != "video/mp4" {
		t.Fatalf("unexpected native enclosure model: %+v", attachments)
	}
	if media, attachments := entryMedia(feed.Entries[2], origin); len(media) != 0 || len(attachments) != 0 {
		t.Fatalf("unexpected media in a plain article: %+v, %+v", media, attachments)
	}
}

func verifyFixtureProxyURL(t *testing.T, signed string) string {
	t.Helper()
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	digest, encoded, _ := strings.Cut(strings.TrimPrefix(u.Path, imagePath), "/")
	target, ok := mediaproxy.VerifyURLParts(digest, encoded, imagePurpose)
	if !ok {
		t.Fatalf("invalid signed URL %s", signed)
	}
	if _, ok := mediaproxy.VerifyURLParts(digest, encoded, ""); ok {
		t.Fatal("a Folo image signature can be used on the native generic proxy")
	}
	return target
}

func TestMediaRejectsUnsafeSources(t *testing.T) {
	mediaTestOptions(t)
	entry := &model.Entry{
		URL:  "https://news.example.org/article",
		Feed: &model.Feed{FeedURL: "https://feed.example.org/feed.xml"},
		Content: `<img src="data:image/png,invalid"><img src="file:///tmp/picture.png"><img src="http://127.1/private.png">
		<img src="http://127.0.0.1/private.png"><img src="https://user:pass@cdn.example.org/image.jpg">
		<img src="https://feed.example.org/cover?key=private"><iframe src="https://attacker.example.org/player"></iframe>
		<audio src="http://169.254.169.254/latest"><source src="javascript:alert(1)"></audio>`,
		Enclosures: model.EnclosureList{
			&model.Enclosure{URL: "https://cdn.example.org/unsafe", MimeType: "text/html"},
			&model.Enclosure{URL: "http://[::1]/unsafe", MimeType: "video/mp4"},
		},
	}
	media, attachments := entryMedia(entry, "https://reader.example.org")
	if len(media) != 0 || len(attachments) != 0 {
		t.Fatalf("unsafe URLs surfaced in media: %+v, %+v", media, attachments)
	}
	body := entryContent(entry, entry.Content, entry.URL, "https://reader.example.org")
	for _, unsafe := range []string{"127.0.0.1", "127.1", "169.254.169.254", "file:", "user:pass", "key=private", "javascript:", "attacker.example.org"} {
		if strings.Contains(body, unsafe) {
			t.Errorf("unsafe source %q surfaced in article %s", unsafe, body)
		}
	}
}

func TestImageProxyAndReadabilityUseScopedRequests(t *testing.T) {
	mediaTestOptions(t)
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aL4UAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("resource request received credentials: %v", r.URL)
		}
		switch r.URL.Path {
		case "/feed/cover.png":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(png)
		case "/feed/fake.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = fmt.Fprint(w, "<script>alert(1)</script>")
		case "/feed/redirect":
			http.Redirect(w, r, "/internal", http.StatusFound)
		case "/feed/article":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<html><article><h1>Scraped article</h1><p>Publisher text</p>
			<img src="cover.png"><script>removedScript()</script></article></html>`)
		case "/internal":
			t.Error("an out-of-scope redirect reached its destination")
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("FOLO_TRUSTED_FEED_BASES", upstream.URL+"/feed/")

	s := newServer(nil)
	s.add("GET /media/image/{digest}/{resource}", false, imageProxy)
	checkImage := func(target string, signatureValid bool, status int) *httptest.ResponseRecorder {
		t.Helper()
		digest, encoded := mediaproxy.SignedURLParts(target, imagePurpose)
		if !signatureValid {
			digest = strings.Repeat("A", 44)
		}
		request := httptest.NewRequest(http.MethodGet, "/media/image/"+digest+"/"+encoded, nil)
		request.AddCookie(&http.Cookie{Name: "better-auth.session_token", Value: "fixture"})
		result := httptest.NewRecorder()
		s.ServeHTTP(result, request)
		if result.Code != status {
			t.Fatalf("image proxy status for %s: %d, want %d: %s", target, result.Code, status, result.Body)
		}
		return result
	}
	result := checkImage(upstream.URL+"/feed/cover.png", true, http.StatusOK)
	if result.Header().Get("Content-Type") != "image/png" || !bytes.Equal(result.Body.Bytes(), png) {
		t.Fatal("the image proxy did not send the original image")
	}
	checkImage(upstream.URL+"/feed/cover.png", false, http.StatusForbidden)
	checkImage(upstream.URL+"/feed/redirect", true, http.StatusForbidden)
	checkImage(upstream.URL+"/feed/fake.png", true, http.StatusUnsupportedMediaType)
	checkImage(upstream.URL+"/internal", true, http.StatusForbidden)

	entry := &model.Entry{
		URL: upstream.URL + "/feed/article", Content: "<p>Feed summary</p>",
		Feed: &model.Feed{FeedURL: upstream.URL + "/feed/source.xml", ScraperRules: "article"},
	}
	request := httptest.NewRequest(http.MethodGet, "http://reader.example.org/folo/entries/readability", nil)
	readable := readableEntry(request, entry)
	content := readable["content"].(string)
	if readable["source"] != "web" || !strings.Contains(content, "Publisher text") ||
		!strings.Contains(content, imagePath) || strings.Contains(content, "removedScript") {
		t.Fatalf("unexpected extracted article: %v", readable)
	}
	entry.URL = upstream.URL + "/feed/missing"
	if fallback := readableEntry(request, entry); fallback["source"] != "feed" || fallback["content"] != entry.Content {
		t.Fatalf("unexpected reader fallback: %v", fallback)
	}
}

func TestFoloMediaProgressPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_FOLO_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_FOLO_DATABASE_URL must name an isolated database")
	}
	mediaTestOptions(t)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	store := storage.NewStorage(db)
	handler := New(store)
	insert := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(query, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	call := func(method, route, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, route, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, r)
		if result.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, route, result.Code, want, result.Body)
		}
		return result
	}
	const password = "fixture-media-password"
	newSession := func() (int64, *http.Cookie) {
		t.Helper()
		name := fmt.Sprintf("media-fixture-%d", time.Now().UnixNano())
		user, err := store.CreateUser(&model.UserCreationRequest{Username: name, Password: password})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.Exec("DELETE FROM users WHERE id=$1", user.ID); err != nil {
				t.Error(err)
			}
		})
		login := call(http.MethodPost, "/better-auth/sign-in/email", fmt.Sprintf(`{"email":%q,"password":%q}`, name, password), nil, http.StatusOK)
		return user.ID, login.Result().Cookies()[0]
	}
	user, owner := newSession()
	_, other := newSession()
	category := insert("INSERT INTO categories(user_id,title) VALUES ($1,'Podcasts') RETURNING id", user)
	feed := insert("INSERT INTO feeds(user_id,category_id,title,feed_url,site_url) VALUES ($1,$2,'Podcast','https://audio.example.org/rss','https://audio.example.org') RETURNING id", user, category)
	entry := insert("INSERT INTO entries(user_id,feed_id,hash,published_at,changed_at,title,url,author,content) VALUES ($1,$2,'episode',now(),now(),'Episode','https://audio.example.org/episode','','') RETURNING id", user, feed)
	enclosure := insert("INSERT INTO enclosures(user_id,entry_id,url,size,mime_type) VALUES ($1,$2,'https://audio.example.org/episode.mp3',123,'audio/mpeg') RETURNING id", user, entry)
	body := func(entryID, position int64) string {
		return fmt.Sprintf(`{"entryId":%q,"enclosureId":%q,"position":%d}`, idOf(entryKind, entryID), idOf(enclosureKind, enclosure), position)
	}
	call(http.MethodPut, "/entries/media-progress", body(entry, 23), nil, http.StatusUnauthorized)
	call(http.MethodPut, "/entries/media-progress", body(entry, 23), other, http.StatusNotFound)
	call(http.MethodPut, "/entries/media-progress", body(entry+1, 23), owner, http.StatusNotFound)
	call(http.MethodPut, "/entries/media-progress", body(entry, -1), owner, http.StatusUnprocessableEntity)
	call(http.MethodPut, "/entries/media-progress", body(entry, 23), owner, http.StatusOK)
	result := call(http.MethodGet, "/entries?id="+idOf(entryKind, entry), "", owner, http.StatusOK)
	var reply struct {
		Data struct {
			Entries struct{ Attachments []entryAttachment }
		}
	}
	if err := json.Unmarshal(result.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	attachments := reply.Data.Entries.Attachments
	if len(attachments) != 1 || attachments[0].ID != idOf(enclosureKind, enclosure) ||
		attachments[0].MediaProgression != 23 || attachments[0].Size != 123 {
		t.Fatalf("unexpected saved progress response: %+v", attachments)
	}
}
