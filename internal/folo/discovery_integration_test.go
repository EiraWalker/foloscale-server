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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/worker"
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
	t.Setenv("HTTP_CLIENT_TIMEOUT", "1")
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
	var mu sync.Mutex
	var attempts []string
	outcomes := map[string]int{}
	empty := map[string]bool{}
	var badHeaders bool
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
		if path == "/ordinary/946974" {
			fmt.Fprint(w, "<!doctype html><title>Fixture creator</title>")
			return
		}
		route := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 2)
		if len(route) != 2 || !slices.Contains([]string{"one", "two", "three"}, route[0]) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hub := route[0]
		key := r.URL.Query().Get("key")
		if route[1] == "api/namespace" {
			if key != hub+"-fixture-key" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			catalog := strings.ReplaceAll(fixtureCatalog, "space.bilibili.com/:uid", "127.0.0.1/ordinary/:uid")
			if hub == "two" {
				catalog = strings.ReplaceAll(catalog, "/user/video/:uid", "/user/video-alt/:uid")
			}
			fmt.Fprint(w, catalog)
			return
		}
		mu.Lock()
		if key != hub+"-fixture-key" || r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
			badHeaders = true
		}
		attempts = append(attempts, hub)
		status, wantsEmpty := outcomes[hub], empty[hub]
		mu.Unlock()
		if status == -1 {
			<-r.Context().Done()
			return
		}
		if status > 0 {
			w.WriteHeader(status)
			return
		}
		if status == -2 {
			fmt.Fprint(w, "<html>invalid feed</html>")
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Header().Set("ETag", hub+"-cache")
		fmt.Fprintf(w, `<rss version="2.0"><channel><title>Fixture %s</title><link>%s/ordinary/page</link><description>Fixture</description>`, hub, feedOrigin)
		if !wantsEmpty {
			fmt.Fprintf(w, `<item><title>Video preview %s</title><link>%s/ordinary/page</link><guid isPermaLink="false">%s</guid></item>`, hub, feedOrigin, route[1])
		}
		fmt.Fprint(w, `</channel></rss>`)
	}))
	defer hubServer.Close()
	origin <- hubServer.URL
	t.Setenv("FOLO_TRUSTED_RSSHUB_BASES", hubServer.URL+"/one/,"+hubServer.URL+"/two/,"+hubServer.URL+"/three/")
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
	for _, hub := range []string{"one", "two", "three"} {
		request("POST", "/rsshub", fmt.Sprintf(`{"baseUrl":%q,"accessKey":%q}`, hubServer.URL+"/"+hub+"/", hub+"-fixture-key"), 200)
	}
	var hubs struct{ Data []struct{ ID string } }
	unmarshal(request("GET", "/rsshub/list", "", 200), &hubs)
	if len(hubs.Data) != 3 {
		t.Fatal("missing private instances")
	}
	selectHub := func(id string) {
		request("POST", "/rsshub/use", fmt.Sprintf(`{"id":%q}`, id), 200)
	}
	assertAttempts := func(want ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(attempts, want) || badHeaders {
			t.Fatalf("provider attempts = %v, want %v (wrong credentials or validators: %t)", attempts, want, badHeaders)
		}
		attempts = nil
	}
	configure := func(states map[string]int, empties map[string]bool) {
		mu.Lock()
		defer mu.Unlock()
		outcomes, empty = states, empties
	}
	selectHub(hubs.Data[0].ID)
	discover := request("POST", "/discover", fmt.Sprintf(`{"keyword":%q,"target":"feeds"}`, hubServer.URL+"/ordinary/946974"), 200)
	const logical = "rsshub://bilibili/user/video/946974"
	if body := discover.Body.String(); !strings.Contains(body, logical) || !strings.Contains(body, "video-alt/946974") ||
		!strings.Contains(body, "rsshubProviders") || !strings.Contains(body, hubServer.URL+"/two/") || strings.Contains(body, "fixture-key") {
		t.Fatalf("discovery did not return provider-specific Radar matches: %s", body)
	}
	webpage := request("POST", "/discover", fmt.Sprintf(`{"keyword":%q}`, hubServer.URL+"/ordinary/page"), 200)
	if !strings.Contains(webpage.Body.String(), "/ordinary/feed.xml") {
		t.Fatalf("native discovery returned %s", webpage.Body)
	}
	assertAttempts()
	preview := request("GET", "/feeds?url="+url.QueryEscape(logical), "", 200)
	if !strings.Contains(preview.Body.String(), "Video preview one") {
		t.Fatalf("wrong preview: %s", preview.Body)
	}
	assertAttempts("one")
	var followed struct {
		Feed struct {
			ID               string
			RSSHubInstanceID *string
		}
	}
	payload := fmt.Sprintf(`{"url":%q,"view":3,"category":"Creators"}`, logical)
	configure(map[string]int{"one": 403}, nil)
	fallbackPreview := request("GET", "/feeds?url="+url.QueryEscape(logical), "", 200)
	if body := fallbackPreview.Body.String(); !strings.Contains(body, "Video preview two") ||
		!strings.Contains(body, hubs.Data[1].ID) || !strings.Contains(body, `"rsshubInstanceId":null`) {
		t.Fatalf("preview did not identify the serving fallback without changing the binding: %s", body)
	}
	assertAttempts("one", "two")
	unmarshal(request("POST", "/subscriptions", payload, 200), &followed)
	assertAttempts("one", "two")
	if followed.Feed.RSSHubInstanceID != nil {
		t.Fatal("fallback was stored as a binding")
	}
	request("POST", "/subscriptions", fmt.Sprintf(`{"url":%q,"instanceId":%q}`, logical, hubs.Data[1].ID), 409)
	assertAttempts()
	request("PATCH", "/categories", `{"from":"Creators","to":"Video creators","view":3}`, 200)
	var nativeFeedID, nativeEntryID int64
	if nativeFeedID, err = readID(feedKind, followed.Feed.ID); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("UPDATE entries SET status='read',starred=true WHERE feed_id=$1 RETURNING id", nativeFeedID).Scan(&nativeEntryID); err != nil {
		t.Fatal(err)
	}
	refresh := "/feeds/refresh?id=" + followed.Feed.ID

	// The first successful fallback stops the request. Next time starts at the primary.
	request("GET", refresh, "", 200)
	assertAttempts("one", "two")
	configure(map[string]int{"one": -1, "two": -2}, nil)
	request("GET", refresh, "", 200)
	assertAttempts("one", "two", "three")
	configure(nil, map[string]bool{"one": true})
	request("GET", refresh, "", 200)
	assertAttempts("one")

	configure(map[string]int{"one": 403, "two": 404, "three": 500}, nil)
	failure := request("GET", refresh, "", 502).Body.String()
	if !strings.Contains(failure, "HTTP 403") || !strings.Contains(failure, "HTTP 500") || strings.Contains(failure, "fixture-key") {
		t.Fatalf("failure is not diagnostic and redacted: %s", failure)
	}
	assertAttempts("one", "two", "three")
	configure(map[string]int{"one": 503, "two": 403, "three": 404}, nil)
	failure = request("GET", refresh, "", 502).Body.String()
	if !strings.Contains(failure, "upstream") || !strings.Contains(failure, "HTTP 403") {
		t.Fatalf("provider rejection masked the temporary primary failure: %s", failure)
	}
	assertAttempts("one", "two", "three")
	detail := request("GET", "/feeds?id="+followed.Feed.ID, "", 200)
	if !strings.Contains(detail.Body.String(), "Video preview three") {
		t.Fatalf("refresh failure lost the previous entries: %s", detail.Body)
	}

	configure(nil, nil)
	selectHub(hubs.Data[1].ID)
	request("GET", refresh, "", 200)
	assertAttempts("two")
	edit := func(binding any) {
		body, err := json.Marshal(obj{"feedId": followed.Feed.ID, "instanceId": binding})
		if err != nil {
			t.Fatal(err)
		}
		request("PATCH", "/subscriptions", string(body), 200)
	}
	edit(hubs.Data[1].ID) // An explicit choice of the current primary is still a binding.
	selectHub(hubs.Data[0].ID)
	configure(map[string]int{"two": 503, "one": 404}, nil)
	request("GET", refresh, "", 200)
	assertAttempts("two", "one", "three")
	request("GET", refresh, "", 200)
	assertAttempts("two", "one", "three")

	// Run the same batch selection and real background worker used by the scheduler.
	edit(nil)
	request("POST", "/rsshub/use", fmt.Sprintf(`{"id":%q,"fallbackIds":[%q,%q]}`, hubs.Data[0].ID, hubs.Data[2].ID, hubs.Data[1].ID), 200)
	if _, err = db.Exec("UPDATE feeds SET next_check_at=NOW()-INTERVAL '1 minute' WHERE id=$1", nativeFeedID); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.NewBatchBuilder().WithUserID(user.ID).WithoutDisabledFeeds().WithNextCheckExpired().FetchJobs()
	if err != nil || len(jobs) != 1 || jobs[0].FeedID != nativeFeedID {
		t.Fatalf("wrong scheduler batch: %v %v", jobs, err)
	}
	pool := worker.NewPool(store, 1)
	pool.Push(jobs)
	pool.Shutdown()
	assertAttempts("one", "three")
	var savedID int64
	var status string
	var starred bool
	if err = db.QueryRow("SELECT id,status,starred FROM entries WHERE feed_id=$1", nativeFeedID).Scan(&savedID, &status, &starred); err != nil ||
		savedID != nativeEntryID || status != "read" || !starred {
		t.Fatalf("entry state changed: %d %s %t (%v)", savedID, status, starred, err)
	}
	configure(nil, nil)
	var explicit struct {
		Feed struct{ RSSHubInstanceID string }
	}
	unmarshal(request("POST", "/subscriptions",
		fmt.Sprintf(`{"url":"rsshub://bilibili/user/video/another","instanceId":%q}`, hubs.Data[1].ID), 200), &explicit)
	if explicit.Feed.RSSHubInstanceID != hubs.Data[1].ID {
		t.Fatal("explicit choice was not persisted on create")
	}
	assertAttempts("two")
	request("DELETE", "/rsshub", fmt.Sprintf(`{"id":%q}`, hubs.Data[1].ID), 409)
	request("DELETE", "/rsshub", fmt.Sprintf(`{"id":%q}`, hubs.Data[0].ID), 409)

	opml := request("GET", "/subscriptions/export", "", 200)
	if !strings.Contains(opml.Body.String(), `foloCategory="Video creators"`) || strings.Contains(opml.Body.String(), "fixture-key") {
		t.Fatal("OPML failed to preserve metadata or exposed a credential")
	}
	if len(request("GET", "/rsshub?id="+hubs.Data[0].ID, "", 200).Body.String()) == 0 {
		t.Fatal("RSSHub instance is unavailable")
	}

	other, err := store.CreateUser(&model.UserCreationRequest{Username: username + "-other", Password: password})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM users WHERE id=$1", other.ID)
	ownerSession := cookie
	login = request("POST", "/better-auth/sign-in/email", fmt.Sprintf(`{"email":%q,"password":%q}`, other.Username, password), 200)
	cookie = login.Result().Cookies()[0]
	request("POST", "/rsshub/use", fmt.Sprintf(`{"id":%q}`, hubs.Data[1].ID), 404)
	request("GET", "/feeds?url="+url.QueryEscape(logical)+"&instanceId="+hubs.Data[1].ID, "", 404)
	cookie = ownerSession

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
