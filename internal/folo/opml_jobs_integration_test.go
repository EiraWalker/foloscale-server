// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/database"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

func TestOPMLJobsIntegration(t *testing.T) {
	dsn := os.Getenv("FOLOSCALE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	t.Setenv("FOLO_ENABLED", "1")
	t.Setenv("FOLO_IMPORT_WORKERS", "4")
	t.Setenv("FOLO_FETCH_HOST_LIMIT", "2")
	t.Setenv("FOLO_FETCH_ATTEMPT_SECONDS", "1")
	t.Setenv("FOLO_SUBSCRIPTION_LIMIT", "40")
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "0")
	t.Setenv("FOLO_RSSHUB_BASE_URL", "")
	var mu sync.Mutex
	active, peak := map[string]int{}, map[string]int{}
	total, maxTotal := 0, 0
	hold := make(chan struct{})
	ordinary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/feed/") {
			w.WriteHeader(404)
			return
		}
		mu.Lock()
		active[r.Host]++
		total++
		maxTotal = max(maxTotal, total)
		peak[r.Host] = max(peak[r.Host], active[r.Host])
		mu.Unlock()
		defer func() { mu.Lock(); active[r.Host]--; total--; mu.Unlock() }()
		switch {
		case strings.HasSuffix(r.URL.Path, "/cancel"):
			<-r.Context().Done()
			return
		case strings.HasSuffix(r.URL.Path, "/blocked"):
			select {
			case <-r.Context().Done():
				return
			case <-hold:
			}
		case strings.HasSuffix(r.URL.Path, "/fail"):
			w.WriteHeader(503)
			return
		case strings.HasSuffix(r.URL.Path, "/alias"):
			http.Redirect(w, r, "/feed/0", 302)
			return
		}
		time.Sleep(45 * time.Millisecond)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<rss version="2.0"><channel><title>Fixture</title><link>http://example.org</link><description>Fixture</description><item><guid>%s</guid><title>Entry</title><link>http://example.org/entry</link></item></channel></rss>`, r.URL.Path)
	}))
	defer ordinary.Close()
	second := strings.Replace(ordinary.URL, "127.0.0.1", "localhost", 1)
	t.Setenv("FOLO_TRUSTED_FEED_BASES", ordinary.URL+"/feed/,"+second+"/feed/")
	opts, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	old := config.Opts
	config.Opts = opts
	t.Cleanup(func() { config.Opts = old })
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	store := storage.NewStorage(db)
	user, err := store.CreateUser(&model.UserCreationRequest{Username: fmt.Sprintf("opml-job-%d", time.Now().UnixNano()), Password: "opml-fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM users WHERE id=$1", user.ID)

	var api *server
	var stop context.CancelFunc
	restart := func() {
		if stop != nil {
			stop()
			<-api.importsDone
		}
		ctx, cancel := context.WithCancel(context.Background())
		stop = cancel
		api = NewWithContext(ctx, store).(*server)
	}
	restart()
	defer func() { stop(); <-api.importsDone }()
	login := httptest.NewRecorder()
	api.ServeHTTP(login, httptest.NewRequest("POST", "/better-auth/sign-in/email", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"opml-fixture-only"}`, user.Username))))
	if login.Code != 200 || len(login.Result().Cookies()) == 0 {
		t.Fatal("fixture sign-in failed")
	}
	cookie := login.Result().Cookies()[0]
	request := func(method, path string, body *bytes.Buffer, kind string, code int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, body)
		r.AddCookie(cookie)
		r.Header.Set("Content-Type", kind)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, r)
		if rec.Code != code {
			t.Fatalf("%s %s: expected %d got %d: %s", method, path, code, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	start := func(key string, addresses []string) string {
		t.Helper()
		b := new(bytes.Buffer)
		form := multipart.NewWriter(b)
		part, err := form.CreateFormFile("file", "jobs.opml")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(part, `<opml version="2.0"><body><outline title="Concurrent category">`)
		for _, u := range addresses {
			fmt.Fprintf(part, `<outline xmlUrl=%q/>`, u)
		}
		fmt.Fprint(part, "</outline></body></opml>")
		form.WriteField("requestId", key)
		form.Close()
		var started struct{ Data struct{ JobID string } }
		if err = json.Unmarshal(request("POST", "/subscriptions/import/jobs", b, form.FormDataContentType(), 202), &started); err != nil {
			t.Fatal(err)
		}
		return started.Data.JobID
	}
	type result struct {
		Data struct {
			Finished         bool
			Processed, Total int
			Counts           map[string]int
		}
	}
	readJob := func(id string) result {
		t.Helper()
		var status result
		if err = json.Unmarshal(request("GET", "/subscriptions/import/jobs/"+id, new(bytes.Buffer), "", 200), &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	wait := func(id string, predicate func(result) bool) result {
		t.Helper()
		last := 0
		for deadline := time.Now().Add(70 * time.Second); time.Now().Before(deadline); {
			j := readJob(id)
			if j.Data.Processed < last || j.Data.Processed > j.Data.Total {
				t.Fatal("progress not monotonic")
			}
			last = j.Data.Processed
			if predicate(j) {
				return j
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatal("job did not reach the expected state")
		return result{}
	}
	addresses := []string{ordinary.URL + "/feed/blocked"}
	for i := range 40 {
		host := ordinary.URL
		if i%2 == 1 {
			host = second
		}
		addresses = append(addresses, fmt.Sprintf("%s/feed/%d", host, i))
	}
	addresses = append(addresses, ordinary.URL+"/feed/alias", ordinary.URL+"/feed/fail", second+"/feed/fail")
	id := start("test-opml-idempotent", addresses)
	if again := start("test-opml-idempotent", addresses); again != id {
		t.Fatal("request id duplicated the task")
	}
	// The client stops polling and the process exits with an active lease. The
	// new worker resumes it, without counting completed entries a second time.
	before := wait(id, func(j result) bool { return j.Data.Processed > 1 && j.Data.Counts["fetching"] > 0 })
	restart()
	if _, err = db.Exec("UPDATE folo_import_items SET lease_until=NOW()-INTERVAL '1 second' WHERE job_id=$1 AND status IN ('fetching','retrying')", id); err != nil {
		t.Fatal(err)
	}
	close(hold)
	final := wait(id, func(j result) bool { return j.Data.Finished })
	if final.Data.Total != 44 || final.Data.Processed != 44 || final.Data.Counts["succeeded"] != 40 ||
		final.Data.Counts["existing"] != 1 || final.Data.Counts["failed"] != 3 || final.Data.Processed < before.Data.Processed {
		t.Fatalf("unexpected final result: %+v", final.Data)
	}
	mu.Lock()
	if maxTotal < 3 || maxTotal > 4 || len(peak) != 2 {
		t.Errorf("worker limit not exercised: %d (%v)", maxTotal, peak)
	}
	for _, count := range peak {
		if count > 2 {
			t.Error("host limit exceeded")
		}
	}
	peakWorkers := maxTotal
	mu.Unlock()
	var feeds, categories int
	if err = db.QueryRow("SELECT count(*) FROM feeds WHERE user_id=$1", user.ID).Scan(&feeds); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("SELECT count(*) FROM categories WHERE user_id=$1 AND title='Concurrent category'", user.ID).Scan(&categories); err != nil {
		t.Fatal(err)
	}
	if feeds != 40 || categories != 1 {
		t.Fatalf("non-atomic quota/category: %d/%d", feeds, categories)
	}
	retryReply := request("POST", "/subscriptions/import/jobs/"+id+"/retry",
		bytes.NewBufferString(`{"requestId":"test-retry-failures"}`), "application/json", 202)
	var retry struct{ Data struct{ JobID string } }
	if err = json.Unmarshal(retryReply, &retry); err != nil {
		t.Fatal(err)
	}
	retryResult := wait(retry.Data.JobID, func(j result) bool { return j.Data.Finished })
	if retryResult.Data.Total != 2 || retryResult.Data.Counts["failed"] != 2 {
		t.Fatalf("wrong retry selection: %+v", retryResult)
	}
	cancelID := start("test-cancellation", []string{ordinary.URL + "/feed/cancel"})
	wait(cancelID, func(j result) bool { return j.Data.Counts["fetching"] == 1 })
	request("POST", "/subscriptions/import/jobs/"+cancelID+"/cancel", new(bytes.Buffer), "", 200)
	canceled := wait(cancelID, func(j result) bool { return j.Data.Finished })
	if canceled.Data.Counts["canceled"] != 1 {
		t.Fatalf("cancel not persisted: %+v", canceled)
	}

	t.Logf("44 items: %d imported, %d existing, %d failed; peak=%d", feeds, final.Data.Counts["existing"], final.Data.Counts["failed"], peakWorkers)
}
