// SPDX-License-Identifier: Apache-2.0
package fetcher

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"miniflux.app/v2/internal/config"
)

func TestConfiguredProxyFallback(t *testing.T) {
	t.Setenv("FOLO_FETCH_PROXY_FALLBACK", "1")
	t.Setenv("FOLO_FETCH_ATTEMPT_SECONDS", "1")
	t.Setenv("FOLO_FETCH_DIRECT_FALLBACK", "0")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("FETCHER_ALLOW_PRIVATE_NETWORKS", "0")
	old := config.Opts
	opts, err := config.NewConfigParser().ParseEnvironmentVariables()
	if err != nil {
		t.Fatal(err)
	}
	config.Opts = opts
	t.Cleanup(func() { config.Opts = old })
	var first, second atomic.Int32
	var result atomic.Int32
	var fallbackCode atomic.Int32
	fallbackCode.Store(200)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		if code := result.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		<-r.Context().Done()
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		if r.URL.Hostname() != "93.184.216.34" {
			t.Error("proxy target was not pinned")
		}
		w.WriteHeader(int(fallbackCode.Load()))
		w.Write([]byte("fixture"))
	}))
	defer backup.Close()
	t.Setenv("HTTP_PROXY", primary.URL)
	proxy, err := url.Parse(backup.URL)
	if err != nil {
		t.Fatal(err)
	}
	builder := NewRequestBuilder().WithCustomApplicationProxyURL(proxy)
	target := []FeedTarget{{URL: "http://93.184.216.34/feed"}}
	response, err := builder.FetchFeed(context.Background(), target, nil)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("transport attempts: %d %d", first.Load(), second.Load())
	}
	result.Store(503)
	fallbackCode.Store(503)
	_, err = builder.FetchFeed(context.Background(), target, nil)
	var failure FeedFailure
	if !errors.As(err, &failure) || failure.Code != "upstream" || !failure.Retryable {
		t.Fatalf("unexpected exhausted result: %v", err)
	}
	result.Store(404)
	_, err = builder.FetchFeed(context.Background(), target, nil)
	if !errors.As(err, &failure) || failure.Retryable || second.Load() != 2 {
		t.Fatalf("permanent error retried: %v", err)
	}

	// The proxy is an authorized hop, not authorization to fetch its private
	// network. Test that the synthetic proxy sees no forbidden destination.
	_, err = builder.UseCustomApplicationProxyURL(true).FetchFeed(context.Background(), []FeedTarget{{URL: "http://127.0.0.1/private"}}, nil)
	if !errors.As(err, &failure) || failure.Code != "destination_blocked" || second.Load() != 2 {
		t.Fatalf("private destination reached proxy: %v", err)
	}
	if strings.Contains(err.Error(), backup.URL) {
		t.Fatal("diagnostic leaked proxy URL")
	}
}
