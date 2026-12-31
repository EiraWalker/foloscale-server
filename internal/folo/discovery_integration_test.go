// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func TestFoloDiscoveryIntegration(t *testing.T) {
	dsn := os.Getenv("FOLOSCALE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("FOLOSCALE_TEST_DATABASE_URL must name an isolated test database")
	}
	t.Setenv("FOLO_ENABLED", "1")
	t.Setenv("FOLO_RSSHUB_BASE_URL", "")
	t.Setenv("FOLO_RSSHUB_ROUTES_FILE", "")
	t.Setenv("FOLO_SUBSCRIPTION_LIMIT", "50")
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "0")
	previous := config.Opts
	cfg, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	config.Opts = cfg
	t.Cleanup(func() { config.Opts = previous })
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	store := storage.NewStorage(db)
	username := fmt.Sprintf("fixture-folo-%d", time.Now().UnixNano())
	const password = "fixture-password-only"
	user, err := store.CreateUser(&model.UserCreationRequest{Username: username, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM users WHERE id=$1", user.ID)

	origin := make(chan string, 1)
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedOrigin := <-origin
		origin <- feedOrigin
		path := r.URL.Path
		if path == "/ordinary/page" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><html><head><link rel="alternate" title="RSS" type="application/rss+xml" href="/ordinary/feed.xml"></head></html>`)
			return
		}
		if path == "/ordinary/feed.xml" {
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<rss version="2.0"><channel><title>Ordinary RSS</title><link>%s/ordinary/page</link><description>Fixture</description><item><title>Ordinary entry</title><link>%s/ordinary/page</link><guid>ordinary-entry</guid></item></channel></rss>`, feedOrigin, feedOrigin)
			return
		}
		hub := "one"
		if strings.HasPrefix(path, "/two/") {
			hub = "two"
		}
		if !strings.HasPrefix(path, "/"+hub+"/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("key") != hub+"-fixture-key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if strings.HasSuffix(path, "/api/namespace") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, fixtureCatalog)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<rss version="2.0"><channel><title>Fixture %s</title><link>%s/ordinary/page</link><description>Fixture</description><item><title>Video preview %s</title><link>https://www.bilibili.com/video/BV1xx411c7mD</link><guid>%s</guid></item></channel></rss>`, hub, feedOrigin, hub, path)
	}))
	defer hubServer.Close()
	origin <- hubServer.URL
	t.Setenv("FOLO_TRUSTED_RSSHUB_BASES", hubServer.URL+"/one/,"+hubServer.URL+"/two/")
	t.Setenv("FOLO_TRUSTED_FEED_BASES", hubServer.URL+"/ordinary/")

	handler := New(store)
	var cookie *http.Cookie
	request := func(method, path, body string, code int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: expected HTTP %d, got %d: %s", method, path, code, w.Code, w.Body)
		}
		return w
	}
	unmarshal := func(w *httptest.ResponseRecorder, result any) {
		t.Helper()
		if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
	request("GET", "/subscriptions", "", 401)
	request("POST", "/better-auth/sign-in/email", fmt.Sprintf(`{"email":%q,"password":"wrong"}`, username), 401)
	login := request("POST", "/better-auth/sign-in/email", fmt.Sprintf(`{"email":%q,"password":%q}`, username, password), 200)
	cookie = login.Result().Cookies()[0]
	if !cookie.HttpOnly || !tokenPattern.MatchString(cookie.Value) || strings.Contains(login.Body.String(), cookie.Value) {
		t.Fatal("local session was exposed or set incorrectly")
	}
	session := request("GET", "/whoami", "", 200)
	if !strings.Contains(session.Body.String(), username) {
		t.Fatalf("wrong local identity: %s", session.Body)
	}
	for _, hub := range []string{"one", "two"} {
		request("POST", "/rsshub", fmt.Sprintf(`{"baseUrl":%q,"accessKey":%q}`, hubServer.URL+"/"+hub+"/", hub+"-fixture-key"), 200)
	}
	var hubs struct{ Data []struct{ ID string } }
	unmarshal(request("GET", "/rsshub/list", "", 200), &hubs)
	if len(hubs.Data) != 2 {
		t.Fatal("missing private instances")
	}
	selectHub := func(id string) {
		request("POST", "/rsshub/use", fmt.Sprintf(`{"id":%q}`, id), 200)
	}
	selectHub(hubs.Data[0].ID)
	discover := request("POST", "/discover", `{"keyword":"https://space.bilibili.com/946974","target":"feeds"}`, 200)
	const logical = "rsshub://bilibili/user/video/946974"
	if !strings.Contains(discover.Body.String(), logical) {
		t.Fatalf("no matching Radar route: %s", discover.Body)
	}
	webpage := request("POST", "/discover", fmt.Sprintf(`{"keyword":%q}`, hubServer.URL+"/ordinary/page"), 200)
	if !strings.Contains(webpage.Body.String(), "/ordinary/feed.xml") {
		t.Fatalf("native feed discovery returned %s", webpage.Body)
	}
	preview := request("GET", "/feeds?url="+url.QueryEscape(logical), "", 200)
	if !strings.Contains(preview.Body.String(), "Video preview one") {
		t.Fatalf("preview omitted real entries: %s", preview.Body)
	}
	var followed struct{ Feed struct{ ID string } }
	body := fmt.Sprintf(`{"url":%q,"view":3,"category":"Creators"}`, logical)
	unmarshal(request("POST", "/subscriptions", body, 200), &followed)
	request("POST", "/subscriptions", body, 409)
	request("PATCH", "/categories", `{"from":"Creators","to":"Video creators","view":3}`, 200)
	feeds := request("GET", "/subscriptions?view=3", "", 200)
	if !strings.Contains(feeds.Body.String(), "Video creators") {
		t.Fatalf("rename did not persist: %s", feeds.Body)
	}

	selectHub(hubs.Data[1].ID)
	detail := request("GET", "/feeds?id="+followed.Feed.ID, "", 200)
	if !strings.Contains(detail.Body.String(), "Video preview one") {
		t.Fatalf("existing feed rebound unexpectedly: %s", detail.Body)
	}
	second := request("GET", "/feeds?url="+url.QueryEscape(logical)+"&instanceId="+hubs.Data[1].ID, "", 200)
	if !strings.Contains(second.Body.String(), "Video preview two") {
		t.Fatalf("explicit instance preview did not use second instance: %s", second.Body)
	}
	var secondFollowed struct{ Feed struct{ ID string } }
	unmarshal(request("POST", "/subscriptions",
		fmt.Sprintf(`{"url":%q,"view":3,"instanceId":%q}`, logical, hubs.Data[1].ID), 200), &secondFollowed)
	if secondFollowed.Feed.ID == followed.Feed.ID {
		t.Fatal("two instances share one native feed")
	}
	for i := range 31 {
		request("POST", "/subscriptions", fmt.Sprintf(`{"url":"rsshub://fixture/item/%d"}`, i+1), 200)
	}
	request("GET", "/feeds/reset?id="+followed.Feed.ID, "", 200)
	opml := request("GET", "/subscriptions/export", "", 200)
	if !strings.Contains(opml.Body.String(), `foloCategory="Video creators"`) || strings.Contains(opml.Body.String(), "fixture-key") {
		t.Fatal("OPML failed to preserve metadata or exposed a credential")
	}
	if len(request("GET", "/rsshub?id="+hubs.Data[0].ID, "", 200).Body.String()) == 0 {
		t.Fatal("RSSHub instance is unavailable")
	}

	apiKey, err := store.CreateAPIKey(user.ID, "Fixture browser exchange")
	if err != nil {
		t.Fatal(err)
	}
	exchanged := request("POST", "/better-auth/sign-in/api-key", fmt.Sprintf(`{"apiKey":%q}`, apiKey.Token), 200)
	if exchanged.Result().Cookies()[0].Value == apiKey.Token {
		t.Fatal("Miniflux API key was reused as a Folo session")
	}
	if _, err := db.ExecContext(context.Background(), "UPDATE folo_sessions SET expires_at=NOW()-INTERVAL '1 minute' WHERE user_id=$1", user.ID); err != nil {
		t.Fatal(err)
	}
	request("GET", "/subscriptions", "", 401)
}
