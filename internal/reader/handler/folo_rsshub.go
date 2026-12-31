// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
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
var ErrRSSHubUnconfigured = errors.New("Configure an RSSHub instance first")

// FetchRSSHub tries an ordered snapshot. The credentials and URL for an attempt
// belong to that provider only. Conditional requests are intentionally omitted,
// since the native validators don't identify their provider or configuration.
func FetchRSSHub(ctx context.Context, logical string, providers []storage.FoloHub) (*RSSHubResult, error) {
	if len(providers) == 0 {
		return nil, ErrRSSHubUnconfigured
	}
	var failures []string
	for i, hub := range providers {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		result, reason := fetchRSSHub(ctx, logical, hub)
		if result != nil {
			return result, nil
		}
		failures = append(failures, fmt.Sprintf("attempt %d: %s", i+1, reason))
	}
	return nil, fmt.Errorf("%w (%s)", ErrRSSHubFetch, strings.Join(failures, "; "))
}

func fetchRSSHub(ctx context.Context, logical string, hub storage.FoloHub) (*RSSHubResult, string) {
	base, err := rsshub.Base(hub.Base)
	if err != nil {
		return nil, "invalid instance URL"
	}
	scope, err := rsshub.InstanceScope(base, hub.Key)
	if err != nil {
		return nil, "instance is not allowed"
	}
	target, err := rsshub.Resolve(logical, base)
	if err != nil {
		return nil, "invalid route"
	}
	response, err := fetcher.NewRequestBuilder().WithContext(ctx).WithFoloScope(scope).
		WithUserAgent("", config.Opts.HTTPClientUserAgent()).
		WithTimeout(config.Opts.HTTPClientTimeout()).ExecuteRequest(target.String())
	if err != nil {
		if errors.Is(err, fetcher.ErrFoloScope) || errors.Is(err, fetcher.ErrPrivateNetworkHost) {
			return nil, "destination or redirect not allowed"
		}
		return nil, "network failure or timeout"
	}
	reader := fetcher.NewResponseHandler(response, nil)
	defer reader.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Sprintf("HTTP %d", response.StatusCode)
	}
	if reader.LocalizedError() != nil {
		return nil, "upstream refused the feed"
	}
	body, failure := reader.ReadBody(config.Opts.HTTPClientMaxBodySize())
	if failure != nil {
		return nil, "could not read the feed"
	}
	feed, err := parser.ParseFeed(reader.EffectiveURL(), bytes.NewReader(body))
	if err != nil {
		return nil, "invalid feed"
	}
	feed.FeedURL = target.String()
	return &RSSHubResult{feed, hub.ID, max(feed.TTL, reader.CacheControlMaxAge(), reader.Expires())}, ""
}

func CreateRSSHubFeed(ctx context.Context, store *storage.Storage, request *model.FeedCreationRequest, result *RSSHubResult, meta storage.FoloSubscription) (*model.Feed, *locale.LocalizedErrorWrapper) {
	return storeNewFeed(store, meta.UserID, request, result.Feed, request.FeedURL, func(feed *model.Feed) error {
		return store.CreateFoloRSSHubFeed(ctx, feed, meta)
	})
}

func refreshRSSHub(ctx context.Context, store *storage.Storage, feed *model.Feed, logical string, binding *int64, weeklyCount int, force bool) *locale.LocalizedErrorWrapper {
	order, err := store.FoloHubOrder(ctx, feed.UserID)
	if err != nil {
		return getTranslatedLocalizedError(store, feed.UserID, feed, locale.NewLocalizedErrorWrapper(err, "error.database_error", err))
	}
	result, err := FetchRSSHub(ctx, logical, storage.FoloHubAttempts(order, binding))
	if err != nil {
		return getTranslatedLocalizedError(store, feed.UserID, feed, locale.NewLocalizedErrorWrapper(err, ""))
	}
	if err := applyFeedRefresh(store, feed, result.Feed, weeklyCount, result.Delay, force); err != nil {
		return err
	}
	feed.EtagHeader, feed.LastModifiedHeader = "", ""
	return finishFeedRefresh(store, feed)
}
