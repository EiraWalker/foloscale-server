// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/proxyrotator"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/parser"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
)

type RSSHubResult struct {
	Feed       *model.Feed
	ProviderID int64
	Delay      time.Duration
}

var ErrRSSHubFetch = errors.New("RSSHub could not fetch the feed")
var ErrRSSHubUnconfigured = errors.New("no RSSHub instance configured")

// FetchRSSHub tries an ordered snapshot. The credentials and URL for an attempt
// belong to that provider only. Conditional requests are intentionally omitted,
// since the native validators don't identify their provider or configuration.
func FetchRSSHub(ctx context.Context, logical string, providers []storage.FoloHub) (*RSSHubResult, error) {
	return FetchRSSHubForImport(ctx, logical, providers, nil)
}

// Configure the ordered instances once per operation. Each fetch attempt binds
// a distinct destination, credentials and private-network scope.
func FetchRSSHubForImport(ctx context.Context, logical string, providers []storage.FoloHub, retry func()) (*RSSHubResult, error) {
	targets := make([]rsshub.FetchTarget, 0, len(providers)+1)
	ids := make(map[string]int64)
	if os.Getenv("FOLO_RSSHUB_PUBLIC_FALLBACK") == "1" {
		providers = append(append([]storage.FoloHub(nil), providers...), storage.FoloHub{Base: rsshub.PublicBase})
	}
	for _, hub := range providers {
		base, err := rsshub.Base(hub.Base)
		if err != nil {
			continue
		}
		scope, err := rsshub.InstanceScope(base, hub.Key)
		if err != nil {
			continue
		}
		target, err := rsshub.Resolve(logical, base)
		if err != nil {
			return nil, fetcher.FeedFailure{Code: "invalid_feed"}
		}
		addr := target.String()
		if _, ok := ids[addr]; ok {
			continue
		}
		ids[addr] = hub.ID
		targets = append(targets, rsshub.FetchTarget{URL: addr, Scope: scope})
	}
	if len(targets) == 0 {
		return nil, ErrRSSHubUnconfigured
	}
	builder := fetcher.NewRequestBuilder().
		WithUserAgent("", config.Opts.HTTPClientUserAgent()).
		WithProxyRotator(proxyrotator.ProxyRotatorInstance).
		WithCustomApplicationProxyURL(config.Opts.HTTPClientProxyURL())
	var result *RSSHubResult
	response, err := builder.FetchFeedChecked(ctx, targets, retry, func(response *http.Response) error {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return fetcher.FeedFailure{Code: "invalid_feed"}
		}
		reader := fetcher.NewResponseHandler(response, nil)
		body, failure := reader.ReadBody(config.Opts.HTTPClientMaxBodySize())
		if failure != nil {
			return fetcher.FeedFetchFailure(failure.Error(), 0)
		}
		address := reader.EffectiveURL()
		feed, err := parser.ParseFeed(address, bytes.NewReader(body))
		if err != nil {
			return fetcher.FeedFailure{Code: "invalid_feed"}
		}
		feed.FeedURL = address
		providerID := ids[address]
		if _, found := ids[address]; !found {
			for _, target := range targets {
				if rsshub.Within(response.Request.URL, target.Scope.Base) {
					providerID = ids[target.URL]
					break
				}
			}
		}
		result = &RSSHubResult{feed, providerID, max(feed.TTL, reader.CacheControlMaxAge(), reader.Expires())}
		return nil
	})
	if err != nil {
		return nil, errors.Join(ErrRSSHubFetch, err)
	}
	defer response.Body.Close()
	return result, nil
}

func refreshRSSHub(ctx context.Context, store *storage.Storage, feed *model.Feed, logical string, binding *int64, weeklyCount int, force bool) *locale.LocalizedErrorWrapper {
	order, err := store.FoloHubOrder(ctx, feed.UserID)
	if err != nil {
		return getTranslatedLocalizedError(store, feed.UserID, feed, locale.NewLocalizedErrorWrapper(err, "error.database_error", err))
	}
	if len(order) == 0 {
		if u, err := rsshub.HTTPURL(feed.FeedURL); err == nil {
			if _, ok := rsshub.PublicLogical(u); ok {
				order = []storage.FoloHub{{Base: rsshub.PublicBase}}
			}
		}
	}
	result, err := FetchRSSHub(ctx, logical, storage.FoloHubAttempts(order, binding))
	if err != nil {
		var failure fetcher.FeedFailure
		if errors.As(err, &failure) && failure.RetryAfter > 0 {
			feed.ScheduleNextCheck(weeklyCount, failure.RetryAfter)
		}
		return getTranslatedLocalizedError(store, feed.UserID, feed, locale.NewLocalizedErrorWrapper(err, ""))
	}
	if err := applyFeedRefresh(store, feed, result.Feed, weeklyCount, result.Delay, force); err != nil {
		return err
	}
	feed.EtagHeader, feed.LastModifiedHeader = "", ""
	return finishFeedRefresh(store, feed)
}
