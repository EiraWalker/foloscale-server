// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package handler // import "miniflux.app/v2/internal/reader/handler"

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/integration"
	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/proxyrotator"
	"miniflux.app/v2/internal/reader/fetcher"
	"miniflux.app/v2/internal/reader/icon"
	"miniflux.app/v2/internal/reader/parser"
	"miniflux.app/v2/internal/reader/processor"
	"miniflux.app/v2/internal/rsshub"
	"miniflux.app/v2/internal/storage"
	"miniflux.app/v2/internal/urllib"
)

var (
	ErrCategoryNotFound = errors.New("fetcher: category not found")
	ErrFeedNotFound     = errors.New("fetcher: feed not found")
	ErrDuplicatedFeed   = errors.New("fetcher: duplicated feed")
)

func getTranslatedLocalizedError(store *storage.Storage, userID int64, originalFeed *model.Feed, localizedError *locale.LocalizedErrorWrapper) *locale.LocalizedErrorWrapper {
	user, storeErr := store.UserByID(userID)
	if storeErr != nil {
		return locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
	}
	originalFeed.WithTranslatedErrorMessage(localizedError.Translate(user.Language))
	store.UpdateFeedError(originalFeed)
	return localizedError
}

func CreateFeedFromSubscriptionDiscovery(store *storage.Storage, userID int64, feedCreationRequest *model.FeedCreationRequestFromSubscriptionDiscovery) (*model.Feed, *locale.LocalizedErrorWrapper) {
	slog.Debug("Begin feed creation process from subscription discovery",
		slog.Int64("user_id", userID),
		slog.String("feed_url", urllib.RedactedURL(feedCreationRequest.FeedURL)),
		slog.String("proxy_url", feedCreationRequest.ProxyURL),
	)

	categoryExists, storeErr := store.CategoryIDExists(userID, feedCreationRequest.CategoryID)
	if storeErr != nil {
		return nil, locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
	}
	if !categoryExists {
		return nil, locale.NewLocalizedErrorWrapper(ErrCategoryNotFound, "error.category_not_found")
	}

	if store.FeedURLExists(userID, feedCreationRequest.FeedURL) || store.FeedURLExists(userID, feedCreationRequest.EffectiveURL) {
		return nil, locale.NewLocalizedErrorWrapper(ErrDuplicatedFeed, "error.duplicated_feed")
	}

	subscription, parseErr := parser.ParseFeed(feedCreationRequest.EffectiveURL, feedCreationRequest.Content)
	if parseErr != nil {
		return nil, locale.NewLocalizedErrorWrapper(parseErr, "error.unable_to_parse_feed", parseErr)
	}

	subscription.UserID = userID
	subscription.UserAgent = feedCreationRequest.UserAgent
	subscription.Cookie = feedCreationRequest.Cookie
	subscription.Username = feedCreationRequest.Username
	subscription.Password = feedCreationRequest.Password
	subscription.Crawler = feedCreationRequest.Crawler
	subscription.IgnoreEntryUpdates = feedCreationRequest.IgnoreEntryUpdates
	subscription.Disabled = feedCreationRequest.Disabled
	subscription.IgnoreHTTPCache = feedCreationRequest.IgnoreHTTPCache
	subscription.AllowSelfSignedCertificates = feedCreationRequest.AllowSelfSignedCertificates
	subscription.FetchViaProxy = feedCreationRequest.FetchViaProxy
	subscription.ScraperRules = feedCreationRequest.ScraperRules
	subscription.RewriteRules = feedCreationRequest.RewriteRules
	subscription.BlocklistRules = feedCreationRequest.BlocklistRules
	subscription.KeeplistRules = feedCreationRequest.KeeplistRules
	subscription.UrlRewriteRules = feedCreationRequest.UrlRewriteRules
	subscription.BlockFilterEntryRules = feedCreationRequest.BlockFilterEntryRules
	subscription.KeepFilterEntryRules = feedCreationRequest.KeepFilterEntryRules
	subscription.EtagHeader = feedCreationRequest.ETag
	subscription.LastModifiedHeader = feedCreationRequest.LastModified
	subscription.FeedURL = feedCreationRequest.FeedURL
	subscription.DisableHTTP2 = feedCreationRequest.DisableHTTP2
	subscription.WithCategoryID(feedCreationRequest.CategoryID)
	subscription.ProxyURL = feedCreationRequest.ProxyURL
	subscription.CheckedNow()

	processor.ProcessFeedEntries(store, subscription, userID, true)

	if storeErr := store.CreateFeed(subscription); storeErr != nil {
		return nil, locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
	}

	slog.Debug("Created feed",
		slog.Int64("user_id", userID),
		slog.Int64("feed_id", subscription.ID),
		slog.String("feed_url", urllib.RedactedURL(subscription.FeedURL)),
	)

	icon.NewIconChecker(store, subscription).UpdateOrCreateFeedIcon()

	return subscription, nil
}

// CreateFeed fetch, parse and store a new feed.
func CreateFeed(store *storage.Storage, userID int64, feedCreationRequest *model.FeedCreationRequest) (*model.Feed, *locale.LocalizedErrorWrapper) {
	return CreateFeedWithFoloScope(store, userID, feedCreationRequest, nil)
}

// CreateFeedWithFoloScope uses the native feed creation pipeline with a restricted RSSHub fetch policy.
func CreateFeedWithFoloScope(store *storage.Storage, userID int64, feedCreationRequest *model.FeedCreationRequest, scope *rsshub.Scope) (*model.Feed, *locale.LocalizedErrorWrapper) {
	slog.Debug("Begin feed creation process",
		slog.Int64("user_id", userID),
		slog.String("feed_url", urllib.RedactedURL(feedCreationRequest.FeedURL)),
		slog.String("proxy_url", feedCreationRequest.ProxyURL),
	)

	categoryExists, storeErr := store.CategoryIDExists(userID, feedCreationRequest.CategoryID)
	if storeErr != nil {
		return nil, locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
	}
	if !categoryExists {
		return nil, locale.NewLocalizedErrorWrapper(ErrCategoryNotFound, "error.category_not_found")
	}

	subscription, aliases, failure := fetchNewFeed(context.Background(), feedCreationRequest, scope, false, nil)
	if failure != nil {
		return nil, failure
	}
	for _, addr := range aliases {
		if store.FeedURLExists(userID, addr) {
			return nil, locale.NewLocalizedErrorWrapper(ErrDuplicatedFeed, "error.duplicated_feed")
		}
	}
	return storeNewFeed(store, userID, feedCreationRequest, subscription, subscription.FeedURL, store.CreateFeed)
}

func fetchNewFeed(ctx context.Context, feedCreationRequest *model.FeedCreationRequest, scope *rsshub.Scope, reliable bool, retry func()) (*model.Feed, []string, *locale.LocalizedErrorWrapper) {
	requestBuilder := fetcher.NewRequestBuilder().
		WithFoloScope(scope).
		WithUsernameAndPassword(feedCreationRequest.Username, feedCreationRequest.Password, feedCreationRequest.FeedURL).
		WithUserAgent(feedCreationRequest.UserAgent, config.Opts.HTTPClientUserAgent()).
		WithCookie(feedCreationRequest.Cookie, feedCreationRequest.FeedURL).
		WithTimeout(config.Opts.HTTPClientTimeout()).
		WithProxyRotator(proxyrotator.ProxyRotatorInstance).
		WithCustomFeedProxyURL(feedCreationRequest.ProxyURL).
		WithCustomApplicationProxyURL(config.Opts.HTTPClientProxyURL()).
		UseCustomApplicationProxyURL(feedCreationRequest.FetchViaProxy).
		IgnoreTLSErrors(feedCreationRequest.AllowSelfSignedCertificates).
		DisableHTTP2(feedCreationRequest.DisableHTTP2)

	var response *http.Response
	var err error
	var fetchedBody []byte
	if reliable {
		response, err = requestBuilder.FetchFeedChecked(ctx, []rsshub.FetchTarget{{URL: feedCreationRequest.FeedURL, Scope: scope}}, retry, func(response *http.Response) error {
			var failure *locale.LocalizedErrorWrapper
			fetchedBody, failure = fetcher.NewResponseHandler(response, nil).ReadBody(config.Opts.HTTPClientMaxBodySize())
			if failure != nil {
				return failure.Error()
			}
			return nil
		})
	} else {
		response, err = requestBuilder.ExecuteRequest(feedCreationRequest.FeedURL)
	}
	responseHandler := fetcher.NewResponseHandler(response, err)
	defer responseHandler.Close()

	if localizedError := responseHandler.LocalizedError(); localizedError != nil {
		if !reliable {
			slog.Warn("Unable to fetch feed", slog.String("feed_url", urllib.RedactedURL(feedCreationRequest.FeedURL)), slog.Any("error", localizedError.Error()))
		}
		return nil, nil, localizedError
	}

	responseBody := fetchedBody
	var localizedError *locale.LocalizedErrorWrapper
	if !reliable {
		responseBody, localizedError = responseHandler.ReadBody(config.Opts.HTTPClientMaxBodySize())
	}
	if localizedError != nil {
		if !reliable {
			slog.Warn("Unable to fetch feed", slog.String("feed_url", urllib.RedactedURL(feedCreationRequest.FeedURL)), slog.Any("error", localizedError.Error()))
		}
		return nil, nil, localizedError
	}

	feedURL := requestBuilder.FeedURLAfterRedirect(feedCreationRequest.FeedURL, responseHandler.EffectiveURL())

	subscription, parseErr := parser.ParseFeed(responseHandler.EffectiveURL(), bytes.NewReader(responseBody))
	if parseErr != nil {
		return nil, nil, locale.NewLocalizedErrorWrapper(parseErr, "error.unable_to_parse_feed", parseErr)
	}

	subscription.EtagHeader = responseHandler.ETag()
	subscription.LastModifiedHeader = responseHandler.LastModified()
	subscription.FeedURL = feedURL
	return subscription, []string{feedCreationRequest.FeedURL, responseHandler.EffectiveURL()}, nil
}

func storeNewFeed(store *storage.Storage, userID int64, feedCreationRequest *model.FeedCreationRequest, subscription *model.Feed, feedURL string, persist func(*model.Feed) error) (*model.Feed, *locale.LocalizedErrorWrapper) {
	prepareNewFeed(store, userID, feedCreationRequest, subscription, feedURL)

	if storeErr := persist(subscription); storeErr != nil {
		return nil, locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
	}

	slog.Debug("Created feed",
		slog.Int64("user_id", userID),
		slog.Int64("feed_id", subscription.ID),
		slog.String("feed_url", urllib.RedactedURL(subscription.FeedURL)),
	)

	icon.NewIconChecker(store, subscription).UpdateOrCreateFeedIcon()

	return subscription, nil
}

// PrepareFoloRSS finishes parsing and processing outside the write transaction.
func PrepareFoloRSS(ctx context.Context, store *storage.Storage, user int64, request *model.FeedCreationRequest, scope *rsshub.Scope, retry func()) (*model.Feed, []string, error) {
	feed, aliases, failure := fetchNewFeed(ctx, request, scope, true, retry)
	if failure != nil {
		return nil, nil, fetcher.FeedFetchFailure(failure.Error(), 0)
	}
	prepareNewFeed(store, user, request, feed, feed.FeedURL)
	return feed, aliases, nil
}

func PrepareFoloRSSHub(store *storage.Storage, user int64, request *model.FeedCreationRequest, feed *model.Feed) {
	prepareNewFeed(store, user, request, feed, feed.FeedURL)
}

func prepareNewFeed(store *storage.Storage, userID int64, feedCreationRequest *model.FeedCreationRequest, subscription *model.Feed, feedURL string) {
	subscription.UserID = userID
	subscription.UserAgent = feedCreationRequest.UserAgent
	subscription.Cookie = feedCreationRequest.Cookie
	subscription.Username = feedCreationRequest.Username
	subscription.Password = feedCreationRequest.Password
	subscription.Crawler = feedCreationRequest.Crawler
	subscription.IgnoreEntryUpdates = feedCreationRequest.IgnoreEntryUpdates
	subscription.Disabled = feedCreationRequest.Disabled
	subscription.IgnoreHTTPCache = feedCreationRequest.IgnoreHTTPCache
	subscription.AllowSelfSignedCertificates = feedCreationRequest.AllowSelfSignedCertificates
	subscription.DisableHTTP2 = feedCreationRequest.DisableHTTP2
	subscription.FetchViaProxy = feedCreationRequest.FetchViaProxy
	subscription.ScraperRules = feedCreationRequest.ScraperRules
	subscription.RewriteRules = feedCreationRequest.RewriteRules
	subscription.UrlRewriteRules = feedCreationRequest.UrlRewriteRules
	subscription.BlocklistRules = feedCreationRequest.BlocklistRules
	subscription.KeeplistRules = feedCreationRequest.KeeplistRules
	subscription.BlockFilterEntryRules = feedCreationRequest.BlockFilterEntryRules
	subscription.KeepFilterEntryRules = feedCreationRequest.KeepFilterEntryRules
	subscription.HideGlobally = feedCreationRequest.HideGlobally
	subscription.NoMediaPlayer = feedCreationRequest.NoMediaPlayer
	subscription.FeedURL = feedURL
	subscription.ProxyURL = feedCreationRequest.ProxyURL
	subscription.WithCategoryID(feedCreationRequest.CategoryID)
	subscription.CheckedNow()

	processor.ProcessFeedEntries(store, subscription, userID, true)
}

// RefreshFeed refreshes a feed.
func RefreshFeed(store *storage.Storage, userID, feedID int64, forceRefresh bool) *locale.LocalizedErrorWrapper {
	slog.Debug("Begin feed refresh process",
		slog.Int64("user_id", userID),
		slog.Int64("feed_id", feedID),
		slog.Bool("force_refresh", forceRefresh),
	)

	originalFeed, storeErr := store.FeedByID(userID, feedID)
	if storeErr != nil {
		return locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
	}

	if originalFeed == nil {
		return locale.NewLocalizedErrorWrapper(ErrFeedNotFound, "error.feed_not_found")
	}

	weeklyEntryCount := 0
	if config.Opts.PollingScheduler() == model.SchedulerEntryFrequency {
		var weeklyCountErr error
		weeklyEntryCount, weeklyCountErr = store.WeeklyFeedEntryCount(userID, feedID)
		if weeklyCountErr != nil {
			return locale.NewLocalizedErrorWrapper(weeklyCountErr, "error.database_error", weeklyCountErr)
		}
	}

	originalFeed.CheckedNow()
	originalFeed.ScheduleNextCheck(weeklyEntryCount, time.Duration(0))

	var scope *rsshub.Scope
	if os.Getenv("FOLO_ENABLED") == "1" {
		ctx := context.Background()
		logical, binding, err := store.FoloRSSHubBinding(ctx, userID, feedID)
		if err != nil {
			return getTranslatedLocalizedError(store, userID, originalFeed, locale.NewLocalizedErrorWrapper(err, "error.database_error", err))
		}
		if logical != "" {
			return refreshRSSHub(ctx, store, originalFeed, logical, binding, weeklyEntryCount, forceRefresh)
		}
		if u, err := rsshub.HTTPURL(originalFeed.FeedURL); err == nil {
			scope = rsshub.OrdinaryScope(u)
		}
	}

	requestBuilder := fetcher.NewRequestBuilder().
		WithFoloScope(scope).
		WithUsernameAndPassword(originalFeed.Username, originalFeed.Password, originalFeed.FeedURL).
		WithUserAgent(originalFeed.UserAgent, config.Opts.HTTPClientUserAgent()).
		WithCookie(originalFeed.Cookie, originalFeed.FeedURL).
		WithTimeout(config.Opts.HTTPClientTimeout()).
		WithProxyRotator(proxyrotator.ProxyRotatorInstance).
		WithCustomFeedProxyURL(originalFeed.ProxyURL).
		WithCustomApplicationProxyURL(config.Opts.HTTPClientProxyURL()).
		UseCustomApplicationProxyURL(originalFeed.FetchViaProxy).
		IgnoreTLSErrors(originalFeed.AllowSelfSignedCertificates).
		DisableHTTP2(originalFeed.DisableHTTP2)

	ignoreHTTPCache := originalFeed.IgnoreHTTPCache || forceRefresh
	if !ignoreHTTPCache {
		requestBuilder = requestBuilder.
			WithETag(originalFeed.EtagHeader).
			WithLastModified(originalFeed.LastModifiedHeader)
	}

	var response *http.Response
	var requestErr error
	var fetchedBody []byte
	reliable := os.Getenv("FOLO_ENABLED") == "1"
	if reliable {
		response, requestErr = requestBuilder.FetchFeedChecked(context.Background(), []rsshub.FetchTarget{{URL: originalFeed.FeedURL, Scope: scope}}, nil, func(response *http.Response) error {
			if response.StatusCode == 304 {
				return nil
			}
			var failure *locale.LocalizedErrorWrapper
			fetchedBody, failure = fetcher.NewResponseHandler(response, nil).ReadBody(config.Opts.HTTPClientMaxBodySize())
			if failure != nil {
				return failure.Error()
			}
			return nil
		})
	} else {
		response, requestErr = requestBuilder.ExecuteRequest(originalFeed.FeedURL)
	}
	responseHandler := fetcher.NewResponseHandler(response, requestErr)
	defer responseHandler.Close()

	var fetchFailure fetcher.FeedFailure
	if errors.As(requestErr, &fetchFailure) && fetchFailure.RetryAfter > 0 {
		originalFeed.ScheduleNextCheck(weeklyEntryCount, fetchFailure.RetryAfter)
	}
	if responseHandler.IsRateLimited() {
		retryDelay := responseHandler.ParseRetryDelay()
		calculatedNextCheckInterval := originalFeed.ScheduleNextCheck(weeklyEntryCount, retryDelay)

		slog.Warn("Feed is rate limited",
			slog.String("feed_url", urllib.RedactedURL(originalFeed.FeedURL)),
			slog.Int("retry_delay_in_seconds", int(retryDelay.Seconds())),
			slog.Int("calculated_next_check_interval_in_minutes", int(calculatedNextCheckInterval.Minutes())),
			slog.Time("new_next_check_at", originalFeed.NextCheckAt),
		)
	}

	if localizedError := responseHandler.LocalizedError(); localizedError != nil {
		slog.Warn("Unable to fetch feed",
			slog.Int64("user_id", userID),
			slog.Int64("feed_id", feedID),
			slog.String("feed_url", urllib.RedactedURL(originalFeed.FeedURL)),
			slog.Any("error", localizedError.Error()),
		)
		return getTranslatedLocalizedError(store, userID, originalFeed, localizedError)
	}

	if store.AnotherFeedURLExists(userID, originalFeed.ID, responseHandler.EffectiveURL()) {
		localizedError := locale.NewLocalizedErrorWrapper(ErrDuplicatedFeed, "error.duplicated_feed")
		return getTranslatedLocalizedError(store, userID, originalFeed, localizedError)
	}

	if ignoreHTTPCache || responseHandler.IsModified(originalFeed.EtagHeader, originalFeed.LastModifiedHeader) {
		slog.Debug("Feed modified",
			slog.Int64("user_id", userID),
			slog.Int64("feed_id", feedID),
			slog.String("etag_header", originalFeed.EtagHeader),
			slog.String("last_modified_header", originalFeed.LastModifiedHeader),
		)

		responseBody := fetchedBody
		var localizedError *locale.LocalizedErrorWrapper
		if !reliable {
			responseBody, localizedError = responseHandler.ReadBody(config.Opts.HTTPClientMaxBodySize())
		}
		if localizedError != nil {
			slog.Warn("Unable to fetch feed", slog.String("feed_url", urllib.RedactedURL(originalFeed.FeedURL)), slog.Any("error", localizedError.Error()))
			return getTranslatedLocalizedError(store, userID, originalFeed, localizedError)
		}

		updatedFeed, parseErr := parser.ParseFeed(responseHandler.EffectiveURL(), bytes.NewReader(responseBody))
		if parseErr != nil {
			localizedError := locale.NewLocalizedErrorWrapper(parseErr, "error.unable_to_parse_feed", parseErr)
			if errors.Is(parseErr, parser.ErrFeedFormatNotDetected) {
				localizedError = locale.NewLocalizedErrorWrapper(parseErr, "error.feed_format_not_detected", parseErr)
			}
			return getTranslatedLocalizedError(store, userID, originalFeed, localizedError)
		}

		refreshDelay := max(updatedFeed.TTL, responseHandler.CacheControlMaxAge(), responseHandler.Expires())
		if err := applyFeedRefresh(store, originalFeed, updatedFeed, weeklyEntryCount, refreshDelay, forceRefresh); err != nil {
			return err
		}
		originalFeed.EtagHeader = responseHandler.ETag()
		originalFeed.LastModifiedHeader = responseHandler.LastModified()
	} else {
		slog.Debug("Feed not modified",
			slog.Int64("user_id", userID),
			slog.Int64("feed_id", feedID),
		)

		// Last-Modified may be updated even if ETag is not. In this case, per
		// RFC9111 sections 3.2 and 4.3.4, the stored response must be updated.
		if responseHandler.LastModified() != "" {
			originalFeed.LastModifiedHeader = responseHandler.LastModified()
		}
	}

	return finishFeedRefresh(store, originalFeed)
}

func finishFeedRefresh(store *storage.Storage, originalFeed *model.Feed) *locale.LocalizedErrorWrapper {
	originalFeed.ResetErrorCounter()

	update := store.UpdateFeed
	if os.Getenv("FOLO_ENABLED") == "1" {
		update = store.UpdateFeedPollState
	}
	if storeErr := update(originalFeed); storeErr != nil {
		localizedError := locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
		return getTranslatedLocalizedError(store, originalFeed.UserID, originalFeed, localizedError)
	}

	return nil
}

func applyFeedRefresh(store *storage.Storage, originalFeed, updatedFeed *model.Feed, weeklyEntryCount int, refreshDelay time.Duration, forceRefresh bool) *locale.LocalizedErrorWrapper {
	userID, feedID := originalFeed.UserID, originalFeed.ID

	// Set the next check at with updated arguments.
	calculatedNextCheckInterval := originalFeed.ScheduleNextCheck(weeklyEntryCount, refreshDelay)

	slog.Debug("Updated next check date",
		slog.Int64("user_id", userID),
		slog.Int64("feed_id", feedID),
		slog.String("feed_url", urllib.RedactedURL(originalFeed.FeedURL)),
		slog.Int("refresh_delay_in_minutes", int(refreshDelay.Minutes())),
		slog.Int("calculated_next_check_interval_in_minutes", int(calculatedNextCheckInterval.Minutes())),
		slog.Time("new_next_check_at", originalFeed.NextCheckAt),
	)

	originalFeed.Entries = updatedFeed.Entries
	processor.ProcessFeedEntries(store, originalFeed, userID, forceRefresh)

	// We don't update existing entries when the crawler is enabled (we crawl only inexisting entries).
	// We also skip updating existing entries if the feed has ignore_entry_updates enabled.
	// Unless it is forced to refresh.
	updateExistingEntries := forceRefresh || (!originalFeed.Crawler && !originalFeed.IgnoreEntryUpdates)
	newEntries, storeErr := store.RefreshFeedEntries(originalFeed.UserID, originalFeed.ID, originalFeed.Entries, updateExistingEntries)
	if storeErr != nil {
		localizedError := locale.NewLocalizedErrorWrapper(storeErr, "error.database_error", storeErr)
		return getTranslatedLocalizedError(store, userID, originalFeed, localizedError)
	}

	userIntegrations, intErr := store.Integration(userID)
	if intErr != nil {
		slog.Error("Fetching integrations failed; the refresh process will go on, but no integrations will run this time",
			slog.Int64("user_id", userID),
			slog.Int64("feed_id", feedID),
			slog.Any("error", intErr),
		)
	} else if userIntegrations != nil && len(newEntries) > 0 {
		go integration.PushEntries(originalFeed, newEntries, userIntegrations)
	}

	originalFeed.Language = updatedFeed.Language
	originalFeed.IconURL = updatedFeed.IconURL
	iconChecker := icon.NewIconChecker(store, originalFeed)
	if forceRefresh {
		iconChecker.UpdateOrCreateFeedIcon()
	} else {
		iconChecker.CreateFeedIconIfMissing()
	}
	return nil
}
