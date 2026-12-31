// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/storage"
)

func TestSafeSettingsPatch(t *testing.T) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"unreadOnly":true,"apiKey":"secret","byok":{"apiKey":"secret"}}`), &request); err != nil {
		t.Fatal(err)
	}
	patch, err := safeSettingPatch("general", request)
	if err != nil || len(patch) != 1 || string(patch["unreadOnly"]) != "true" {
		t.Fatalf("patch = %s, err = %v", patch, err)
	}
	if _, err := safeSettingPatch("ai", request); err == nil {
		t.Fatal("accepted unsupported tab")
	}
	if _, err := safeSettingPatch("appearance", map[string]json.RawMessage{
		"timelineTabs": []byte(`{"visible":[],"hidden":[],"token":"secret"}`),
	}); err == nil {
		t.Fatal("accepted unknown key inside a supported setting")
	}
}

func TestFoloSyncPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_FOLO_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_FOLO_DATABASE_URL is not set")
	}
	previousConfig := config.Opts
	config.Opts = config.NewConfigOptions()
	t.Cleanup(func() { config.Opts = previousConfig })
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatalf("re-run migrations: %v", err)
	}

	store := storage.NewStorage(db)
	server := New(store)
	insert := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(query, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	user := insert("INSERT INTO users(username) VALUES($1) RETURNING id", fmt.Sprintf("sync-test-%d", time.Now().UnixNano()))
	other := insert("INSERT INTO users(username) VALUES($1) RETURNING id", fmt.Sprintf("sync-other-%d", time.Now().UnixNano()))
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM users WHERE id IN ($1,$2)", user, other); err != nil {
			t.Error(err)
		}
	})
	session := func(user int64, suffix string) string {
		t.Helper()
		token := "fs_" + strings.Repeat(suffix, 43)
		hash := sha256.Sum256([]byte(token))
		exec("DELETE FROM folo_sessions WHERE token_hash=$1", hash[:])
		if err := store.CreateFoloSession(context.Background(), user, hash[:], time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		return token
	}
	firstDevice := session(user, "A")
	secondDevice := session(user, "B")
	otherDevice := session(other, "C")
	request := func(method, path, token, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s returned %d: %s", method, path, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	var headReply struct {
		Data struct{ LastSyncID int64 }
	}
	head := func() int64 {
		t.Helper()
		if err := json.Unmarshal(request("GET", "/sync/state", firstDevice, "", 200), &headReply); err != nil {
			t.Fatal(err)
		}
		return headReply.Data.LastSyncID
	}
	type deltaPage struct {
		Actions []struct {
			ID      int64
			Model   string
			ModelID *string
			Action  string
			Data    json.RawMessage
		}
		LastSyncID int64
		HasMore    bool
		Reset      bool
	}
	delta := func(device string, cursor int64, limit int) (deltaPage, string) {
		t.Helper()
		var reply struct{ Data deltaPage }
		path := "/sync/delta?lastSyncId=" + strconv.FormatInt(cursor, 10) + "&limit=" + strconv.Itoa(limit)
		body := request("GET", path, device, "", 200)
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Data, string(body)
	}

	request("GET", "/sync/state", "", "", 401)
	request("GET", "/sync/delta?lastSyncId=-1", firstDevice, "", 422)
	initial := head()
	category := insert("INSERT INTO categories(user_id,title) VALUES($1,'All') RETURNING id", user)
	feed := insert("INSERT INTO feeds(user_id,category_id,title,feed_url,site_url) VALUES($1,$2,'Feed','https://feed.example/rss','') RETURNING id", user, category)
	entrySQL := "INSERT INTO entries(user_id,feed_id,hash,published_at,changed_at,title,url,author,content) VALUES($1,$2,$3,now(),now(),'Title','https://feed.example/entry','','') RETURNING id"
	entry := insert(entrySQL, user, feed, "first")
	entryID := idOf(entryKind, entry)
	request("POST", "/reads", firstDevice, fmt.Sprintf(`{"entryIds":[%q]}`, entryID), 200)
	request("POST", "/collections", secondDevice, fmt.Sprintf(`{"entryId":%q}`, entryID), 200)
	exec("UPDATE categories SET title='News' WHERE id=$1", category)
	settingsPath := "/settings/general"
	beforeSettings := head()
	if reply := request("PATCH", settingsPath, firstDevice, `{"expectedVersion":1,"unreadOnly":true}`, 409); !strings.Contains(string(reply), `"version":0`) {
		t.Fatalf("missing tab conflict = %s", reply)
	}
	if head() != beforeSettings {
		t.Fatal("a conflicting create advanced the head")
	}
	if reply := request("PATCH", settingsPath, firstDevice, `{"expectedVersion":0,"unreadOnly":true,"apiKey":"server-secret"}`, 200); !strings.Contains(string(reply), `"version":1`) {
		t.Fatalf("created settings = %s", reply)
	}
	beforeConflict := head()
	if reply := request("PATCH", settingsPath, secondDevice, `{"expectedVersion":0,"dimRead":true,"renderMarkUnread":true}`, 409); !strings.Contains(string(reply), `"version":1`) {
		t.Fatalf("stale tab conflict = %s", reply)
	}
	if head() != beforeConflict {
		t.Fatal("a conflicting update advanced the head")
	}
	request("PATCH", settingsPath, secondDevice, `{"expectedVersion":1,"dimRead":true}`, 200)
	request("PATCH", settingsPath, secondDevice, `{"expectedVersion":-1,"dimRead":false}`, 422)
	request("PATCH", "/settings/ai", secondDevice, `{"byok":{"apiKey":"server-secret"}}`, 404)
	page, rawPage := delta(secondDevice, initial, 2)
	_, repeated := delta(secondDevice, initial, 2)
	if repeated != rawPage || !page.HasMore || page.Reset || len(page.Actions) != 2 {
		t.Fatalf("unexpected first or repeated page: %+v", page)
	}
	seen := map[string]bool{}
	cursor := initial
	for {
		page, raw := delta(secondDevice, cursor, 2)
		if strings.Contains(raw, "server-secret") {
			t.Fatal("secret in sync payload")
		}
		for _, action := range page.Actions {
			if action.ID <= cursor {
				t.Fatalf("action %d behind cursor %d", action.ID, cursor)
			}
			cursor = action.ID
			seen[action.Model+action.Action] = true
		}
		if cursor != page.LastSyncID {
			t.Fatalf("cursor %d differs from page tail %d", cursor, page.LastSyncID)
		}
		if !page.HasMore {
			break
		}
	}
	for _, key := range []string{"subscriptionI", "subscriptionU", "timelineN", "timelineU", "collectionI", "settingU"} {
		if !seen[key] {
			t.Errorf("missing action %s", key)
		}
	}
	if isolated, _ := delta(otherDevice, 0, 10); len(isolated.Actions) != 0 || isolated.LastSyncID != 0 {
		t.Fatalf("another user received actions: %+v", isolated)
	}
	if ahead, _ := delta(secondDevice, cursor+100, 10); !ahead.Reset || ahead.LastSyncID != cursor {
		t.Fatalf("ahead page = %+v", ahead)
	}

	// A slow transaction takes an earlier queue ID. Publishing a later committed
	// row must leave the slow row available to the next request after it commits.
	slow, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Rollback()
	if _, err := slow.Exec(entrySQL, user, feed, "slow"); err != nil {
		t.Fatal(err)
	}
	insert(entrySQL, user, feed, "fast")
	fast, _ := delta(secondDevice, cursor, 10)
	if len(fast.Actions) != 1 || fast.Actions[0].Model != "timeline" {
		t.Fatalf("fast page published tentative data: %+v", fast)
	}
	if err := slow.Commit(); err != nil {
		t.Fatal(err)
	}
	finished, _ := delta(secondDevice, fast.LastSyncID, 10)
	if len(finished.Actions) != 1 || finished.LastSyncID <= fast.LastSyncID {
		t.Fatalf("slow commit was missed: %+v", finished)
	}

	server = New(storage.NewStorage(db))
	settings := request("GET", "/settings", secondDevice, "", 200)
	if !strings.Contains(string(settings), `"versions":{"general":2}`) ||
		!strings.Contains(string(settings), `"dimRead":true`) || !strings.Contains(string(settings), `"unreadOnly":true`) ||
		strings.Contains(string(settings), "server-secret") || strings.Contains(string(settings), "renderMarkUnread") {
		t.Fatalf("stored settings = %s", settings)
	}
	reads := request("GET", "/reads", secondDevice, "", 200)
	if !strings.Contains(string(reads), fmt.Sprintf(`%q:2`, idOf(feedKind, feed))) ||
		!strings.Contains(string(reads), fmt.Sprintf(`"lastSyncId":%d`, finished.LastSyncID)) {
		t.Fatalf("unread snapshot = %s", reads)
	}
	star := request("GET", "/collections?entryId="+entryID, secondDevice, "", 200)
	if !strings.Contains(string(star), `"data":true`) {
		t.Fatalf("saved collection state = %s", star)
	}
	request("PATCH", "/settings/general", firstDevice, `{"unreadOnly":true}`, 200)
	if head() != finished.LastSyncID {
		t.Fatal("idempotent settings write advanced the head")
	}
	iconName := fmt.Sprintf("sync-icon-%d", user)
	icon := insert("INSERT INTO icons(hash,mime_type,content,external_id) VALUES($1,'image/png','',$1) RETURNING id", iconName)
	t.Cleanup(func() { exec("DELETE FROM icons WHERE id=$1", icon) })
	exec("INSERT INTO feed_icons(feed_id,icon_id) VALUES($1,$2)", feed, icon)
	iconPage, iconBody := delta(secondDevice, finished.LastSyncID, 10)
	if len(iconPage.Actions) != 1 || !strings.Contains(iconBody, "/feed-icon/"+iconName) {
		t.Fatalf("icon delta = %s", iconBody)
	}

	exec("UPDATE folo_sync_log SET created_at=now()-interval '31 days' WHERE user_id=$1", user)
	request("DELETE", "/collections", secondDevice, fmt.Sprintf(`{"entryId":%q}`, entryID), 200)
	if expired, _ := delta(secondDevice, initial, 10); !expired.Reset {
		t.Fatalf("expired cursor did not reset: %+v", expired)
	}

	// Both devices try to create the same missing tab at version zero. One wins,
	// and the other must observe the version it lost to without changing state.
	var expected int64
	begin := make(chan struct{})
	type outcome struct {
		version int64
		err     error
	}
	done := make(chan outcome, 2)
	for _, patch := range []string{`{"wideMode":true}`, `{"hideExtraBadge":true}`} {
		go func() {
			<-begin
			version, err := store.PutFoloSettings(context.Background(), user, "appearance", []byte(patch), &expected)
			done <- outcome{version, err}
		}()
	}
	close(begin)
	var successes, conflicts int
	for range 2 {
		result := <-done
		if result.version != 1 {
			t.Fatalf("racing settings write = %+v", result)
		}
		switch {
		case result.err == nil:
			successes++
		case errors.Is(result.err, storage.ErrFoloSettingsVersion):
			conflicts++
		default:
			t.Fatal(result.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("settings race: %d successes, %d conflicts", successes, conflicts)
	}
	appearance := request("GET", "/settings?tab=appearance", secondDevice, "", 200)
	if strings.Contains(string(appearance), "wideMode") == strings.Contains(string(appearance), "hideExtraBadge") {
		t.Fatalf("exactly one racing patch must persist: %s", appearance)
	}
}
